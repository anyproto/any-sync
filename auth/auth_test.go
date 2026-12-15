package auth

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/limiter/limiterproto"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
)

const (
	testNow     = uint64(1_800_000_000)
	testSpace   = "space1"
	clientPeer  = "clientPeer"
	treeNode    = "treeNode"
	fileNode    = "fileNode"
	coordinator = "coordinatorNode"
)

var syncWrite = Action{SpaceId: testSpace, Op: "test", Perm: authproto.Permission_SyncWrite}

func allSpaces(until uint64, perms ...authproto.Permission) *authproto.Grant {
	return &authproto.Grant{Perms: perms, ValidUntil: until, Scope: &authproto.Grant_AllSpaces{AllSpaces: true}}
}

func inSpaces(until uint64, perm authproto.Permission, spaceIds ...string) *authproto.Grant {
	return &authproto.Grant{
		Perms:      []authproto.Permission{perm},
		ValidUntil: until,
		Scope:      &authproto.Grant_Spaces{Spaces: &authproto.SpaceList{SpaceIds: spaceIds}},
	}
}

type testConfig struct {
	conf Config
}

func (c *testConfig) Init(*app.App) error { return nil }
func (c *testConfig) Name() string        { return "config" }
func (c *testConfig) GetAuth() Config     { return c.conf }

// testHistory is a configuration store that retains past configurations.
type testHistory struct {
	confs []nodeconf.Configuration
	reads int
}

func (h *testHistory) Init(*app.App) error { return nil }
func (h *testHistory) Name() string        { return nodeconf.CNameStore }

func (h *testHistory) GetLast(context.Context, string) (nodeconf.Configuration, error) {
	return nodeconf.Configuration{}, nodeconf.ErrConfigurationNotFound
}

func (h *testHistory) SaveLast(context.Context, nodeconf.Configuration) error { return nil }

func (h *testHistory) Epochs(context.Context, string) (epochs []uint64, err error) {
	h.reads++
	for _, conf := range h.confs {
		epochs = append(epochs, conf.Epoch)
	}
	return epochs, nil
}

func (h *testHistory) GetByEpoch(_ context.Context, _ string, epoch uint64) (nodeconf.Configuration, error) {
	h.reads++
	for _, conf := range h.confs {
		if conf.Epoch == epoch {
			return conf, nil
		}
	}
	return nodeconf.Configuration{}, nodeconf.ErrConfigurationNotFound
}

type fixtureParams struct {
	history *testHistory
	// noEpochs gives the network configuration no epoch
	noEpochs bool
	conf     Config
}

type fixture struct {
	*authService
	a          *app.App
	nodeConf   *mock_nodeconf.MockService
	networkKey crypto.PrivKey
	account    crypto.PrivKey
	registry   *prometheus.Registry
	observer   nodeconf.ChangeObserver
	conf       nodeconf.Configuration
	mu         sync.Mutex
	now        uint64
}

func newFixture(t *testing.T, p fixtureParams) *fixture {
	networkKey, networkPub, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	account, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	fx := &fixture{
		authService: New().(*authService),
		a:           new(app.App),
		networkKey:  networkKey,
		account:     account,
		registry:    prometheus.NewRegistry(),
		now:         testNow,
		conf: nodeconf.Configuration{
			Id:        "conf1",
			NetworkId: networkPub.Network(),
			Epoch:     10,
			Nodes: []nodeconf.Node{
				{PeerId: treeNode, Types: []nodeconf.NodeType{nodeconf.NodeTypeTree}},
				{PeerId: fileNode, Types: []nodeconf.NodeType{nodeconf.NodeTypeFile}},
				{PeerId: coordinator, Types: []nodeconf.NodeType{nodeconf.NodeTypeCoordinator}},
			},
		},
	}
	if p.noEpochs {
		fx.conf.Epoch = 0
	}
	fx.authService.now = func() time.Time {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		return time.Unix(int64(fx.now), 0)
	}
	fx.nodeConf = mock_nodeconf.NewMockService(gomock.NewController(t))
	fx.nodeConf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	fx.nodeConf.EXPECT().Init(gomock.Any()).AnyTimes()
	fx.nodeConf.EXPECT().Run(gomock.Any()).AnyTimes()
	fx.nodeConf.EXPECT().Close(gomock.Any()).AnyTimes()
	fx.nodeConf.EXPECT().Configuration().DoAndReturn(func() nodeconf.Configuration {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		return fx.conf
	}).AnyTimes()
	fx.nodeConf.EXPECT().ObserveChanges(gomock.Any()).Do(func(observer nodeconf.ChangeObserver) {
		fx.observer = observer
	})

	fx.a.Register(&testConfig{conf: p.conf}).Register(fx.nodeConf)
	if p.history != nil {
		fx.a.Register(p.history)
	}
	fx.a.Register(fx.authService)
	require.NoError(t, fx.a.Start(context.Background()))
	// the tests sweep by hand: the sweep the service starts with would fall among their calls
	fx.sweeper.Close()
	// the metric component needs a whole node; the service counts the same with a bare registry
	fx.metrics, err = newMetrics(fx.registry, fx.accountCount)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fx.a.Close(context.Background())) })
	return fx
}

func (fx *fixture) setNow(now uint64) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.now = now
}

// changeConf applies a new configuration the way nodeconf does.
func (fx *fixture) changeConf(t *testing.T, next nodeconf.Configuration) {
	fx.mu.Lock()
	prev := fx.conf
	fx.conf = next
	fx.mu.Unlock()
	ctrl := gomock.NewController(t)
	prevConf, nextConf := mock_nodeconf.NewMockService(ctrl), mock_nodeconf.NewMockService(ctrl)
	prevConf.EXPECT().Configuration().Return(prev).AnyTimes()
	nextConf.EXPECT().Configuration().Return(next).AnyTimes()
	fx.observer(prevConf, nextConf)
}

func (fx *fixture) identity(t *testing.T, key crypto.PrivKey) []byte {
	identity, err := key.GetPublic().Marshall()
	require.NoError(t, err)
	return identity
}

// receipt issues a receipt for the account that runs from an hour ago for a day.
func (fx *fixture) receipt(t *testing.T, grants ...*authproto.Grant) []byte {
	return fx.issue(t, ReceiptParams{Account: fx.account.GetPublic(), Grants: grants, IssuedAt: testNow - 3600, ValidUntil: testNow - 3600 + 86400})
}

func (fx *fixture) issue(t *testing.T, p ReceiptParams) []byte {
	raw, err := IssueReceipt(fx.networkKey, p)
	require.NoError(t, err)
	return raw
}

// conn is the context of a client connection of the account that carries the receipt; nil is none.
func (fx *fixture) conn(t *testing.T, raw []byte) context.Context {
	ctx := peer.CtxWithPeerId(context.Background(), clientPeer)
	ctx = peer.CtxWithIdentity(ctx, fx.identity(t, fx.account))
	if raw != nil {
		ctx = peer.CtxWithHeaders(ctx, map[string][]byte{HeaderSyncReceipt: raw})
	}
	return ctx
}

