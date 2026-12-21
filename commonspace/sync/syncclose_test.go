package sync

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/config"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/commonspace/peermanager/mock_peermanager"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/any-sync/testutil/anymock"
	"github.com/anyproto/any-sync/util/multiqueue"
	"github.com/anyproto/any-sync/util/syncqueues"
)

var closePeerCtx = peer.CtxWithPeerId(context.Background(), "peerId")

// entryPoint is a way for a call to reach the sync handler.
type entryPoint struct {
	name   string
	method string
	// start makes one call reach the handler; the channel, when there is one,
	// gives what the entry point returns
	start func(t *testing.T, f *closeFixture) <-chan error
}

var entryPoints = []entryPoint{
	{
		name:   "head update",
		method: "HandleHeadUpdate",
		start: func(t *testing.T, f *closeFixture) <-chan error {
			require.NoError(t, f.HandleMessage(closePeerCtx, &testMessage{objectId: "objectId"}))
			return nil
		},
	},
	{
		name:   "stream request",
		method: "HandleStreamRequest",
		start: func(t *testing.T, f *closeFixture) <-chan error {
			return goErr(func() error {
				return f.HandleStreamRequest(closePeerCtx, closeRequest(), &testStream{ctx: closePeerCtx})
			})
		},
	},
	{
		name:   "queued request",
		method: "ApplyRequest",
		start: func(t *testing.T, f *closeFixture) <-chan error {
			require.NoError(t, f.QueueRequest(context.Background(), closeRequest()))
			return nil
		},
	},
	{
		name:   "sent request",
		method: "SendStreamRequest",
		start: func(t *testing.T, f *closeFixture) <-chan error {
			return goErr(func() error {
				return f.SendRequest(context.Background(), closeRequest(), f.handler.collector)
			})
		},
	},
	{
		name:   "response collector",
		method: "CollectResponse",
		start: func(t *testing.T, f *closeFixture) <-chan error {
			f.handler.respond = true
			return goErr(func() error {
				return f.SendRequest(context.Background(), closeRequest(), blockingCollector{h: f.handler})
			})
		},
	},
}

func TestSyncService_StopHandlers(t *testing.T) {
	for _, ep := range entryPoints {
		bubble(t, ep.name+": the call ends before the service closes", func(t *testing.T) {
			f := newCloseFixture(t)
			f.handler.cleanup = time.Second
			res := ep.start(t, f)
			c := recv(t, f.handler.calls)

			start := time.Now()
			f.StopHandlers(context.Background())
			assert.Equal(t, time.Second, time.Since(start))
			requireDone(t, c.done, "the call returned before the stop")
			assert.ErrorIs(t, c.ctx.Err(), context.Canceled)
			if res != nil {
				assert.ErrorIs(t, recv(t, res), context.Canceled)
			}
			f.handler.respond = true
			assert.ErrorIs(t, f.SendRequest(context.Background(), closeRequest(), f.handler.collector), ErrClosed)
			assert.Empty(t, f.handler.collector.responses, "the refused send collected a response")
		})
		bubble(t, ep.name+": close does not wait again for a call that ignored the stop", func(t *testing.T) {
			f := newCloseFixture(t)
			f.handler.ignoreCancel = true
			ep.start(t, f)
			c := recv(t, f.handler.calls)

			start := time.Now()
			f.StopHandlers(context.Background())
			assert.Equal(t, testCloseTimeout, time.Since(start))
			require.NoError(t, f.space.Close(context.Background()))
			assert.Equal(t, testCloseTimeout, time.Since(start))
			requireBlocked(t, c.done, "the call")

			close(c.release)
			recv(t, c.done)
		})
		bubble(t, ep.name+": with no close timeout the call is cancelled and not awaited", func(t *testing.T) {
			f := newCloseFixtureTimeout(t, 0)
			f.handler.cleanup = time.Second
			ep.start(t, f)
			c := recv(t, f.handler.calls)

			start := time.Now()
			require.NoError(t, f.space.Close(context.Background()))
			assert.Zero(t, time.Since(start))
			synctest.Wait()
			assert.ErrorIs(t, c.ctx.Err(), context.Canceled)
			requireBlocked(t, c.done, "the call")
			assert.ErrorIs(t, f.SendRequest(context.Background(), closeRequest(), f.handler.collector), ErrClosed)

			time.Sleep(time.Second)
			recv(t, c.done)
		})
	}
}

