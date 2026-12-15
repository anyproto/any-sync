package peer

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/net/secureservice/handshake"
	"github.com/anyproto/any-sync/net/secureservice/handshake/handshakeproto"
	"github.com/anyproto/any-sync/net/transport"
)

const testHeader = "testHeader"

func TestPeerHeaders(t *testing.T) {
	t.Run("empty holder", func(t *testing.T) {
		h := NewPeerHeaders()
		assert.Nil(t, h.Load())
		val, ok := h.Load().Get(testHeader)
		assert.False(t, ok)
		assert.Nil(t, val)
		assert.Zero(t, h.Load().Gen())
	})
	t.Run("store copies", func(t *testing.T) {
		h := NewPeerHeaders()
		src := map[string][]byte{testHeader: []byte("v1")}
		h.Store(src)
		src[testHeader][0] = 'x'
		src["other"] = []byte("added later")
		val, ok := h.Load().Get(testHeader)
		require.True(t, ok)
		assert.Equal(t, "v1", string(val))
		_, ok = h.Load().Get("other")
		assert.False(t, ok)
	})
	t.Run("empty store keeps the set", func(t *testing.T) {
		h := NewPeerHeaders()
		h.Store(map[string][]byte{testHeader: []byte("v1")})
		first := h.Load()
		h.Store(nil)
		h.Store(map[string][]byte{})
		assert.Same(t, first, h.Load())
	})
	t.Run("generations are unique across holders", func(t *testing.T) {
		a, b := NewPeerHeaders(), NewPeerHeaders()
		a.Store(map[string][]byte{testHeader: []byte("a1")})
		b.Store(map[string][]byte{testHeader: []byte("b1")})
		a.Store(map[string][]byte{testHeader: []byte("a2")})
		gens := []uint64{b.Load().Gen(), a.Load().Gen()}
		assert.NotEqual(t, gens[0], gens[1])
		assert.Greater(t, a.Load().Gen(), b.Load().Gen())
	})
	t.Run("an ordered set never replaces a later one", func(t *testing.T) {
		h := NewPeerHeaders()
		value := func() string {
			val, _ := h.Load().Get(testHeader)
			return string(val)
		}
		h.StoreOrdered(map[string][]byte{testHeader: []byte("second")}, 2)
		h.StoreOrdered(map[string][]byte{testHeader: []byte("first")}, 1)
		assert.Equal(t, "second", value())
		h.StoreOrdered(map[string][]byte{testHeader: []byte("second again")}, 2)
		assert.Equal(t, "second again", value())
		// a plain store replaces and keeps the place
		h.Store(map[string][]byte{testHeader: []byte("plain")})
		assert.Equal(t, "plain", value())
		h.StoreOrdered(map[string][]byte{testHeader: []byte("first")}, 1)
		assert.Equal(t, "plain", value())
		h.StoreOrdered(map[string][]byte{testHeader: []byte("third")}, 3)
		assert.Equal(t, "third", value())
	})
	t.Run("memo runs once per set", func(t *testing.T) {
		h := NewPeerHeaders()
		h.Store(map[string][]byte{testHeader: []byte("v1")})
		var calls atomic.Int32
		compute := func(val []byte) any {
			calls.Add(1)
			return string(val) + " checked"
		}
		set := h.Load()
		var wg sync.WaitGroup
		for range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.Equal(t, "v1 checked", set.Memo(testHeader, compute))
			}()
		}
		wg.Wait()
		assert.Equal(t, int32(1), calls.Load())

		h.Store(map[string][]byte{testHeader: []byte("v2")})
		assert.Equal(t, "v2 checked", h.Load().Memo(testHeader, compute))
		assert.Equal(t, int32(2), calls.Load())
	})
	t.Run("context", func(t *testing.T) {
		_, ok := CtxHeader(context.Background(), testHeader)
		assert.False(t, ok)
		assert.Nil(t, CtxPeerHeaders(context.Background()))
		assert.Nil(t, CtxHeaderProvider(context.Background()))

		hctx := CtxWithHeaders(context.Background(), map[string][]byte{testHeader: []byte("v1")})
		val, ok := CtxHeader(hctx, testHeader)
		require.True(t, ok)
		assert.Equal(t, "v1", string(val))

		assert.Equal(t, context.Background(), CtxWithHeaderProvider(context.Background(), nil))
	})
}