func (fx *fixture) verified(result string) float64 {
	return counterValue(fx.metrics.verified.WithLabelValues(result))
}

func (fx *fixture) checked(op, status string) float64 {
	return counterValue(fx.metrics.checked.WithLabelValues(op, status))
}

func (fx *fixture) denied(op, reason string, enforced bool) float64 {
	return counterValue(fx.metrics.denied.WithLabelValues(op, reason, strconv.FormatBool(enforced)))
}

func counterValue(c prometheus.Counter) float64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		return -1
	}
	return m.GetCounter().GetValue()
}

func TestAuth_Exempt(t *testing.T) {
	fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
	t.Run("every peer of the configuration", func(t *testing.T) {
		for _, peerId := range []string{treeNode, fileNode, coordinator} {
			// no account and no receipt: the peer id alone exempts
			st := fx.Inspect(peer.CtxWithPeerId(context.Background(), peerId), syncWrite)
			assert.Equal(t, State{Status: authproto.TokenStatus_PeerExempt, Enforced: true, Allowed: true}, st, peerId)
			assert.True(t, fx.IsAllow(peer.CtxWithPeerId(context.Background(), peerId), syncWrite))
		}
	})
	t.Run("a missing account never exempts", func(t *testing.T) {
		for name, ctx := range map[string]context.Context{
			"no peer id":   context.Background(),
			"other peer":   peer.CtxWithPeerId(context.Background(), clientPeer),
			"empty peer":   peer.CtxWithPeerId(context.Background(), ""),
			"empty acount": peer.CtxWithIdentity(peer.CtxWithPeerId(context.Background(), clientPeer), nil),
		} {
			st := fx.Inspect(ctx, syncWrite)
			assert.Equal(t, State{Status: authproto.TokenStatus_TokenMissing, Enforced: true}, st, name)
			assert.False(t, fx.IsAllow(ctx, syncWrite), name)
		}
	})
	t.Run("a node without types is no peer of the network", func(t *testing.T) {
		next := fx.conf
		next.Id, next.Epoch = "conf2", 11
		next.Nodes = append(next.Nodes[:len(next.Nodes):len(next.Nodes)], nodeconf.Node{PeerId: "typeless"})
		fx.changeConf(t, next)
		assert.False(t, fx.IsAllow(peer.CtxWithPeerId(context.Background(), "typeless"), syncWrite))
	})
}

func TestAuth_DrainedTreeNodes(t *testing.T) {
	conf := func(epoch uint64, nodes ...nodeconf.Node) nodeconf.Configuration {
		return nodeconf.Configuration{Id: "old" + string(rune('0'+epoch)), Epoch: epoch, Nodes: nodes}
	}
	tree := func(peerId string) nodeconf.Node {
		return nodeconf.Node{PeerId: peerId, Types: []nodeconf.NodeType{nodeconf.NodeTypeTree}}
	}
	file := func(peerId string) nodeconf.Node {
		return nodeconf.Node{PeerId: peerId, Types: []nodeconf.NodeType{nodeconf.NodeTypeFile}}
	}
	history := &testHistory{confs: []nodeconf.Configuration{
		conf(1, tree("tree1")),
		conf(2, tree("tree2")),
		conf(3, tree("tree3"), file("file3")),
		conf(4, tree("tree4")),
		conf(5, tree("tree5")),
		conf(6, tree("tree6")),
	}}
	fx := newFixture(t, fixtureParams{history: history, conf: Config{Enforced: true}})
	exempt := func(peerId string) bool {
		return fx.IsAllow(peer.CtxWithPeerId(context.Background(), peerId), syncWrite)
	}

	t.Run("tree nodes of the last configurations", func(t *testing.T) {
		assert.False(t, exempt("tree1"), "out of the window")
		for _, peerId := range []string{"tree2", "tree3", "tree4", "tree5", "tree6"} {
			assert.True(t, exempt(peerId), peerId)
		}
		assert.False(t, exempt("file3"), "only tree nodes drain")
	})
	t.Run("a configuration saved after the current one was read is no past one", func(t *testing.T) {
		// the first refresh of the configuration has saved the next epoch already
		ahead := &testHistory{confs: append(slices.Clone(history.confs), conf(fx.conf.Epoch+1, tree("treeNext")))}
		fx := newFixture(t, fixtureParams{history: ahead, conf: Config{Enforced: true}})
		exempt := func(peerId string) bool {
			return fx.IsAllow(peer.CtxWithPeerId(context.Background(), peerId), syncWrite)
		}
		assert.True(t, exempt("tree2"), "the oldest of the window stays in it")
		assert.False(t, exempt("treeNext"))
	})
	t.Run("the write path reads no storage", func(t *testing.T) {
		reads := history.reads
		for range 100 {
			exempt("tree3")
			exempt(clientPeer)
		}
		assert.Equal(t, reads, history.reads)
	})
	t.Run("a removed tree node stays exempt, a removed file node does not", func(t *testing.T) {
		next := fx.conf
		next.Id, next.Epoch = "conf2", 11
		next.Nodes = []nodeconf.Node{tree("treeNew"), {PeerId: coordinator, Types: []nodeconf.NodeType{nodeconf.NodeTypeCoordinator}}}
		fx.changeConf(t, next)
		assert.True(t, exempt("treeNew"))
		assert.True(t, exempt(treeNode), "drains its spaces")
		assert.False(t, exempt(fileNode))
		assert.False(t, exempt("tree2"), "the window moved on")
		assert.True(t, exempt("tree3"))
	})
	t.Run("the same configuration counts once", func(t *testing.T) {
		before := len(fx.exempt.drained)
		fx.changeConf(t, fx.conf)
		assert.Len(t, fx.exempt.drained, before)
	})
}

// The store retains the configuration in use too: it takes no place among the past ones.
func TestAuth_DrainedTreeNodes_CurrentInHistory(t *testing.T) {
	var confs []nodeconf.Configuration
	for epoch := uint64(1); epoch <= 6; epoch++ {
		confs = append(confs, nodeconf.Configuration{
			Id:    "old" + strconv.FormatUint(epoch, 10),
			Epoch: epoch,
			Nodes: []nodeconf.Node{{PeerId: "tree" + strconv.FormatUint(epoch, 10), Types: []nodeconf.NodeType{nodeconf.NodeTypeTree}}},
		})
	}
	// the configuration of the fixture, as the store saved it
	confs = append(confs, nodeconf.Configuration{Id: "conf1", Epoch: 10})
	fx := newFixture(t, fixtureParams{history: &testHistory{confs: confs}, conf: Config{Enforced: true}})

	assert.False(t, fx.exempt.contains("tree1"), "out of the window")
	for _, peerId := range []string{"tree2", "tree3", "tree4", "tree5", "tree6"} {
		assert.True(t, fx.exempt.contains(peerId), peerId)
	}
	assert.Len(t, fx.exempt.drained, historyEpochs)
}

