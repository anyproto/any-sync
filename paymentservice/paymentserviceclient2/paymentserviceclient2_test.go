package paymentserviceclient2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	pp "github.com/anyproto/any-sync/paymentservice/paymentserviceproto"
)

func TestWatchStatus_EventsAndClose(t *testing.T) {
	events := []*pp.MembershipV2_WatchStatusEvent{
		{Kind: pp.MembershipV2_WatchStatusEvent_Snapshot, MembershipVersion: "1:a", GrantRevision: 3, GrantUntil: 100},
		{Kind: pp.MembershipV2_WatchStatusEvent_Update, MembershipVersion: "1:b", GrantRevision: 4, Degraded: true},
	}
	fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{events: events})})

	st, err := fx.WatchStatus(ctx(t))
	require.NoError(t, err)
	assert.Equal(t, "p1", st.PeerId())
	for _, want := range events {
		ev, err := st.Recv()
		require.NoError(t, err)
		assert.Equal(t, want.Kind, ev.Kind)
		assert.Equal(t, want.MembershipVersion, ev.MembershipVersion)
		assert.Equal(t, want.GrantRevision, ev.GrantRevision)
		assert.Equal(t, want.GrantUntil, ev.GrantUntil)
		assert.Equal(t, want.Degraded, ev.Degraded)
	}

	// Close while another goroutine waits in Recv, twice and concurrently
	recvErr := make(chan error, 1)
	go func() {
		_, err := st.Recv()
		recvErr <- err
	}()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = st.Close()
		}()
	}
	wg.Wait()
	select {
	case err := <-recvErr:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Recv not unblocked by Close")
	}
	_ = st.Close()
	p := fx.peer("p1")
	assert.Equal(t, int32(1), p.acquired.Load())
	assert.Equal(t, int32(1), p.released.Load())
	assert.Equal(t, int32(0), p.active.Load())
	assert.Equal(t, time.Duration(0), p.ttl())
}

func TestWatchStatus_ServerEndIsEOF(t *testing.T) {
	fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{
		events: []*pp.MembershipV2_WatchStatusEvent{{Kind: pp.MembershipV2_WatchStatusEvent_Snapshot}},
		end:    true,
	})})
	st, err := fx.WatchStatus(ctx(t))
	require.NoError(t, err)
	_, err = st.Recv()
	require.NoError(t, err)
	_, err = st.Recv()
	require.Equal(t, io.EOF, err)
	require.NoError(t, st.Close())
	// an ended stream is not a reason to skip the peer
	assert.Equal(t, []string{"p1"}, fx.watchCandidates())
	assert.Equal(t, int32(0), fx.peer("p1").active.Load())
}

func TestWatchStatus_PeerTTL(t *testing.T) {
	fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{})})
	st1, err := fx.WatchStatus(ctx(t))
	require.NoError(t, err)
	p := fx.peer("p1")
	assert.Equal(t, watchPeerTTL, p.ttl())

	// the TTL stays up until the last stream of the peer closes
	st2, err := fx.WatchStatus(ctx(t))
	require.NoError(t, err)
	require.NoError(t, st1.Close())
	assert.Equal(t, watchPeerTTL, p.ttl())
	require.NoError(t, st1.Close())
	assert.Equal(t, watchPeerTTL, p.ttl(), "a second Close does not count")
	require.NoError(t, st2.Close())
	assert.Equal(t, time.Duration(0), p.ttl())
	assert.Equal(t, int32(2), p.ttlSets.Load(), "one raise, one reset")

	// a failed open puts it back too
	fx.pool.failOpen = true
	p.failOpen = true
	_, err = fx.WatchStatus(ctx(t))
	require.ErrorIs(t, err, errOpenFailed)
	assert.Equal(t, time.Duration(0), p.ttl())

	// longer than a node keeps a stream silent: its lifetime is 10 min ± 1 min
	assert.GreaterOrEqual(t, watchPeerTTL, 15*time.Minute)
}