type testHeaderProvider struct {
	mu      sync.Mutex
	headers map[string][]byte
	gen     uint64
	asked   []string
}

func (p *testHeaderProvider) set(val string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gen++
	p.headers = map[string][]byte{testHeader: []byte(val)}
}

// asks returns how many times the provider has been asked.
func (p *testHeaderProvider) asks() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.asked)
}

func (p *testHeaderProvider) ProtoHeaders(peerId string) (map[string][]byte, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, peerId)
	return p.headers, p.gen
}

// headerRemote plays the remote side of sub conns and records the headers each handshake carried.
type headerRemote struct {
	mu       sync.Mutex
	received []map[string][]byte
	// fail makes the remote close a sub conn instead of answering
	fail atomic.Bool
	// failures is how many of the next sub conns the remote closes instead of answering
	failures atomic.Int32
	// failHeaders makes the remote close a sub conn whose handshake carries headers
	failHeaders atomic.Bool
	// hold, when set, keeps the remote from answering until it is closed
	hold atomic.Pointer[chan struct{}]
}

func (r *headerRemote) open(t *testing.T) net.Conn {
	in, out := net.Pipe()
	t.Cleanup(func() { _ = out.Close() })
	go func() {
		if hold := r.hold.Load(); hold != nil {
			<-*hold
		}
		if r.fail.Load() || r.failures.Add(-1) >= 0 {
			_ = out.Close()
			return
		}
		checker := defaultProtoChecker
		var got map[string][]byte
		checker.OnHeaders = func(headers map[string][]byte) {
			got = headers
			if r.failHeaders.Load() {
				_ = out.Close()
			}
		}
		if _, err := handshake.IncomingProtoHandshake(ctx, out, checker); err != nil {
			return
		}
		r.mu.Lock()
		r.received = append(r.received, got)
		r.mu.Unlock()
	}()
	return in
}

func (r *headerRemote) handshakes() (total int, values []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range r.received {
		if h != nil {
			values = append(values, string(h[testHeader]))
		}
	}
	return len(r.received), values
}

// wait blocks until the remote has finished total handshakes and returns the header values they carried.
func (r *headerRemote) wait(t *testing.T, total int) (values []string) {
	require.Eventually(t, func() bool { got, _ := r.handshakes(); return got >= total }, 5*time.Second, time.Millisecond)
	got, values := r.handshakes()
	require.Equal(t, total, got)
	return values
}

func newHeaderFixture(t *testing.T, provider HeaderProvider) (*fixture, *headerRemote) {
	fx := newFixtureCtx(t, CtxWithHeaderProvider(CtxWithPeerId(context.Background(), "p1"), provider))
	remote := &headerRemote{}
	fx.mc.EXPECT().Open(gomock.Any()).DoAndReturn(func(context.Context) (net.Conn, error) {
		return remote.open(t), nil
	}).AnyTimes()
	return fx, remote
}

func TestPeer_SendsHeadersOncePerGeneration(t *testing.T) {
	provider := &testHeaderProvider{}
	provider.set("v1")
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()

	first, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	second, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"v1"}, remote.wait(t, 2), "the first sub conn carries the headers, the next one does not")
	assert.Equal(t, []string{"p1", "p1"}, provider.asked[:2])

	// an idle conn is there, yet a new generation takes a new sub conn
	fx.ReleaseDrpcConn(ctx, first)
	fx.ReleaseDrpcConn(ctx, second)
	provider.set("v2")
	refreshed, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.NotSame(t, first, refreshed)
	assert.NotSame(t, second, refreshed)
	assert.Equal(t, []string{"v1", "v2"}, remote.wait(t, 3))

	// delivered: the idle conns serve again
	reused, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.True(t, reused == first || reused == second)
	remote.wait(t, 3)
}