// TestSyncService_StopHandlers_Broadcast checks that the stop leaves
// broadcasts alone and that a head update queued after it reaches no handler.
func TestSyncService_StopHandlers_Broadcast(t *testing.T) {
	bubble(t, "a broadcast after the stop goes out; a head update is queued and dropped", func(t *testing.T) {
		f := newCloseFixture(t)
		f.StopHandlers(context.Background())
		msg := &testMessage{objectId: "objectId"}
		f.peerManager.EXPECT().BroadcastMessage(gomock.Any(), msg).Return(nil)
		assert.NoError(t, f.BroadcastMessage(context.Background(), msg))
		assert.NoError(t, f.HandleMessage(closePeerCtx, &testMessage{objectId: "objectId"}))
		synctest.Wait()
		select {
		case c := <-f.handler.calls:
			require.Failf(t, "the handler was called", "method %s", c.method)
		default:
		}
	})
}

// TestRequestManager_SendRequest checks that a request manager made by
// NewRequestManager sends and collects the response.
func TestRequestManager_SendRequest(t *testing.T) {
	h := newBlockingHandler()
	h.respond = true
	manager := NewRequestManager(h, &syncMetric{}, nil, nil)
	require.NoError(t, manager.SendRequest(context.Background(), closeRequest(), h.collector))
	require.Len(t, h.collector.responses, 1)
	assert.Equal(t, "response", h.collector.responses[0].resp.(*testResponse).msg)
}

