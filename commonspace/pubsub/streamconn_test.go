package pubsub

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/streampool"
)

// TestOpenStreamReleasesConn: the sub connection of an ended stream isn't taken anymore
func TestOpenStreamReleasesConn(t *testing.T) {
	node := newEngineFx(t, "node", &fakeMembership{}, &fakeRelay{})
	defer node.finish()
	client := newEngineFx(t, "client", &fakeMembership{}, nil)
	defer client.finish()
	p := connect(t, client, node)
	taken := func() int { return p.(peer.StatProvider).ProvideStat().SubConnections }

	for range 15 {
		stream, _, _, err := client.svc.OpenStream(p.Context(), p)
		require.NoError(t, err)
		require.Equal(t, 1, taken())
		require.NoError(t, stream.Close())
		require.Eventually(t, func() bool { return taken() == 0 }, 2*time.Second, 5*time.Millisecond,
			"sub connection taken by an ended stream")
	}
}

// recordingPool records when the interest is sent, and closes the stream the first times
type recordingPool struct {
	streampool.StreamPool
	s       *service
	start   time.Time
	refuses int
	sent    []time.Duration
}

func (p *recordingPool) Send(context.Context, drpc.Message, streampool.PeerGetter) error {
	p.sent = append(p.sent, time.Since(p.start))
	if len(p.sent) <= p.refuses {
		p.s.onStreamClose(1, "p", nil)
	}
	return nil
}

// runResyncLoop returns when the interest is sent if streams close at the given times
func runResyncLoop(t *testing.T, cfg Config, refuses int, runs time.Duration, closes ...time.Duration) (sent []time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		s := &service{
			cfg:       cfg.withDefaults(),
			deps:      Deps{Peers: &staticPeers{}},
			localSubs: map[string]map[string][]localSub{testSpace: {"chat/>": nil}},
			resyncNow: make(chan struct{}, 1),
		}
		pool := &recordingPool{s: s, start: time.Now(), refuses: refuses}
		s.pool = pool
		s.ctx, s.ctxCancel = context.WithCancel(testCtx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.resyncLoop()
		}()
		for _, at := range closes {
			time.Sleep(at - time.Since(pool.start))
			s.onStreamClose(1, "p", nil)
		}
		time.Sleep(runs - time.Since(pool.start))
		s.ctxCancel()
		<-done
		sent = pool.sent
	})
	return sent
}

func TestResyncAfterStreamClose(t *testing.T) {
	const s, ms = time.Second, time.Millisecond
	for _, tc := range []struct {
		name   string
		cfg    Config
		runs   time.Duration
		closes []time.Duration
		sent   []time.Duration
	}{
		{
			name: "no stream closes",
			runs: 41 * s,
			sent: []time.Duration{20 * s, 40 * s},
		},
		{
			name:   "sent at once, but not again and again",
			runs:   41 * s,
			closes: []time.Duration{3 * s, 5 * s, 6 * s, 33 * s},
			sent:   []time.Duration{3 * s, 13 * s, 20 * s, 33 * s, 40 * s},
		},
		{
			name:   "periodic resync isn't held back",
			runs:   41 * s,
			closes: []time.Duration{15 * s, 16 * s, 21 * s},
			sent:   []time.Duration{15 * s, 20 * s, 25 * s, 40 * s},
		},
		{
			name:   "short interval",
			cfg:    Config{ResyncInterval: s},
			runs:   2100 * ms,
			closes: []time.Duration{300 * ms, 400 * ms},
			sent:   []time.Duration{300 * ms, 1000 * ms, 1300 * ms, 2000 * ms},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.sent, runResyncLoop(t, tc.cfg, 0, tc.runs, tc.closes...))
		})
	}
}

func TestResyncRefusedStream(t *testing.T) {
	sent := runResyncLoop(t, Config{}, 2000, time.Hour, 0)
	// at most every 10 seconds because of the closed streams, and every 20 periodically
	assert.LessOrEqual(t, len(sent), 360+180+1)
	assert.GreaterOrEqual(t, len(sent), 360)
}