// A node saves the configuration it starts with again, under another id, when its
// coordinator addresses differ from the saved ones: the epoch tells what is past.
func TestAuth_DrainedTreeNodes_SavedAgain(t *testing.T) {
	tree := func(peerId string) []nodeconf.Node {
		return []nodeconf.Node{{PeerId: peerId, Types: []nodeconf.NodeType{nodeconf.NodeTypeTree}}}
	}
	var confs []nodeconf.Configuration
	for epoch := uint64(4); epoch <= 8; epoch++ {
		id := strconv.FormatUint(epoch, 10)
		confs = append(confs, nodeconf.Configuration{Id: "old" + id, Epoch: epoch, Nodes: tree("tree" + id)})
	}

	t.Run("the configuration in use under another id takes no place among the past ones", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{history: &testHistory{confs: confs}, conf: Config{Enforced: true}})
		require.True(t, fx.exempt.contains("tree4"))
		saved, real := fx.conf, fx.conf
		saved.Id = "-1"
		fx.changeConf(t, saved)
		fx.changeConf(t, real)
		assert.True(t, fx.exempt.contains("tree4"), "the oldest of the window stays in it")
		assert.Len(t, fx.exempt.drained, historyEpochs)
	})
	t.Run("a past configuration with the id of the one in use is a past one", func(t *testing.T) {
		// both were saved again by a start each
		history := &testHistory{confs: append(slices.Clone(confs),
			nodeconf.Configuration{Id: "conf1", Epoch: 9, Nodes: tree("treeRemoved")},
			nodeconf.Configuration{Id: "conf1", Epoch: 10},
		)}
		fx := newFixture(t, fixtureParams{history: history, conf: Config{Enforced: true}})
		assert.True(t, fx.exempt.contains("treeRemoved"))
		assert.False(t, fx.exempt.contains("tree4"), "out of the window")
		assert.True(t, fx.exempt.contains("tree5"))
	})
	t.Run("a configuration that comes back under another id counts once", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{history: &testHistory{confs: confs}, conf: Config{Enforced: true}})
		first, saved, next := fx.conf, fx.conf, fx.conf
		saved.Id = "-1"
		next.Id, next.Epoch = "conf2", 11
		for _, conf := range []nodeconf.Configuration{next, saved, next, first, next} {
			fx.changeConf(t, conf)
		}
		// epochs 6, 7, 8, 10 and 11
		assert.Len(t, fx.exempt.drained, historyEpochs)
		assert.False(t, fx.exempt.contains("tree5"))
		assert.True(t, fx.exempt.contains("tree6"))
	})
	t.Run("a network without epochs tells its configurations apart by id", func(t *testing.T) {
		var confs []nodeconf.Configuration
		for _, id := range []string{"a", "b", "conf1"} {
			confs = append(confs, nodeconf.Configuration{Id: id, Nodes: tree("tree-" + id)})
		}
		history := &testHistory{confs: confs[1:]}
		fx := newFixture(t, fixtureParams{history: history, noEpochs: true, conf: Config{Enforced: true}})
		// the history has one configuration per epoch, and both have none
		assert.Len(t, fx.exempt.drained, 1)
		assert.True(t, fx.exempt.contains("tree-b"))
		prev := fx.conf
		next := fx.conf
		next.Id = "conf2"
		fx.changeConf(t, next)
		assert.Len(t, fx.exempt.drained, 2)
		fx.changeConf(t, prev)
		assert.Len(t, fx.exempt.drained, 3)
		fx.changeConf(t, next)
		assert.Len(t, fx.exempt.drained, 3, "the same id counts once")
	})
}

// respell returns other encodings of a marshalled public key.
func respell(identity []byte) map[string][]byte {
	return map[string][]byte{
		"explicit type": append([]byte{0x08, 0x00}, identity...),
		"unknown field": append(bytes.Clone(identity), 0x7a, 0x04, 'j', 'u', 'n', 'k'),
	}
}

// An account is its key, whatever bytes spell it on the connection or in the receipt.
func TestAuth_AccountSpelling(t *testing.T) {
	day := testNow - 3600 + 86400
	fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
	canonical := fx.identity(t, fx.account)
	raw := fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite))
	withReceipt := func(identity, raw []byte) context.Context {
		ctx := peer.CtxWithIdentity(peer.CtxWithPeerId(context.Background(), clientPeer), identity)
		return peer.CtxWithHeaders(ctx, map[string][]byte{HeaderSyncReceipt: raw})
	}

	t.Run("on the connection", func(t *testing.T) {
		for name, identity := range respell(canonical) {
			st := fx.Inspect(withReceipt(identity, raw), syncWrite)
			assert.Equal(t, authproto.TokenStatus_TokenValid, st.Status, name)
			assert.True(t, st.Allowed, name)
		}
		assert.Equal(t, float64(1), fx.accountCount(), "one account, however spelled")
	})
	t.Run("in the receipt", func(t *testing.T) {
		for name, identity := range respell(canonical) {
			// a cache that knows nothing: the receipt alone decides
			other := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
			payload, err := (&authproto.ReceiptPayload{
				Version:         ReceiptVersion,
				NetworkId:       other.conf.NetworkId,
				AccountIdentity: identity,
				IssuedAt:        testNow - 3600,
				ValidUntil:      day,
				Grants:          []*authproto.Grant{allSpaces(day, authproto.Permission_SyncWrite)},
			}).MarshalVT()
			require.NoError(t, err)
			spelled := signedRaw(t, other.networkKey, payload, signedBytes(payload))
			st := other.Inspect(withReceipt(canonical, spelled), syncWrite)
			assert.Equal(t, authproto.TokenStatus_TokenValid, st.Status, name)
			assert.True(t, st.Allowed, name)

			stranger := other.identity(t, other.account)
			st = other.Inspect(withReceipt(stranger, spelled), Action{Perm: authproto.Permission_FileWrite})
			assert.Equal(t, authproto.TokenStatus_TokenInvalid, st.Status, name+": another account")
		}
	})
	t.Run("an identity that is no key is no account", func(t *testing.T) {
		st := fx.Inspect(withReceipt([]byte("no key"), raw), syncWrite)
		assert.Equal(t, authproto.TokenStatus_TokenMissing, st.Status)
		assert.False(t, st.Allowed)
	})
	t.Run("one budget", func(t *testing.T) {
		handler := rpcHandler{s: fx.authService}
		req := &authproto.CheckAuthRequest{Perm: authproto.Permission_SyncWrite}
		require.NoError(t, fx.sweep(context.Background()))
		spellings := respell(canonical)
		for i := range checkAuthBudget {
			identity := canonical
			if i%2 == 1 {
				identity = spellings["unknown field"]
			}
			_, err := handler.CheckAuth(withReceipt(identity, raw), req)
			require.NoError(t, err)
		}
		_, err := handler.CheckAuth(withReceipt(spellings["explicit type"], raw), req)
		assert.ErrorIs(t, err, limiterproto.ErrLimitExceeded)
		fx.budgetMu.Lock()
		assert.Len(t, fx.budgets, 1)
		fx.budgetMu.Unlock()
	})
}