func TestWatchStatus_PeerTTLAcrossRedial(t *testing.T) {
	fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{})})
	st1, err := fx.WatchStatus(ctx(t))
	require.NoError(t, err)
	old := fx.peer("p1")
	assert.Equal(t, watchPeerTTL, old.ttl())

	// the pool redials p1 while st1 is still open: the new peer gets its own TTL
	fx.pool.mu.Lock()
	delete(fx.pool.peers, "p1")
	fx.pool.mu.Unlock()
	st2, err := fx.WatchStatus(ctx(t))
	require.NoError(t, err)
	cur := fx.peer("p1")
	require.NotSame(t, old, cur)
	assert.Equal(t, watchPeerTTL, cur.ttl())

	require.NoError(t, st1.Close())
	assert.Equal(t, time.Duration(0), old.ttl())
	assert.Equal(t, watchPeerTTL, cur.ttl())
	require.NoError(t, st2.Close())
	assert.Equal(t, time.Duration(0), cur.ttl())
	_ = old.Close()
}

func TestWatchStatus_PeerTTLKeepsTransportTTL(t *testing.T) {
	for _, own := range []time.Duration{5 * time.Minute, 2 * time.Hour} {
		t.Run(own.String(), func(t *testing.T) {
			fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{})})
			fx.pool.ctxTTL = own
			st, err := fx.WatchStatus(ctx(t))
			require.NoError(t, err)
			p := fx.peer("p1")
			assert.Equal(t, max(watchPeerTTL, own), p.ttl())
			require.NoError(t, st.Close())
			assert.Equal(t, own, p.ttl())
		})
	}
}

func TestWatchStatus_Unsupported(t *testing.T) {
	cases := map[string]func(t *testing.T) *rpctest.TestServer{
		// a node built without the call
		"no method": func(t *testing.T) *rpctest.TestServer { return rpctest.NewTestServer() },
		// a node built with the call and no handler
		"unimplemented": func(t *testing.T) *rpctest.TestServer {
			ts := rpctest.NewTestServer()
			require.NoError(t, pp.DRPCRegisterAnyPaymentProcessingV2(ts, &pp.DRPCAnyPaymentProcessingV2UnimplementedServer{}))
			return ts
		},
	}
	for name, oldServer := range cases {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, map[string]*rpctest.TestServer{
				"p1": oldServer(t),
				"p2": watchServer(t, &testWatchServer{events: []*pp.MembershipV2_WatchStatusEvent{{Kind: pp.MembershipV2_WatchStatusEvent_Snapshot}}}),
			})

			// the pool picks p1 first; its answer comes on the first Recv
			st, err := fx.WatchStatus(ctx(t))
			if err == nil {
				assert.Equal(t, "p1", st.PeerId())
				_, err = st.Recv()
				require.NoError(t, st.Close())
			}
			require.ErrorIs(t, err, ErrStatusWatchUnsupported)
			assert.Equal(t, int32(0), fx.peer("p1").active.Load())

			// the next open skips p1
			st, err = fx.WatchStatus(ctx(t))
			require.NoError(t, err)
			assert.Equal(t, "p2", st.PeerId())
			ev, err := st.Recv()
			require.NoError(t, err)
			assert.Equal(t, pp.MembershipV2_WatchStatusEvent_Snapshot, ev.Kind)
			require.NoError(t, st.Close())
			assert.Equal(t, int32(0), fx.peer("p2").active.Load())

			// with every peer marked, no dial
			fx.markUnsupported("p2", time.Now())
			dials := fx.pool.dials.Load()
			_, err = fx.WatchStatus(ctx(t))
			require.ErrorIs(t, err, ErrStatusWatchUnsupported)
			assert.Equal(t, dials, fx.pool.dials.Load())

			// the mark lasts 5 min, whatever the constant says
			fx.markUnsupported("p1", time.Now().Add(-4*time.Minute))
			fx.markUnsupported("p2", time.Now().Add(-5*time.Minute))
			assert.Equal(t, []string{"p2"}, fx.watchCandidates())
		})
	}
}