func TestPeer_HeaderRefreshIsSingleFlight(t *testing.T) {
	provider := &testHeaderProvider{}
	provider.set("v1")
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()

	const callers = 16
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := fx.AcquireDrpcConn(ctx)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	assert.Equal(t, []string{"v1"}, remote.wait(t, callers), "one caller delivers a generation")
}

// idleConn puts one usable sub conn into the pool.
func idleConn(t *testing.T, fx *fixture) drpc.Conn {
	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	fx.ReleaseDrpcConn(ctx, conn)
	return conn
}

// While the headers are on their way, requests wait for them, an idle sub conn or not.
func TestPeer_RequestsWaitForHeaderDelivery(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	idle := idleConn(t, fx)

	hold := make(chan struct{})
	remote.hold.Store(&hold)
	provider.set("v1")

	type acquired struct {
		conn drpc.Conn
		err  error
	}
	acquire := func(ctx context.Context) chan acquired {
		ch := make(chan acquired, 1)
		go func() {
			conn, err := fx.AcquireDrpcConn(ctx)
			ch <- acquired{conn: conn, err: err}
		}()
		return ch
	}
	deliverer := acquire(ctx)
	require.Eventually(t, func() bool {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		return fx.headerRefresh != nil
	}, time.Second, time.Millisecond)

	// a waiter leaves with its own context
	cctx, cancel := context.WithCancel(ctx)
	cancelled := acquire(cctx)
	waiter := acquire(ctx)
	select {
	case res := <-waiter:
		require.Fail(t, "a request ran ahead of the headers", "%v", res)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	assert.ErrorIs(t, (<-cancelled).err, context.Canceled)

	close(hold)
	delivered := <-deliverer
	require.NoError(t, delivered.err)
	waited := <-waiter
	require.NoError(t, waited.err)
	assert.NotSame(t, delivered.conn, waited.conn)
	assert.Contains(t, []drpc.Conn{delivered.conn, waited.conn}, idle, "the pool serves as usual once the headers are there")
	assert.Equal(t, []string{"v1"}, remote.wait(t, 2))
}

// A delivery that takes long holds no request back for longer than the wait.
func TestPeer_RequestsDoNotWaitForSlowHeaderDelivery(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	fx.headerWait = 20 * time.Millisecond
	idle := idleConn(t, fx)

	hold := make(chan struct{})
	remote.hold.Store(&hold)
	provider.set("v1")
	for range 2 {
		conn, err := fx.AcquireDrpcConn(ctx)
		require.NoError(t, err)
		assert.Same(t, idle, conn)
		assert.Zero(t, fx.HeadersSent())
		fx.mu.Lock()
		assert.NotNil(t, fx.headerRefresh, "the delivery goes on")
		assert.Zero(t, fx.headerFails)
		fx.mu.Unlock()
		fx.ReleaseDrpcConn(ctx, conn)
	}

	close(hold)
	require.Eventually(t, func() bool { return fx.HeadersSent() == 1 }, time.Second, time.Millisecond)
	assert.Equal(t, []string{"v1"}, remote.wait(t, 2), "one delivery for the two requests")
}

// Deliveries that follow one another hold a request back for headerWait in all.
func TestPeer_RequestWaitsOnceForHeaderDeliveries(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	const wait = 400 * time.Millisecond
	fx.headerWait = wait
	idleConn(t, fx)

	first := make(chan struct{})
	remote.hold.Store(&first)
	provider.set("v1")
	last := make(chan chan struct{}, 1)
	go func() {
		// each delivery ends after a quarter of the wait, with newer headers pending
		held := first
		for _, next := range []string{"v2", "v3", "v4"} {
			time.Sleep(wait / 4)
			provider.set(next)
			hold := make(chan struct{})
			remote.hold.Store(&hold)
			close(held)
			held = hold
		}
		last <- held
	}()
	start := time.Now()
	conn, err := fx.AcquireDrpcConn(ctx)
	took := time.Since(start)
	require.NoError(t, err)
	require.NotNil(t, conn)
	close(<-last)
	assert.GreaterOrEqual(t, took, wait)
	assert.Less(t, took, wait+wait/2, "three deliveries and a full wait for the fourth take longer")
}

func TestPeer_HeadersSent(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	fx.headerPause = time.Hour
	var sender HeaderSender = fx.peer
	assert.Zero(t, sender.HeadersSent())

	provider.set("v1")
	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	remote.wait(t, 1)
	assert.Equal(t, uint64(1), sender.HeadersSent())
	fx.ReleaseDrpcConn(ctx, conn)

	// the request goes on with the idle sub conn and the remote keeps the headers before
	provider.set("v2")
	remote.fail.Store(true)
	fallback, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Same(t, conn, fallback)
	assert.Equal(t, uint64(1), sender.HeadersSent())
}

// A delivery that fails leaves the request to the pool and is tried again after a pause.
func TestPeer_HeaderDeliveryFailureDoesNotFailRequests(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	fx.headerPause = time.Hour
	idle := idleConn(t, fx)

	provider.set("v1")
	remote.fail.Store(true)
	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Same(t, idle, conn)
	assert.Zero(t, fx.sentHeaderGen.Load(), "a failed handshake delivers nothing")
	fx.ReleaseDrpcConn(ctx, conn)

	// within the pause nobody tries again
	remote.fail.Store(false)
	conn, err = fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Same(t, idle, conn)
	assert.Zero(t, fx.sentHeaderGen.Load())
	fx.ReleaseDrpcConn(ctx, conn)
	fx.mu.Lock()
	assert.Nil(t, fx.headerRefresh)
	assert.Equal(t, 1, fx.headerFails)
	fx.headerRetryAt = time.Time{}
	fx.mu.Unlock()

	// after it the next request delivers
	conn, err = fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.NotSame(t, idle, conn)
	assert.Equal(t, uint64(1), fx.sentHeaderGen.Load())
	fx.mu.Lock()
	assert.Zero(t, fx.headerFails)
	fx.mu.Unlock()
	assert.Equal(t, []string{"v1"}, remote.wait(t, 2))
}

// One lost handshake costs no pause: the sub conn the request opens anyway carries the headers.
func TestPeer_SubConnAfterFailedDeliveryCarriesHeaders(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	fx.headerPause = time.Hour

	provider.set("v1")
	remote.failures.Store(1)
	_, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), fx.sentHeaderGen.Load())
	fx.mu.Lock()
	assert.Zero(t, fx.headerFails)
	fx.mu.Unlock()
	assert.Equal(t, []string{"v1"}, remote.wait(t, 1))
}

