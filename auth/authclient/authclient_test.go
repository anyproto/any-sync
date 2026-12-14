package authclient

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"storj.io/drpc/drpcerr"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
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
	mu     sync.Mutex
}

func (p *fakePool) Init(*app.App) error         { return nil }
func (p *fakePool) Name() string                { return pool.CName }
func (p *fakePool) Run(context.Context) error   { return nil }
func (p *fakePool) Close(context.Context) error { return nil }

func (p *fakePool) Pick(_ context.Context, id string) (peer.Peer, error) {
	p.mu.Lock()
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
	if ok {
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
	mu    sync.Mutex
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

func TestClient_RenewalFloor(t *testing.T) {
	fx := newFixture(t, fixtureParams{})
	// the grant ends in 20 minutes and the receipt with it
	end := testStart.Add(20 * time.Minute)
	fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{
		Receipt: fx.issue(t, testStart, end, allSpaces(end, authproto.Permission_SyncWrite)),
	}, nil)
	assert.Equal(t, 15*time.Minute, fx.stepAfter(0), "never sooner than the floor")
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
	store := &memStore{}
	fx := newFixture(t, fixtureParams{store: store})
	fx.grant(t, true)
	fx.stepAfter(0)
	require.False(t, fx.canSync(testSpace))

	// a coordinator that does not know the call
	fx.source.answer(nil, drpcerr.WithCode(errors.New("unknown rpc"), drpcerr.Unimplemented))
	fx.Refresh()
	assert.Equal(t, 6*time.Hour, fx.stepAfter(0))
	assert.Equal(t, State{Fetched: true}, fx.State())
	assert.True(t, fx.canSync(testSpace))
	headers, gen := fx.ProtoHeaders(treePeer)
	assert.Nil(t, headers)
	assert.Zero(t, gen)
	assert.Equal(t, Saved{}, store.only(t))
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

	for name, raw := range map[string][]byte{
		"of another account": ofStranger,
		"of another network": ofNetwork,
		"garbage":            []byte("garbage"),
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
		broken := newFixture(t, fixtureParams{store: &memStore{err: errors.New("disk")}})
		assert.Equal(t, State{}, broken.State())
	})
}

func TestClient_ExpectGrants(t *testing.T) {
	day := testStart.Add(24 * time.Hour)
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

		fx.grant(t, true, allSpaces(day, syncWrite))
		assert.Equal(t, 12*time.Hour, fx.stepAfter(10*time.Second), "the schedule of the new receipt")
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("slower after two minutes, no more after fifteen", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		fx.grant(t, true)
		fx.stepAfter(0)
		fx.ExpectGrants()
		var paces []time.Duration
		for next := fx.stepAfter(0); ; next = fx.stepAfter(next) {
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

func TestClient_NetworkPeerDoesNothing(t *testing.T) {
	fx := newIdleFixture(t, fixtureParams{})
	fx.nodeConf.conf.Nodes = append(fx.nodeConf.conf.Nodes, nodeconf.Node{
		PeerId: fx.account.PeerId,
		Types:  []nodeconf.NodeType{nodeconf.NodeTypeFileV2},
	})
	fx.source.answer(nil, errors.New("must not be asked"))
	require.NoError(t, fx.a.Start(ctx))
	fx.Refresh()
	fx.ExpectGrants()
	fx.WriteDenied(treePeer, authproto.Permission_SyncWrite, testSpace)
	require.NoError(t, fx.a.Close(ctx))

	assert.Zero(t, fx.source.called())
	provider, sets := fx.secure.current()
	assert.Nil(t, provider)
	assert.Zero(t, sets)
	assert.True(t, fx.canSync(testSpace))
	headers, gen := fx.ProtoHeaders(treePeer)
	assert.Nil(t, headers)
	assert.Zero(t, gen)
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

	assert.Equal(t, 12*time.Hour, renewAfter(24*time.Hour))
	assert.Equal(t, renewFloor, renewAfter(10*time.Minute))
	assert.Equal(t, renewFloor, renewAfter(-time.Hour))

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