func TestWatchStatus_LostConnIsNotEOF(t *testing.T) {
	fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{})})
	// how a sub conn reports its transport closing: drpc's "manager closed" wraps io.EOF
	lost := transport.NewConnClosedError(fmt.Errorf("manager closed: %w", io.EOF))
	err := fx.watchErr("p1", lost)
	assert.NotEqual(t, io.EOF, err)
	assert.ErrorIs(t, err, transport.ErrConnClosed)
	// the node's own end passes as is
	assert.Equal(t, io.EOF, fx.watchErr("p1", io.EOF))
	assert.Equal(t, []string{"p1"}, fx.watchCandidates())
}

func TestWatchStatus_NoPeers(t *testing.T) {
	fx := newFixture(t, map[string]*rpctest.TestServer{})
	_, err := fx.WatchStatus(ctx(t))
	require.ErrorIs(t, err, ErrStatusWatchUnsupported)
	assert.Equal(t, int32(0), fx.pool.dials.Load())
}

func TestWatchStatus_ServerErrors(t *testing.T) {
	for _, want := range []error{pp.ErrStatusWatchLimit, pp.ErrStatusWatchDisabled} {
		t.Run(want.Error(), func(t *testing.T) {
			fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{err: want})})
			st, err := fx.WatchStatus(ctx(t))
			require.NoError(t, err)
			_, err = st.Recv()
			require.ErrorIs(t, err, want)
			require.NoError(t, st.Close())
			// not a reason to skip the peer
			assert.Equal(t, []string{"p1"}, fx.watchCandidates())
			assert.Equal(t, int32(0), fx.peer("p1").active.Load())
		})
	}
}

func TestWatchStatus_FailedOpenReleases(t *testing.T) {
	fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{})})
	fx.pool.failOpen = true
	c := ctx(t)
	_, err := fx.WatchStatus(c)
	require.ErrorIs(t, err, errOpenFailed)
	p := fx.peer("p1")
	assert.Equal(t, c, *p.releaseCtx.Load(), "released with the acquire ctx")
	assert.Equal(t, int32(1), p.acquired.Load())
	assert.Equal(t, int32(1), p.released.Load())
	assert.Equal(t, int32(0), p.active.Load())
	assert.Equal(t, []string{"p1"}, fx.watchCandidates())
}

func TestWatchStatus_CtxCancelUnblocksRecv(t *testing.T) {
	fx := newFixture(t, map[string]*rpctest.TestServer{"p1": watchServer(t, &testWatchServer{
		events: []*pp.MembershipV2_WatchStatusEvent{{Kind: pp.MembershipV2_WatchStatusEvent_Snapshot}},
	})})
	cctx, cancel := context.WithCancel(ctx(t))
	st, err := fx.WatchStatus(cctx)
	require.NoError(t, err)
	_, err = st.Recv()
	require.NoError(t, err)

	recvErr := make(chan error, 1)
	go func() {
		_, err := st.Recv()
		recvErr <- err
	}()
	cancel()
	select {
	case err := <-recvErr:
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrStatusWatchUnsupported)
	case <-time.After(5 * time.Second):
		t.Fatal("Recv not unblocked by ctx cancel")
	}
	_ = st.Close()
	assert.Equal(t, int32(0), fx.peer("p1").active.Load())
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

type fixture struct {
	*service
	pool *testPool
}

// newFixture serves each peer id from its server; nodeconf lists the ids sorted
func newFixture(t *testing.T, servers map[string]*rpctest.TestServer) *fixture {
	ctrl := gomock.NewController(t)
	nc := mock_nodeconf.NewMockService(ctrl)
	var ids []string
	for _, id := range []string{"p1", "p2"} {
		if _, ok := servers[id]; ok {
			ids = append(ids, id)
		}
	}
	nc.EXPECT().PaymentProcessingNodePeers().Return(ids).AnyTimes()
	tp := &testPool{servers: servers, peers: map[string]*countingPeer{}}
	t.Cleanup(tp.close)
	return &fixture{service: &service{pool: tp, nodeconf: nc}, pool: tp}
}

func (fx *fixture) peer(id string) *countingPeer {
	fx.pool.mu.Lock()
	defer fx.pool.mu.Unlock()
	return fx.pool.peers[id]
}

func (fx *fixture) markUnsupported(id string, at time.Time) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	if fx.unsupported == nil {
		fx.unsupported = map[string]time.Time{}
	}
	fx.unsupported[id] = at
}