func TestSyncService_Close(t *testing.T) {
	for _, ep := range entryPoints {
		bubble(t, ep.name+": close cancels the call and returns after it", func(t *testing.T) {
			f := newCloseFixture(t)
			f.handler.cleanup = time.Second
			res := ep.start(t, f)
			c := recv(t, f.handler.calls)
			require.Equal(t, ep.method, c.method)
			require.NoError(t, c.ctx.Err())

			start := time.Now()
			require.NoError(t, f.space.Close(context.Background()))
			assert.Equal(t, time.Second, time.Since(start), "close waits for the call to clean up")
			requireDone(t, c.done, "the call returned before close")
			assert.ErrorIs(t, c.ctx.Err(), context.Canceled)
			if res != nil {
				assert.ErrorIs(t, recv(t, res), context.Canceled)
			}
		})
		bubble(t, ep.name+": a call that ignores cancel holds close for the timeout", func(t *testing.T) {
			f := newCloseFixture(t)
			f.handler.ignoreCancel = true
			res := ep.start(t, f)
			c := recv(t, f.handler.calls)
			require.Equal(t, ep.method, c.method)

			start := time.Now()
			require.NoError(t, f.space.Close(context.Background()))
			assert.Equal(t, testCloseTimeout, time.Since(start))
			assert.ErrorIs(t, c.ctx.Err(), context.Canceled, "the call is asked to stop")
			requireBlocked(t, c.done, "the call")

			close(c.release)
			recv(t, c.done)
			if res != nil {
				assert.NoError(t, recv(t, res))
			}
		})
	}
	bubble(t, "after close every entry point is refused", func(t *testing.T) {
		f := newCloseFixture(t)
		require.NoError(t, f.space.Close(context.Background()))

		assert.ErrorIs(t, f.HandleMessage(closePeerCtx, &testMessage{objectId: "objectId"}), multiqueue.ErrClosed)
		// the guard of the request and the limit of the peer are given back: a refused
		// request is never a duplicate, and the peer never runs out of requests
		for range 30 {
			res := goErr(func() error {
				return f.HandleStreamRequest(closePeerCtx, closeRequest(), &testStream{ctx: closePeerCtx})
			})
			require.ErrorIs(t, recv(t, res), ErrClosed)
		}
		res := goErr(func() error {
			return f.SendRequest(context.Background(), closeRequest(), f.handler.collector)
		})
		assert.ErrorIs(t, recv(t, res), ErrClosed)
		// the pool of the parent app runs the queued action, the gate refuses it
		require.NoError(t, f.QueueRequest(context.Background(), closeRequest()))
		synctest.Wait()

		requireNoCall(t, f.handler)
		state := f.metric.SyncMetricState()
		assert.Zero(t, state.IncomingMsgCount)
		assert.Zero(t, state.IncomingReqCount)
		assert.Zero(t, state.OutgoingReqCount)
		assert.Zero(t, state.TotalSize)
	})
	bubble(t, "a request that ApplyRequest sends ends with it", func(t *testing.T) {
		f := newCloseFixture(t)
		f.handler.nested = sendFirst
		require.NoError(t, f.QueueRequest(context.Background(), closeRequest()))
		c := recv(t, f.handler.calls)
		require.Equal(t, "SendStreamRequest", c.method)

		start := time.Now()
		require.NoError(t, f.space.Close(context.Background()))
		assert.Zero(t, time.Since(start))
		requireDone(t, c.done, "the sent request")
		assert.ErrorIs(t, recv(t, f.handler.sent), context.Canceled)
	})
	bubble(t, "a request that ApplyRequest sends after close is refused", func(t *testing.T) {
		f := newCloseFixture(t)
		f.handler.nested = sendAfterCancel
		require.NoError(t, f.QueueRequest(context.Background(), closeRequest()))
		c := recv(t, f.handler.calls)
		require.Equal(t, "ApplyRequest", c.method)

		start := time.Now()
		require.NoError(t, f.space.Close(context.Background()))
		assert.Zero(t, time.Since(start))
		assert.ErrorIs(t, recv(t, f.handler.sent), ErrClosed)
		requireNoCall(t, f.handler)
	})
	bubble(t, "a head update refused after close goes back to the pool", func(t *testing.T) {
		f := newCloseFixture(t)
		require.NoError(t, f.HandleMessage(closePeerCtx, &testMessage{objectId: "objectId"}))
		c := recv(t, f.handler.calls)
		require.Equal(t, "HandleHeadUpdate", c.method)
		// queued behind the blocked update of the same object
		queued := pooledHeadUpdate(t, "objectId")
		require.NoError(t, f.HandleMessage(closePeerCtx, queued))

		require.NoError(t, f.space.Close(context.Background()))
		// the queue of the object hands the update to the closed gate and ends
		synctest.Wait()
		assert.Nil(t, queued.Bytes)
		requireNoCall(t, f.handler)
		assert.Zero(t, f.metric.SyncMetricState().IncomingMsgCount)
	})
}

// TestSyncService_HandleMessage_NotQueued: a head update the receive queue
// does not take goes back to the pool.
func TestSyncService_HandleMessage_NotQueued(t *testing.T) {
	bubble(t, "after close", func(t *testing.T) {
		f := newCloseFixture(t)
		require.NoError(t, f.space.Close(context.Background()))
		update := pooledHeadUpdate(t, "objectId")
		assert.ErrorIs(t, f.HandleMessage(closePeerCtx, update), multiqueue.ErrClosed)
		assert.Nil(t, update.Bytes)
	})
	bubble(t, "on a full queue", func(t *testing.T) {
		// the queue of an object holds this many updates behind the one in the handler
		const queueSize = 100
		f := newCloseFixture(t)
		require.NoError(t, f.HandleMessage(closePeerCtx, &testMessage{objectId: "objectId"}))
		c := recv(t, f.handler.calls)
		for range queueSize {
			require.NoError(t, f.HandleMessage(closePeerCtx, &testMessage{objectId: "objectId"}))
		}
		update := pooledHeadUpdate(t, "objectId")
		require.NoError(t, f.HandleMessage(closePeerCtx, update), "a dropped update is no error")
		assert.Nil(t, update.Bytes)

		close(c.release)
		for range queueSize {
			close(recv(t, f.handler.calls).release)
		}
		synctest.Wait()
		requireNoCall(t, f.handler)
	})
}

