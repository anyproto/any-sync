package sync

import (
	"context"
	"errors"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
)

// ErrClosed is returned by a handler call that starts after StopHandlers.
// HandleMessage and QueueRequest do not return it: what they queue is
// refused when it runs.
var ErrClosed = errors.New("sync service closed")

// callGate holds the handler calls of one space. Each call runs under a
// context that ends when the gate closes; close refuses new calls,
// cancels the ones inside and waits for them.
type callGate struct {
	mu      sync.Mutex
	closed  bool
	nextId  uint64
	cancels map[uint64]context.CancelFunc
	idle    chan struct{}
}

func newCallGate() *callGate {
	return &callGate{cancels: make(map[uint64]context.CancelFunc)}
}

// enter admits one call. callCtx ends with ctx and with the gate; leave
// must be called once.
func (g *callGate) enter(ctx context.Context) (callCtx context.Context, leave func(), err error) {
	callCtx, cancel := context.WithCancel(ctx)
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		cancel()
		return nil, nil, ErrClosed
	}
	id := g.nextId
	g.nextId++
	g.cancels[id] = cancel
	g.mu.Unlock()
	return callCtx, func() {
		cancel()
		g.mu.Lock()
		delete(g.cancels, id)
		if len(g.cancels) == 0 && g.idle != nil {
			close(g.idle)
			g.idle = nil
		}
		g.mu.Unlock()
	}, nil
}

// isClosed reports whether close has started.
func (g *callGate) isClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

// close refuses new calls and cancels the ones inside before it returns,
// then waits for the gate to empty, for at most timeout and until ctx
// ends. A timeout of zero does not wait. It reports whether the gate
// emptied.
func (g *callGate) close(ctx context.Context, timeout time.Duration) bool {
	g.mu.Lock()
	g.closed = true
	for _, cancel := range g.cancels {
		cancel()
	}
	var idle chan struct{}
	if len(g.cancels) > 0 {
		if g.idle == nil {
			g.idle = make(chan struct{})
		}
		idle = g.idle
	}
	g.mu.Unlock()
	if idle == nil {
		return true
	}
	if timeout <= 0 {
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-idle:
		return true
	case <-timer.C:
	case <-ctx.Done():
	}
	return false
}

// gatedHandler passes every call of the space's sync handler through the
// service's gate.
type gatedHandler struct {
	syncdeps.SyncHandler
	gate *callGate
}

func (h gatedHandler) HandleHeadUpdate(ctx context.Context, headUpdate drpc.Message) (syncdeps.Request, error) {
	ctx, leave, err := h.gate.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	return h.SyncHandler.HandleHeadUpdate(ctx, headUpdate)
}

func (h gatedHandler) HandleStreamRequest(ctx context.Context, rq syncdeps.Request, updater syncdeps.QueueSizeUpdater, sendResponse func(resp proto.Message) error) (syncdeps.Request, error) {
	ctx, leave, err := h.gate.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	return h.SyncHandler.HandleStreamRequest(ctx, rq, updater, sendResponse)
}

func (h gatedHandler) ApplyRequest(ctx context.Context, rq syncdeps.Request, requestSender syncdeps.RequestSender) error {
	ctx, leave, err := h.gate.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	return h.SyncHandler.ApplyRequest(ctx, rq, requestSender)
}

func (h gatedHandler) SendStreamRequest(ctx context.Context, rq syncdeps.Request, receive func(stream drpc.Stream) error) error {
	ctx, leave, err := h.gate.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	return h.SyncHandler.SendStreamRequest(ctx, rq, receive)
}