func TestAuth_Receipt(t *testing.T) {
	day := testNow - 3600 + 86400
	t.Run("no receipt", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenMissing}, fx.Inspect(fx.conn(t, nil), syncWrite))
	})
	t.Run("a grant for all spaces", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		ctx := fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite)))
		assert.Equal(t, State{ValidUntil: day, Status: authproto.TokenStatus_TokenValid, Allowed: true}, fx.Inspect(ctx, syncWrite))
		assert.Equal(t, State{ValidUntil: day, Status: authproto.TokenStatus_TokenValid, Allowed: true},
			fx.Inspect(ctx, Action{Perm: authproto.Permission_SyncWrite}), "a write that belongs to no space")
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenValid},
			fx.Inspect(ctx, Action{SpaceId: testSpace, Perm: authproto.Permission_FileWrite}), "another permission")
	})
	t.Run("a receipt without grants is valid and allows nothing", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenValid}, fx.Inspect(fx.conn(t, fx.receipt(t)), syncWrite))
	})
	t.Run("a grant ends before its receipt", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		ctx := fx.conn(t, fx.receipt(t, allSpaces(testNow+100, authproto.Permission_SyncWrite)))
		assert.Equal(t, State{ValidUntil: testNow + 100, Status: authproto.TokenStatus_TokenValid, Allowed: true}, fx.Inspect(ctx, syncWrite))
		fx.setNow(testNow + 100)
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenValid}, fx.Inspect(ctx, syncWrite), "the end is exclusive")
	})
	t.Run("a grant never outlives its receipt", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		ctx := fx.conn(t, fx.receipt(t, allSpaces(day+1_000_000, authproto.Permission_SyncWrite)))
		assert.Equal(t, day, fx.Inspect(ctx, syncWrite).ValidUntil)
		fx.setNow(day)
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenExpired}, fx.Inspect(ctx, syncWrite))
	})
	t.Run("grants for single spaces", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		ctx := fx.conn(t, fx.receipt(t,
			inSpaces(day, authproto.Permission_SyncWrite, testSpace, "space2"),
			inSpaces(testNow+50, authproto.Permission_FileWrite, testSpace),
		))
		assert.True(t, fx.Inspect(ctx, syncWrite).Allowed)
		assert.True(t, fx.Inspect(ctx, Action{SpaceId: "space2", Perm: authproto.Permission_SyncWrite}).Allowed)
		assert.False(t, fx.Inspect(ctx, Action{SpaceId: "space3", Perm: authproto.Permission_SyncWrite}).Allowed)
		assert.False(t, fx.Inspect(ctx, Action{Perm: authproto.Permission_SyncWrite}).Allowed, "no space, no space grant")
		assert.Equal(t, testNow+50, fx.Inspect(ctx, Action{SpaceId: testSpace, Perm: authproto.Permission_FileWrite}).ValidUntil)
		assert.False(t, fx.Inspect(ctx, Action{SpaceId: "space2", Perm: authproto.Permission_FileWrite}).Allowed)
	})
	t.Run("kinds this version does not know grant nothing", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		ctx := fx.conn(t, fx.receipt(t,
			// a later permission next to a known one: the known one still counts
			allSpaces(day, authproto.Permission(77), authproto.Permission_FileWrite),
			// a scope of a later version
			&authproto.Grant{Perms: []authproto.Permission{authproto.Permission_SyncWrite}, ValidUntil: day},
			&authproto.Grant{Perms: []authproto.Permission{authproto.Permission_SyncWrite}, ValidUntil: day, Scope: &authproto.Grant_AllSpaces{}},
			allSpaces(day, authproto.Permission_PermUnspecified),
		))
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenValid}, fx.Inspect(ctx, syncWrite))
		assert.True(t, fx.Inspect(ctx, Action{SpaceId: testSpace, Perm: authproto.Permission_FileWrite}).Allowed)
		assert.False(t, fx.Inspect(ctx, Action{SpaceId: testSpace, Perm: authproto.Permission(77)}).Allowed)
		assert.False(t, fx.Inspect(ctx, Action{SpaceId: testSpace}).Allowed)
	})
	t.Run("expired", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		ctx := fx.conn(t, fx.issue(t, ReceiptParams{
			Account:    fx.account.GetPublic(),
			Grants:     []*authproto.Grant{allSpaces(testNow, authproto.Permission_SyncWrite)},
			IssuedAt:   testNow - 86400,
			ValidUntil: testNow,
		}))
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenExpired}, fx.Inspect(ctx, syncWrite))
	})
}