// closeFixture is a sync service in a space app whose parent holds the sync
// queues, as a space of a running node or client has them.
type closeFixture struct {
	*syncService
	parent      *app.App
	space       *app.App
	handler     *blockingHandler
	peerManager *mock_peermanager.MockPeerManager
}

func newCloseFixture(t *testing.T) *closeFixture {
	return newCloseFixtureTimeout(t, testCloseTimeout)
}

// newCloseFixtureTimeout is a fixture whose space config has the given
// handlers close timeout.
func newCloseFixtureTimeout(t *testing.T, closeTimeout time.Duration) *closeFixture {
	ctrl := gomock.NewController(t)
	nodeConf := mock_nodeconf.NewMockService(ctrl)
	anymock.ExpectComp(nodeConf.EXPECT(), nodeconf.CName)
	nodeConf.EXPECT().Configuration().Return(nodeconf.Configuration{})
	peerManager := mock_peermanager.NewMockPeerManager(ctrl)
	anymock.ExpectComp(peerManager.EXPECT(), peermanager.CName)

	f := &closeFixture{
		syncService: NewSyncService().(*syncService),
		parent:      &app.App{},
		handler:     newBlockingHandler(),
		peerManager: peerManager,
	}
	f.parent.Register(&accounttest.AccountTestService{}).
		Register(spaceConfig{config.Config{HandlersCloseTimeout: int(closeTimeout / time.Second)}}).
		Register(nodeConf).
		Register(syncqueues.New())
	require.NoError(t, f.parent.Start(context.Background()))
	// the action pool runs its first gc at start, and a gc closes a peer queue that
	// has not served yet: requests wait for it to end
	synctest.Wait()
	f.space = f.parent.ChildApp()
	f.space.Register(peerManager).
		Register(&spacestate.SpaceState{SpaceId: "spaceId"}).
		Register(f.syncService).
		Register(f.handler)
	require.NoError(t, f.space.Start(context.Background()))
	t.Cleanup(func() {
		close(f.handler.stop)
		require.NoError(t, f.space.Close(context.Background()))
		require.NoError(t, f.parent.Close(context.Background()))
	})
	return f
}

// nestedMode tells when ApplyRequest sends its request through the request
// sender, as objectsync does.
type nestedMode int

const (
	sendNone nestedMode = iota
	// sendFirst sends the request at once and returns what it gave
	sendFirst
	// sendAfterCancel blocks until its context ends, then sends the request
	sendAfterCancel
)

// blockingHandler is a sync handler whose calls block until they are released,
// until their context ends (unless ignoreCancel) or until the handler stops.
type blockingHandler struct {
	calls     chan *handlerCall
	stop      chan struct{}
	sent      chan error
	collector *testResponseCollector
	// cleanup is how long a call works after its context ends
	cleanup      time.Duration
	nested       nestedMode
	ignoreCancel bool
	// respond makes SendStreamRequest hand receive a stream with one
	// response instead of blocking
	respond bool
}

func newBlockingHandler() *blockingHandler {
	return &blockingHandler{
		calls:     make(chan *handlerCall, 16),
		stop:      make(chan struct{}),
		sent:      make(chan error, 16),
		collector: &testResponseCollector{},
	}
}

func (h *blockingHandler) Init(a *app.App) error { return nil }

func (h *blockingHandler) Name() string { return syncdeps.CName }

func (h *blockingHandler) HandleHeadUpdate(ctx context.Context, headUpdate drpc.Message) (syncdeps.Request, error) {
	return nil, h.block(ctx, "HandleHeadUpdate")
}