// A remote that fails every handshake with headers still serves requests: after a few
// failures the sub conns go without the headers until the pause is over.
func TestPeer_SubConnsGoBareWhenHeadersKeepFailing(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	fx.headerPause = time.Hour

	provider.set("v1")
	remote.failHeaders.Store(true)
	for range headerBareAfter - 1 {
		_, err := fx.AcquireDrpcConn(ctx)
		require.Error(t, err)
	}
	fx.mu.Lock()
	assert.Equal(t, headerBareAfter, fx.headerFails)
	fx.mu.Unlock()

	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Zero(t, fx.sentHeaderGen.Load())
	assert.Empty(t, remote.wait(t, 1))
	fx.ReleaseDrpcConn(ctx, conn)

	// the pause over, the next request delivers
	remote.failHeaders.Store(false)
	fx.mu.Lock()
	fx.headerRetryAt = time.Time{}
	fx.mu.Unlock()
	_, err = fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), fx.sentHeaderGen.Load())
	fx.mu.Lock()
	assert.Zero(t, fx.headerFails)
	fx.mu.Unlock()
	assert.Equal(t, []string{"v1"}, remote.wait(t, 2))
}

// A remote that does not answer holds requests back no longer than the delivery timeout.
func TestPeer_HeaderDeliveryTimeout(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	fx.headerTimeout = 20 * time.Millisecond
	idle := idleConn(t, fx)

	hold := make(chan struct{})
	defer close(hold)
	remote.hold.Store(&hold)
	provider.set("v1")

	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Same(t, idle, conn)
	assert.Zero(t, fx.sentHeaderGen.Load())
}

