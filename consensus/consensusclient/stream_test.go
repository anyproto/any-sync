package consensusclient

import (
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
)

func TestService_StreamReleasesConn(t *testing.T) {
	fx := newFixture(t)
	p, err := fx.drpcTS.Dial("c1")
	require.NoError(t, err)
	defer p.Close()
	require.NoError(t, fx.a.MustComponent(pool.CName).(*rpctest.TestPool).AddPeer(ctx, p))
	fx.run(t)
	defer fx.Finish()

	fx.testServer.waitStream(t)
	fx.testServer.releaseStream <- nil
	// the stream is opened again
	fx.testServer.waitStream(t)
	taken := func() int { return p.(peer.StatProvider).ProvideStat().SubConnections }
	assert.Eventually(t, func() bool { return taken() == 1 }, 5*time.Second, 5*time.Millisecond,
		"sub connection taken by an ended stream")
	require.NoError(t, fx.Service.Close(ctx))
	assert.Eventually(t, func() bool { return taken() == 0 }, 5*time.Second, 5*time.Millisecond,
		"sub connection taken after Close")
	fx.testServer.releaseStream <- nil
}

const (
	// cantOpen in lives stands for a stream that can't be opened
	cantOpen = -1
	// openedByClose stands for one that is opened just when the service is closed
	openedByClose = -2
)

func TestService_StreamRetryDelay(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name string
		// lives of the streams, in order; the one after these doesn't end
		lives []time.Duration
		// events each stream starts with, and how long the first one is handled
		events  int
		handle  time.Duration
		sendErr error
		// opening is how long it takes to get the peer each time
		opening time.Duration
		// minHandled is the least number of events that must be handled
		minHandled int
		// waits before each opening
		waits []time.Duration
		// closeAfter is the time from the last opening to Close
		closeAfter time.Duration
	}{
		{
			name:  "streams end at once",
			lives: make([]time.Duration, 12),
			waits: append(seconds(0, 5), 5*s, 5*s, 5*s, 5*s, 5*s, 5*s, 5*s),
		},
		{
			name:  "streams end too soon",
			lives: []time.Duration{9 * s, 9 * s, 9 * s},
			waits: []time.Duration{0, 9*s + 1*s, 9*s + 2*s, 9*s + 3*s},
		},
		{
			name:  "long-lived stream is opened again at once and resets the delay",
			lives: []time.Duration{0, 0, 10 * s, 0, 0},
			waits: []time.Duration{0, 1 * s, 2 * s, 10 * s, 1 * s, 2 * s},
		},
		{
			name:  "streams can't be opened",
			lives: slices.Repeat([]time.Duration{cantOpen}, 62),
			waits: append(seconds(0, 60), 60*s, 60*s),
		},
		{
			name:  "stream ends at once between failed openings",
			lives: append(slices.Repeat([]time.Duration{cantOpen}, 12), 0, cantOpen),
			waits: append(seconds(0, 12), 5*s, 6*s),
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
			name:    "log ids can't be sent",
			lives:   []time.Duration{time.Hour, time.Hour},
			sendErr: errors.New("failed"),
			waits:   []time.Duration{0, 1 * s, 2 * s},
		},
		{
			name:   "last attempt was long ago because of slow handling",
			lives:  []time.Duration{100 * time.Millisecond},
			events: 1,
			handle: 11 * s,
			waits:  []time.Duration{0, 11 * s},
		},
		{
			name:   "stream ends while its queue is full",
			lives:  []time.Duration{1 * s},
			events: 300,
			handle: 2 * s,
			// the event handled first and the 100 in the queue, and all of the next stream
			minHandled: 101 + 300,
			waits:      []time.Duration{0, 2*s + 1*s},
		},
		{
			name:       "not opened again after Close",
			waits:      []time.Duration{0},
			closeAfter: time.Hour,
		},
		{
			name:       "closed while waiting to retry",
			lives:      slices.Repeat([]time.Duration{cantOpen}, 6),
			waits:      seconds(0, 5),
			closeAfter: 1 * s,
		},
		{
			name:  "closed while a stream is opened",
			lives: []time.Duration{openedByClose},
			waits: []time.Duration{0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conf := mock_nodeconf.NewMockService(gomock.NewController(t))
				conf.EXPECT().ConsensusPeers().Return([]string{"c1"}).AnyTimes()
				p := &endingStreams{last: time.Now(), lives: tc.lives, events: tc.events, sendErr: tc.sendErr}
				w := &slowWatcher{first: tc.handle}
				peers := &onePeerPool{p: p, opening: tc.opening}
				srv := &service{
					pool:     peers,
					nodeconf: conf,
					watchers: map[string]Watcher{"1": w},
				}
				srv.ctx, srv.ctxCancel = context.WithCancel(ctx)
				require.NoError(t, srv.Run(ctx))
				var total time.Duration
				for _, wait := range tc.waits {
					total += wait
				}
				time.Sleep(total + tc.closeAfter)
				synctest.Wait()
				assert.LessOrEqual(t, p.open.Load(), int32(1), "ended streams left open")
				closing := time.Now()
				require.NoError(t, srv.Close(ctx))
				assert.Zero(t, time.Since(closing), "Close waited")
				sent := len(p.sent)
				// the test fails if a goroutine is left after this
				synctest.Wait()
				assert.Equal(t, tc.waits, p.waits)
				assert.Equal(t, len(tc.waits), peers.attempts, "tried again after Close")
				assert.GreaterOrEqual(t, w.handled, tc.minHandled)
				assert.Zero(t, p.open.Load(), "streams left open")
				assert.Len(t, p.sent, sent, "used after Close")
				for _, ids := range p.sent {
					assert.Equal(t, []string{"1"}, ids, "log ids not restored")
				}
				assert.Len(t, p.sent, int(p.opened.Load()))
			})
		})
	}
}

