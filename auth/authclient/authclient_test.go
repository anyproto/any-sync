package authclient

import (
	"context"
	"errors"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"storj.io/drpc"
	"storj.io/drpc/drpcconn"
	"storj.io/drpc/drpcerr"
	"storj.io/drpc/drpcmux"
	"storj.io/drpc/drpcserver"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/any-sync/util/crypto"
)

var ctx = context.Background()

const (
	treePeer        = "treePeer"
	filePeer        = "filePeer"
	fileV2Peer      = "fileV2Peer"
	coordinatorPeer = "coordinatorPeer"
	consensusPeer   = "consensusPeer"
	testSpace       = "space1"
)

var testStart = time.Unix(1_800_000_000, 0)

func allSpaces(until time.Time, perms ...authproto.Permission) *authproto.Grant {
	return &authproto.Grant{Perms: perms, ValidUntil: uint64(until.Unix()), Scope: &authproto.Grant_AllSpaces{AllSpaces: true}}
}

func inSpaces(until time.Time, perm authproto.Permission, spaceIds ...string) *authproto.Grant {
	return &authproto.Grant{
		Perms:      []authproto.Permission{perm},
		ValidUntil: uint64(until.Unix()),
		Scope:      &authproto.Grant_Spaces{Spaces: &authproto.SpaceList{SpaceIds: spaceIds}},
	}
}

// fakeSource is a coordinator that answers GetSyncReceipt with what the test set.
type fakeSource struct {
	resp  *coordinatorproto.GetSyncReceiptResponse
	err   error
	block chan struct{}
	calls int
	mu    sync.Mutex
}

func (s *fakeSource) Init(*app.App) error { return nil }
func (s *fakeSource) Name() string        { return coordinatorclient.CName }

func (s *fakeSource) GetSyncReceipt(ctx context.Context) (*coordinatorproto.GetSyncReceiptResponse, error) {
	s.mu.Lock()
	s.calls++
	resp, err, block := s.resp, s.err, s.block
	s.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return resp, err
}

func (s *fakeSource) answer(resp *coordinatorproto.GetSyncReceiptResponse, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resp, s.err = resp, err
}

func (s *fakeSource) called() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// fakeNodeConf is a network of one node per kind.
type fakeNodeConf struct {
	nodeconf.Service
	conf nodeconf.Configuration
}

func newFakeNodeConf(networkId string) *fakeNodeConf {
	node := func(peerId string, t nodeconf.NodeType) nodeconf.Node {
		return nodeconf.Node{PeerId: peerId, Types: []nodeconf.NodeType{t}}
	}
	return &fakeNodeConf{conf: nodeconf.Configuration{
		Id:        "conf1",
		NetworkId: networkId,
		Nodes: []nodeconf.Node{
			node(treePeer, nodeconf.NodeTypeTree),
			node(filePeer, nodeconf.NodeTypeFile),
			node(fileV2Peer, nodeconf.NodeTypeFileV2),
			node(coordinatorPeer, nodeconf.NodeTypeCoordinator),
			node(consensusPeer, nodeconf.NodeTypeConsensus),
		},
	}}
}

func (n *fakeNodeConf) Init(*app.App) error                    { return nil }
func (n *fakeNodeConf) Name() string                           { return nodeconf.CName }
func (n *fakeNodeConf) Run(context.Context) error              { return nil }
func (n *fakeNodeConf) Close(context.Context) error            { return nil }
func (n *fakeNodeConf) Configuration() nodeconf.Configuration  { return n.conf }
func (n *fakeNodeConf) ObserveChanges(nodeconf.ChangeObserver) {}

func (n *fakeNodeConf) CoordinatorPeers() (peerIds []string) {
	for _, node := range n.conf.Nodes {
		if slices.Contains(node.Types, nodeconf.NodeTypeCoordinator) {
			peerIds = append(peerIds, node.PeerId)
		}
	}
	return peerIds
}

func (n *fakeNodeConf) NodeTypes(peerId string) []nodeconf.NodeType {
	for _, node := range n.conf.Nodes {
		if node.PeerId == peerId {
			return node.Types
		}
	}
	return nil
}

// fakePool holds the peers the client is connected to.
type fakePool struct {
	pool.Pool
	peers map[string]peer.Peer
	picks map[string]int
	// onPick runs on every pick, outside the lock
	onPick func()
	// pickLimit is the time the last pick was given
	pickLimit time.Duration
	mu        sync.Mutex
}

func (p *fakePool) Init(*app.App) error         { return nil }
func (p *fakePool) Name() string                { return pool.CName }
func (p *fakePool) Run(context.Context) error   { return nil }
func (p *fakePool) Close(context.Context) error { return nil }

func (p *fakePool) Pick(ctx context.Context, id string) (peer.Peer, error) {
	p.mu.Lock()
	p.pickLimit = 0
	if deadline, ok := ctx.Deadline(); ok {
		p.pickLimit = time.Until(deadline)
	}
	if p.picks == nil {
		p.picks = map[string]int{}
	}
	p.picks[id]++
	pr, ok := p.peers[id]
	onPick := p.onPick
	p.mu.Unlock()
	if onPick != nil {
		onPick()
	}
	if ok && !pr.IsClosed() {
		return pr, nil
	}
	return nil, errors.New("not connected")
}

func (p *fakePool) picked(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.picks[id]
}

func (p *fakePool) connect(id string, pr peer.Peer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.peers == nil {
		p.peers = map[string]peer.Peer{}
	}
	p.peers[id] = pr
}

// stubPeer is a connected node that answers CheckAuth with what the test sets.
type stubPeer struct {
	peer.Peer
	// resp is the answer; without one the node gives none
	resp *authproto.CheckAuthResponse
	// sent is the generation of headers the node has got
	sent  atomic.Uint64
	calls atomic.Int32
}

func (p *stubPeer) IsClosed() bool      { return false }
func (p *stubPeer) HeadersSent() uint64 { return p.sent.Load() }

func (p *stubPeer) DoDrpc(_ context.Context, do func(conn drpc.Conn) error) error {
	p.calls.Add(1)
	return do(stubConn{resp: p.resp})
}

// stubConn is a sub conn of a stubPeer.
type stubConn struct {
	drpc.Conn
	resp *authproto.CheckAuthResponse
}

func (c stubConn) Invoke(_ context.Context, _ string, _ drpc.Encoding, _, out drpc.Message) error {
	if c.resp == nil {
		return errors.New("no answer")
	}
	resp := out.(*authproto.CheckAuthResponse)
	resp.Enforced, resp.Allowed = c.resp.Enforced, c.resp.Allowed
	return nil
}

// fakeSecure records the header provider it is given.
type fakeSecure struct {
	provider peer.HeaderProvider
	sets     int
	mu       sync.Mutex
}

func (s *fakeSecure) Init(*app.App) error { return nil }
func (s *fakeSecure) Name() string        { return secureservice.CName }

func (s *fakeSecure) SetHeaderProvider(hp peer.HeaderProvider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.provider = hp
	s.sets++
}

func (s *fakeSecure) current() (hp peer.HeaderProvider, sets int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.provider, s.sets
}

// memStore is a Store in memory.
type memStore struct {
	saved map[string]Saved
	saves int
	err   error
	// saveErr is what a save fails with
	saveErr error
	mu      sync.Mutex
}

func (s *memStore) Init(*app.App) error { return nil }
func (s *memStore) Name() string        { return CNameStore }

func (s *memStore) LoadReceipt(_ context.Context, networkId, account string) (Saved, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved[networkId+"/"+account], s.err
}

func (s *memStore) SaveReceipt(_ context.Context, networkId, account string, saved Saved) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	if s.saved == nil {
		s.saved = map[string]Saved{}
	}
	s.saved[networkId+"/"+account] = saved
	s.saves++
	return nil
}

func (s *memStore) only(t *testing.T) Saved {
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Len(t, s.saved, 1)
	for _, saved := range s.saved {
		return saved
	}
	return Saved{}
}

// testClock is the local clock of the device.
type testClock struct {
	now time.Time
	mu  sync.Mutex
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *testClock) set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

type fixtureParams struct {
	store *memStore
	// now is the time the clock of the device starts at; testStart when zero
	now time.Time
	// account is the account of the device; a new one when nil
	account *accountdata.AccountKeys
	// networkKey signs the receipts; a new one when nil
	networkKey crypto.PrivKey
}

// fixture is a client that the test drives step by step on its own clock.
type fixture struct {
	*client
	a          *app.App
	source     *fakeSource
	nodeConf   *fakeNodeConf
	pool       *fakePool
	secure     *fakeSecure
	store      *memStore
	clock      *testClock
	networkKey crypto.PrivKey
	account    *accountdata.AccountKeys
}

// newFixture builds a client that is initialised and has loaded its saved state. Its
// worker does not run: the test calls step.
func newFixture(t *testing.T, p fixtureParams) *fixture {
	fx := newIdleFixture(t, p)
	require.NoError(t, fx.client.Init(fx.a))
	fx.client.load(ctx)
	return fx
}

// newIdleFixture builds the components and registers them; nothing is initialised.
func newIdleFixture(t *testing.T, p fixtureParams) *fixture {
	fx := &fixture{
		client:     New().(*client),
		a:          new(app.App),
		source:     &fakeSource{},
		pool:       &fakePool{},
		secure:     &fakeSecure{},
		store:      p.store,
		clock:      &testClock{now: testStart},
		networkKey: p.networkKey,
		account:    p.account,
	}
	if !p.now.IsZero() {
		fx.clock.set(p.now)
	}
	if fx.networkKey == nil {
		var err error
		fx.networkKey, _, err = crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
	}
	if fx.account == nil {
		var err error
		fx.account, err = accountdata.NewRandom()
		require.NoError(t, err)
	}
	fx.nodeConf = newFakeNodeConf(fx.networkKey.GetPublic().Network())
	fx.client.now = fx.clock.Now
	fx.client.jitter = func(time.Duration) time.Duration { return 0 }
	fx.a.Register(accounttest.NewWithAcc(fx.account)).
		Register(fx.nodeConf).
		Register(fx.source).
		Register(fx.pool).
		Register(fx.secure)
	if fx.store != nil {
		fx.a.Register(fx.store)
	}
	fx.a.Register(fx.client)
	return fx
}

// issue signs a receipt of the account that the coordinator issues at its time now.
func (fx *fixture) issue(t *testing.T, now, until time.Time, grants ...*authproto.Grant) []byte {
	raw, err := auth.IssueReceipt(fx.networkKey, auth.ReceiptParams{
		Account:    fx.account.SignKey.GetPublic(),
		Grants:     grants,
		IssuedAt:   uint64(now.Unix()),
		ValidUntil: uint64(until.Unix()),
	})
	require.NoError(t, err)
	return raw
}