func TestAuth_InvalidReceipt(t *testing.T) {
	day := testNow - 3600 + 86400
	grant := allSpaces(day, authproto.Permission_SyncWrite)
	invalid := State{Status: authproto.TokenStatus_TokenInvalid}

	t.Run("garbage", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		assert.Equal(t, invalid, fx.Inspect(fx.conn(t, []byte("not a receipt")), syncWrite))
		assert.Equal(t, invalid, fx.Inspect(fx.conn(t, []byte{}), syncWrite), "an empty header is a receipt that fails")
		assert.Equal(t, float64(2), fx.verified("malformed"))
	})
	t.Run("signed by another key", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		otherKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		payload, err := ParseReceipt(fx.receipt(t, grant))
		require.NoError(t, err)
		data, err := payload.MarshalVT()
		require.NoError(t, err)
		sign, err := otherKey.Sign(signedBytes(data))
		require.NoError(t, err)
		forged, err := (&authproto.SignedReceipt{Payload: data, Signature: sign}).MarshalVT()
		require.NoError(t, err)
		assert.Equal(t, invalid, fx.Inspect(fx.conn(t, forged), syncWrite))
		assert.Equal(t, float64(1), fx.verified("signature"))
	})
	t.Run("of another network", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		otherKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		raw, err := IssueReceipt(otherKey, ReceiptParams{Account: fx.account.GetPublic(), Grants: []*authproto.Grant{grant}, IssuedAt: testNow, ValidUntil: day})
		require.NoError(t, err)
		assert.Equal(t, invalid, fx.Inspect(fx.conn(t, raw), syncWrite))
	})
	t.Run("of another account", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		other, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		raw := fx.issue(t, ReceiptParams{Account: other.GetPublic(), Grants: []*authproto.Grant{grant}, IssuedAt: testNow, ValidUntil: day})
		ctx := fx.conn(t, raw)
		assert.Equal(t, invalid, fx.Inspect(ctx, syncWrite))
		// it adds nothing to either account
		otherCtx := peer.CtxWithIdentity(peer.CtxWithPeerId(context.Background(), "otherPeer"), fx.identity(t, other))
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenMissing}, fx.Inspect(otherCtx, syncWrite))
		assert.Zero(t, fx.accountCount())
	})
	t.Run("a node does not start with a period no receipt fits", func(t *testing.T) {
		for _, period := range []time.Duration{86400, -time.Hour} {
			nodeConf := mock_nodeconf.NewMockService(gomock.NewController(t))
			nodeConf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
			nodeConf.EXPECT().Init(gomock.Any()).AnyTimes()
			nodeConf.EXPECT().Close(gomock.Any()).AnyTimes()
			a := new(app.App)
			a.Register(&testConfig{conf: Config{MaxReceiptPeriod: period}}).Register(nodeConf).Register(New())
			assert.ErrorContains(t, a.Start(context.Background()), "maxReceiptPeriod", period)
		}
	})
	t.Run("signed for longer than the node accepts", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{MaxReceiptPeriod: time.Hour}})
		leeway := uint64(clockLeeway / time.Second)
		longest := fx.issue(t, ReceiptParams{Account: fx.account.GetPublic(), Grants: []*authproto.Grant{grant}, IssuedAt: testNow, ValidUntil: testNow + 3600 + leeway})
		assert.True(t, fx.Inspect(fx.conn(t, longest), syncWrite).Allowed)

		fx = newFixture(t, fixtureParams{conf: Config{MaxReceiptPeriod: time.Hour}})
		tooLong := fx.issue(t, ReceiptParams{Account: fx.account.GetPublic(), Grants: []*authproto.Grant{grant}, IssuedAt: testNow, ValidUntil: testNow + 3600 + leeway + 1})
		assert.Equal(t, invalid, fx.Inspect(fx.conn(t, tooLong), syncWrite))
		assert.Equal(t, float64(1), fx.verified("period"))

		backwards := fx.issue(t, ReceiptParams{Account: fx.account.GetPublic(), Grants: []*authproto.Grant{grant}, IssuedAt: testNow, ValidUntil: testNow})
		assert.Equal(t, invalid, fx.Inspect(fx.conn(t, backwards), syncWrite))
	})
	t.Run("issued in the future", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		leeway := uint64(clockLeeway / time.Second)
		ahead := fx.conn(t, fx.issue(t, ReceiptParams{Account: fx.account.GetPublic(), Grants: []*authproto.Grant{grant}, IssuedAt: testNow + leeway + 1, ValidUntil: day}))
		assert.Equal(t, invalid, fx.Inspect(ahead, syncWrite))
		assert.Zero(t, fx.accountCount())
		// the verdict follows the clock: nothing about time is kept with the receipt
		fx.setNow(testNow + 1)
		assert.True(t, fx.Inspect(ahead, syncWrite).Allowed)
	})
}

func TestAuth_Enforcement(t *testing.T) {
	day := testNow - 3600 + 86400
	upload := Action{SpaceId: testSpace, Op: "blockPush", Perm: authproto.Permission_FileWrite}
	for _, enforced := range []bool{false, true} {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: enforced}})
		// a client per reason, each its own account
		client := func(peerId string) (ctx context.Context, account crypto.PrivKey) {
			account, _, err := crypto.GenerateRandomEd25519KeyPair()
			require.NoError(t, err)
			return peer.CtxWithIdentity(peer.CtxWithPeerId(context.Background(), peerId), fx.identity(t, account)), account
		}
		withReceipt := func(ctx context.Context, raw []byte) context.Context {
			return peer.CtxWithHeaders(ctx, map[string][]byte{HeaderSyncReceipt: raw})
		}
		missing, _ := client("p1")
		emptyCtx, emptyAcc := client("p2")
		empty := withReceipt(emptyCtx, fx.issue(t, ReceiptParams{Account: emptyAcc.GetPublic(), IssuedAt: testNow, ValidUntil: day}))
		expiredCtx, expiredAcc := client("p3")
		expired := withReceipt(expiredCtx, fx.issue(t, ReceiptParams{Account: expiredAcc.GetPublic(), IssuedAt: testNow - 86400, ValidUntil: testNow}))
		invalidCtx, _ := client("p4")
		invalid := withReceipt(invalidCtx, []byte("junk"))
		paidCtx, paidAcc := client("p5")
		paid := withReceipt(paidCtx, fx.issue(t, ReceiptParams{
			Account: paidAcc.GetPublic(), IssuedAt: testNow, ValidUntil: day,
			Grants: []*authproto.Grant{allSpaces(day, authproto.Permission_FileWrite)},
		}))

		// without a grant the write goes on only while enforcement is off
		for reason, ctx := range map[string]context.Context{
			reasonMissing: missing,
			reasonNoGrant: empty,
			reasonExpired: expired,
			reasonInvalid: invalid,
		} {
			assert.Equal(t, !enforced, fx.IsAllow(ctx, upload), reason)
			st := fx.Inspect(ctx, upload)
			assert.Equal(t, enforced, st.Enforced, reason)
			assert.False(t, st.Allowed, "the grant does not depend on enforcement: %s", reason)
			assert.Equal(t, float64(1), fx.denied("blockPush", reason, enforced), "counted once, by IsAllow only: %s", reason)
			assert.Zero(t, fx.denied("blockPush", reason, !enforced), reason)
			assert.Equal(t, float64(1), fx.checked("blockPush", reason), reason)
		}
		assert.Zero(t, fx.checked("blockPush", statusValid))

		assert.True(t, fx.IsAllow(paid, upload))
		assert.Equal(t, !enforced, fx.IsAllow(paid, syncWrite), "another permission")
		assert.Equal(t, float64(1), fx.denied("test", reasonNoGrant, enforced))
		assert.Equal(t, float64(1), fx.denied("blockPush", reasonNoGrant, enforced), "an allowed write is not counted")
		assert.Equal(t, float64(1), fx.checked("blockPush", statusValid), "every write of a client is checked")
		assert.Equal(t, float64(1), fx.checked("test", reasonNoGrant))
		assert.Equal(t, float64(1), fx.checked("blockPush", reasonNoGrant))
	}
}

func TestAuth_CheckedWrites(t *testing.T) {
	const op = "test"
	t.Run("a client older than the headers counts as an old version", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		old := peer.CtxWithProtoVersion(fx.conn(t, nil), headersProtoVersion-1)
		assert.True(t, fx.IsAllow(old, syncWrite))
		assert.Equal(t, float64(1), fx.checked(op, statusOldVersion))
		assert.Zero(t, fx.checked(op, reasonMissing))
		assert.Equal(t, float64(1), fx.denied(op, reasonMissing, false), "the reason of the denial stays")
	})

	t.Run("also when another connection of the account has presented a grant", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		granted := fx.conn(t, fx.receipt(t, allSpaces(testNow+3600, authproto.Permission_SyncWrite)))
		require.True(t, fx.IsAllow(peer.CtxWithProtoVersion(granted, headersProtoVersion), syncWrite))
		require.Equal(t, float64(1), fx.checked(op, statusValid))

		old := peer.CtxWithProtoVersion(fx.conn(t, nil), headersProtoVersion-1)
		assert.True(t, fx.IsAllow(old, syncWrite))
		assert.Equal(t, float64(1), fx.checked(op, statusOldVersion))
		assert.Equal(t, float64(1), fx.checked(op, statusValid))
	})

	t.Run("a client with the headers and no receipt counts as missing", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		assert.True(t, fx.IsAllow(peer.CtxWithProtoVersion(fx.conn(t, nil), headersProtoVersion), syncWrite))
		// a context without a version is not known to be old
		assert.True(t, fx.IsAllow(fx.conn(t, nil), syncWrite))
		assert.Equal(t, float64(2), fx.checked(op, reasonMissing))
		assert.Zero(t, fx.checked(op, statusOldVersion))
	})

	t.Run("a peer of the network is no client", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		node := peer.CtxWithProtoVersion(peer.CtxWithPeerId(context.Background(), treeNode), headersProtoVersion-1)
		assert.True(t, fx.IsAllow(node, syncWrite))
		for _, status := range []string{statusValid, statusOldVersion, reasonMissing} {
			assert.Zero(t, fx.checked(op, status), status)
		}
	})
}