func (h *blockingHandler) HandleStreamRequest(ctx context.Context, rq syncdeps.Request, updater syncdeps.QueueSizeUpdater, sendResponse func(resp proto.Message) error) (syncdeps.Request, error) {
	return nil, h.block(ctx, "HandleStreamRequest")
}

func (h *blockingHandler) ApplyRequest(ctx context.Context, rq syncdeps.Request, requestSender syncdeps.RequestSender) error {
	switch h.nested {
	case sendFirst:
	case sendAfterCancel:
		_ = h.block(ctx, "ApplyRequest")
	default:
		return h.block(ctx, "ApplyRequest")
	}
	err := requestSender.SendRequest(ctx, rq, h.collector)
	h.sent <- err
	return err
}

func (h *blockingHandler) SendStreamRequest(ctx context.Context, rq syncdeps.Request, receive func(stream drpc.Stream) error) error {
	if h.respond {
		return receive(&testStream{ctx: ctx, toSend: []*testResponse{{msg: "response"}}})
	}
	return h.block(ctx, "SendStreamRequest")
}

// block announces the call and waits for its end.
func (h *blockingHandler) block(ctx context.Context, method string) error {
	c := &handlerCall{ctx: ctx, release: make(chan struct{}), done: make(chan struct{}), method: method}
	defer close(c.done)
	h.calls <- c
	cancelled := ctx.Done()
	if h.ignoreCancel {
		cancelled = nil
	}
	select {
	case <-c.release:
		return nil
	case <-h.stop:
		return nil
	case <-cancelled:
		time.Sleep(h.cleanup)
		return ctx.Err()
	}
}

// handlerCall is a call of blockingHandler in flight.
type handlerCall struct {
	ctx     context.Context
	release chan struct{}
	// done is closed when the call returns
	done   chan struct{}
	method string
}

// blockingCollector is a response collector whose CollectResponse is a
// blocking call of h.
type blockingCollector struct {
	h *blockingHandler
}

func (c blockingCollector) NewResponse() syncdeps.Response {
	return &testResponse{}
}

func (c blockingCollector) CollectResponse(ctx context.Context, peerId, objectId string, resp syncdeps.Response) error {
	return c.h.block(ctx, "CollectResponse")
}

func closeRequest() *testRequest {
	return &testRequest{peerId: "peerId", objectId: "objectId"}
}

// pooledHeadUpdate returns a head update whose message comes from the pool,
// as a stream reads it.
func pooledHeadUpdate(t *testing.T, objectId string) *objectmessages.HeadUpdate {
	data, err := (&spacesyncproto.ObjectSyncMessage{SpaceId: "spaceId", ObjectId: objectId, Payload: []byte("payload")}).MarshalVT()
	require.NoError(t, err)
	update := &objectmessages.HeadUpdate{}
	msg, err := update.ProtoMessage()
	require.NoError(t, err)
	require.NoError(t, msg.UnmarshalVT(data))
	require.NoError(t, update.SetProtoMessage(msg))
	require.NotEmpty(t, update.Bytes)
	return update
}

// testCloseTimeout is the handlers close timeout of the fixture's space.
const testCloseTimeout = 3 * time.Second

// spaceConfig is the config component of the fixture.
type spaceConfig struct{ config.Config }

func (c spaceConfig) Init(*app.App) error { return nil }
func (c spaceConfig) Name() string        { return "config" }
func (c spaceConfig) GetSpace() config.Config {
	return c.Config
}

// goErr runs f in a goroutine and returns its error.
func goErr(f func() error) <-chan error {
	res := make(chan error, 1)
	go func() { res <- f() }()
	return res
}

// requireDone fails when ch is not closed yet.
func requireDone(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	default:
		require.Failf(t, "not done", "%s has not returned", what)
	}
}

// requireNoCall fails when a call has reached h.
func requireNoCall(t *testing.T, h *blockingHandler) {
	t.Helper()
	select {
	case c := <-h.calls:
		require.Failf(t, "unexpected call", "%s reached the handler", c.method)
	default:
	}
}