// grant makes the coordinator answer with a day-long receipt that gives the grants.
func (fx *fixture) grant(t *testing.T, enforced bool, grants ...*authproto.Grant) []byte {
	now := fx.clock.Now()
	raw := fx.issue(t, now, now.Add(24*time.Hour), grants...)
	fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: enforced}, nil)
	return raw
}

// stepAfter moves the clock and lets the worker do what is due.
func (fx *fixture) stepAfter(d time.Duration) (next time.Duration) {
	fx.clock.add(d)
	return fx.step(ctx).Sub(fx.clock.Now())
}

func (fx *fixture) canSync(spaceId string) bool {
	return fx.CanWrite(authproto.Permission_SyncWrite, spaceId)
}

func TestClient_FetchesAndPresents(t *testing.T) {
	fx := newFixture(t, fixtureParams{})
	day := testStart.Add(24 * time.Hour)
	raw := fx.grant(t, false, allSpaces(day, authproto.Permission_SyncWrite))

	assert.Equal(t, State{}, fx.State(), "nothing is known before the first answer")
	headers, gen := fx.ProtoHeaders(treePeer)
	assert.Nil(t, headers)
	assert.Zero(t, gen)

	next := fx.stepAfter(0)
	assert.Equal(t, 1, fx.source.called(), "the account starts: fetch at once")
	assert.Equal(t, 12*time.Hour, next, "renewal at half the life")
	assert.Equal(t, State{Receipt: raw, ValidUntil: uint64(day.Unix()), Fetched: true}, fx.State())

	t.Run("to sync and file nodes only", func(t *testing.T) {
		for _, peerId := range []string{treePeer, filePeer, fileV2Peer} {
			headers, gen := fx.ProtoHeaders(peerId)
			assert.Equal(t, map[string][]byte{auth.HeaderSyncReceipt: raw}, headers, peerId)
			assert.Equal(t, uint64(1), gen, peerId)
		}
		for _, peerId := range []string{coordinatorPeer, consensusPeer, "somePeer", ""} {
			headers, gen := fx.ProtoHeaders(peerId)
			assert.Nil(t, headers, peerId)
			assert.Zero(t, gen, peerId)
		}
	})
	t.Run("the secure service has the client as its provider", func(t *testing.T) {
		provider, sets := fx.secure.current()
		assert.Same(t, fx.client, provider)
		assert.Equal(t, 1, sets)
	})
	t.Run("nothing is due before the renewal", func(t *testing.T) {
		fx.stepAfter(12*time.Hour - time.Second)
		assert.Equal(t, 1, fx.source.called())
	})
	t.Run("a renewed receipt is a new generation", func(t *testing.T) {
		renewed := fx.grant(t, false, allSpaces(day.Add(12*time.Hour), authproto.Permission_SyncWrite))
		fx.stepAfter(time.Second)
		assert.Equal(t, 2, fx.source.called())
		headers, gen := fx.ProtoHeaders(treePeer)
		assert.Equal(t, renewed, headers[auth.HeaderSyncReceipt])
		assert.Equal(t, uint64(2), gen)
	})
	t.Run("the same receipt again is the same generation", func(t *testing.T) {
		fx.Refresh()
		fx.stepAfter(0)
		assert.Equal(t, 3, fx.source.called())
		_, gen := fx.ProtoHeaders(treePeer)
		assert.Equal(t, uint64(2), gen)
	})
}

func TestClient_Renewal(t *testing.T) {
	syncWrite, fileWrite := authproto.Permission_SyncWrite, authproto.Permission_FileWrite
	// answer makes the coordinator sign a receipt now that lasts for the given time
	answer := func(t *testing.T, fx *fixture, life time.Duration, grants ...*authproto.Grant) []byte {
		now := fx.clock.Now()
		raw := fx.issue(t, now, now.Add(life), grants...)
		fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
		return raw
	}

	t.Run("a short receipt of a lasting grant is renewed before it ends", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		const life = 10 * time.Minute
		var next time.Duration
		for range 6 {
			end := fx.clock.Now().Add(next + life)
			fx.clock.add(next)
			raw := answer(t, fx, life, allSpaces(end, syncWrite))
			next = fx.stepAfter(0)
			assert.Equal(t, life/2, next)
			assert.Equal(t, raw, fx.State().Receipt)
			assert.True(t, fx.canSync(testSpace))
			fx.clock.add(next - time.Second)
			assert.True(t, fx.canSync(testSpace), "the grant lasts to the renewal")
			fx.clock.add(-(next - time.Second))
		}
	})

	t.Run("an end that stays waits for the floor and is asked for when it comes", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		end := testStart.Add(2 * time.Hour)
		var steps []time.Duration
		for next := time.Duration(0); fx.clock.Now().Add(next).Before(end); {
			fx.clock.add(next)
			answer(t, fx, end.Sub(fx.clock.Now()), allSpaces(end, syncWrite))
			next = fx.stepAfter(0)
			steps = append(steps, next)
			require.Less(t, len(steps), 10)
		}
		assert.Equal(t, []time.Duration{time.Hour, 30 * time.Minute, 15 * time.Minute, 15 * time.Minute}, steps)
		require.True(t, fx.canSync(testSpace))

		// the grant was extended a moment before its end
		fx.clock.set(end)
		day := end.Add(24 * time.Hour)
		raw := answer(t, fx, 24*time.Hour, allSpaces(day, syncWrite))
		assert.Equal(t, 12*time.Hour, fx.stepAfter(0))
		assert.Equal(t, raw, fx.State().Receipt)
		assert.True(t, fx.canSync(testSpace))
	})

	t.Run("a grant that ends before its receipt", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		day := testStart.Add(24 * time.Hour)
		end := testStart.Add(time.Hour)
		var steps []time.Duration
		for next := time.Duration(0); fx.clock.Now().Add(next).Before(end); {
			fx.clock.add(next)
			answer(t, fx, 24*time.Hour, allSpaces(end, syncWrite), allSpaces(day, fileWrite))
			next = fx.stepAfter(0)
			steps = append(steps, next)
			require.Less(t, len(steps), 10)
		}
		assert.Equal(t, []time.Duration{30 * time.Minute, 15 * time.Minute, 15 * time.Minute}, steps)

		fx.clock.set(end)
		answer(t, fx, 24*time.Hour, allSpaces(day, syncWrite), allSpaces(day, fileWrite))
		assert.Equal(t, 11*time.Hour+30*time.Minute, fx.stepAfter(0), "half the time to the next end")
		assert.True(t, fx.canSync(testSpace))
	})

	t.Run("the same receipt again keeps the pace", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		const life = 10 * time.Minute
		answer(t, fx, life, allSpaces(testStart.Add(time.Hour), syncWrite))
		require.Equal(t, life/2, fx.stepAfter(0))
		fx.Refresh()
		assert.Equal(t, 4*time.Minute, fx.stepAfter(2*time.Minute), "half of what is left")
		assert.Equal(t, 2, fx.source.called())
	})

	t.Run("a receipt that has ended is asked for at a growing pause", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		end := testStart.Add(time.Minute)
		answer(t, fx, time.Minute, allSpaces(end, syncWrite))
		require.Equal(t, 30*time.Second, fx.stepAfter(0))
		fx.clock.add(30 * time.Second)
		answer(t, fx, 30*time.Second, allSpaces(end, syncWrite))
		require.Equal(t, 30*time.Second, fx.stepAfter(0), "at the end")
		// the coordinator answers from its cache, then is stuck with the receipt
		var pauses []time.Duration
		for next := 30 * time.Second; next < renewFloor; {
			next = fx.stepAfter(next)
			pauses = append(pauses, next)
			require.Less(t, len(pauses), 20)
		}
		assert.Equal(t, []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, renewFloor}, pauses,
			"no sooner than the receipt is old")
		assert.False(t, fx.canSync(testSpace))
	})

	t.Run("receipts signed with no time left are not asked for in a loop", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		for range 3 {
			answer(t, fx, 0, allSpaces(testStart.Add(time.Hour), syncWrite))
			assert.Equal(t, renewFloor, fx.stepAfter(0))
			assert.False(t, fx.canSync(testSpace))
			fx.clock.add(renewFloor)
		}
	})

	t.Run("a receipt of the same second tells nothing of the end", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		const life = 40 * time.Second
		answer(t, fx, life)
		fx.stepAfter(0)
		// the grant comes within the second: the same times, other bytes
		raw := answer(t, fx, life, allSpaces(testStart.Add(time.Hour), syncWrite))
		fx.Refresh()
		assert.Equal(t, life/2, fx.stepAfter(0))
		assert.Equal(t, raw, fx.State().Receipt)
	})

	t.Run("which of two receipts of one second is the newer is asked again", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		answer(t, fx, 24*time.Hour, allSpaces(testStart.Add(48*time.Hour), syncWrite))
		require.Equal(t, 12*time.Hour, fx.stepAfter(0))
		// a replica answers from its cache of the same second: it may not have the grant yet
		raw := answer(t, fx, 24*time.Hour)
		fx.Refresh()
		assert.Equal(t, expectFast, fx.stepAfter(0), "the grant it drops is asked for at once")
		assert.Equal(t, raw, fx.State().Receipt)

		fx.clock.add(cacheAge)
		answer(t, fx, 24*time.Hour, allSpaces(testStart.Add(48*time.Hour), syncWrite))
		assert.Equal(t, 12*time.Hour, fx.stepAfter(0))
		assert.True(t, fx.canSync(testSpace))
	})

	t.Run("a start with the saved receipt, answered again by the coordinator", func(t *testing.T) {
		const life = 10 * time.Minute
		account, err := accountdata.NewRandom()
		require.NoError(t, err)
		networkKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		params := fixtureParams{store: &memStore{}, account: account, networkKey: networkKey}
		first := newFixture(t, params)
		raw := answer(t, first, life, allSpaces(testStart.Add(time.Hour), syncWrite))
		first.stepAfter(0)

		params.now = testStart.Add(10 * time.Second)
		fx := newFixture(t, params)
		require.Equal(t, raw, fx.State().Receipt)
		fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
		assert.Equal(t, life/2, fx.stepAfter(0), "before it ends, as far as the client can tell")
	})

	t.Run("the cache of the coordinator is not asked over and over", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		// an end that moves is not spread: the receipt is asked for at its end at the latest
		fx.client.jitter = func(d time.Duration) time.Duration { return d }
		end := testStart.Add(20 * time.Second)
		answer(t, fx, 20*time.Second, allSpaces(end, syncWrite))
		// the same receipt comes back until the cache lets it go, 40 seconds after it was signed
		var asked []time.Duration
		next := fx.stepAfter(0)
		for fx.clock.Now().Add(next).Before(testStart.Add(40 * time.Second)) {
			asked = append(asked, next)
			next = fx.stepAfter(next)
			require.Less(t, len(asked), 10)
		}
		assert.Equal(t, []time.Duration{10 * time.Second, 10 * time.Second}, asked, "half the time, then the end")
		assert.Equal(t, 20*time.Second, next, "then as long as the receipt is old")
	})

	t.Run("a grant that ends in a receipt the cache still answers", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		day := testStart.Add(24 * time.Hour)
		end := testStart.Add(30*time.Minute + 40*time.Second)
		grants := func() []*authproto.Grant {
			return []*authproto.Grant{allSpaces(end, syncWrite), allSpaces(day, fileWrite)}
		}
		answer(t, fx, 24*time.Hour, grants()...)
		require.Equal(t, 15*time.Minute+20*time.Second, fx.stepAfter(0))
		fx.clock.add(15*time.Minute + 20*time.Second)
		answer(t, fx, 24*time.Hour, grants()...)
		require.Equal(t, renewFloor, fx.stepAfter(0))
		fx.clock.add(renewFloor)
		answer(t, fx, 24*time.Hour, grants()...)
		require.Equal(t, 20*time.Second, fx.stepAfter(0), "at the end of the grant")

		// the grant was extended at another replica: this one still answers from its cache
		assert.Equal(t, 20*time.Second, fx.stepAfter(20*time.Second), "not at the next end, ten hours away")
		assert.False(t, fx.canSync(testSpace))
		fx.clock.add(20 * time.Second)
		answer(t, fx, 24*time.Hour, allSpaces(day, syncWrite), allSpaces(day, fileWrite))
		fx.stepAfter(0)
		assert.True(t, fx.canSync(testSpace))
	})

	t.Run("receipts that end together are not asked for together", func(t *testing.T) {
		for name, tc := range map[string]struct {
			left   time.Duration
			spread time.Duration
		}{
			"by as long as the wait for the end": {2 * time.Minute, 2 * time.Minute},
			"by no more than the spread":         {12 * time.Minute, endSpread},
		} {
			fx := newFixture(t, fixtureParams{})
			fx.client.jitter = func(d time.Duration) time.Duration { return d }
			var calls int
			fx.Observe(func(State) { calls++ })
			end := testStart.Add(2 * tc.left)
			answer(t, fx, 2*tc.left, allSpaces(end, syncWrite))
			require.Equal(t, tc.left, fx.stepAfter(0), name)
			fx.clock.add(tc.left)
			answer(t, fx, tc.left, allSpaces(end, syncWrite))
			require.Equal(t, tc.left, fx.stepAfter(0), name)
			require.Equal(t, 2, calls, name)

			asked := fx.source.called()
			assert.Equal(t, tc.spread, fx.stepAfter(tc.left), name)
			assert.Equal(t, asked, fx.source.called(), "no fetch at the end, %s", name)
			assert.Equal(t, 3, calls, "the end is told at once, %s", name)
			assert.False(t, fx.canSync(testSpace), name)
		}
	})

	t.Run("an answer signed before the receipt held", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		day := testStart.Add(24 * time.Hour)
		fx.clock.add(time.Hour)
		held := answer(t, fx, 24*time.Hour, allSpaces(day.Add(time.Hour), syncWrite))
		fx.stepAfter(0)
		require.True(t, fx.canSync(testSpace))
		now := fx.clock.Now()
		refresh := func(signed time.Time) time.Duration {
			raw := fx.issue(t, signed, signed.Add(24*time.Hour))
			fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
			fx.Refresh()
			return fx.stepAfter(0)
		}

		// a replica that has not heard of the grant yet answers from its cache; its clock may be behind
		for _, before := range []time.Duration{time.Second, 20 * time.Second, cacheAge + 3*time.Second, staleWindow} {
			assert.Equal(t, cacheAge, refresh(now.Add(-before)), "asked again once that cache has let go, %s", before)
			assert.Equal(t, held, fx.State().Receipt, before)
			assert.True(t, fx.canSync(testSpace), before)
		}

		// a receipt signed long before is no cache: the coordinator is taken at its word,
		// and asked again soon for the grant it drops
		assert.Equal(t, expectFast, refresh(now.Add(-staleWindow-time.Second)))
		assert.NotEqual(t, held, fx.State().Receipt)
		assert.False(t, fx.canSync(testSpace))
	})

	t.Run("a grant signed by a replica whose clock is behind is taken a minute later", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		month := testStart.Add(30 * 24 * time.Hour)
		answer(t, fx, 24*time.Hour, allSpaces(month, syncWrite))
		require.Equal(t, 12*time.Hour, fx.stepAfter(0))

		// the file grant is set at a replica half a minute behind: its receipt looks like a cache
		const behind = 30 * time.Second
		fx.clock.add(5 * time.Second)
		lagging := func() {
			signed := fx.clock.Now().Add(-behind)
			raw := fx.issue(t, signed, signed.Add(24*time.Hour), allSpaces(month, syncWrite), allSpaces(month, fileWrite))
			fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
		}
		lagging()
		fx.Refresh()
		require.Equal(t, cacheAge, fx.stepAfter(0))
		require.False(t, fx.CanWrite(fileWrite, testSpace))

		fx.clock.add(cacheAge)
		lagging()
		assert.Equal(t, 12*time.Hour, fx.stepAfter(0))
		assert.True(t, fx.CanWrite(fileWrite, testSpace))
	})

	t.Run("a saved receipt that stays takes the clock of the answer", func(t *testing.T) {
		account, err := accountdata.NewRandom()
		require.NoError(t, err)
		networkKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		// the clock of the device is two days ahead
		const ahead = 48 * time.Hour
		params := fixtureParams{store: &memStore{}, account: account, networkKey: networkKey, now: testStart.Add(ahead)}
		grant := allSpaces(testStart.Add(30*24*time.Hour), syncWrite)
		first := newFixture(t, params)
		held := first.issue(t, testStart, testStart.Add(24*time.Hour), grant)
		first.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: held, Enforced: true}, nil)
		first.stepAfter(0)
		require.True(t, first.canSync(testSpace))

		params.now = testStart.Add(ahead + 10*time.Second)
		fx := newFixture(t, params)
		require.False(t, fx.canSync(testSpace), "ended by the clock of the device")
		// another replica answers from its cache, signed before the saved receipt
		signed := testStart.Add(-30 * time.Second)
		cached := fx.issue(t, signed, signed.Add(24*time.Hour), grant)
		fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: cached, Enforced: true}, nil)
		fx.stepAfter(0)
		assert.Equal(t, held, fx.State().Receipt)
		assert.True(t, fx.canSync(testSpace))
	})

	t.Run("the spread stops before a receipt that lives on", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.client.jitter = func(d time.Duration) time.Duration { return d }
		end := testStart.Add(10 * time.Minute)
		until := end.Add(2 * time.Minute)
		issue := func() {
			raw := fx.issue(t, fx.clock.Now(), until, allSpaces(end, syncWrite), allSpaces(until.Add(time.Hour), fileWrite))
			fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
		}
		issue()
		require.Equal(t, 5*time.Minute, fx.stepAfter(0))
		fx.clock.add(5 * time.Minute)
		issue()
		require.Equal(t, 5*time.Minute, fx.stepAfter(0), "the end of the grant")
		asked := fx.source.called()
		assert.Equal(t, time.Minute, fx.stepAfter(5*time.Minute), "half of what the receipt has left after the end of the grant")
		assert.Equal(t, asked, fx.source.called())
	})
}