// What the receipts of an account add up to holds for all its connections on the node.
func TestAuth_AccountCache(t *testing.T) {
	day := testNow - 3600 + 86400
	allowed := func(fx *fixture, until uint64) State {
		return State{ValidUntil: until, Status: authproto.TokenStatus_TokenValid, Enforced: fx.enforced, Allowed: true}
	}
	t.Run("a paid receipt on one connection covers the others", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		empty := fx.conn(t, fx.receipt(t))
		bare := fx.conn(t, nil)
		require.False(t, fx.IsAllow(empty, syncWrite))
		require.False(t, fx.IsAllow(bare, syncWrite))

		paid := fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite)))
		require.True(t, fx.IsAllow(paid, syncWrite))
		assert.True(t, fx.IsAllow(empty, syncWrite))
		assert.True(t, fx.IsAllow(bare, syncWrite))
		assert.Equal(t, allowed(fx, day), fx.Inspect(bare, syncWrite))
		assert.Equal(t, float64(1), fx.accountCount())
	})
	t.Run("the order receipts come in does not matter", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		paid := fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite)))
		require.True(t, fx.IsAllow(paid, syncWrite))
		// an empty receipt issued later takes nothing away
		later := fx.conn(t, fx.issue(t, ReceiptParams{Account: fx.account.GetPublic(), IssuedAt: testNow, ValidUntil: testNow + 86400}))
		assert.Equal(t, allowed(fx, day), fx.Inspect(later, syncWrite))
		assert.True(t, fx.IsAllow(later, syncWrite))
	})
	t.Run("per permission and scope the latest end wins", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		short := fx.conn(t, fx.receipt(t, allSpaces(testNow+100, authproto.Permission_SyncWrite), inSpaces(day, authproto.Permission_FileWrite, testSpace)))
		long := fx.conn(t, fx.receipt(t, allSpaces(testNow+500, authproto.Permission_SyncWrite), inSpaces(testNow+10, authproto.Permission_FileWrite, testSpace)))
		file := Action{SpaceId: testSpace, Perm: authproto.Permission_FileWrite}
		for _, ctx := range []context.Context{short, long, short} {
			fx.Inspect(ctx, syncWrite)
		}
		bare := fx.conn(t, nil)
		assert.Equal(t, allowed(fx, testNow+500), fx.Inspect(bare, syncWrite))
		assert.Equal(t, allowed(fx, day), fx.Inspect(bare, file))
	})
	t.Run("a receipt sent again extends nothing", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		raw := fx.receipt(t, allSpaces(testNow+100, authproto.Permission_SyncWrite))
		for range 3 {
			assert.Equal(t, allowed(fx, testNow+100), fx.Inspect(fx.conn(t, raw), syncWrite))
		}
		fx.setNow(testNow + 100)
		assert.False(t, fx.Inspect(fx.conn(t, raw), syncWrite).Allowed)
	})
	t.Run("an account is another account", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		require.True(t, fx.IsAllow(fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite))), syncWrite))
		other, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		// the same peer id says nothing about the account
		otherCtx := peer.CtxWithIdentity(peer.CtxWithPeerId(context.Background(), clientPeer), fx.identity(t, other))
		assert.False(t, fx.IsAllow(otherCtx, syncWrite))
	})
	t.Run("the first write of a connection brings its renewed receipt to the other connections", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		old := fx.conn(t, fx.receipt(t, allSpaces(testNow+100, authproto.Permission_SyncWrite)))
		require.True(t, fx.IsAllow(old, syncWrite))
		// the receipt came with the handshake: no CheckAuth follows
		renewed := fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite)))
		assert.Equal(t, testNow+100, fx.Inspect(fx.conn(t, nil), syncWrite).ValidUntil)
		// the cache allows the write, and takes the receipt
		require.True(t, fx.IsAllow(renewed, syncWrite))
		assert.Equal(t, allowed(fx, day), fx.Inspect(fx.conn(t, nil), syncWrite))
		fx.setNow(testNow + 100)
		assert.True(t, fx.IsAllow(fx.conn(t, nil), syncWrite), "a connection without a receipt, past the old end")
		fx.setNow(testNow)
		verified := fx.verified("ok")
		for range 10 {
			require.True(t, fx.IsAllow(renewed, syncWrite))
		}
		assert.Equal(t, verified, fx.verified("ok"), "one signature check per receipt")
	})
	t.Run("a write does not take a receipt of another account or one that has ended", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		require.True(t, fx.IsAllow(fx.conn(t, fx.receipt(t, allSpaces(testNow+100, authproto.Permission_SyncWrite))), syncWrite))
		other, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		foreign := fx.issue(t, ReceiptParams{Account: other.GetPublic(), Grants: []*authproto.Grant{allSpaces(day, authproto.Permission_SyncWrite)}, IssuedAt: testNow - 3600, ValidUntil: testNow - 3600 + 86400})
		ended := fx.issue(t, ReceiptParams{Account: fx.account.GetPublic(), Grants: []*authproto.Grant{allSpaces(day, authproto.Permission_SyncWrite)}, IssuedAt: testNow - 7200, ValidUntil: testNow - 1})
		for _, raw := range [][]byte{foreign, ended, []byte("no receipt")} {
			require.True(t, fx.IsAllow(fx.conn(t, raw), syncWrite), "the cache allows the write")
		}
		assert.Equal(t, testNow+100, fx.Inspect(fx.conn(t, nil), syncWrite).ValidUntil)
	})
	t.Run("Inspect brings a renewed receipt to the other connections", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		old := fx.conn(t, fx.receipt(t, allSpaces(testNow+100, authproto.Permission_SyncWrite)))
		require.True(t, fx.IsAllow(old, syncWrite))
		renewed := fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite)))
		// CheckAuth after a renewal runs Inspect
		assert.Equal(t, allowed(fx, day), fx.Inspect(renewed, syncWrite))
		assert.Equal(t, allowed(fx, day), fx.Inspect(old, syncWrite))
		fx.setNow(testNow + 100)
		assert.True(t, fx.IsAllow(old, syncWrite))
	})
	t.Run("an expired account leaves the cache", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		ctx := fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite)))
		require.True(t, fx.Inspect(ctx, syncWrite).Allowed)
		require.NoError(t, fx.sweep(context.Background()))
		assert.Equal(t, float64(1), fx.accountCount())

		fx.setNow(day)
		// between the end and the sweep the account reads as expired on a connection without a receipt
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenExpired}, fx.Inspect(fx.conn(t, nil), syncWrite))
		require.NoError(t, fx.sweep(context.Background()))
		assert.Zero(t, fx.accountCount())
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenMissing}, fx.Inspect(fx.conn(t, nil), syncWrite))
		assert.Equal(t, State{Status: authproto.TokenStatus_TokenExpired}, fx.Inspect(ctx, syncWrite))
	})
	t.Run("the spaces whose rights have ended leave the cache of an account that stays", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		soon := uint64(testNow + 100)
		ctx := fx.conn(t, fx.receipt(t,
			inSpaces(soon, authproto.Permission_SyncWrite, "ended", "kept"),
			inSpaces(day, authproto.Permission_FileWrite, "kept"),
		))
		require.True(t, fx.Inspect(ctx, Action{Perm: authproto.Permission_SyncWrite, SpaceId: "ended"}).Allowed)
		spacesOf := func() []string {
			fx.authService.mu.RLock()
			defer fx.authService.mu.RUnlock()
			require.Len(t, fx.accounts, 1)
			for _, acc := range fx.accounts {
				return slices.Sorted(maps.Keys(acc.grants.spaces))
			}
			return nil
		}
		require.NoError(t, fx.sweep(context.Background()))
		assert.Equal(t, []string{"ended", "kept"}, spacesOf())

		fx.setNow(soon)
		require.NoError(t, fx.sweep(context.Background()))
		assert.Equal(t, []string{"kept"}, spacesOf())
		other := fx.conn(t, nil)
		assert.True(t, fx.IsAllow(other, Action{Perm: authproto.Permission_FileWrite, SpaceId: "kept"}))
		assert.False(t, fx.IsAllow(other, Action{Perm: authproto.Permission_SyncWrite, SpaceId: "kept"}))
	})
	t.Run("a lost cache comes back from the connection without a new signature check", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
		ctx := fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite)))
		require.True(t, fx.IsAllow(ctx, syncWrite))
		fx.authService.mu.Lock()
		clear(fx.accounts)
		fx.authService.mu.Unlock()
		assert.True(t, fx.IsAllow(ctx, syncWrite))
		assert.Equal(t, float64(1), fx.accountCount())
		assert.Equal(t, float64(1), fx.verified("ok"))
	})
}

