package streampool

import (
	"fmt"
	"io"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/net/context"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/debugstat"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/net/streampool/streamhandler"
	"github.com/anyproto/any-sync/net/streampool/testservice"
)

var ctx = context.Background()

func makePeerPair(t *testing.T, fx *fixture, peerId string) (pS, pC peer.Peer) {
	mcS, mcC := rpctest.MultiConnPair(peerId+"server", peerId)
	pS, err := peer.NewPeer(mcS, fx.ts)
	require.NoError(t, err)
	pC, err = peer.NewPeer(mcC, fx.ts)
	require.NoError(t, err)
	return
}

func newClientStream(t *testing.T, fx *fixture, peerId string) (st testservice.DRPCTest_TestStreamClient, p peer.Peer) {
	_, pC := makePeerPair(t, fx, peerId)
	drpcConn, err := pC.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	st, err = testservice.NewDRPCTestClient(drpcConn).TestStream(pC.Context())
	require.NoError(t, err)
	return st, pC
}

func TestStreamPool_AddStream(t *testing.T) {
	t.Run("broadcast incoming", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.Finish(t)

		s1, _ := newClientStream(t, fx, "p1")
		require.NoError(t, fx.AddStream(s1, 100, "space1", "common"))
		s2, _ := newClientStream(t, fx, "p2")
		require.NoError(t, fx.AddStream(s2, 100, "space2", "common"))

		require.NoError(t, fx.Broadcast(ctx, &testservice.StreamMessage{ReqData: "space1"}, "space1"))
		require.NoError(t, fx.Broadcast(ctx, &testservice.StreamMessage{ReqData: "space2"}, "space2"))
		require.NoError(t, fx.Broadcast(ctx, &testservice.StreamMessage{ReqData: "common"}, "common"))

		var serverResults []string
		for i := 0; i < 4; i++ {
			select {
			case msg := <-fx.tsh.receiveCh:
				serverResults = append(serverResults, msg.ReqData)
			case <-time.After(time.Second):
				require.NoError(t, fmt.Errorf("timeout"))
			}
		}

		sort.Strings(serverResults)
		assert.Equal(t, []string{"common", "common", "space1", "space2"}, serverResults)

		assert.NoError(t, s1.Close())
		assert.NoError(t, s2.Close())
	})

	t.Run("send incoming", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.Finish(t)

		s1, p1 := newClientStream(t, fx, "p1")
		defer s1.Close()
		require.NoError(t, fx.AddStream(s1, 100, "space1", "common"))

		require.NoError(t, fx.Send(ctx, &testservice.StreamMessage{ReqData: "test"}, func(ctx context.Context) (peers []peer.Peer, err error) {
			return []peer.Peer{p1}, nil
		}))
		var msg *testservice.StreamMessage
		select {
		case msg = <-fx.tsh.receiveCh:
		case <-time.After(time.Second):
			require.NoError(t, fmt.Errorf("timeout"))
		}
		assert.Equal(t, "test", msg.ReqData)
	})
}

func TestStreamPool_Send(t *testing.T) {
	t.Run("open stream", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.Finish(t)

		pS, _ := makePeerPair(t, fx, "p1")

		require.NoError(t, fx.Send(ctx, &testservice.StreamMessage{ReqData: "should open stream"}, func(ctx context.Context) (peers []peer.Peer, err error) {
			return []peer.Peer{pS}, nil
		}))

		var msg *testservice.StreamMessage
		select {
		case msg = <-fx.tsh.receiveCh:
		case <-time.After(time.Second):
			require.NoError(t, fmt.Errorf("timeout"))
		}
		assert.Equal(t, "should open stream", msg.ReqData)
	})

	t.Run("parallel open stream", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.Finish(t)

		pS, _ := makePeerPair(t, fx, "p1")

		fx.th.streamOpenDelay = time.Second / 3

		var numMsgs = 5

		for i := 0; i < numMsgs; i++ {
			go require.NoError(t, fx.Send(ctx, &testservice.StreamMessage{ReqData: "should open stream"}, func(ctx context.Context) (peers []peer.Peer, err error) {
				return []peer.Peer{pS}, nil
			}))
		}

		var msgs []*testservice.StreamMessage
		for i := 0; i < numMsgs; i++ {
			select {
			case msg := <-fx.tsh.receiveCh:
				msgs = append(msgs, msg)
			case <-time.After(time.Second):
				require.NoError(t, fmt.Errorf("timeout"))
			}
		}
		assert.Len(t, msgs, numMsgs)
		// make sure that we have only one stream
		assert.Equal(t, int32(1), fx.tsh.streamsCount.Load())
	})
	t.Run("parallel open stream error", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.Finish(t)

		pS, _ := makePeerPair(t, fx, "p1")
		_ = pS.Close()

		fx.th.streamOpenDelay = time.Second / 3

		var numMsgs = 5

		var wg sync.WaitGroup
		for i := 0; i < numMsgs; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.Error(t, fx.StreamPool.(*streamPool).sendOne(ctx, pS, &testservice.StreamMessage{ReqData: "should open stream"}))
			}()
		}
		wg.Wait()
	})

}