func TestService_CloseWithoutRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &service{}
		srv.ctx, srv.ctxCancel = context.WithCancel(ctx)
		started := time.Now()
		require.NoError(t, srv.Close(ctx))
		assert.Zero(t, time.Since(started), "waited for a watcher that never ran")
	})
}

// Close waits for the watcher that handles records, but not for ever, and the records left in
// the queue aren't handled anymore
func TestService_CloseWhileHandling(t *testing.T) {
	for _, tc := range []struct {
		name         string
		handle       time.Duration
		closeTimeout time.Duration
		waits        time.Duration
	}{
		{name: "handled in time", handle: 9 * time.Second, closeTimeout: time.Minute, waits: 9 * time.Second},
		{name: "handled for too long", handle: 11 * time.Second, closeTimeout: time.Minute, waits: closeTimeout},
		{name: "caller waits less", handle: 9 * time.Second, closeTimeout: time.Second, waits: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conf := mock_nodeconf.NewMockService(gomock.NewController(t))
				conf.EXPECT().ConsensusPeers().Return([]string{"c1"}).AnyTimes()
				w := &slowWatcher{each: tc.handle}
				srv := &service{
					pool:     &onePeerPool{p: &endingStreams{last: time.Now(), events: 50}},
					nodeconf: conf,
					watchers: map[string]Watcher{"1": w},
				}
				srv.ctx, srv.ctxCancel = context.WithCancel(ctx)
				require.NoError(t, srv.Run(ctx))
				// the tenth is just being handled, with others left in its batch
				time.Sleep(9 * tc.handle)
				synctest.Wait()

				closeCtx, cancel := context.WithTimeout(ctx, tc.closeTimeout)
				defer cancel()
				started := time.Now()
				require.NoError(t, srv.Close(closeCtx))
				assert.Equal(t, tc.waits, time.Since(started))
				<-srv.done
				assert.Equal(t, 10, w.handled)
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

type slowWatcher struct {
	Watcher
	first   time.Duration // is how long the first records are handled
	each    time.Duration // is how long all records are handled
	handled int
}

func (w *slowWatcher) AddConsensusRecords([]*consensusproto.RawRecordWithId) {
	w.handled++
	time.Sleep(w.first + w.each)
	w.first = 0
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
	lives   []time.Duration
	events  int
	sendErr error
	last    time.Time       // opening
	waits   []time.Duration // before each opening
	sent    [][]string      // log ids by stream
	opened  atomic.Int32
	open    atomic.Int32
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
	switch life {
	case cantOpen:
		return nil, errors.New("failed")
	case openedByClose:
		<-ctx.Done()
		life = time.Hour
	}
	return endingConn{p: p, life: life}, nil
}

type endingConn struct {
	drpc.Conn
	p    *endingStreams
	life time.Duration
}

func (c endingConn) Close() error { return nil }

func (c endingConn) NewStream(ctx context.Context, _ string, _ drpc.Encoding) (drpc.Stream, error) {
	c.p.opened.Add(1)
	c.p.open.Add(1)
	st := &endingStream{p: c.p, events: c.p.events}
	st.ctx, st.cancel = context.WithTimeout(ctx, c.life)
	return st, nil
}

type endingStream struct {
	drpc.Stream
	p      *endingStreams
	events int
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
}

func (s *endingStream) Context() context.Context { return s.ctx }

func (s *endingStream) MsgSend(msg drpc.Message, _ drpc.Encoding) error {
	s.p.sent = append(s.p.sent, msg.(*consensusproto.LogWatchRequest).WatchIds)
	return s.p.sendErr
}

func (s *endingStream) MsgRecv(msg drpc.Message, _ drpc.Encoding) error {
	if s.events > 0 {
		s.events--
		msg.(*consensusproto.LogWatchEvent).LogId = "1"
		return nil
	}
	<-s.ctx.Done()
	return io.EOF
}

func (s *endingStream) Close() error {
	s.once.Do(func() {
		s.cancel()
		s.p.open.Add(-1)
	})
	return nil
}