// A receipt is checked once per set of headers, valid or not, whatever the load.
func TestAuth_VerifiesOncePerHeaders(t *testing.T) {
	day := testNow - 3600 + 86400
	fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
	valid := fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite)))
	empty := fx.conn(t, fx.receipt(t))
	invalid := fx.conn(t, []byte("junk"))

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				fx.IsAllow(invalid, syncWrite)
				fx.IsAllow(empty, Action{SpaceId: testSpace, Perm: authproto.Permission_FileWrite})
				fx.IsAllow(valid, syncWrite)
				fx.Inspect(valid, syncWrite)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, float64(2), fx.verified("ok"))
	assert.Equal(t, float64(1), fx.verified("malformed"))
	assert.Equal(t, float64(1), fx.accountCount())

	// the same bytes on another connection are another set of headers: its first write
	// looks at the receipt, though the cache covers syncWrite
	junk := fx.conn(t, []byte("junk"))
	fx.IsAllow(junk, syncWrite)
	assert.Equal(t, float64(2), fx.verified("malformed"))
	fx.IsAllow(junk, Action{SpaceId: testSpace, Perm: authproto.Permission_FileWrite})
	assert.Equal(t, float64(2), fx.verified("malformed"))
}

func TestAuth_CheckAuth(t *testing.T) {
	day := testNow - 3600 + 86400
	fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
	handler := rpcHandler{s: fx.authService}
	req := &authproto.CheckAuthRequest{Perm: authproto.Permission_SyncWrite, SpaceId: testSpace}

	t.Run("the verdict of the node", func(t *testing.T) {
		resp, err := handler.CheckAuth(fx.conn(t, nil), req)
		require.NoError(t, err)
		assert.Equal(t, authproto.TokenStatus_TokenMissing, resp.Status)
		assert.True(t, resp.Enforced)
		assert.False(t, resp.Allowed)
		assert.Zero(t, resp.ValidUntil)

		resp, err = handler.CheckAuth(fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_SyncWrite))), req)
		require.NoError(t, err)
		assert.Equal(t, authproto.TokenStatus_TokenValid, resp.Status)
		assert.True(t, resp.Allowed)
		assert.Equal(t, day, resp.ValidUntil)

		resp, err = handler.CheckAuth(peer.CtxWithPeerId(context.Background(), treeNode), req)
		require.NoError(t, err)
		assert.Equal(t, authproto.TokenStatus_PeerExempt, resp.Status)
		assert.True(t, resp.Allowed)
		assert.Zero(t, fx.denied("", reasonMissing, true), "a question is no write")
	})
	t.Run("a budget per account", func(t *testing.T) {
		require.NoError(t, fx.sweep(context.Background()))
		ctx := fx.conn(t, nil)
		for range checkAuthBudget {
			_, err := handler.CheckAuth(ctx, req)
			require.NoError(t, err)
		}
		_, err := handler.CheckAuth(ctx, req)
		assert.ErrorIs(t, err, limiterproto.ErrLimitExceeded)
		// another connection of the account shares the budget
		_, err = handler.CheckAuth(peer.CtxWithIdentity(peer.CtxWithPeerId(context.Background(), "p2"), fx.identity(t, fx.account)), req)
		assert.ErrorIs(t, err, limiterproto.ErrLimitExceeded)

		other, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		_, err = handler.CheckAuth(peer.CtxWithIdentity(peer.CtxWithPeerId(context.Background(), clientPeer), fx.identity(t, other)), req)
		assert.NoError(t, err, "another account has its own")

		for range checkAuthBudget * 2 {
			_, err = handler.CheckAuth(peer.CtxWithPeerId(context.Background(), treeNode), req)
			require.NoError(t, err, "exempt peers spend nothing")
		}
		require.NoError(t, fx.sweep(context.Background()))
		_, err = handler.CheckAuth(ctx, req)
		assert.NoError(t, err, "the budget starts over")
	})
}