func TestClient_ReceiptWithoutGrants(t *testing.T) {
	day := testStart.Add(24 * time.Hour)
	for name, tc := range map[string]struct {
		retryAfter uint32
		until      time.Time
		expected   time.Duration
	}{
		"the default":                     {0, day, 6 * time.Hour},
		"what the coordinator asks":       {3600, day, time.Hour},
		"not sooner than the lower bound": {1, day, 5 * time.Minute},
		"not later than the upper bound":  {7 * 86400, testStart.Add(72 * time.Hour), 24 * time.Hour},
		"not later than the end":          {86400, testStart.Add(2 * time.Hour), 2 * time.Hour},
	} {
		fx := newFixture(t, fixtureParams{})
		raw := fx.issue(t, testStart, tc.until)
		fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, RetryAfter: tc.retryAfter}, nil)
		assert.Equal(t, tc.expected, fx.stepAfter(0), name)
		// it is presented like any other
		headers, _ := fx.ProtoHeaders(treePeer)
		assert.Equal(t, raw, headers[auth.HeaderSyncReceipt], name)
	}
}

func TestClient_FailureKeepsState(t *testing.T) {
	fx := newFixture(t, fixtureParams{})
	day := testStart.Add(24 * time.Hour)
	raw := fx.grant(t, true, allSpaces(day, authproto.Permission_SyncWrite))
	fx.stepAfter(0)
	require.True(t, fx.canSync(testSpace))

	fx.source.answer(nil, errors.New("no connection"))
	var pauses []time.Duration
	fx.clock.add(12 * time.Hour)
	for range 7 {
		next := fx.step(ctx).Sub(fx.clock.Now())
		pauses = append(pauses, next)
		fx.clock.add(next)
	}
	// 3/4 of the doubling base with no jitter, never under the lower bound
	assert.Equal(t, []time.Duration{
		30 * time.Second, 45 * time.Second, 90 * time.Second, 3 * time.Minute, 6 * time.Minute,
		675 * time.Second, 675 * time.Second,
	}, pauses)
	assert.Equal(t, State{Receipt: raw, ValidUntil: uint64(day.Unix()), Enforced: true, Fetched: true}, fx.State())
	_, gen := fx.ProtoHeaders(treePeer)
	assert.Equal(t, uint64(1), gen)

	// the next success starts the count over
	fx.grant(t, true, allSpaces(fx.clock.Now().Add(24*time.Hour), authproto.Permission_SyncWrite))
	assert.Equal(t, 12*time.Hour, fx.stepAfter(0))
	fx.source.answer(nil, errors.New("no connection"))
	assert.Equal(t, 30*time.Second, fx.stepAfter(12*time.Hour))
}

func TestClient_OpenNetwork(t *testing.T) {
	for name, unknown := range map[string]error{
		"a coordinator built with the call and no handler": drpcerr.WithCode(errors.New("Unimplemented"), drpcerr.Unimplemented),
		"a coordinator built without the call":             errors.New(`protocol error: unknown rpc: "/coordinator.Coordinator/GetSyncReceipt"`),
	} {
		store := &memStore{}
		fx := newFixture(t, fixtureParams{store: store})
		fx.grant(t, true)
		fx.stepAfter(0)
		require.False(t, fx.canSync(testSpace), name)

		fx.source.answer(nil, unknown)
		fx.Refresh()
		assert.Equal(t, 6*time.Hour, fx.stepAfter(0), name)
		assert.Equal(t, State{Fetched: true}, fx.State(), name)
		assert.True(t, fx.canSync(testSpace), name)
		assert.False(t, fx.Refused(authproto.Permission_SyncWrite, testSpace), name)
		headers, gen := fx.ProtoHeaders(treePeer)
		assert.Nil(t, headers, name)
		assert.Zero(t, gen, name)
		assert.Equal(t, Saved{}, store.only(t), name)
	}
}

