package headsync

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/config"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
)

// connPeer is a peer on a connection of its own.
type connPeer struct {
	rpctest.MockPeer
	closed chan struct{}
}

func newConnPeer() connPeer {
	return connPeer{closed: make(chan struct{})}
}

func (p connPeer) CloseChan() <-chan struct{} {
	return p.closed
}

// spaceConfig is the config component of a space.
type spaceConfig struct {
	config.Config
}

func (c spaceConfig) Init(*app.App) error {
	return nil
}

func (c spaceConfig) Name() string {
	return "config"
}

func (c spaceConfig) GetSpace() config.Config {
	return c.Config
}

func TestPeerReads_Init(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want time.Duration
	}{
		{name: "ten sync periods where the config has none", cfg: config.Config{SyncPeriod: 30}, want: 5 * time.Minute},
		{name: "the period of the config", cfg: config.Config{SyncPeriod: 30, ReadOnlySyncPeriod: 45}, want: 45 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := new(app.App)
			a.Register(spaceConfig{tc.cfg})
			reads := NewPeerReads()
			require.NoError(t, reads.Init(a))
			assert.Equal(t, syncdeps.CNamePeerReads, reads.Name())
			assert.Equal(t, tc.want, reads.(*peerReads).period)
		})
	}
}

func TestPeerReads(t *testing.T) {
	const (
		peerId = "peerId"
		period = time.Minute
	)
	var (
		start = time.Unix(1_000_000, 0)
		hashA = totalHashes{local: "l", remote: []byte{1}}
		hashB = totalHashes{local: "l", remote: []byte{2}}
		// the heads of the peer and what they are in the diff
		heads1, heads2 = []string{"a", "b"}, []string{"c"}
		head1, head2   = headsHash(heads1), headsHash(heads2)
	)
	newReads := func() *peerReads {
		return &peerReads{peers: make(map[string]*peerRead), period: period}
	}
	ids := func(unread map[string]struct{}) []string {
		return slices.Collect(maps.Keys(unread))
	}

	t.Run("the first round with a peer walks", func(t *testing.T) {
		assert.False(t, newReads().skip(newConnPeer(), hashA, start))
	})

	t.Run("every round walks after a round that is not complete", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, nil)
		r.compared(p, comparison{at: start, hashes: hashA, complete: false})
		assert.False(t, r.skip(p, hashA, start.Add(time.Second)))
	})

	t.Run("a peer with the same hash and nothing to read is walked once in a while", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, nil)
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		assert.True(t, r.skip(p, hashA, start.Add(sameHashWalkEvery-time.Second)))
		assert.False(t, r.skip(p, hashA, start.Add(sameHashWalkEvery)))
		// a new connection does not bring that walk closer
		assert.True(t, r.skip(newConnPeer(), hashA, start.Add(time.Second)))
	})

	t.Run("a peer with a new hash is walked a period after the last walk, at once on a new connection", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, nil)
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		assert.True(t, r.skip(p, hashB, start.Add(period-time.Second)))
		assert.False(t, r.skip(p, hashB, start.Add(period)))
		assert.False(t, r.skip(newConnPeer(), hashB, start.Add(time.Second)))
	})

	t.Run("a change on this side is walked a period after the last walk, at once on a new connection", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, nil)
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		changed := totalHashes{local: "changed", remote: hashA.remote}
		assert.True(t, r.skip(p, changed, start.Add(period-time.Second)))
		assert.False(t, r.skip(p, changed, start.Add(period)))
		assert.False(t, r.skip(newConnPeer(), changed, start.Add(time.Second)))
	})

	t.Run("a peer that tells no hash is walked", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		none := totalHashes{local: "l"}
		r.unread(peerId, 0, nil)
		r.compared(p, comparison{at: start, hashes: none, complete: true})
		assert.False(t, r.skip(p, none, start.Add(time.Second)))
	})

	t.Run("every object that differs is unread at first, with its head as the mark", func(t *testing.T) {
		r := newReads()
		assert.ElementsMatch(t, []string{"x", "y"}, ids(r.unread(peerId, 0, map[string]string{"x": head1, "y": head2})))
		assert.Equal(t, head1, r.ReadStarted(peerId, "x"))
		assert.Equal(t, head2, r.ReadStarted(peerId, "y"))
		assert.Empty(t, r.ReadStarted(peerId, "other"))
		assert.Empty(t, r.ReadStarted("otherPeer", "x"))
	})

	t.Run("every round walks until what the last one has asked for is read", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, map[string]string{"x": head1, "y": head2})
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		assert.False(t, r.skip(p, hashA, start))

		r.ReadDone(peerId, "x", r.ReadStarted(peerId, "x"))
		assert.False(t, r.skip(p, hashA, start), "y is not read")
		r.PeerHeads(peerId, "y", heads2)
		assert.True(t, r.skip(p, hashA, start))

		// what is read at the head of the peer is not asked for again
		assert.Empty(t, r.unread(peerId, 0, map[string]string{"x": head1, "y": head2}))
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		assert.True(t, r.skip(p, hashA, start))
	})

	t.Run("a round that has asked leaves no walk out until it has told what else is left to read", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, nil)
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		require.True(t, r.skip(p, hashA, start))

		r.unread(peerId, 0, nil)
		assert.False(t, r.skip(p, hashA, start))
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		assert.True(t, r.skip(p, hashA, start))
	})

	t.Run("the heads of a peer count in any order", func(t *testing.T) {
		r := newReads()
		r.unread(peerId, 0, map[string]string{"x": head1})
		// a response has the heads in the order of the peer's storage
		reversed := []string{"b", "a"}
		r.PeerHeads(peerId, "x", reversed)
		assert.Equal(t, []string{"b", "a"}, reversed)
		assert.Empty(t, r.unread(peerId, 0, map[string]string{"x": head1}))
	})

	t.Run("of rounds at once the one that has started last counts", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		first, last := r.startRound(), r.startRound()
		assert.ElementsMatch(t, []string{"x", "y"}, ids(r.unread(peerId, last, map[string]string{"x": head1, "y": head2})))
		// the first round has walked before the peer has changed y: y stays asked for
		assert.Equal(t, []string{"x"}, ids(r.unread(peerId, first, map[string]string{"x": head1})))
		assert.Equal(t, head2, r.ReadStarted(peerId, "y"))
		r.compared(p, comparison{at: start, hashes: hashB, round: last, complete: true})
		r.compared(p, comparison{at: start.Add(time.Second), hashes: hashA, round: first})
		r.ReadDone(peerId, "x", head1)
		assert.False(t, r.skip(p, hashB, start.Add(time.Second)))
		r.ReadDone(peerId, "y", head2)
		assert.True(t, r.skip(p, hashB, start.Add(time.Second)))
	})

	t.Run("a round counts while none that has started later has walked", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		first := r.startRound()
		r.startRound()
		assert.Equal(t, []string{"x"}, ids(r.unread(peerId, first, map[string]string{"x": head1})))
		r.compared(p, comparison{at: start, hashes: hashA, round: first, complete: true})
		r.ReadDone(peerId, "x", r.ReadStarted(peerId, "x"))
		assert.True(t, r.skip(p, hashA, start.Add(time.Second)))
	})

	t.Run("an object that does not differ any more is not waited for", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, map[string]string{"x": head1})
		assert.Empty(t, r.unread(peerId, 0, nil))
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		assert.True(t, r.skip(p, hashA, start))
		assert.Empty(t, r.ReadStarted(peerId, "x"))
	})

	t.Run("an object is unread again when the peer has it at another head", func(t *testing.T) {
		r := newReads()
		r.unread(peerId, 0, map[string]string{"x": head1})
		r.ReadDone(peerId, "x", head1)
		assert.Equal(t, []string{"x"}, ids(r.unread(peerId, 0, map[string]string{"x": head2})))
		assert.Equal(t, head2, r.ReadStarted(peerId, "x"))
	})

	t.Run("a read that started before the walk has asked at another head does not count", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, map[string]string{"x": head1})
		mark := r.ReadStarted(peerId, "x")
		r.unread(peerId, 0, map[string]string{"x": head2})
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		r.ReadDone(peerId, "x", mark)
		assert.False(t, r.skip(p, hashA, start))
		assert.Equal(t, []string{"x"}, ids(r.unread(peerId, 0, map[string]string{"x": head2})))
	})

	t.Run("a read without a mark does not count", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, map[string]string{"x": ""})
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		assert.Empty(t, r.ReadStarted(peerId, "x"))
		r.ReadDone(peerId, "x", "")
		r.ReadDone("otherPeer", "x", head1)
		assert.False(t, r.skip(p, hashA, start))
		// an object whose head the walk has not told stays unread
		assert.Equal(t, []string{"x"}, ids(r.unread(peerId, 0, map[string]string{"x": ""})))
	})

	t.Run("heads of the peer other than the asked ones are noted and leave the object asked for", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, map[string]string{"x": head1})
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		r.PeerHeads(peerId, "x", heads2)
		assert.False(t, r.skip(p, hashA, start))

		// the read of the walk ends: the heads noted since stay
		r.ReadDone(peerId, "x", head1)
		assert.True(t, r.skip(p, hashA, start))
		assert.Empty(t, r.unread(peerId, 0, map[string]string{"x": head2}))
	})

	t.Run("heads noted before the first walk count at it", func(t *testing.T) {
		r := newReads()
		r.PeerHeads(peerId, "x", heads1)
		assert.Equal(t, []string{"y"}, ids(r.unread(peerId, 0, map[string]string{"x": head1, "y": head2})))
	})

	t.Run("an object that does not differ any more is forgotten", func(t *testing.T) {
		r := newReads()
		r.PeerHeads(peerId, "x", heads1)
		r.PeerHeads(peerId, "y", heads2)
		assert.Empty(t, r.unread(peerId, 0, map[string]string{"y": head2}))
		assert.Equal(t, map[string]string{"y": head2}, r.peers[peerId].read)
		assert.Equal(t, []string{"x"}, ids(r.unread(peerId, 0, map[string]string{"x": head1})))
	})

	t.Run("a peer that is forgotten is walked from the start", func(t *testing.T) {
		r := newReads()
		p := newConnPeer()
		r.unread(peerId, 0, nil)
		r.compared(p, comparison{at: start, hashes: hashA, complete: true})
		r.PeerHeads(peerId, "x", heads1)
		r.forget(peerId)
		assert.Empty(t, r.peers)
		assert.False(t, r.skip(p, hashA, start))
		assert.Equal(t, []string{"x"}, ids(r.unread(peerId, 0, map[string]string{"x": head1})))
	})

	t.Run("the peers are kept apart", func(t *testing.T) {
		r := newReads()
		r.PeerHeads("other", "x", heads1)
		assert.Equal(t, []string{"x"}, ids(r.unread(peerId, 0, map[string]string{"x": head1})))
	})
}