// noPeerIdHandler opens a stream whose ctx has no peer id, which AddStream refuses.
type noPeerIdHandler struct {
	*testHandler
	stream *fakeStream
	onOpen func()
	opened atomic.Int32
}

func (h *noPeerIdHandler) OpenStream(context.Context, peer.Peer) (stream drpc.Stream, tags []string, queueSize int, err error) {
	h.opened.Add(1)
	if h.onOpen != nil {
		h.onOpen()
	}
	return h.stream, nil, 100, nil
}

func newNoPeerIdFixture(t *testing.T) (pool *streamPool, h *noPeerIdHandler, p peer.Peer) {
	fx := newFixture(t)
	t.Cleanup(func() { fx.Finish(t) })
	st := newFakeStream("")
	st.ctx.Context = context.Background()
	h = &noPeerIdHandler{testHandler: fx.th, stream: st}
	pool = fx.StreamPool.(*streamPool)
	pool.handler = h
	pS, pC := makePeerPair(t, fx, "p1")
	t.Cleanup(func() {
		_ = pS.Close()
		_ = pC.Close()
	})
	return pool, h, pS
}

func (h *noPeerIdHandler) assertRefusedOnce(t *testing.T) {
	t.Helper()
	assert.Equal(t, int32(1), h.opened.Load(), "the waiter must not open again")
	select {
	case <-h.stream.closed:
	default:
		assert.Fail(t, "the refused stream is left open")
	}
}

func TestStreamPool_OpenStreamAddFails(t *testing.T) {
	t.Run("the waiter gets the error", func(t *testing.T) {
		pool, h, p := newNoPeerIdFixture(t)
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()

		_, err := pool.getStreams(ctx, p)
		require.ErrorIs(t, err, peer.ErrPeerIdNotFoundInContext)
		h.assertRefusedOnce(t)
	})
	// A handler that finds a live stream of the peer returns a stream the pool
	// refuses, and the waiters use the live one.
	t.Run("the waiter gets the stream added meanwhile", func(t *testing.T) {
		pool, h, p := newNoPeerIdFixture(t)
		live := newFakeStream(p.Id())
		defer live.Close()
		h.onOpen = func() { assert.NoError(t, pool.AddStream(live, 100)) }
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()

		streams, err := pool.getStreams(ctx, p)
		require.NoError(t, err)
		require.Len(t, streams, 1)
		assert.Same(t, live, streams[0].stream)
		h.assertRefusedOnce(t)
	})
}

// A stream serves every later message of the peer, so its ctx has no log
// fields of the call that opened it.
func TestStreamPool_MessageCtxHasNoOpenerFields(t *testing.T) {
	fx := newFixture(t)
	defer fx.Finish(t)
	h := &ctxHandler{testHandler: fx.th, ctxs: make(chan context.Context, 1)}
	fx.StreamPool.(*streamPool).handler = h
	st := newFakeStream("p1")
	defer st.Close()
	st.ctx.Context = logger.CtxWithFields(st.ctx.Context, zap.String("rootOp", "periodicCall"), zap.String("peerId", "opener"))
	require.NoError(t, fx.AddStream(st, 100))

	msgCtx := nextMessageCtx(t, st, h)
	assert.Equal(t, []zap.Field{zap.String("peerId", "p1")}, logger.CtxGetFields(msgCtx))
}