// One coordinator of several may be a build without the call.
func TestClient_OpenNetworkKeepsLiveReceipt(t *testing.T) {
	unknown := errors.New(`protocol error: unknown rpc: "/coordinator.Coordinator/GetSyncReceipt"`)
	store := &memStore{}
	fx := newFixture(t, fixtureParams{store: store})
	raw := fx.grant(t, true, allSpaces(testStart.Add(time.Hour), authproto.Permission_SyncWrite))
	fx.stepAfter(0)
	require.True(t, fx.canSync(testSpace))

	// the receipt gives a right: the answer is a failed fetch
	fx.source.answer(nil, unknown)
	fx.Refresh()
	assert.Equal(t, 30*time.Second, fx.stepAfter(0))
	assert.Equal(t, raw, fx.State().Receipt)
	assert.True(t, fx.canSync(testSpace))
	headers, _ := fx.ProtoHeaders(treePeer)
	assert.Equal(t, raw, headers[auth.HeaderSyncReceipt])
	assert.Equal(t, raw, store.only(t).Receipt)

	// it gives none any more: the network has no grants
	fx.Refresh()
	fx.stepAfter(2 * time.Hour)
	assert.Equal(t, State{Fetched: true}, fx.State())
	assert.True(t, fx.canSync(testSpace))
	assert.Equal(t, Saved{}, store.only(t))
}

// A network that has given its grants up is open again when the last right held ends.
func TestClient_FailedFetchComesAgainAtAnEnd(t *testing.T) {
	unknown := errors.New(`protocol error: unknown rpc: "/coordinator.Coordinator/GetSyncReceipt"`)
	end := testStart.Add(time.Hour)
	fx := newFixture(t, fixtureParams{})
	fx.grant(t, true, allSpaces(end, authproto.Permission_SyncWrite))
	fx.stepAfter(0)
	fx.clock.add(40 * time.Minute)

	fx.source.answer(nil, unknown)
	fx.Refresh()
	next := fx.stepAfter(0)
	for fx.clock.Now().Add(next).Before(end) {
		require.True(t, fx.canSync(testSpace))
		next = fx.stepAfter(next)
	}
	require.Equal(t, end, fx.clock.Now().Add(next))
	fx.stepAfter(next)
	assert.Equal(t, State{Fetched: true}, fx.State())
	assert.True(t, fx.canSync(testSpace))
}

// A server built before a call exists has no entry for it: its answer carries no code.
func TestIsUnknownRPC(t *testing.T) {
	cliConn, srvConn := net.Pipe()
	srvCtx, cancel := context.WithCancel(ctx)
	go func() { _ = drpcserver.New(drpcmux.New()).ServeOne(srvCtx, srvConn) }()
	conn := drpcconn.New(cliConn)
	defer func() {
		cancel()
		_ = conn.Close()
	}()

	_, err := coordinatorproto.NewDRPCCoordinatorClient(conn).GetSyncReceipt(ctx, &coordinatorproto.GetSyncReceiptRequest{})
	require.Error(t, err)
	assert.True(t, isUnknownRPC(rpcerr.Unwrap(err)), err)
	_, err = authproto.NewDRPCAuthClient(conn).CheckAuth(ctx, &authproto.CheckAuthRequest{})
	require.Error(t, err)
	assert.True(t, isUnknownRPC(err), err)

	assert.False(t, isUnknownRPC(nil))
	assert.False(t, isUnknownRPC(errors.New("no connection")))
	assert.False(t, isUnknownRPC(auth.ErrGrantRequired))
}

// The schedule runs on the wall clock: the monotonic one stands still while a device sleeps.
func TestWallNow(t *testing.T) {
	now := New().(*client).now()
	assert.True(t, now == now.Round(0), "the time carries a monotonic reading")
	assert.WithinDuration(t, time.Now(), now, time.Minute)
}

func TestClient_ForeignReceipt(t *testing.T) {
	fx := newFixture(t, fixtureParams{})
	day := testStart.Add(24 * time.Hour)
	mine := fx.grant(t, false, allSpaces(day, authproto.Permission_SyncWrite))
	fx.stepAfter(0)

	stranger, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	otherNetwork, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	ofStranger, err := auth.IssueReceipt(fx.networkKey, auth.ReceiptParams{Account: stranger.GetPublic(), IssuedAt: 1, ValidUntil: 2})
	require.NoError(t, err)
	ofNetwork, err := auth.IssueReceipt(otherNetwork, auth.ReceiptParams{Account: fx.account.SignKey.GetPublic(), IssuedAt: 1, ValidUntil: 2})
	require.NoError(t, err)

	// signed by the network for the account, and more than a handshake carries
	payload, err := auth.ParseReceipt(mine)
	require.NoError(t, err)
	payload.Grants = append(payload.Grants, &authproto.Grant{Scope: &authproto.Grant_Spaces{
		Spaces: &authproto.SpaceList{SpaceIds: []string{strings.Repeat("s", auth.MaxReceiptSize)}},
	}})
	data, err := payload.MarshalVT()
	require.NoError(t, err)
	tooLarge, err := (&authproto.SignedReceipt{Payload: data, Signature: []byte("the client checks no signature")}).MarshalVT()
	require.NoError(t, err)

	for name, raw := range map[string][]byte{
		"of another account": ofStranger,
		"of another network": ofNetwork,
		"garbage":            []byte("garbage"),
		"too large":          tooLarge,
	} {
		fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
		fx.Refresh()
		fx.stepAfter(0)
		assert.Equal(t, mine, fx.State().Receipt, name)
		assert.False(t, fx.State().Enforced, name+": nothing of the answer is taken")
	}
}

func TestClient_CanWrite(t *testing.T) {
	day := testStart.Add(24 * time.Hour)
	fileWrite := authproto.Permission_FileWrite
	syncWrite := authproto.Permission_SyncWrite

	t.Run("before the coordinator answers", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("not enforced: everything", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, false)
		fx.stepAfter(0)
		assert.True(t, fx.canSync(testSpace))
		assert.True(t, fx.CanWrite(fileWrite, ""))
	})
	t.Run("enforced", func(t *testing.T) {
		for name, tc := range map[string]struct {
			grants   []*authproto.Grant
			perm     authproto.Permission
			spaceId  string
			expected bool
		}{
			"no grants":                       {nil, syncWrite, testSpace, false},
			"all spaces":                      {[]*authproto.Grant{allSpaces(day, syncWrite)}, syncWrite, testSpace, true},
			"all spaces, no space":            {[]*authproto.Grant{allSpaces(day, syncWrite)}, syncWrite, "", true},
			"another permission":              {[]*authproto.Grant{allSpaces(day, fileWrite)}, syncWrite, testSpace, false},
			"the space":                       {[]*authproto.Grant{inSpaces(day, syncWrite, "other", testSpace)}, syncWrite, testSpace, true},
			"another space":                   {[]*authproto.Grant{inSpaces(day, syncWrite, "other")}, syncWrite, testSpace, false},
			"a space grant, no space":         {[]*authproto.Grant{inSpaces(day, syncWrite, testSpace)}, syncWrite, "", false},
			"an ended grant":                  {[]*authproto.Grant{allSpaces(testStart, syncWrite)}, syncWrite, testSpace, false},
			"unspecified is no permission":    {[]*authproto.Grant{allSpaces(day, authproto.Permission_PermUnspecified)}, authproto.Permission_PermUnspecified, testSpace, false},
			"nor with one not known":          {[]*authproto.Grant{allSpaces(day, authproto.Permission(99))}, authproto.Permission_PermUnspecified, testSpace, false},
			"all spaces switched off":         {[]*authproto.Grant{{Perms: []authproto.Permission{syncWrite}, ValidUntil: uint64(day.Unix()), Scope: &authproto.Grant_AllSpaces{}}}, syncWrite, testSpace, false},
			"a permission not known could":    {[]*authproto.Grant{allSpaces(day, authproto.Permission(99))}, syncWrite, testSpace, true},
			"not known, but another space":    {[]*authproto.Grant{inSpaces(day, authproto.Permission(99), "other")}, syncWrite, testSpace, false},
			"a scope not known could":         {[]*authproto.Grant{{Perms: []authproto.Permission{syncWrite}, ValidUntil: uint64(day.Unix())}}, syncWrite, testSpace, true},
			"a scope not known, another perm": {[]*authproto.Grant{{Perms: []authproto.Permission{fileWrite}, ValidUntil: uint64(day.Unix())}}, syncWrite, testSpace, false},
		} {
			fx := newFixture(t, fixtureParams{})
			fx.grant(t, true, tc.grants...)
			fx.stepAfter(0)
			assert.Equal(t, tc.expected, fx.CanWrite(tc.perm, tc.spaceId), name)
		}
	})
	t.Run("a grant ends while its receipt runs on", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true, allSpaces(testStart.Add(time.Hour), syncWrite))
		fx.stepAfter(0)
		assert.True(t, fx.canSync(testSpace))
		fx.clock.add(time.Hour)
		assert.False(t, fx.canSync(testSpace))
	})
}

