package sync

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cheggaaa/mb/v3"
	"go.uber.org/zap"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/config"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/metric"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/multiqueue"
	"github.com/anyproto/any-sync/util/syncqueues"
)

const CName = "common.commonspace.sync"

var log = logger.NewNamed("sync")

var ErrUnexpectedMessage = errors.New("unexpected message")

type SyncService interface {
	app.Component
	BroadcastMessage(ctx context.Context, msg drpc.Message) error
	HandleStreamRequest(ctx context.Context, req syncdeps.Request, stream drpc.Stream) error
	HandleMessage(ctx context.Context, msg drpc.Message) error
	SendRequest(ctx context.Context, rq syncdeps.Request, collector syncdeps.ResponseCollector) error
	QueueRequest(ctx context.Context, rq syncdeps.Request) error
	CloseReceiveQueue(id string) error
	// StopHandlers refuses new handler calls and broadcasts and cancels
	// the ones in flight. The first call then waits for them, for the
	// space config's HandlersCloseTimeout and until ctx ends; a call that
	// ignores its context outlives the wait. The space calls it before
	// its components close.
	StopHandlers(ctx context.Context)
}

type syncService struct {
	receiveQueue multiqueue.MultiQueue[msgCtx]
	manager      RequestManager
	peerManager  peermanager.PeerManager
	nodeConf     nodeconf.NodeConf
	handler      syncdeps.SyncHandler
	// writeGate is nil where every peer may write
	writeGate    syncdeps.WriteGate
	spaceId      string
	metric       *syncMetric
	commonMetric metric.Metric
	// gate holds the handler calls and broadcasts in flight
	gate *callGate
	// closeTimeout is the handlers close timeout, in nanoseconds
	closeTimeout atomic.Int64
	stopOnce     sync.Once
}

type msgCtx struct {
	ctx context.Context
	multiqueue.Sizeable
}

func (m msgCtx) MsgSize() uint64 {
	return m.Sizeable.MsgSize()
}

func NewSyncService() SyncService {
	return &syncService{gate: newCallGate()}
}

func (s *syncService) Name() (name string) {
	return CName
}

func (s *syncService) Init(a *app.App) (err error) {
	s.metric = &syncMetric{}
	s.spaceId = a.MustComponent(spacestate.CName).(*spacestate.SpaceState).SpaceId
	if cfg, ok := a.Component("config").(config.ConfigGetter); ok {
		s.closeTimeout.Store(int64(time.Duration(cfg.GetSpace().HandlersCloseTimeout) * time.Second))
	}
	s.handler = gatedHandler{SyncHandler: a.MustComponent(syncdeps.CName).(syncdeps.SyncHandler), gate: s.gate}
	if s.writeGate, err = syncdeps.WriteGateOf(a); err != nil {
		return err
	}
	s.receiveQueue = multiqueue.New[msgCtx](s.handleIncomingMessage, s.metric, syncdeps.MsgTypeIncoming, 100)
	s.peerManager = a.MustComponent(peermanager.CName).(peermanager.PeerManager)
	s.commonMetric, _ = a.Component(metric.CName).(metric.Metric)
	syncQueues := a.MustComponent(syncqueues.CName).(syncqueues.SyncQueues)
	s.manager = NewRequestManager(s.handler, s.metric, syncQueues.ActionPool(s.spaceId), syncQueues.Limit(s.spaceId))
	return nil
}

func (s *syncService) Run(ctx context.Context) (err error) {
	if s.commonMetric != nil {
		s.commonMetric.RegisterSyncMetric(s.spaceId, s.metric)
	}
	return nil
}

func (s *syncService) StopHandlers(ctx context.Context) {
	s.stopOnce.Do(func() {
		timeout := time.Duration(s.closeTimeout.Load())
		if !s.gate.close(ctx, timeout) && timeout > 0 {
			log.Warn("sync handlers still running after the close wait", zap.String("spaceId", s.spaceId))
		}
	})
}

func (s *syncService) Close(ctx context.Context) (err error) {
	err = s.receiveQueue.Close()
	s.StopHandlers(ctx)
	if s.commonMetric != nil {
		s.commonMetric.UnregisterSyncMetric(s.spaceId)
	}
	s.manager.Close()
	return
}

func (s *syncService) BroadcastMessage(ctx context.Context, msg drpc.Message) error {
	ctx, leave, err := s.gate.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	// ctx ends on return: a send the peer manager queues runs under its own
	return s.peerManager.BroadcastMessage(ctx, msg)
}

func (s *syncService) handleIncomingMessage(msg msgCtx) {
	req, err := s.handler.HandleHeadUpdate(msg.ctx, msg.Sizeable)
	if errors.Is(err, ErrClosed) {
		// the handlers free the update they are given; a refused one is freed here
		if update, ok := msg.Sizeable.(*objectmessages.HeadUpdate); ok {
			objectmessages.FreeHeadUpdate(update)
		}
		return
	}
	if err != nil {
		if s.gate.isClosed() {
			log.Debug("head update dropped by the closing space", zap.Error(err))
		} else {
			log.Error("failed to handle head update", zap.Error(err))
		}
	}
	if req == nil {
		return
	}
	err = s.manager.QueueRequest(req)
	if err != nil {
		log.Error("failed to queue request", zap.Error(err))
	}
}

func (s *syncService) HandleMessage(ctx context.Context, msg drpc.Message) error {
	idMsg, ok := msg.(syncdeps.Message)
	if !ok {
		return ErrUnexpectedMessage
	}
	// asked before the update is queued: a refused one starts no queue for its object
	if s.writeGate != nil && !s.writeGate.AllowPeerWrite(ctx, s.spaceId, syncdeps.WriteHeadUpdate) {
		// the handlers free the update they are given; a dropped one is freed here
		if update, ok := msg.(*objectmessages.HeadUpdate); ok {
			objectmessages.FreeHeadUpdate(update)
		}
		return nil
	}
	objectId := idMsg.ObjectId()
	err := s.receiveQueue.Add(ctx, objectId, msgCtx{
		ctx:      ctx,
		Sizeable: idMsg,
	})
	if err != nil {
		// the handlers free the update they are given; one that was not queued is freed here
		if update, ok := msg.(*objectmessages.HeadUpdate); ok {
			objectmessages.FreeHeadUpdate(update)
		}
	}
	if errors.Is(err, mb.ErrOverflowed) {
		return nil
	}
	return err
}

func (s *syncService) QueueRequest(ctx context.Context, rq syncdeps.Request) error {
	return s.manager.QueueRequest(rq)
}

func (s *syncService) SendRequest(ctx context.Context, rq syncdeps.Request, collector syncdeps.ResponseCollector) error {
	return s.manager.SendRequest(ctx, rq, collector)
}

func (s *syncService) HandleStreamRequest(ctx context.Context, req syncdeps.Request, stream drpc.Stream) error {
	return s.manager.HandleStreamRequest(ctx, req, stream)
}

func (s *syncService) CloseReceiveQueue(id string) error {
	return s.receiveQueue.CloseThread(id)
}