func TestStreamPool_SendById(t *testing.T) {
	fx := newFixture(t)
	defer fx.Finish(t)

	s1, _ := newClientStream(t, fx, "p1")
	defer s1.Close()
	require.NoError(t, fx.AddStream(s1, 100, "space1", "common"))

	require.NoError(t, fx.SendById(ctx, &testservice.StreamMessage{ReqData: "test"}, "p1"))
	var msg *testservice.StreamMessage
	select {
	case msg = <-fx.tsh.receiveCh:
	case <-time.After(time.Second):
		require.NoError(t, fmt.Errorf("timeout"))
	}
	assert.Equal(t, "test", msg.ReqData)
}

func TestStreamPool_Tags(t *testing.T) {
	fx := newFixture(t)
	defer fx.Finish(t)

	s1, _ := newClientStream(t, fx, "p1")
	defer s1.Close()
	require.NoError(t, fx.AddStream(s1, 100, "t1"))

	s2, _ := newClientStream(t, fx, "p2")
	defer s1.Close()
	require.NoError(t, fx.AddStream(s2, 100, "t2"))

	err := fx.AddTagsCtx(streamCtx(ctx, 1, "p1"), "t3", "t3")
	require.NoError(t, err)
	assert.Equal(t, []uint32{1}, fx.StreamPool.(*streamPool).streamIdsByTag["t3"])

	err = fx.RemoveTagsCtx(streamCtx(ctx, 2, "p2"), "t2")
	require.NoError(t, err)
	assert.Len(t, fx.StreamPool.(*streamPool).streamIdsByTag["t2"], 0)

}

// TestStreamPool_MessageCtx: on a stream whose context has a Done channel of
// its own, neither a child of a message's ctx nor a message starts a
// goroutine, and the ctx ends when the stream closes.
func TestStreamPool_MessageCtx(t *testing.T) {
	const messages = 200
	h := &ctxHandler{testHandler: &testHandler{}, ctxs: make(chan context.Context, 1)}
	s := NewStreamPool(h, StreamConfig{SendQueueSize: 10, DialQueueWorkers: 1, DialQueueSize: 10})
	require.NoError(t, s.Run(ctx))
	defer func() { require.NoError(t, s.Close(ctx)) }()
	start := runtime.NumGoroutine()
	st := newFakeStream("p1")
	require.NoError(t, s.AddStream(st, 10))
	msgCtx := nextMessageCtx(t, st, h)

	before := runtime.NumGoroutine()
	cancels := make([]context.CancelFunc, 100)
	for i := range cancels {
		_, cancels[i] = context.WithCancel(msgCtx)
	}
	grown := runtime.NumGoroutine() - before
	for _, cancel := range cancels {
		cancel()
	}
	assert.Less(t, grown, 50, "goroutines started for 100 children")

	for range messages {
		nextMessageCtx(t, st, h)
	}
	assert.Less(t, runtime.NumGoroutine()-before, messages/2, "goroutines started for %d messages", messages)

	require.NoError(t, st.Close())
	select {
	case <-msgCtx.Done():
	case <-time.After(time.Second):
		require.FailNow(t, "the message ctx did not end with the stream")
	}
	assert.LessOrEqual(t, goroutinesDownTo(start), start, "the goroutines of the stream end with it")
}

func newFixture(t *testing.T) *fixture {
	fx := &fixture{}
	fx.ts = rpctest.NewTestServer()
	fx.tsh = &testServerHandler{receiveCh: make(chan *testservice.StreamMessage, 100)}
	require.NoError(t, testservice.DRPCRegisterTest(fx.ts, fx.tsh))
	fx.th = &testHandler{}
	s := New().(*streamPool)
	s.handler = fx.th
	s.statService = debugstat.NewNoOp()
	s.streamConfig = StreamConfig{
		SendQueueSize:    10,
		DialQueueWorkers: 1,
		DialQueueSize:    10,
	}
	fx.StreamPool = s
	require.NoError(t, fx.StreamPool.Run(context.Background()))
	return fx
}

type fixture struct {
	StreamPool
	th  *testHandler
	tsh *testServerHandler
	ts  *rpctest.TestServer
}

func (fx *fixture) Finish(t *testing.T) {
	require.NoError(t, fx.Close(context.Background()))
}