// A refusal is the word of the coordinator: a receipt that has ended says what it said
// while it ran, and a coordinator out of reach says nothing new.
func TestClient_Refused(t *testing.T) {
	day := testStart.Add(24 * time.Hour)
	fileWrite := authproto.Permission_FileWrite
	syncWrite := authproto.Permission_SyncWrite
	offline := errors.New("no connection")

	t.Run("no snapshot", func(t *testing.T) {
		fx := newIdleFixture(t, fixtureParams{})
		require.NoError(t, fx.client.Init(fx.a))
		assert.True(t, fx.canSync(testSpace))
		assert.False(t, fx.Refused(syncWrite, testSpace))
	})
	t.Run("before the coordinator answers", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.source.answer(nil, offline)
		fx.stepAfter(0)
		assert.True(t, fx.canSync(testSpace))
		assert.False(t, fx.Refused(syncWrite, testSpace))
	})
	t.Run("not enforced", func(t *testing.T) {
		for name, answer := range map[string]func(fx *fixture){
			"no receipt": func(fx *fixture) {
				fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{}, nil)
			},
			"a receipt without grants":  func(fx *fixture) { fx.grant(t, false) },
			"a receipt of another kind": func(fx *fixture) { fx.grant(t, false, allSpaces(day, fileWrite)) },
		} {
			fx := newFixture(t, fixtureParams{})
			answer(fx)
			fx.stepAfter(0)
			assert.True(t, fx.canSync(testSpace), name)
			assert.False(t, fx.Refused(syncWrite, testSpace), name)
			assert.False(t, fx.Refused(authproto.Permission_PermUnspecified, testSpace), name)
		}
	})
	t.Run("the coordinator answers with no receipt", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Enforced: true}, nil)
		fx.stepAfter(0)
		for _, w := range []write{{testSpace, syncWrite}, {"", syncWrite}, {testSpace, fileWrite}} {
			assert.False(t, fx.CanWrite(w.perm, w.spaceId), w)
			assert.True(t, fx.Refused(w.perm, w.spaceId), w)
		}
	})
	t.Run("a live receipt", func(t *testing.T) {
		for name, tc := range map[string]struct {
			grants   []*authproto.Grant
			perm     authproto.Permission
			spaceId  string
			expected bool
		}{
			"no grants":                    {nil, syncWrite, testSpace, true},
			"all spaces":                   {[]*authproto.Grant{allSpaces(day, syncWrite)}, syncWrite, testSpace, false},
			"all spaces, no space":         {[]*authproto.Grant{allSpaces(day, syncWrite)}, syncWrite, "", false},
			"a file write":                 {[]*authproto.Grant{allSpaces(day, fileWrite)}, fileWrite, testSpace, false},
			"another permission":           {[]*authproto.Grant{allSpaces(day, fileWrite)}, syncWrite, testSpace, true},
			"the space":                    {[]*authproto.Grant{inSpaces(day, syncWrite, "other", testSpace)}, syncWrite, testSpace, false},
			"another space":                {[]*authproto.Grant{inSpaces(day, syncWrite, "other")}, syncWrite, testSpace, true},
			"a space grant, no space":      {[]*authproto.Grant{inSpaces(day, syncWrite, testSpace)}, syncWrite, "", true},
			"a grant that ended before it": {[]*authproto.Grant{allSpaces(testStart, syncWrite)}, syncWrite, testSpace, true},
			"unspecified is no permission": {[]*authproto.Grant{allSpaces(day, authproto.Permission_PermUnspecified)}, authproto.Permission_PermUnspecified, testSpace, true},
			"nor next to a full grant":     {[]*authproto.Grant{allSpaces(day, syncWrite, fileWrite)}, authproto.Permission_PermUnspecified, testSpace, true},
			"a permission not known could": {[]*authproto.Grant{allSpaces(day, authproto.Permission(99))}, syncWrite, testSpace, false},
			"a scope not known could":      {[]*authproto.Grant{{Perms: []authproto.Permission{syncWrite}, ValidUntil: uint64(day.Unix())}}, syncWrite, testSpace, false},
		} {
			fx := newFixture(t, fixtureParams{})
			fx.grant(t, true, tc.grants...)
			fx.stepAfter(0)
			assert.Equal(t, tc.expected, fx.Refused(tc.perm, tc.spaceId), name)
			assert.Equal(t, !tc.expected, fx.CanWrite(tc.perm, tc.spaceId), name)
		}
	})
	t.Run("a covering receipt that ended is no refusal", func(t *testing.T) {
		for name, grantEnd := range map[string]time.Time{
			"the grant ends with the receipt": day,
			"the grant outlives the receipt":  day.Add(30 * 24 * time.Hour),
		} {
			fx := newFixture(t, fixtureParams{})
			fx.grant(t, true, inSpaces(grantEnd, syncWrite, testSpace))
			fx.stepAfter(0)
			fx.source.answer(nil, offline)
			// the last second of the receipt, its end, and long after
			for _, at := range []time.Duration{24*time.Hour - time.Second, 24 * time.Hour, 90 * 24 * time.Hour} {
				fx.clock.set(testStart.Add(at))
				fx.step(ctx)
				assert.Equal(t, at < 24*time.Hour, fx.canSync(testSpace), name)
				assert.False(t, fx.Refused(syncWrite, testSpace), name)
				assert.True(t, fx.Refused(syncWrite, "other"), "what it never covered stays refused")
				assert.True(t, fx.Refused(syncWrite, ""), name)
				assert.True(t, fx.Refused(fileWrite, testSpace), name)
			}
		}
	})
	t.Run("a receipt without grants that ended is one", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true)
		fx.stepAfter(0)
		fx.source.answer(nil, offline)
		for _, at := range []time.Duration{0, 24 * time.Hour, 90 * 24 * time.Hour} {
			fx.clock.set(testStart.Add(at))
			fx.step(ctx)
			assert.False(t, fx.canSync(testSpace), at)
			assert.True(t, fx.Refused(syncWrite, testSpace), at)
		}
	})
	t.Run("a grant that ends inside its receipt is one from its end", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		var seen []bool
		fx.Observe(func(State) { seen = append(seen, fx.Refused(syncWrite, testSpace)) })
		end := testStart.Add(time.Hour)
		fx.grant(t, true, allSpaces(end, syncWrite))
		fx.stepAfter(0)
		fx.source.answer(nil, offline)
		fx.clock.set(end.Add(-time.Second))
		fx.step(ctx)
		assert.False(t, fx.Refused(syncWrite, testSpace))
		assert.Equal(t, []bool{false}, seen)

		fx.clock.set(end)
		fx.step(ctx)
		assert.True(t, fx.Refused(syncWrite, testSpace))
		assert.Equal(t, []bool{false, true}, seen, "the observers learn of it at the end of the grant")

		// the end of the receipt changes nothing
		fx.clock.set(day.Add(time.Hour))
		fx.step(ctx)
		assert.True(t, fx.Refused(syncWrite, testSpace))
	})
	t.Run("the ends are judged by the clock of the coordinator", func(t *testing.T) {
		for name, skew := range map[string]time.Duration{
			"device ahead":  48 * time.Hour,
			"device behind": -48 * time.Hour,
		} {
			fx := newFixture(t, fixtureParams{now: testStart.Add(skew)})
			end := testStart.Add(time.Hour)
			fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{
				Receipt:  fx.issue(t, testStart, day, allSpaces(end, syncWrite)),
				Enforced: true,
			}, nil)
			fx.stepAfter(0)
			fx.clock.add(time.Hour - time.Second)
			assert.False(t, fx.Refused(syncWrite, testSpace), name)
			fx.clock.add(time.Second)
			assert.True(t, fx.Refused(syncWrite, testSpace), name)
		}
	})
	t.Run("the next run, with no answer", func(t *testing.T) {
		for name, tc := range map[string]struct {
			grants []*authproto.Grant
			// after is the time between the two runs
			after    time.Duration
			canWrite bool
			refused  bool
		}{
			"a covering receipt that still runs": {[]*authproto.Grant{allSpaces(day, syncWrite)}, time.Hour, true, false},
			"a covering receipt that has ended":  {[]*authproto.Grant{allSpaces(day, syncWrite)}, 30 * 24 * time.Hour, false, false},
			"a receipt that covers another kind": {[]*authproto.Grant{allSpaces(day, fileWrite)}, time.Hour, false, true},
			"a receipt without grants, ended":    {nil, 30 * 24 * time.Hour, false, true},
		} {
			params := fixtureParams{store: &memStore{}}
			var err error
			params.account, err = accountdata.NewRandom()
			require.NoError(t, err)
			params.networkKey, _, err = crypto.GenerateRandomEd25519KeyPair()
			require.NoError(t, err)
			fx := newFixture(t, params)
			fx.grant(t, true, tc.grants...)
			fx.stepAfter(0)

			params.now = testStart.Add(tc.after)
			next := newFixture(t, params)
			next.source.answer(nil, offline)
			next.stepAfter(0)
			require.False(t, next.State().Fetched, name)
			assert.Equal(t, tc.canWrite, next.canSync(testSpace), name)
			assert.Equal(t, tc.refused, next.Refused(syncWrite, testSpace), name)
		}
	})
	t.Run("a saved receipt that can't be read is no refusal", func(t *testing.T) {
		other := newFixture(t, fixtureParams{})
		for name, raw := range map[string][]byte{
			"not a receipt":      []byte("not a receipt"),
			"too long":           make([]byte, auth.MaxReceiptSize+1),
			"of another account": other.issue(t, testStart, day, allSpaces(day, syncWrite)),
		} {
			store := &memStore{}
			fx := newIdleFixture(t, fixtureParams{store: store, networkKey: other.networkKey})
			require.NoError(t, fx.client.Init(fx.a))
			store.saved = map[string]Saved{fx.networkId + "/" + fx.accountId: {Receipt: raw, Enforced: true}}
			fx.client.load(ctx)
			var seen []bool
			fx.Observe(func(State) { seen = append(seen, fx.Refused(syncWrite, testSpace)) })
			fx.source.answer(nil, offline)
			fx.stepAfter(0)
			assert.Equal(t, State{Enforced: true}, fx.State(), name)
			assert.False(t, fx.canSync(testSpace), name)
			assert.False(t, fx.Refused(syncWrite, testSpace), "what the coordinator gave is not known")
			assert.Empty(t, seen, name)
			assert.Equal(t, Saved{Receipt: raw, Enforced: true}, store.only(t), "an offline step keeps what is saved")

			// the coordinator says what it gives: nothing
			fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Enforced: true}, nil)
			fx.Refresh()
			fx.stepAfter(0)
			assert.True(t, fx.Refused(syncWrite, testSpace), name)
			assert.Equal(t, []bool{true}, seen, name)
		}
	})
	t.Run("the next run after an answer with no receipt", func(t *testing.T) {
		store := &memStore{}
		fx := newIdleFixture(t, fixtureParams{store: store})
		require.NoError(t, fx.client.Init(fx.a))
		store.saved = map[string]Saved{fx.networkId + "/" + fx.accountId: {Enforced: true}}
		fx.client.load(ctx)
		fx.source.answer(nil, offline)
		fx.stepAfter(0)
		assert.False(t, fx.canSync(testSpace))
		assert.True(t, fx.Refused(syncWrite, testSpace), "the last word of the coordinator stands")
	})
}

