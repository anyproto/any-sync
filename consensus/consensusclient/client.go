//go:generate mockgen -destination mock_consensusclient/mock_consensusclient.go github.com/anyproto/any-sync/consensus/consensusclient Service
package consensusclient

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
	"github.com/anyproto/any-sync/nodeconf"
)

const CName = "consensus.consensusclient"

// closeTimeout is how long Close waits for the stream watcher
const closeTimeout = 10 * time.Second

var log = logger.NewNamed(CName)

var (
	ErrWatcherExists    = errors.New("watcher exists")
	ErrWatcherNotExists = errors.New("watcher not exists")
)

func New() Service {
	return new(service)
}

// Watcher watches new events by specified logId
type Watcher interface {
	AddConsensusRecords(recs []*consensusproto.RawRecordWithId)
	AddConsensusError(err error)
}

type Service interface {
	// AddLog adds new log to consensus servers
	AddLog(ctx context.Context, logId string, rec *consensusproto.RawRecordWithId) (err error)
	// DeleteLog deletes the log from the consensus node
	DeleteLog(ctx context.Context, logId string) (err error)
	// AddRecord adds new record to consensus servers
	AddRecord(ctx context.Context, logId string, rec *consensusproto.RawRecord) (record *consensusproto.RawRecordWithId, err error)
	// Watch starts watching to given logId and calls watcher when any relative event received
	Watch(logId string, w Watcher) (err error)
	// UnWatch stops watching given logId and removes watcher
	UnWatch(logId string) (err error)
	app.ComponentRunnable
}

type service struct {
	pool     pool.Pool
	nodeconf nodeconf.Service

	watchers map[string]Watcher
	stream   *stream
	mu       sync.Mutex

	ctx       context.Context
	ctxCancel context.CancelFunc
	done      chan struct{} // closed when streamWatcher returns
}

func (s *service) Init(a *app.App) (err error) {
	s.pool = a.MustComponent(pool.CName).(pool.Pool)
	s.nodeconf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	s.watchers = make(map[string]Watcher)
	s.ctx, s.ctxCancel = context.WithCancel(context.Background())
	return nil
}

func (s *service) Name() (name string) {
	return CName
}

func (s *service) Run(_ context.Context) error {
	s.done = make(chan struct{})
	go s.streamWatcher()
	return nil
}

func (s *service) doClient(ctx context.Context, fn func(cl consensusproto.DRPCConsensusClient) error) error {
	peer, err := s.pool.GetOneOf(ctx, s.nodeconf.ConsensusPeers())
	if err != nil {
		return err
	}
	dc, err := peer.AcquireDrpcConn(ctx)
	if err != nil {
		return err
	}
	defer peer.ReleaseDrpcConn(ctx, dc)
	return fn(consensusproto.NewDRPCConsensusClient(dc))
}