// Failures in a row double the pause up to its limit.
func TestPeer_HeaderDeliveryBackoff(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	idleConn(t, fx)
	provider.set("v1")
	remote.fail.Store(true)

	var pauses []time.Duration
	for range 4 {
		before := time.Now()
		conn, err := fx.AcquireDrpcConn(ctx)
		require.NoError(t, err)
		fx.ReleaseDrpcConn(ctx, conn)
		fx.mu.Lock()
		pauses = append(pauses, fx.headerRetryAt.Sub(before).Round(time.Second))
		fx.headerRetryAt = time.Time{}
		fx.mu.Unlock()
	}
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}, pauses)

	fx.mu.Lock()
	fx.headerFails = 1000
	fx.mu.Unlock()
	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	fx.ReleaseDrpcConn(ctx, conn)
	fx.mu.Lock()
	assert.LessOrEqual(t, time.Until(fx.headerRetryAt), headerRefreshPauseMax)
	assert.Greater(t, time.Until(fx.headerRetryAt), headerRefreshPauseMax-time.Minute)
	fx.mu.Unlock()
}

func TestAdvance(t *testing.T) {
	var gen atomic.Uint64
	advance(&gen, 5)
	advance(&gen, 3)
	assert.Equal(t, uint64(5), gen.Load())
	advance(&gen, 7)
	assert.Equal(t, uint64(7), gen.Load())
}

func TestPeer_HeadersThatDoNotFitAreNotSent(t *testing.T) {
	provider := &testHeaderProvider{}
	provider.mu.Lock()
	provider.gen = 1
	provider.headers = map[string][]byte{testHeader: make([]byte, handshake.MaxProtoHeadersSize+1)}
	provider.mu.Unlock()
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()

	idle := idleConn(t, fx)
	assert.Equal(t, uint64(1), fx.skippedHeaderGen.Load(), "the generation is not offered again")
	assert.Zero(t, fx.HeadersSent(), "the remote has not got it")
	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Same(t, idle, conn, "nothing to deliver, so no new sub conn")
	assert.Empty(t, remote.wait(t, 1))
}

// A generation without headers sends nothing and opens nothing.
func TestPeer_EmptyGenerationOpensNoSubConn(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	idle := idleConn(t, fx)
	provider.mu.Lock()
	provider.gen = 3
	provider.headers = nil
	provider.mu.Unlock()

	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Same(t, idle, conn)
	assert.Equal(t, uint64(3), fx.sentHeaderGen.Load())
	assert.Empty(t, remote.wait(t, 1))
}

func TestPeer_NoProviderNoHeaders(t *testing.T) {
	fx, remote := newHeaderFixture(t, nil)
	defer fx.finish()
	_, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Empty(t, remote.wait(t, 1))
}