// A receipt that has ended is judged at its last second, one that never ran covers nothing.
func TestReceipt_CouldCover(t *testing.T) {
	syncWrite := authproto.Permission_SyncWrite
	w := write{perm: syncWrite, spaceId: testSpace}
	end := testStart.Add(time.Hour)
	rc := &receipt{validUntil: uint64(end.Unix()), grants: []*authproto.Grant{allSpaces(end, syncWrite)}}
	for _, in := range []time.Duration{0, time.Hour - time.Second, time.Hour, 1000 * time.Hour} {
		assert.Equal(t, in < time.Hour, rc.mayCover(w, testStart.Add(in)), in)
		assert.True(t, rc.couldCover(w, testStart.Add(in)), in)
	}
	// the grant ends a second before the receipt does
	rc.grants = []*authproto.Grant{allSpaces(end.Add(-time.Second), syncWrite)}
	assert.True(t, rc.couldCover(w, end.Add(-2*time.Second)))
	for _, in := range []time.Duration{-time.Second, 0, time.Hour} {
		assert.False(t, rc.couldCover(w, end.Add(in)), in)
	}
	// the end of the grant is one of the coordinator's clock, whatever the device shows
	mid := testStart.Add(30 * time.Minute)
	for _, offset := range []int64{1000, -1000} {
		rc = &receipt{validUntil: uint64(end.Unix()), grants: []*authproto.Grant{allSpaces(mid, syncWrite)}, offset: offset}
		local := mid.Add(-time.Duration(offset) * time.Second)
		assert.True(t, rc.couldCover(w, local.Add(-time.Second)), offset)
		assert.False(t, rc.couldCover(w, local), offset)
	}

	for _, local := range []time.Time{time.Unix(0, 0), testStart} {
		rc = &receipt{grants: []*authproto.Grant{allSpaces(end, syncWrite)}}
		assert.False(t, rc.couldCover(w, local), "a receipt that ends at zero")
		rc = &receipt{validUntil: 1, grants: []*authproto.Grant{allSpaces(end, syncWrite)}}
		assert.True(t, rc.couldCover(w, local), "one that ran for the first second")
	}
}

// The end of a receipt is judged by the clock that set it: a wrong device clock pauses nothing.
func TestClient_CoordinatorClock(t *testing.T) {
	for name, skew := range map[string]time.Duration{
		"device ahead":  48 * time.Hour,
		"device behind": -48 * time.Hour,
	} {
		fx := newFixture(t, fixtureParams{})
		coordinatorNow := testStart
		fx.clock.set(coordinatorNow.Add(skew))
		end := coordinatorNow.Add(24 * time.Hour)
		fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{
			Receipt:  fx.issue(t, coordinatorNow, end, allSpaces(end, authproto.Permission_SyncWrite)),
			Enforced: true,
		}, nil)
		fx.Refresh()
		assert.Equal(t, 12*time.Hour, fx.stepAfter(0), name)
		assert.True(t, fx.canSync(testSpace), name)
		fx.clock.add(24*time.Hour - time.Second)
		assert.True(t, fx.canSync(testSpace), name)
		fx.clock.add(time.Second)
		assert.False(t, fx.canSync(testSpace), name)
	}
}

func TestClient_Store(t *testing.T) {
	day := testStart.Add(24 * time.Hour)
	store := &memStore{}
	account, err := accountdata.NewRandom()
	require.NoError(t, err)
	networkKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	params := fixtureParams{store: store, account: account, networkKey: networkKey}

	fx := newFixture(t, params)
	raw := fx.grant(t, true, allSpaces(day, authproto.Permission_SyncWrite))
	fx.stepAfter(0)
	assert.Equal(t, Saved{Receipt: raw, Enforced: true}, store.only(t))

	t.Run("an answer that changes nothing is not saved again", func(t *testing.T) {
		fx.Refresh()
		fx.stepAfter(0)
		assert.Equal(t, 1, store.saves)
	})
	t.Run("the next run starts with what is saved", func(t *testing.T) {
		next := newFixture(t, params)
		next.source.answer(nil, errors.New("no connection"))
		next.stepAfter(0)
		assert.Equal(t, State{Receipt: raw, ValidUntil: uint64(day.Unix()), Enforced: true}, next.State())
		headers, gen := next.ProtoHeaders(treePeer)
		assert.Equal(t, raw, headers[auth.HeaderSyncReceipt])
		assert.Equal(t, uint64(1), gen)
		assert.True(t, next.canSync(testSpace))
		assert.False(t, next.CanWrite(authproto.Permission_FileWrite, testSpace))

		// the first answer replaces it
		renewed := next.grant(t, false, allSpaces(day, authproto.Permission_SyncWrite), allSpaces(day, authproto.Permission_FileWrite))
		next.Refresh()
		next.stepAfter(0)
		_, gen = next.ProtoHeaders(treePeer)
		assert.Equal(t, uint64(2), gen)
		assert.Equal(t, Saved{Receipt: renewed}, store.only(t))
	})
	t.Run("a saved receipt of another account is not used", func(t *testing.T) {
		other, err := accountdata.NewRandom()
		require.NoError(t, err)
		foreign := newFixture(t, fixtureParams{store: store, account: other, networkKey: networkKey})
		store.mu.Lock()
		store.saved[foreign.networkId+"/"+foreign.accountId] = Saved{Receipt: raw, Enforced: true}
		store.mu.Unlock()
		foreign.client.load(ctx)
		assert.Equal(t, State{Enforced: true}, foreign.State())
		assert.False(t, foreign.canSync(testSpace), "enforcement is known, a grant is not")
	})
	t.Run("without a saved state nothing is enforced", func(t *testing.T) {
		fresh := newFixture(t, fixtureParams{store: &memStore{}})
		fresh.source.answer(nil, errors.New("no connection"))
		fresh.stepAfter(0)
		assert.True(t, fresh.canSync(testSpace))
	})
	t.Run("a store that fails is a store that holds nothing", func(t *testing.T) {
		broken := newIdleFixture(t, fixtureParams{store: &memStore{err: errors.New("disk")}})
		require.NoError(t, broken.client.Init(broken.a))
		broken.store.saved = map[string]Saved{broken.networkId + "/" + broken.accountId: {Receipt: raw, Enforced: true}}
		broken.client.load(ctx)
		assert.Equal(t, State{}, broken.State())
	})
}

// A saved receipt is judged by the local clock until the coordinator answers, with the
// same receipt too.
func TestClient_SavedReceiptTakesCoordinatorClock(t *testing.T) {
	store := &memStore{}
	account, err := accountdata.NewRandom()
	require.NoError(t, err)
	networkKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	// the clock of the device is two days ahead
	params := fixtureParams{store: store, account: account, networkKey: networkKey, now: testStart.Add(48 * time.Hour)}
	end := testStart.Add(24 * time.Hour)

	fx := newFixture(t, params)
	resp := &coordinatorproto.GetSyncReceiptResponse{
		Receipt:  fx.issue(t, testStart, end, allSpaces(end, authproto.Permission_SyncWrite)),
		Enforced: true,
	}
	fx.source.answer(resp, nil)
	fx.stepAfter(0)
	require.True(t, fx.canSync(testSpace))

	next := newFixture(t, params)
	assert.False(t, next.canSync(testSpace), "ended by the clock of the device")
	next.source.answer(resp, nil)
	next.stepAfter(0)
	assert.True(t, next.canSync(testSpace))
	_, gen := next.ProtoHeaders(treePeer)
	assert.Equal(t, uint64(1), gen, "the nodes have these bytes")
}

func TestReceipt_Rights(t *testing.T) {
	day := uint64(testStart.Add(24 * time.Hour).Unix())
	syncWrite, fileWrite := authproto.Permission_SyncWrite, authproto.Permission_FileWrite
	grant := func(until uint64, scope any, perms ...authproto.Permission) *authproto.Grant {
		g := &authproto.Grant{Perms: perms, ValidUntil: until}
		switch scope := scope.(type) {
		case bool:
			g.Scope = &authproto.Grant_AllSpaces{AllSpaces: scope}
		case []string:
			g.Scope = &authproto.Grant_Spaces{Spaces: &authproto.SpaceList{SpaceIds: scope}}
		}
		return g
	}
	rc := &receipt{validUntil: day, grants: []*authproto.Grant{
		grant(day, true, syncWrite, authproto.Permission_PermUnspecified),
		grant(day, []string{"a", "b"}, fileWrite),
		grant(day, nil, authproto.Permission(99)),
		// these give nothing: switched off, ended
		grant(day, false, fileWrite),
		grant(uint64(testStart.Unix()), true, fileWrite),
	}}
	assert.Equal(t, map[string]struct{}{"1/*": {}, "2/a": {}, "2/b": {}, "99/?": {}}, rc.rights(testStart))
	assert.Empty(t, rc.rights(testStart.Add(24*time.Hour)), "nothing outlives the receipt")
	assert.Empty(t, (*receipt)(nil).rights(testStart))
}

// The end of a receipt is a whole second of the coordinator's clock: the time to it counts
// the part of the second the device is in.
func TestReceipt_Until(t *testing.T) {
	end := testStart.Add(10 * time.Second)
	rc := &receipt{validUntil: uint64(end.Unix())}
	for _, in := range []time.Duration{0, 300 * time.Millisecond, 9*time.Second + 999*time.Millisecond} {
		local := testStart.Add(in)
		assert.Equal(t, 10*time.Second-in, rc.remaining(local), in)
		assert.True(t, rc.nextEnd(local).Equal(end), in)
	}
	assert.Zero(t, rc.remaining(end))
	assert.Equal(t, -1500*time.Millisecond, rc.remaining(end.Add(1500*time.Millisecond)))
	// a device five seconds ahead of the coordinator
	rc.offset = -5
	assert.Equal(t, 14700*time.Millisecond, rc.remaining(testStart.Add(300*time.Millisecond)))
}

func TestReceipt_FarEnds(t *testing.T) {
	forever := uint64(math.MaxUint64)
	rc := &receipt{
		validUntil: forever,
		grants: []*authproto.Grant{{
			Perms:      []authproto.Permission{authproto.Permission_SyncWrite},
			ValidUntil: forever,
			Scope:      &authproto.Grant_AllSpaces{AllSpaces: true},
		}},
	}
	assert.Positive(t, rc.remaining(testStart))
	assert.Positive(t, renewAfter(rc.remaining(testStart), true))
	assert.Positive(t, renewAfter(rc.remaining(testStart), false))
	assert.True(t, rc.mayCover(write{perm: authproto.Permission_SyncWrite}, testStart))
	assert.True(t, rc.nextEnd(testStart).After(testStart))

	// an end long gone, by a clock far ahead and by one before the epoch
	for _, offset := range []int64{0, math.MaxInt64 / 2} {
		rc = &receipt{validUntil: 1, offset: offset}
		assert.Negative(t, rc.remaining(testStart), offset)
		assert.Negative(t, rc.remaining(testStart.Add(time.Second-1)), offset)
		assert.True(t, rc.nextEnd(testStart).IsZero(), offset)
	}
	rc = &receipt{validUntil: 1, offset: math.MinInt64 / 2}
	assert.Equal(t, time.Second, rc.remaining(testStart))
	assert.True(t, (*receipt)(nil).nextEnd(testStart).IsZero())
}