type testHandler struct {
	streamOpenDelay  time.Duration
	incomingMessages []drpc.Message
	mu               sync.Mutex
}

func (t *testHandler) Init(a *app.App) (err error) {
	return nil
}

func (t *testHandler) Name() (name string) {
	return streamhandler.CName
}

func (t *testHandler) OpenStream(ctx context.Context, p peer.Peer) (stream drpc.Stream, tags []string, queueSize int, err error) {
	if t.streamOpenDelay > 0 {
		time.Sleep(t.streamOpenDelay)
	}
	conn, err := p.AcquireDrpcConn(ctx)
	if err != nil {
		return
	}
	queueSize = 100
	stream, err = testservice.NewDRPCTestClient(conn).TestStream(p.Context())
	return
}

func (t *testHandler) HandleMessage(ctx context.Context, peerId string, msg drpc.Message) (err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.incomingMessages = append(t.incomingMessages, msg)
	return nil
}

func (t *testHandler) DRPCEncoding() drpc.Encoding {
	return nil
}

func (t *testHandler) NewReadMessage() drpc.Message {
	return new(testservice.StreamMessage)
}

type testServerHandler struct {
	receiveCh    chan *testservice.StreamMessage
	streamsCount atomic.Int32
	mu           sync.Mutex
}

func (t *testServerHandler) TestStream(st testservice.DRPCTest_TestStreamStream) error {
	t.streamsCount.Add(1)
	defer t.streamsCount.Add(-1)
	for {
		msg, err := st.Recv()
		if err != nil {
			return err
		}
		t.receiveCh <- msg
		if err = st.Send(msg); err != nil {
			return err
		}
	}
	return nil
}

func (t *testServerHandler) TestStream2(msg *testservice.StreamMessage, st testservice.DRPCTest_TestStream2Stream) error {
	return fmt.Errorf("not implemented")
}

// ctxHandler is a testHandler that hands the ctx of each message to the test.
type ctxHandler struct {
	*testHandler
	ctxs chan context.Context
}

func (h *ctxHandler) HandleMessage(ctx context.Context, peerId string, msg drpc.Message) error {
	h.ctxs <- ctx
	return nil
}

// ownDoneCtx has a Done channel of its own, as the drpc stream context has:
// a context.WithCancel child needs a goroutine to follow it.
type ownDoneCtx struct {
	context.Context
	done chan struct{}
}

func (c *ownDoneCtx) Done() <-chan struct{} { return c.done }

func (c *ownDoneCtx) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

// fakeStream is a drpc.Stream that receives a message for each value on recv
// and fails its reads once closed. Its context stays live after Close.
type fakeStream struct {
	ctx       *ownDoneCtx
	recv      chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func (s *fakeStream) Context() context.Context { return s.ctx }

func (s *fakeStream) MsgSend(drpc.Message, drpc.Encoding) error { return nil }

func (s *fakeStream) MsgRecv(drpc.Message, drpc.Encoding) error {
	select {
	case <-s.recv:
		return nil
	case <-s.closed:
		return io.EOF
	}
}

func (s *fakeStream) CloseSend() error { return nil }

func (s *fakeStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func newFakeStream(peerId string) *fakeStream {
	return &fakeStream{
		ctx:    &ownDoneCtx{Context: peer.CtxWithPeerId(context.Background(), peerId), done: make(chan struct{})},
		recv:   make(chan struct{}),
		closed: make(chan struct{}),
	}
}

// nextMessageCtx makes st receive a message and returns the ctx h gets with it.
func nextMessageCtx(t *testing.T, st *fakeStream, h *ctxHandler) context.Context {
	t.Helper()
	select {
	case st.recv <- struct{}{}:
	case <-time.After(time.Second):
		require.FailNow(t, "the stream does not read")
	}
	select {
	case msgCtx := <-h.ctxs:
		return msgCtx
	case <-time.After(time.Second):
		require.FailNow(t, "HandleMessage was not called")
	}
	return nil
}

// goroutinesDownTo waits up to a second for the goroutine count to fall to n
// and returns the count.
func goroutinesDownTo(n int) int {
	deadline := time.Now().Add(time.Second)
	for {
		count := runtime.NumGoroutine()
		if count <= n || time.Now().After(deadline) {
			return count
		}
		time.Sleep(time.Millisecond)
	}
}