// The headers a remote sends land in the context every inbound request of the
// connection runs with, and a later handshake replaces them for open streams too.
func TestPeer_IncomingHeadersReachPeerContext(t *testing.T) {
	fx := newFixture(t, "p1")
	defer fx.finish()
	streamCtx := fx.Context()
	_, ok := CtxHeader(streamCtx, testHeader)
	require.False(t, ok)

	dial := func(headers map[string][]byte) {
		in, out := net.Pipe()
		t.Cleanup(func() { _ = in.Close() })
		fx.acceptCh <- acceptedConn{conn: out}
		proto := &handshakeproto.Proto{
			Proto:     defaultHandshakeProto.Proto,
			Encodings: defaultHandshakeProto.Encodings,
			Headers:   headers,
		}
		_, err := handshake.OutgoingProtoHandshake(ctx, in, proto)
		require.NoError(t, err)
	}

	dial(map[string][]byte{testHeader: []byte("v1")})
	// set before the reply: the dialer can rely on it as soon as its handshake returns
	val, ok := CtxHeader(streamCtx, testHeader)
	require.True(t, ok)
	assert.Equal(t, "v1", string(val))
	firstGen := CtxPeerHeaders(streamCtx).Gen()

	dial(nil)
	assert.Equal(t, firstGen, CtxPeerHeaders(streamCtx).Gen(), "a handshake without headers keeps the set")

	dial(map[string][]byte{testHeader: []byte("v2")})
	val, _ = CtxHeader(streamCtx, testHeader)
	assert.Equal(t, "v2", string(val))
	assert.Greater(t, CtxPeerHeaders(streamCtx).Gen(), firstGen)
}

// A caller that gives up leaves at once. The delivery goes on, and how it ends tells of
// the remote: a failure pauses the next one.
func TestPeer_HeaderDeliveryOutlivesItsCaller(t *testing.T) {
	provider := &testHeaderProvider{}
	provider.set("v1")
	fx := newFixtureCtx(t, CtxWithHeaderProvider(CtxWithPeerId(context.Background(), "p1"), provider))
	defer fx.finish()
	fx.headerTimeout = 100 * time.Millisecond
	fx.headerPause = time.Hour
	remote := &headerRemote{}
	gomock.InOrder(
		fx.mc.EXPECT().Open(gomock.Any()).DoAndReturn(func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}),
		fx.mc.EXPECT().Open(gomock.Any()).DoAndReturn(func(context.Context) (net.Conn, error) {
			return remote.open(t), nil
		}),
	)
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := fx.AcquireDrpcConn(cctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), fx.headerTimeout)
	fx.mu.Lock()
	assert.NotNil(t, fx.headerRefresh)
	assert.Zero(t, fx.headerFails)
	fx.mu.Unlock()

	require.Eventually(t, func() bool {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		return fx.headerRefresh == nil
	}, time.Second, time.Millisecond)
	fx.mu.Lock()
	assert.Equal(t, 1, fx.headerFails)
	assert.Greater(t, time.Until(fx.headerRetryAt), time.Minute)
	fx.mu.Unlock()

	// within the pause the sub conn a request opens carries the headers
	_, err = fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"v1"}, remote.wait(t, 1))
}

// Sub conns that carry headers open their streams in the order of their generations: the
// remote keeps the headers of the stream it has accepted last.
func TestPeer_HeaderStreamsOpenInGenerationOrder(t *testing.T) {
	provider := &testHeaderProvider{}
	provider.set("v1")
	fx := newFixtureCtx(t, CtxWithHeaderProvider(CtxWithPeerId(context.Background(), "p1"), provider))
	defer fx.finish()
	remote := &headerRemote{}
	var (
		opens  atomic.Int32
		opened = make(chan struct{})
	)
	fx.mc.EXPECT().Open(gomock.Any()).DoAndReturn(func(context.Context) (net.Conn, error) {
		// the first stream is slow to open
		if opens.Add(1) == 1 {
			<-opened
		}
		return remote.open(t), nil
	}).Times(2)

	results := make(chan error, 2)
	open := func() {
		_, _, err := fx.openDrpcConn(ctx, true)
		results <- err
	}
	go open()
	require.Eventually(t, func() bool { return opens.Load() == 1 }, time.Second, time.Millisecond)
	provider.set("v2")
	go open()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(1), opens.Load(), "the second stream waits for the first to open")

	close(opened)
	require.NoError(t, <-results)
	require.NoError(t, <-results)
	assert.Equal(t, uint64(2), fx.HeadersSent())

	// a caller that gives up while it waits opens nothing
	fx.headerOpen <- struct{}{}
	provider.set("v3")
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	_, carried, err := fx.openDrpcConn(cctx, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, carried)
	<-fx.headerOpen
}