func TestClient_SaveRetry(t *testing.T) {
	store := &memStore{saveErr: errors.New("disk")}
	fx := newFixture(t, fixtureParams{store: store})
	raw := fx.grant(t, true, allSpaces(testStart.Add(72*time.Hour), authproto.Permission_SyncWrite))
	assert.Equal(t, saveRetry, fx.stepAfter(0), "a save that failed is tried again")
	assert.Equal(t, saveRetry, fx.stepAfter(saveRetry), "and again while it fails")
	assert.Equal(t, 1, fx.source.called())

	store.mu.Lock()
	store.saveErr = nil
	store.mu.Unlock()
	assert.Equal(t, 12*time.Hour-2*saveRetry, fx.stepAfter(saveRetry), "the schedule of the receipt")
	assert.Equal(t, Saved{Receipt: raw, Enforced: true}, store.only(t))
	assert.Equal(t, 1, store.saves)
	assert.Equal(t, 1, fx.source.called())
}

// A replica of the coordinator that is behind signs what it knew: an answer that drops a
// right is followed by fetches at the pace of a purchase.
func TestClient_DroppedRight(t *testing.T) {
	lasting := testStart.Add(72 * time.Hour)
	syncWrite := authproto.Permission_SyncWrite
	// granted returns a client that holds a receipt with the grant
	granted := func(t *testing.T, until time.Time) *fixture {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true, allSpaces(until, syncWrite))
		fx.stepAfter(0)
		require.True(t, fx.canSync(testSpace))
		fx.clock.add(time.Hour)
		return fx
	}

	t.Run("asked for until an answer gives it again", func(t *testing.T) {
		for name, drop := range map[string]func(fx *fixture){
			"a receipt without the grant": func(fx *fixture) { fx.grant(t, true) },
			"no receipt": func(fx *fixture) {
				fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Enforced: true}, nil)
			},
		} {
			fx := granted(t, lasting)
			drop(fx)
			fx.Refresh()
			assert.Equal(t, expectFast, fx.stepAfter(0), name)
			assert.False(t, fx.canSync(testSpace), name)
			for range 3 {
				assert.Equal(t, expectFast, fx.stepAfter(expectFast), name)
			}
			// a failed fetch keeps the pace
			fx.source.answer(nil, errors.New("no connection"))
			assert.Equal(t, expectFast, fx.stepAfter(expectFast), name)

			fx.grant(t, true, allSpaces(lasting, syncWrite))
			assert.Equal(t, 12*time.Hour, fx.stepAfter(expectFast), "the schedule of the receipt, %s", name)
			assert.True(t, fx.canSync(testSpace), name)
		}
	})
	t.Run("a right for a space that becomes one for all spaces is not dropped", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true, inSpaces(lasting, syncWrite, testSpace))
		fx.stepAfter(0)
		require.True(t, fx.canSync(testSpace))
		fx.clock.add(time.Hour)

		fx.grant(t, true, allSpaces(lasting, syncWrite))
		fx.Refresh()
		assert.Equal(t, 12*time.Hour, fx.stepAfter(0), "the schedule of the receipt")
		fx.mu.Lock()
		assert.Empty(t, fx.plan.lost)
		assert.True(t, fx.plan.lostSince.IsZero())
		fx.mu.Unlock()

		// the other way a right is lost
		fx.grant(t, true, inSpaces(lasting, syncWrite, "otherSpace"))
		fx.Refresh()
		assert.Equal(t, expectFast, fx.stepAfter(0))
	})
	t.Run("slower after two minutes, no more after fifteen", func(t *testing.T) {
		fx := granted(t, lasting)
		fx.grant(t, true)
		fx.Refresh()
		var paces []time.Duration
		for next := fx.stepAfter(0); len(paces) < 100; next = fx.stepAfter(next) {
			paces = append(paces, next)
			if next > time.Minute {
				break
			}
		}
		assert.Equal(t, 12, countOf(paces, expectFast), "every 10s for 2 minutes")
		assert.Equal(t, 13, countOf(paces, expectSlow), "every minute up to 15 minutes")
		assert.Equal(t, defaultRetryAfter, paces[len(paces)-1], "then the schedule of the receipt")
		assert.False(t, fx.canSync(testSpace))
	})
	t.Run("replicas that disagree for long are not asked without end", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		// answer makes the coordinator answer with a receipt of ten minutes, renewed after five
		answer := func(spaceId string) {
			now := fx.clock.Now()
			raw := fx.issue(t, now, now.Add(10*time.Minute), inSpaces(lasting, syncWrite, spaceId))
			fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
		}
		answer("x")
		fx.stepAfter(0)
		fetches := func(during time.Duration) int {
			before, end := fx.source.called(), fx.clock.Now().Add(during)
			for next := time.Duration(0); !fx.clock.Now().Add(next).After(end); {
				// every answer drops the right the last one gave
				answer([]string{"x", "y"}[fx.source.called()%2])
				next = fx.stepAfter(next)
			}
			fx.clock.set(end)
			return fx.source.called() - before
		}
		first := fetches(lostPause)
		assert.Greater(t, first, 25, "one wait")
		assert.Less(t, first, 50, "that ends after fifteen minutes")
		later := fetches(5 * lostPause)
		assert.Greater(t, later, 100, "a wait begins again")
		assert.Less(t, later, 5*50, "an hour after the last one began at the earliest")
	})
	t.Run("a right about to end is not waited for", func(t *testing.T) {
		// an hour has passed: the grant has less left than the clocks of the replicas differ
		fx := granted(t, testStart.Add(time.Hour+staleWindow))
		fx.grant(t, true)
		fx.Refresh()
		assert.Equal(t, defaultRetryAfter, fx.stepAfter(0))
	})
	t.Run("another right of the receipt does not end the wait", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fileWrite := authproto.Permission_FileWrite
		fx.grant(t, true, allSpaces(lasting, syncWrite), allSpaces(lasting, fileWrite))
		fx.stepAfter(0)
		fx.clock.add(time.Hour)
		fx.grant(t, true, allSpaces(lasting, fileWrite))
		fx.Refresh()
		assert.Equal(t, expectFast, fx.stepAfter(0))
		assert.Equal(t, expectFast, fx.stepAfter(expectFast))
		assert.False(t, fx.canSync(testSpace))
	})
}

func TestClient_ExpectGrants(t *testing.T) {
	day := testStart.Add(24 * time.Hour)
	// lasting ends after every receipt of the test
	lasting := day.Add(time.Hour)
	syncWrite := authproto.Permission_SyncWrite

	t.Run("asks until the receipt gives other rights", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true)
		require.Equal(t, 6*time.Hour, fx.stepAfter(0))

		fx.ExpectGrants()
		assert.Equal(t, 10*time.Second, fx.stepAfter(0))
		for range 3 {
			assert.Equal(t, 10*time.Second, fx.stepAfter(10*time.Second))
		}
		assert.Equal(t, 5, fx.source.called())

		fx.grant(t, true, allSpaces(lasting, syncWrite))
		assert.Equal(t, 12*time.Hour, fx.stepAfter(10*time.Second), "the schedule of the new receipt")
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("a receipt that ends before the next question is renewed in time", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		const life = 8 * time.Second
		short := func() {
			now := fx.clock.Now()
			raw := fx.issue(t, now, now.Add(life), allSpaces(lasting, syncWrite))
			fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
		}
		short()
		fx.stepAfter(0)
		fx.ExpectGrants()
		assert.Equal(t, life/2, fx.stepAfter(0))
		short()
		assert.Equal(t, life/2, fx.stepAfter(life/2))
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("a call before the client has loaded its state counts", func(t *testing.T) {
		fx := newIdleFixture(t, fixtureParams{})
		require.NoError(t, fx.client.Init(fx.a))
		fx.ExpectGrants()
		fx.client.load(ctx)
		fx.grant(t, true)
		assert.Equal(t, expectFast, fx.stepAfter(0))
		assert.Equal(t, expectFast, fx.stepAfter(expectFast))
		fx.grant(t, true, allSpaces(lasting, syncWrite))
		assert.Equal(t, 12*time.Hour, fx.stepAfter(expectFast))
	})
	t.Run("slower after two minutes, no more after fifteen", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true)
		fx.stepAfter(0)
		fx.ExpectGrants()
		var paces []time.Duration
		for next := fx.stepAfter(0); len(paces) < 100; next = fx.stepAfter(next) {
			paces = append(paces, next)
			if next > time.Minute {
				break
			}
		}
		assert.Equal(t, 12, countOf(paces, 10*time.Second), "every 10s for 2 minutes")
		assert.Equal(t, 13, countOf(paces, time.Minute), "every minute up to 15 minutes")
		assert.Equal(t, 6*time.Hour, paces[len(paces)-1], "then the schedule of the receipt")
	})
	t.Run("a renewal with the same rights is no new grant", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true, allSpaces(day, syncWrite))
		fx.stepAfter(0)
		fx.ExpectGrants()
		fx.stepAfter(0)
		// the same grant, renewed: later ends, other bytes
		fx.clock.add(10 * time.Second)
		fx.grant(t, true, allSpaces(day.Add(10*time.Second), syncWrite))
		assert.Equal(t, 10*time.Second, fx.step(ctx).Sub(fx.clock.Now()))
	})
	t.Run("a grant that has ended is not a right the account holds", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true, allSpaces(testStart.Add(time.Minute), syncWrite))
		fx.stepAfter(0)
		// the plan ran out, the user buys one and the coordinator has not heard yet
		fx.clock.add(2 * time.Minute)
		fx.grant(t, true)
		fx.ExpectGrants()
		assert.Equal(t, 10*time.Second, fx.stepAfter(0), "the receipt lost nothing it still gave")
		fx.clock.add(10 * time.Second)
		fx.grant(t, true, allSpaces(lasting, syncWrite))
		assert.Equal(t, 12*time.Hour, fx.stepAfter(0))
	})
	t.Run("a right that ends during the wait is new when it comes back", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true, allSpaces(testStart.Add(15*time.Second), syncWrite))
		fx.stepAfter(0)
		fx.ExpectGrants()
		assert.Equal(t, 7500*time.Millisecond, fx.stepAfter(0), "the receipt is asked for before its grant ends")
		assert.Equal(t, 5*time.Second, fx.stepAfter(10*time.Second), "and at the end at the latest")
		assert.Equal(t, 10*time.Second, fx.stepAfter(5*time.Second))
		assert.False(t, fx.canSync(testSpace))
		fx.grant(t, true, allSpaces(lasting, syncWrite))
		assert.Equal(t, 12*time.Hour, fx.stepAfter(10*time.Second))
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("failures do not slow the wait down", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true)
		fx.stepAfter(0)
		fx.source.answer(nil, errors.New("no connection"))
		fx.ExpectGrants()
		for range 5 {
			assert.Equal(t, 10*time.Second, fx.stepAfter(10*time.Second))
		}
	})
}

func countOf(paces []time.Duration, pace time.Duration) (n int) {
	for _, p := range paces {
		if p == pace {
			n++
		}
	}
	return n
}

