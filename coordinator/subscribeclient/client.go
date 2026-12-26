//go:generate mockgen -destination mock_subscribeclient/mock_subscribeclient.go github.com/anyproto/any-sync/coordinator/subscribeclient SubscribeClientService
package subscribeclient

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
	"github.com/anyproto/any-sync/nodeconf"
	"go.uber.org/zap"
)

const CName = "common.subscribeclient"

var log = logger.NewNamed(CName)

func New() SubscribeClientService {
	return new(subscribeClient)
}

type EventCallback func(*coordinatorproto.NotifySubscribeEvent)

type SubscribeClientService interface {
	Subscribe(eventType coordinatorproto.NotifyEventType, callback EventCallback) error
	app.ComponentRunnable
}

type subscribeClient struct {
	nodeconf nodeconf.Service
	pool     pool.Pool

	mucb      sync.Mutex
	callbacks map[coordinatorproto.NotifyEventType]EventCallback

	mu        sync.Mutex
	stream    *stream
	ctx       context.Context
	ctxCancel context.CancelFunc
	close     chan struct{}
	running   bool
}

func (s *subscribeClient) Init(a *app.App) (err error) {
	s.pool = a.MustComponent(pool.CName).(pool.Pool)
	s.nodeconf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	s.ctx, s.ctxCancel = context.WithCancel(context.Background())
	s.close = make(chan struct{})

	s.callbacks = make(map[coordinatorproto.NotifyEventType]EventCallback)
	return
}

func (s *subscribeClient) Name() (name string) {
	return CName
}

func (s *subscribeClient) Run(ctx context.Context) error {
	s.mu.Lock()
	s.running = true
	s.mu.Unlock()
	go s.streamWatcher()
	return nil
}

func (s *subscribeClient) Close(_ context.Context) (err error) {
	// first, so that streamWatcher doesn't open the closed stream again
	s.ctxCancel()
	s.mu.Lock()
	running := s.running
	if s.stream != nil {
		_ = s.stream.Close()
	}
	s.mu.Unlock()
	// s.close is closed by streamWatcher, which only exists after Run: app.Start
	// closes components it never ran
	if running {
		<-s.close
	}
	return nil
}

func (s *subscribeClient) Subscribe(eventType coordinatorproto.NotifyEventType, callback EventCallback) error {
	s.mucb.Lock()
	defer s.mucb.Unlock()

	_, ok := s.callbacks[eventType]
	if ok {
		return fmt.Errorf("event type %s is already registered", eventType.String())
	}

	s.callbacks[eventType] = callback
	return nil
}

func (s *subscribeClient) openStream(ctx context.Context) (st *stream, err error) {
	log.Warn("streamWatcher: trying to connect")
	pr, err := s.pool.GetOneOf(ctx, s.nodeconf.CoordinatorPeers())
	if err != nil {
		log.Warn("streamWatcher: pool error", zap.Error(err))
		return nil, err
	}
	pr.SetTTL(time.Hour * 24)
	dc, err := peer.AcquireStreamConn(ctx, pr)
	if err != nil {
		log.Warn("streamWatcher: drpc conn error")
		return nil, err
	}
	req := &coordinatorproto.NotifySubscribeRequest{
		EventType: coordinatorproto.NotifyEventType_InboxNewMessageEvent,
	}
	rpcStream, err := coordinatorproto.NewDRPCCoordinatorClient(dc).NotifySubscribe(ctx, req)
	if err != nil {
		log.Warn("streamWatcher: notify subscribe error")
		return nil, rpcerr.Unwrap(err)
	}
	return runStream(rpcStream), nil
}

func (s *subscribeClient) streamWatcher() {
	defer close(s.close)
	var i int
	for s.ctx.Err() == nil {
		log.Info("streamWatcher: open inbox stream")
		started := time.Now()
		st, err := s.openStream(s.ctx)
		if err == nil {
			s.mu.Lock()
			s.stream = st
			s.mu.Unlock()
			// if stream is error or shutdown, we continue to retry via openStream
			// we exit only in case of s.close, i.e. client component close
			err = s.streamReader()
			log.Error("streamWatcher: error, continue", zap.Error(err))
			if time.Since(started) >= peer.StreamRetryInterval {
				i = 0
				continue
			}
		}
		// can't open stream or it ended too soon, we will retry until success connection or close
		if i < 60 {
			i++
		}
		sleepTime := time.Second * time.Duration(i)

		select {
		case <-time.After(sleepTime):
			log.Error("streamWatcher: subscribe watch error, retry", zap.Error(err), zap.Duration("waitTime", sleepTime))
		case <-s.ctx.Done():
			log.Info("streamWatcher: ctx.Done, closing", zap.Error(err))
			return
		}
	}
}

func (s *subscribeClient) streamReader() error {
	for {
		event, err := s.stream.WaitNotifyEvents(s.ctx)
		if err != nil {
			return err
		}
		s.mucb.Lock()

		if receiver, ok := s.callbacks[event.EventType]; ok {
			receiver(event)
		} else {
			log.Warn("unipmlemented event type", zap.String("event", fmt.Sprintf("%#v", event)))
		}
		s.mucb.Unlock()
	}
}