// A generation that comes while another is being delivered follows it.
func TestPeer_NewGenerationDuringDelivery(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()

	hold := make(chan struct{})
	remote.hold.Store(&hold)
	provider.set("v1")
	delivered := make(chan error, 1)
	go func() {
		_, err := fx.AcquireDrpcConn(ctx)
		delivered <- err
	}()
	// the acquisition asks once, the delivery once more: after that it carries v1
	require.Eventually(t, func() bool { return provider.asks() == 2 }, time.Second, time.Millisecond)

	provider.set("v2")
	waited := make(chan error, 1)
	go func() {
		_, err := fx.AcquireDrpcConn(ctx)
		waited <- err
	}()
	// the second caller has seen v2 while v1 is on its way
	require.Eventually(t, func() bool { return provider.asks() == 3 }, time.Second, time.Millisecond)
	close(hold)
	require.NoError(t, <-delivered)
	require.NoError(t, <-waited)
	// the remote records a handshake after it has answered it: the order of the two is open
	assert.ElementsMatch(t, []string{"v1", "v2"}, remote.wait(t, 2))
	assert.Equal(t, uint64(2), fx.sentHeaderGen.Load())
}

// The pause after a failure holds back the generation that failed, not a newer one.
func TestPeer_NewGenerationSkipsPause(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	fx.headerPause = time.Hour
	idle := idleConn(t, fx)

	provider.set("v1")
	remote.fail.Store(true)
	conn, err := fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	require.Same(t, idle, conn)
	fx.ReleaseDrpcConn(ctx, conn)
	remote.fail.Store(false)

	provider.set("v2")
	conn, err = fx.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	assert.NotSame(t, idle, conn)
	assert.Equal(t, uint64(2), fx.sentHeaderGen.Load())
	assert.Equal(t, []string{"v2"}, remote.wait(t, 2))
}

// A connection that closes while headers are delivered ends the deliverer and the waiters alike.
func TestPeer_ClosedDuringHeaderDelivery(t *testing.T) {
	provider := &testHeaderProvider{}
	fx, remote := newHeaderFixture(t, provider)
	defer fx.finish()
	idleConn(t, fx)

	hold := make(chan struct{})
	remote.hold.Store(&hold)
	remote.fail.Store(true)
	provider.set("v1")
	results := make(chan error, 2)
	acquire := func() {
		_, err := fx.AcquireDrpcConn(ctx)
		results <- err
	}
	go acquire()
	require.Eventually(t, func() bool {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		return fx.headerRefresh != nil
	}, time.Second, time.Millisecond)
	go acquire()

	fx.mcClosed.Store(true)
	close(hold)
	for range 2 {
		assert.ErrorIs(t, <-results, transport.ErrConnClosed)
	}
}

// Handshakes of accepted sub conns run side by side. The headers of a sub conn the
// remote opened earlier never replace those of one it opened later.
func TestPeer_IncomingHeadersKeepOpenOrder(t *testing.T) {
	fx := newFixture(t, "p1")
	defer fx.finish()

	accept := func() net.Conn {
		in, out := net.Pipe()
		t.Cleanup(func() { _ = in.Close() })
		fx.acceptCh <- acceptedConn{conn: out}
		return in
	}
	send := func(conn net.Conn, value string) {
		_, err := handshake.OutgoingProtoHandshake(ctx, conn, &handshakeproto.Proto{
			Proto:     defaultHandshakeProto.Proto,
			Encodings: defaultHandshakeProto.Encodings,
			Headers:   map[string][]byte{testHeader: []byte(value)},
		})
		require.NoError(t, err)
	}
	earlier, later := accept(), accept()
	send(later, "new")
	send(earlier, "old")
	val, _ := CtxHeader(fx.Context(), testHeader)
	assert.Equal(t, "new", string(val))

	send(accept(), "newest")
	val, _ = CtxHeader(fx.Context(), testHeader)
	assert.Equal(t, "newest", string(val))
}