func TestClient_DoesNothing(t *testing.T) {
	for name, change := range map[string]func(fx *fixture){
		"for a peer of the network": func(fx *fixture) {
			fx.nodeConf.conf.Nodes = append(fx.nodeConf.conf.Nodes, nodeconf.Node{
				PeerId: fx.account.PeerId,
				Types:  []nodeconf.NodeType{nodeconf.NodeTypeFileV2},
			})
		},
		"without a network": func(fx *fixture) {
			fx.nodeConf.conf.NetworkId = ""
		},
		"without a coordinator": func(fx *fixture) {
			fx.nodeConf.conf.Nodes = slices.DeleteFunc(fx.nodeConf.conf.Nodes, func(node nodeconf.Node) bool {
				return slices.Contains(node.Types, nodeconf.NodeTypeCoordinator)
			})
		},
	} {
		fx := newIdleFixture(t, fixtureParams{})
		change(fx)
		fx.source.answer(nil, errors.New("must not be asked"))
		require.NoError(t, fx.a.Start(ctx), name)
		fx.Refresh()
		fx.ExpectGrants()
		fx.WriteDenied(treePeer, authproto.Permission_SyncWrite, testSpace)
		require.NoError(t, fx.a.Close(ctx), name)

		assert.Zero(t, fx.source.called(), name)
		provider, sets := fx.secure.current()
		assert.Nil(t, provider, name)
		assert.Zero(t, sets, name)
		assert.True(t, fx.canSync(testSpace), name)
		assert.False(t, fx.Refused(authproto.Permission_SyncWrite, testSpace), name)
		headers, gen := fx.ProtoHeaders(treePeer)
		assert.Nil(t, headers, name)
		assert.Zero(t, gen, name)
	}
}

func TestClient_Observe(t *testing.T) {
	fx := newFixture(t, fixtureParams{})
	var seen []State
	cancel := fx.Observe(func(st State) { seen = append(seen, st) })

	raw := fx.grant(t, false)
	fx.stepAfter(0)
	require.Len(t, seen, 1)
	assert.Equal(t, State{Receipt: raw, ValidUntil: uint64(testStart.Add(24 * time.Hour).Unix()), Fetched: true}, seen[0])

	fx.Refresh()
	fx.stepAfter(0)
	assert.Len(t, seen, 1, "nothing changed")

	fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: true}, nil)
	fx.Refresh()
	fx.stepAfter(0)
	require.Len(t, seen, 2)
	assert.True(t, seen[1].Enforced)

	cancel()
	fx.grant(t, false)
	fx.Refresh()
	fx.stepAfter(0)
	assert.Len(t, seen, 2)
}

// The end of a grant changes what CanWrite answers with no new receipt.
func TestClient_ObserveGrantEnd(t *testing.T) {
	fx := newFixture(t, fixtureParams{})
	var calls int
	fx.Observe(func(State) { calls++ })
	end := testStart.Add(20 * time.Minute)
	fx.grant(t, true, allSpaces(end, authproto.Permission_SyncWrite))
	next := fx.stepAfter(0)
	require.Equal(t, 10*time.Minute, next, "the renewal comes before the end of the grant")
	require.Equal(t, 1, calls)

	// the coordinator is out of reach from then on
	fx.source.answer(nil, errors.New("no connection"))
	for attempts := 0; fx.clock.Now().Add(next).Before(end); attempts++ {
		require.Less(t, attempts, 100)
		next = fx.stepAfter(next)
		require.Equal(t, 1, calls)
		require.True(t, fx.canSync(testSpace))
	}
	fx.clock.set(end)
	fx.step(ctx)
	assert.Equal(t, 2, calls, "the grant has ended")
	assert.False(t, fx.canSync(testSpace))

	// then the receipt ends
	fx.clock.set(testStart.Add(24*time.Hour - time.Second))
	fx.step(ctx)
	require.Equal(t, 2, calls)
	fx.clock.set(testStart.Add(24 * time.Hour))
	fx.step(ctx)
	assert.Equal(t, 3, calls)
}

// The worker runs on its own: the start fetches, a trigger fetches, the close stops it.
func TestClient_Worker(t *testing.T) {
	t.Run("fetches at the start and on Refresh", func(t *testing.T) {
		fx := newIdleFixture(t, fixtureParams{})
		raw := fx.grant(t, true, allSpaces(testStart.Add(24*time.Hour), authproto.Permission_SyncWrite))
		changed := make(chan State, 4)
		fx.Observe(func(st State) { changed <- st })
		require.NoError(t, fx.a.Start(ctx))
		defer func() { require.NoError(t, fx.a.Close(ctx)) }()

		select {
		case st := <-changed:
			assert.Equal(t, raw, st.Receipt)
		case <-time.After(5 * time.Second):
			require.Fail(t, "no fetch at the start")
		}
		fx.Refresh()
		require.Eventually(t, func() bool { return fx.source.called() == 2 }, 5*time.Second, time.Millisecond)
	})
	t.Run("tells of the saved state at the start, with a fetch that fails", func(t *testing.T) {
		store := &memStore{}
		first := newFixture(t, fixtureParams{store: store})
		raw := first.grant(t, true, allSpaces(testStart.Add(24*time.Hour), authproto.Permission_SyncWrite))
		first.stepAfter(0)
		require.Equal(t, raw, store.only(t).Receipt)

		fx := newIdleFixture(t, fixtureParams{store: store, account: first.account, networkKey: first.networkKey})
		fx.source.answer(nil, errors.New("no connection"))
		changed := make(chan State, 4)
		fx.Observe(func(st State) { changed <- st })
		require.NoError(t, fx.a.Start(ctx))
		defer func() { require.NoError(t, fx.a.Close(ctx)) }()
		select {
		case st := <-changed:
			assert.Equal(t, State{Receipt: raw, ValidUntil: st.ValidUntil, Enforced: true}, st)
			assert.NotZero(t, st.ValidUntil)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the saved state is not told")
		}
	})
	t.Run("a connection wakes a worker that slept through its time", func(t *testing.T) {
		fx := newIdleFixture(t, fixtureParams{})
		fx.grant(t, false)
		require.NoError(t, fx.a.Start(ctx))
		defer func() { require.NoError(t, fx.a.Close(ctx)) }()
		require.Eventually(t, func() bool { return fx.wakeAt.Load() != 0 }, 5*time.Second, time.Millisecond)
		require.Equal(t, 1, fx.source.called())

		// the worker waits six hours of a clock that stood still while the device slept
		fx.ProtoHeaders(treePeer)
		assert.Equal(t, 1, fx.source.called(), "on time: nothing to do")
		fx.clock.add(7 * time.Hour)
		fx.ProtoHeaders(treePeer)
		require.Eventually(t, func() bool { return fx.source.called() == 2 }, 5*time.Second, time.Millisecond)
	})
	t.Run("the close ends a fetch in flight and takes nothing from it", func(t *testing.T) {
		fx := newIdleFixture(t, fixtureParams{store: &memStore{}})
		fx.grant(t, true)
		fx.source.mu.Lock()
		fx.source.block = make(chan struct{})
		fx.source.mu.Unlock()
		require.NoError(t, fx.a.Start(ctx))
		require.Eventually(t, func() bool { return fx.source.called() == 1 }, 5*time.Second, time.Millisecond)

		closed := make(chan error, 1)
		go func() { closed <- fx.a.Close(ctx) }()
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the close waits for the fetch")
		}
		assert.Equal(t, State{}, fx.State())
		assert.Zero(t, fx.store.saves)
		provider, sets := fx.secure.current()
		assert.Nil(t, provider, "the secure service is given the client back")
		assert.Equal(t, 2, sets)
	})
}

func TestSchedule(t *testing.T) {
	none := func(time.Duration) time.Duration { return 0 }
	most := func(d time.Duration) time.Duration { return d }

	for _, tc := range []struct {
		remaining time.Duration
		slides    bool
		expected  time.Duration
	}{
		{24 * time.Hour, true, 12 * time.Hour},
		{5 * time.Second, true, 2500 * time.Millisecond},
		{time.Second, true, minRenew},
		{24 * time.Hour, false, 12 * time.Hour},
		{20 * time.Minute, false, renewFloor},
		{10 * time.Minute, false, 10 * time.Minute},
		{time.Millisecond, false, minRenew},
		{0, true, renewFloor},
		{-time.Hour, false, renewFloor},
	} {
		assert.Equal(t, tc.expected, renewAfter(tc.remaining, tc.slides), "%s %v", tc.remaining, tc.slides)
	}
	for _, tc := range []struct {
		remaining, age time.Duration
		slides, ended  bool
		expected       time.Duration
	}{
		{24 * time.Hour, 10 * time.Second, true, false, 12 * time.Hour},
		{20 * time.Second, 15 * time.Second, true, false, 15 * time.Second},
		{10 * time.Second, 30 * time.Second, true, false, 10 * time.Second},
		{time.Millisecond, 0, true, false, minRenew},
		{10 * time.Hour, 20 * time.Second, false, true, 20 * time.Second},
		{-time.Second, time.Hour, false, true, renewFloor},
	} {
		assert.Equal(t, tc.expected, againAfter(tc.remaining, tc.age, tc.slides, tc.ended), "%s %s", tc.remaining, tc.age)
	}
	for _, tc := range []struct {
		remaining, life, expected time.Duration
	}{
		{2 * time.Minute, 2 * time.Minute, 2 * time.Minute},
		{12 * time.Minute, 12 * time.Minute, endSpread},
		{12 * time.Minute, 24 * time.Hour, endSpread},
		{5 * time.Minute, 7 * time.Minute, time.Minute},
		{5 * time.Minute, 5*time.Minute + time.Second, time.Second / 2},
	} {
		assert.Equal(t, tc.expected, spreadAfter(tc.remaining, tc.life), "%s %s", tc.remaining, tc.life)
	}

	assert.Equal(t, defaultRetryAfter, retryAfter(0))
	assert.Equal(t, minRetryAfter, retryAfter(1))
	assert.Equal(t, maxRetryAfter, retryAfter(1<<31))

	for fails := range 40 {
		for _, jitter := range []func(time.Duration) time.Duration{none, most, randomUpTo} {
			pause := backoff(fails, jitter)
			assert.GreaterOrEqual(t, pause, minBackoff, fails)
			assert.LessOrEqual(t, pause, maxBackoff, fails)
		}
	}
	assert.Less(t, backoff(3, none), backoff(3, most), "the pause is spread")
	assert.Zero(t, randomUpTo(0))

	delay, more := expectAfter(0)
	assert.Equal(t, expectFast, delay)
	assert.True(t, more)
	delay, more = expectAfter(expectFastWindow)
	assert.Equal(t, expectSlow, delay)
	assert.True(t, more)
	_, more = expectAfter(expectWindow)
	assert.False(t, more)
}
