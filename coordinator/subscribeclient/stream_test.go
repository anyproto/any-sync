package subscribeclient

import (
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
)

func newTestClient(t *testing.T, p peer.Peer) *subscribeClient {
	conf := mock_nodeconf.NewMockService(gomock.NewController(t))
	conf.EXPECT().CoordinatorPeers().Return([]string{"c1"}).AnyTimes()
	s := &subscribeClient{
		pool:      &onePeerPool{p: p},
		nodeconf:  conf,
		callbacks: make(map[coordinatorproto.NotifyEventType]EventCallback),
		close:     make(chan struct{}),
	}
	s.ctx, s.ctxCancel = context.WithCancel(context.Background())
	return s
}

type testServer struct {
	coordinatorproto.DRPCCoordinatorUnimplementedServer
	opened  chan struct{}
	release chan struct{}
}

func (s *testServer) NotifySubscribe(_ *coordinatorproto.NotifySubscribeRequest, stream coordinatorproto.DRPCCoordinator_NotifySubscribeStream) error {
	select {
	case s.opened <- struct{}{}:
	case <-stream.Context().Done():
		return nil
	}
	select {
	case <-s.release:
	case <-stream.Context().Done():
	}
	return nil
}

func TestSubscribeClient_StreamReleasesConn(t *testing.T) {
	srv := &testServer{opened: make(chan struct{}), release: make(chan struct{})}
	ts := rpctest.NewTestServer()
	require.NoError(t, coordinatorproto.DRPCRegisterCoordinator(ts.Mux, srv))
	p, err := ts.Dial("c1")
	require.NoError(t, err)
	defer p.Close()
	waitOpened := func() {
		t.Helper()
		select {
		case <-srv.opened:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "stream not opened")
		}
	}

	s := newTestClient(t, p)
	require.NoError(t, s.Run(context.Background()))
	defer s.Close(context.Background())
	waitOpened()
	srv.release <- struct{}{}
	// the stream is opened again
	waitOpened()
	taken := func() int { return p.(peer.StatProvider).ProvideStat().SubConnections }
	assert.Eventually(t, func() bool { return taken() == 1 }, 5*time.Second, 5*time.Millisecond,
		"sub connection taken by an ended stream")
	require.NoError(t, s.Close(context.Background()))
	assert.Eventually(t, func() bool { return taken() == 0 }, 5*time.Second, 5*time.Millisecond,
		"sub connection taken after Close")
}

// cantOpen in lives stands for a stream that can't be opened
const cantOpen = -1