// The receipt of the connection is bad: other receipts of the account still count for
// what they allow, and for the rest the verdict names the bad receipt.
func TestAuth_InvalidReceiptNextToCachedGrants(t *testing.T) {
	day := testNow - 3600 + 86400
	fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
	fileWrite := Action{SpaceId: testSpace, Op: "test", Perm: authproto.Permission_FileWrite}
	require.True(t, fx.IsAllow(fx.conn(t, fx.receipt(t, allSpaces(day, authproto.Permission_FileWrite))), fileWrite))

	bad := fx.conn(t, []byte("garbage"))
	st := fx.Inspect(bad, fileWrite)
	assert.Equal(t, authproto.TokenStatus_TokenValid, st.Status)
	assert.True(t, st.Allowed)

	st = fx.Inspect(bad, syncWrite)
	assert.Equal(t, authproto.TokenStatus_TokenInvalid, st.Status)
	assert.False(t, st.Allowed)
	assert.False(t, fx.IsAllow(bad, syncWrite))
	assert.Equal(t, float64(1), fx.denied("test", reasonInvalid, true))

	// no receipt on the connection: the account has one that runs and allows no sync write
	st = fx.Inspect(fx.conn(t, nil), syncWrite)
	assert.Equal(t, authproto.TokenStatus_TokenValid, st.Status)
	assert.False(t, st.Allowed)
}

// The cache holds accounts with grants and never more than its limit.
func TestAuth_CacheBounds(t *testing.T) {
	day := testNow - 3600 + 86400
	fx := newFixture(t, fixtureParams{conf: Config{Enforced: true}})
	connOf := func(t *testing.T, raw []byte) (ctx context.Context, bare context.Context) {
		key, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		if raw == nil {
			raw = fx.issue(t, ReceiptParams{Account: key.GetPublic(), Grants: []*authproto.Grant{allSpaces(day, authproto.Permission_SyncWrite)}, IssuedAt: testNow - 3600, ValidUntil: day})
		}
		bare = peer.CtxWithIdentity(peer.CtxWithPeerId(context.Background(), clientPeer), fx.identity(t, key))
		return peer.CtxWithHeaders(bare, map[string][]byte{HeaderSyncReceipt: raw}), bare
	}

	t.Run("a receipt without grants is not kept", func(t *testing.T) {
		ctx := fx.conn(t, fx.receipt(t))
		st := fx.Inspect(ctx, syncWrite)
		assert.Equal(t, authproto.TokenStatus_TokenValid, st.Status)
		assert.False(t, st.Allowed)
		assert.Zero(t, fx.accountCount())
		// grants of kinds this version does not know are no grants to it
		unknown := &authproto.Grant{Perms: []authproto.Permission{authproto.Permission_SyncWrite}, ValidUntil: day}
		fx.Inspect(fx.conn(t, fx.receipt(t, unknown, allSpaces(day, authproto.Permission(99)), inSpaces(day, authproto.Permission_SyncWrite, ""))), syncWrite)
		assert.Zero(t, fx.accountCount())
	})
	t.Run("past the limit a receipt counts on its own connection", func(t *testing.T) {
		fx.maxAccounts = 2
		first, firstBare := connOf(t, nil)
		second, _ := connOf(t, nil)
		third, thirdBare := connOf(t, nil)
		for _, ctx := range []context.Context{first, second, third} {
			assert.True(t, fx.IsAllow(ctx, syncWrite))
		}
		assert.Equal(t, float64(2), fx.accountCount())
		assert.True(t, fx.IsAllow(firstBare, syncWrite), "a kept account covers its other connections")
		assert.False(t, fx.IsAllow(thirdBare, syncWrite))
		assert.True(t, fx.IsAllow(third, syncWrite))
	})
	t.Run("budgets", func(t *testing.T) {
		handler := rpcHandler{s: fx.authService}
		req := &authproto.CheckAuthRequest{Perm: authproto.Permission_SyncWrite}
		require.NoError(t, fx.sweep(context.Background()))
		fx.maxBudgets = 2
		_, first := connOf(t, nil)
		_, second := connOf(t, nil)
		_, third := connOf(t, nil)
		for _, ctx := range []context.Context{first, second} {
			_, err := handler.CheckAuth(ctx, req)
			require.NoError(t, err)
		}
		_, err := handler.CheckAuth(third, req)
		assert.ErrorIs(t, err, limiterproto.ErrLimitExceeded, "no room for another account")
		_, err = handler.CheckAuth(first, req)
		assert.NoError(t, err, "an account that has a budget keeps it")

		require.NoError(t, fx.sweep(context.Background()))
		_, err = handler.CheckAuth(third, req)
		assert.NoError(t, err)
	})
	t.Run("a budget map that grew is not kept", func(t *testing.T) {
		fx.budgetMu.Lock()
		for i := range budgetsKeep + 1 {
			var key accountKey
			key[0], key[1], key[2] = byte(i), byte(i>>8), 1
			fx.budgets[key] = 1
		}
		grown := fx.budgets
		fx.budgetMu.Unlock()
		require.NoError(t, fx.sweep(context.Background()))
		fx.budgetMu.Lock()
		assert.Empty(t, fx.budgets)
		assert.NotEmpty(t, grown, "a new map took its place")
		fx.budgetMu.Unlock()
	})
}

func TestAuth_Init(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		fx := newFixture(t, fixtureParams{})
		assert.Equal(t, uint64(86400), fx.maxPeriod)
		assert.False(t, fx.enforced)
	})
	// start runs the service on a configuration with the network id
	start := func(t *testing.T, networkId string, conf Config) (svc *authService, err error) {
		svc = New().(*authService)
		nodeConf := mock_nodeconf.NewMockService(gomock.NewController(t))
		nodeConf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
		nodeConf.EXPECT().Init(gomock.Any()).AnyTimes()
		nodeConf.EXPECT().Run(gomock.Any()).AnyTimes()
		nodeConf.EXPECT().Close(gomock.Any()).AnyTimes()
		nodeConf.EXPECT().ObserveChanges(gomock.Any()).AnyTimes()
		nodeConf.EXPECT().Configuration().Return(nodeconf.Configuration{NetworkId: networkId}).AnyTimes()
		a := new(app.App)
		a.Register(&testConfig{conf: conf}).Register(nodeConf).Register(svc)
		if err = a.Start(context.Background()); err == nil {
			t.Cleanup(func() { require.NoError(t, a.Close(context.Background())) })
		}
		return svc, err
	}
	t.Run("a network id that is no key", func(t *testing.T) {
		_, err := start(t, "not a key", Config{})
		require.Error(t, err)
	})
	t.Run("no network id: nothing verifies, nothing is denied", func(t *testing.T) {
		svc, err := start(t, "", Config{})
		require.NoError(t, err)
		fx := newFixture(t, fixtureParams{})
		ctx := fx.conn(t, fx.receipt(t, allSpaces(testNow+86400, authproto.Permission_SyncWrite)))
		st := svc.Inspect(ctx, syncWrite)
		assert.Equal(t, authproto.TokenStatus_TokenInvalid, st.Status)
		assert.False(t, st.Allowed)
		assert.True(t, svc.IsAllow(ctx, syncWrite))
	})
	t.Run("no network id and enforcement do not start", func(t *testing.T) {
		_, err := start(t, "", Config{Enforced: true})
		require.Error(t, err)
	})
}