func (s *service) AddLog(ctx context.Context, logId string, rec *consensusproto.RawRecordWithId) (err error) {
	return s.doClient(ctx, func(cl consensusproto.DRPCConsensusClient) error {
		if _, err = cl.LogAdd(ctx, &consensusproto.LogAddRequest{
			LogId:  logId,
			Record: rec,
		}); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
}

func (s *service) DeleteLog(ctx context.Context, logId string) (err error) {
	return s.doClient(ctx, func(cl consensusproto.DRPCConsensusClient) error {
		if _, err = cl.LogDelete(ctx, &consensusproto.LogDeleteRequest{
			LogId: logId,
		}); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
}

func (s *service) AddRecord(ctx context.Context, logId string, rec *consensusproto.RawRecord) (record *consensusproto.RawRecordWithId, err error) {
	err = s.doClient(ctx, func(cl consensusproto.DRPCConsensusClient) error {
		if record, err = cl.RecordAdd(ctx, &consensusproto.RecordAddRequest{
			LogId:  logId,
			Record: rec,
		}); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) Watch(logId string, w Watcher) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.watchers[logId]; ok {
		return ErrWatcherExists
	}
	s.watchers[logId] = w
	if s.stream != nil {
		if wErr := s.stream.WatchIds([]string{logId}); wErr != nil {
			log.Warn("WatchIds error", zap.Error(wErr))
		}
	}
	return
}

func (s *service) UnWatch(logId string) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.watchers[logId]; !ok {
		return ErrWatcherNotExists
	}
	delete(s.watchers, logId)
	if s.stream != nil {
		if wErr := s.stream.UnwatchIds([]string{logId}); wErr != nil {
			log.Warn("UnWatchIds error", zap.Error(wErr))
		}
	}
	return
}

func (s *service) openStream(ctx context.Context) (st *stream, err error) {
	pr, err := s.pool.GetOneOf(ctx, s.nodeconf.ConsensusPeers())
	if err != nil {
		return nil, err
	}
	pr.SetTTL(time.Hour * 24)
	dc, err := peer.AcquireStreamConn(ctx, pr)
	if err != nil {
		return nil, err
	}
	rpcStream, err := consensusproto.NewDRPCConsensusClient(dc).LogWatch(ctx)
	if err != nil {
		return nil, rpcerr.Unwrap(err)
	}
	return runStream(rpcStream), nil
}

func (s *service) streamWatcher() {
	defer close(s.done)
	var i int
	for s.ctx.Err() == nil {
		started := time.Now()
		maxWait := 60
		// open stream
		st, err := s.openStream(s.ctx)
		if err == nil {
			err = s.watchStream(st)
			if time.Since(started) >= peer.StreamRetryInterval {
				i = 0
				continue
			}
			// the server is up, and spaces wait for their logs
			maxWait = 5
		}
		if s.ctx.Err() != nil {
			return
		}
		// can't open stream or it ended too soon, we will retry until success connection or close
		i = min(i+1, maxWait)
		sleepTime := time.Second * time.Duration(i)
		log.Error("watch log error", zap.Error(err), zap.Duration("waitTime", sleepTime))
		select {
		case <-time.After(sleepTime):
		case <-s.ctx.Done():
		}
	}
}

// watchStream reads the stream until it ends
func (s *service) watchStream(st *stream) (err error) {
	// collect ids and setup stream
	s.mu.Lock()
	var logIds = make([]string, 0, len(s.watchers))
	for id := range s.watchers {
		logIds = append(logIds, id)
	}
	s.stream = st
	s.mu.Unlock()

	// restore subscriptions
	if len(logIds) > 0 {
		if err = st.WatchIds(logIds); err != nil {
			log.Error("watch ids error", zap.Error(err))
			_ = st.Close()
			return err
		}
	}

	// read stream
	if err = s.streamReader(); err != nil && s.ctx.Err() == nil {
		log.Error("stream read error", zap.Error(err))
	}
	return err
}

func (s *service) streamReader() error {
	for {
		events := s.stream.WaitLogs()
		if len(events) == 0 {
			return s.stream.Err()
		}
		s.mu.Lock()
		for _, e := range events {
			if err := s.ctx.Err(); err != nil {
				// closed: the events left in the queue aren't handled anymore
				s.mu.Unlock()
				return err
			}
			if w, ok := s.watchers[e.LogId]; ok {
				if e.Error == nil {
					w.AddConsensusRecords(e.Records)
				} else {
					w.AddConsensusError(rpcerr.Err(uint64(e.Error.Error)))
				}
			} else {
				log.Warn("received unexpected log id", zap.String("logId", e.LogId))
			}
		}
		s.mu.Unlock()
	}
}

func (s *service) Close(ctx context.Context) error {
	// ends the stream, too
	s.ctxCancel()
	if s.done == nil {
		// app.Start closes components it never ran
		return nil
	}
	// not for longer, because app.Close panics after a minute: a watcher can be busy with the
	// records, and the name lookup of a dial can't be canceled
	ctx, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()
	select {
	case <-s.done:
	case <-ctx.Done():
		// not an error: that would make the whole app.Close fail
		log.Warn("stream watcher still runs after close", zap.Error(ctx.Err()))
	}
	return nil
}