type testWatchServer struct {
	pp.DRPCAnyPaymentProcessingV2UnimplementedServer
	events []*pp.MembershipV2_WatchStatusEvent
	err    error
	// end returns after the events, as a node does at the stream's lifetime
	end bool
}

func (s *testWatchServer) WatchStatus(_ *pp.MembershipV2_WatchStatusRequest, st pp.DRPCAnyPaymentProcessingV2_WatchStatusStream) error {
	for _, ev := range s.events {
		if err := st.Send(ev); err != nil {
			return err
		}
	}
	if s.err != nil {
		return s.err
	}
	if s.end {
		return nil
	}
	<-st.Context().Done()
	return nil
}

func watchServer(t *testing.T, srv *testWatchServer) *rpctest.TestServer {
	ts := rpctest.NewTestServer()
	require.NoError(t, pp.DRPCRegisterAnyPaymentProcessingV2(ts, srv))
	return ts
}

// testPool dials the first candidate, one peer per id
type testPool struct {
	rpctest.TestPool
	mu       sync.Mutex
	servers  map[string]*rpctest.TestServer
	peers    map[string]*countingPeer
	dials    atomic.Int32
	failOpen bool
	// ctxTTL is the TTL a transport sets on new peers
	ctxTTL time.Duration
}

func (tp *testPool) GetOneOf(_ context.Context, peerIds []string) (peer.Peer, error) {
	tp.dials.Add(1)
	tp.mu.Lock()
	defer tp.mu.Unlock()
	if len(peerIds) == 0 {
		return nil, net.ErrUnableToConnect
	}
	id := peerIds[0]
	if p, ok := tp.peers[id]; ok {
		return p, nil
	}
	ts, ok := tp.servers[id]
	if !ok {
		return nil, net.ErrUnableToConnect
	}
	p, err := ts.Dial(id)
	if err != nil {
		return nil, err
	}
	cp := &countingPeer{Peer: p, failOpen: tp.failOpen}
	if tp.ctxTTL > 0 {
		cp.ctx = peer.CtxWithTTL(p.Context(), tp.ctxTTL)
	}
	tp.peers[id] = cp
	return cp, nil
}

func (tp *testPool) close() {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	for _, p := range tp.peers {
		_ = p.Close()
	}
}

// countingPeer counts the conns its callers hold
type countingPeer struct {
	peer.Peer
	acquired, released, active atomic.Int32
	ttlSets                    atomic.Int32
	ttlNanos                   atomic.Int64
	releaseCtx                 atomic.Pointer[context.Context]
	failOpen                   bool
	ctx                        context.Context
}

func (p *countingPeer) Context() context.Context {
	if p.ctx != nil {
		return p.ctx
	}
	return p.Peer.Context()
}

func (p *countingPeer) SetTTL(ttl time.Duration) {
	p.ttlSets.Add(1)
	p.ttlNanos.Store(int64(ttl))
}

func (p *countingPeer) ttl() time.Duration {
	return time.Duration(p.ttlNanos.Load())
}

func (p *countingPeer) AcquireDrpcConn(ctx context.Context) (drpc.Conn, error) {
	dc, err := p.Peer.AcquireDrpcConn(ctx)
	if err != nil {
		return nil, err
	}
	p.acquired.Add(1)
	p.active.Add(1)
	if p.failOpen {
		return failingConn{dc}, nil
	}
	return dc, nil
}

func (p *countingPeer) ReleaseDrpcConn(ctx context.Context, dc drpc.Conn) {
	p.released.Add(1)
	p.active.Add(-1)
	p.releaseCtx.Store(&ctx)
	if fc, ok := dc.(failingConn); ok {
		dc = fc.Conn
	}
	p.Peer.ReleaseDrpcConn(ctx, dc)
}

var errOpenFailed = errors.New("open failed")

// failingConn fails every stream open after the conn was acquired
type failingConn struct{ drpc.Conn }

func (failingConn) NewStream(context.Context, string, drpc.Encoding) (drpc.Stream, error) {
	return nil, errOpenFailed
}