func TestSubscribeClient_StreamRetryDelay(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name string
		// lives of the streams, in order; the one after these doesn't end
		lives []time.Duration
		// events each stream starts with, and how long the first one is handled
		events int
		handle time.Duration
		// opening is how long it takes to get the peer each time
		opening time.Duration
		// waits before each opening
		waits []time.Duration
		// closeAfter is the time from the last opening to Close
		closeAfter time.Duration
	}{
		{
			name:  "streams end at once",
			lives: make([]time.Duration, 62),
			waits: append(seconds(0, 60), 60*s, 60*s),
		},
		{
			name:  "streams can't be opened",
			lives: slices.Repeat([]time.Duration{cantOpen}, 62),
			waits: append(seconds(0, 60), 60*s, 60*s),
		},
		{
			name:  "streams end too soon",
			lives: []time.Duration{9 * s, 9 * s, 9 * s},
			waits: []time.Duration{0, 9*s + 1*s, 9*s + 2*s, 9*s + 3*s},
		},
		{
			name:  "long-lived stream is opened again at once and resets the delay",
			lives: []time.Duration{0, cantOpen, 10 * s, 0, cantOpen},
			waits: []time.Duration{0, 1 * s, 2 * s, 10 * s, 1 * s, 2 * s},
		},
		{
			name:    "opening counts towards the attempt",
			lives:   []time.Duration{5 * s},
			opening: 6 * s,
			waits:   []time.Duration{6 * s, 5*s + 6*s},
		},
		{
			name:    "delay after openings that fail slowly",
			lives:   []time.Duration{cantOpen, cantOpen},
			opening: 12 * s,
			waits:   []time.Duration{12 * s, 1*s + 12*s, 2*s + 12*s},
		},
		{
			name:   "last attempt was long ago because of slow handling",
			lives:  []time.Duration{100 * time.Millisecond},
			events: 1,
			handle: 11 * s,
			waits:  []time.Duration{0, 11 * s},
		},
		{
			name:       "closed while waiting to retry",
			lives:      slices.Repeat([]time.Duration{cantOpen}, 6),
			waits:      seconds(0, 5),
			closeAfter: 1 * s,
		},
		{
			name:       "not opened again after Close",
			waits:      []time.Duration{0},
			closeAfter: time.Hour,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &endingStreams{last: time.Now(), lives: tc.lives, events: tc.events}
				client := newTestClient(t, p)
				peers := client.pool.(*onePeerPool)
				peers.opening = tc.opening
				require.NoError(t, client.Subscribe(coordinatorproto.NotifyEventType_InboxNewMessageEvent,
					func(*coordinatorproto.NotifySubscribeEvent) {
						time.Sleep(tc.handle)
						tc.handle = 0
					}))
				require.NoError(t, client.Run(context.Background()))
				var total time.Duration
				for _, wait := range tc.waits {
					total += wait
				}
				time.Sleep(total + tc.closeAfter)
				synctest.Wait()
				closing := time.Now()
				require.NoError(t, client.Close(context.Background()))
				assert.Zero(t, time.Since(closing), "Close waited")
				// the test fails if a goroutine is left after this
				synctest.Wait()
				assert.Equal(t, tc.waits, p.waits)
				assert.Equal(t, len(tc.waits), peers.attempts, "tried again after Close")
			})
		})
	}
}

// seconds is from, from+1, ..., to seconds
func seconds(from, to int) (res []time.Duration) {
	for i := from; i <= to; i++ {
		res = append(res, time.Duration(i)*time.Second)
	}
	return res
}

type onePeerPool struct {
	pool.Pool
	p        peer.Peer
	opening  time.Duration
	attempts int
}

func (o *onePeerPool) GetOneOf(ctx context.Context, _ []string) (peer.Peer, error) {
	o.attempts++
	select {
	case <-time.After(o.opening):
		return o.p, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// endingStreams is a peer whose streams end on their own
type endingStreams struct {
	rpctest.MockPeer
	lives  []time.Duration
	events int
	last   time.Time       // opening
	waits  []time.Duration // before each opening
}

func (p *endingStreams) AcquireDrpcConn(ctx context.Context) (drpc.Conn, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	life := time.Duration(math.MaxInt64)
	if n := len(p.waits); n < len(p.lives) {
		life = p.lives[n]
	}
	p.waits = append(p.waits, time.Since(p.last))
	p.last = time.Now()
	if life == cantOpen {
		return nil, errors.New("failed")
	}
	return endingConn{life: life, events: p.events}, nil
}

type endingConn struct {
	drpc.Conn
	life   time.Duration
	events int
}

func (c endingConn) Close() error { return nil }

func (c endingConn) NewStream(ctx context.Context, _ string, _ drpc.Encoding) (drpc.Stream, error) {
	st := &endingStream{events: c.events}
	st.ctx, st.cancel = context.WithTimeout(ctx, c.life)
	return st, nil
}

type endingStream struct {
	drpc.Stream
	events int
	ctx    context.Context
	cancel context.CancelFunc
}

func (s *endingStream) Context() context.Context { return s.ctx }

func (s *endingStream) MsgSend(drpc.Message, drpc.Encoding) error { return nil }

func (s *endingStream) CloseSend() error { return nil }

func (s *endingStream) MsgRecv(msg drpc.Message, _ drpc.Encoding) error {
	if s.events > 0 {
		s.events--
		msg.(*coordinatorproto.NotifySubscribeEvent).EventType = coordinatorproto.NotifyEventType_InboxNewMessageEvent
		return nil
	}
	<-s.ctx.Done()
	return io.EOF
}

func (s *endingStream) Close() error {
	s.cancel()
	return nil
}
