package authclient

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/net/rpc/rpctest/multiconntest"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
)

type nodeConfig struct {
	conf auth.Config
}

func (c *nodeConfig) Init(*app.App) error  { return nil }
func (c *nodeConfig) Name() string         { return "config" }
func (c *nodeConfig) GetAuth() auth.Config { return c.conf }

// nodeFx is a node of the network: the auth service of a node behind a dRPC server.
type nodeFx struct {
	auth auth.AuthService
	ts   *rpctest.TestServer
	// clientSide and nodeSide are the two ends of the connection of the client
	clientSide peer.Peer
	nodeSide   peer.Peer
}

// newNode starts a node of the network with the id and connects the client to it as the peer.
func newNode(t *testing.T, fx *fixture, peerId, networkId string, enforced bool) *nodeFx {
	n := &nodeFx{auth: auth.New(), ts: rpctest.NewTestServer()}
	a := new(app.App)
	a.Register(&nodeConfig{conf: auth.Config{Enforced: enforced}}).
		Register(newFakeNodeConf(networkId)).
		Register(n.ts).
		Register(n.auth)
	require.NoError(t, a.Start(ctx))

	identity, err := fx.account.SignKey.GetPublic().Marshall()
	require.NoError(t, err)
	// what the secure service puts into the contexts of the two ends
	atNode := peer.CtxWithProtoVersion(peer.CtxWithIdentity(peer.CtxWithPeerId(ctx, fx.account.PeerId), identity), secureservice.ProtoVersion)
	atClient := peer.CtxWithProtoVersion(peer.CtxWithHeaderProvider(peer.CtxWithPeerId(ctx, peerId), fx.client), secureservice.ProtoVersion)
	mcNode, mcClient := multiconntest.MultiConnPair(atNode, atClient)
	n.nodeSide, err = peer.NewPeer(mcNode, n.ts)
	require.NoError(t, err)
	n.clientSide, err = peer.NewPeer(mcClient, rpctest.NewTestServer())
	require.NoError(t, err)
	fx.pool.connect(peerId, n.clientSide)
	t.Cleanup(func() {
		_ = n.clientSide.Close()
		_ = n.nodeSide.Close()
		require.NoError(t, a.Close(ctx))
	})
	return n
}

// verdict is what the node makes of a write of the client.
func (n *nodeFx) verdict(spaceId string, perm authproto.Permission) auth.State {
	return n.auth.Inspect(n.nodeSide.Context(), auth.Action{SpaceId: spaceId, Perm: perm})
}

// newNodeFixture is a fixture on the clock of the nodes, which is the real one.
func newNodeFixture(t *testing.T) *fixture {
	return newFixture(t, fixtureParams{now: time.Now()})
}

func TestClient_PresentsToConnectedNodes(t *testing.T) {
	fx := newNodeFixture(t)
	node := newNode(t, fx, treePeer, fx.networkId, true)
	day := fx.clock.Now().Add(24 * time.Hour)
	syncWrite, fileWrite := authproto.Permission_SyncWrite, authproto.Permission_FileWrite

	require.Equal(t, authproto.TokenStatus_TokenMissing, node.verdict(testSpace, syncWrite).Status)

	fx.grant(t, true, allSpaces(day, syncWrite))
	fx.stepAfter(0)
	st := node.verdict(testSpace, syncWrite)
	assert.Equal(t, authproto.TokenStatus_TokenValid, st.Status, "the node has the receipt without a request of the app")
	assert.True(t, st.Allowed)
	assert.False(t, node.verdict(testSpace, fileWrite).Allowed)
	fx.mu.Lock()
	assert.Empty(t, fx.plan.pushes, "nodes without a connection get it with their handshake")
	fx.mu.Unlock()

	t.Run("a renewed receipt follows", func(t *testing.T) {
		fx.grant(t, true, allSpaces(day, syncWrite, fileWrite))
		fx.Refresh()
		fx.stepAfter(0)
		assert.True(t, node.verdict(testSpace, fileWrite).Allowed)
	})
	t.Run("the same receipt is presented once", func(t *testing.T) {
		fx.Refresh()
		fx.stepAfter(0)
		fx.mu.Lock()
		assert.True(t, fx.plan.checkAt.IsZero())
		fx.mu.Unlock()
	})
}

func TestClient_WriteDenied(t *testing.T) {
	syncWrite := authproto.Permission_SyncWrite

	t.Run("a refusal the node confirms", func(t *testing.T) {
		fx := newNodeFixture(t)
		node := newNode(t, fx, treePeer, fx.networkId, true)
		// the coordinator does not say enforced yet and this node enforces already
		fx.grant(t, false)
		fx.stepAfter(0)
		require.True(t, fx.canSync(testSpace))
		var changes int
		fx.Observe(func(State) { changes++ })

		for _, peerId := range []string{"somePeer", coordinatorPeer, consensusPeer} {
			fx.WriteDenied(peerId, syncWrite, testSpace)
		}
		fx.mu.Lock()
		assert.Empty(t, fx.plan.suspects, "only sync and file nodes are heard")
		fx.mu.Unlock()

		fx.WriteDenied(treePeer, syncWrite, testSpace)
		assert.True(t, fx.canSync(testSpace), "a signal alone is no answer")
		assert.Equal(t, denialRecheck, fx.stepAfter(0), "the node is asked again in a while")
		assert.False(t, fx.canSync(testSpace))
		assert.True(t, fx.canSync("otherSpace"), "the answer is for that write")
		assert.False(t, fx.Refused(syncWrite, testSpace), "the coordinator has refused nothing")
		assert.True(t, fx.CanWrite(authproto.Permission_FileWrite, testSpace))
		assert.Equal(t, 1, changes)

		fx.WriteDenied(treePeer, syncWrite, testSpace)
		fx.mu.Lock()
		assert.Empty(t, fx.plan.suspects, "a refusal that is known is not asked about on every signal")
		fx.mu.Unlock()

		t.Run("a receipt with the grant ends it", func(t *testing.T) {
			fx.grant(t, false, allSpaces(fx.clock.Now().Add(24*time.Hour), syncWrite))
			fx.Refresh()
			fx.stepAfter(0)
			assert.True(t, fx.canSync(testSpace))
			assert.True(t, node.verdict(testSpace, syncWrite).Allowed)
			assert.Equal(t, 2, changes, "the receipt ends the refusal")
		})
	})
	t.Run("a grant that reaches the node another way ends it at the next question", func(t *testing.T) {
		fx := newNodeFixture(t)
		node := newNode(t, fx, treePeer, fx.networkId, true)
		fx.grant(t, false)
		fx.stepAfter(0)
		fx.WriteDenied(treePeer, syncWrite, testSpace)
		fx.stepAfter(0)
		require.False(t, fx.canSync(testSpace))

		// another device of the account presents a receipt with the grant
		now := time.Now()
		granted := fx.issue(t, now, now.Add(24*time.Hour), allSpaces(now.Add(24*time.Hour), syncWrite))
		identity, err := fx.account.SignKey.GetPublic().Marshall()
		require.NoError(t, err)
		device := peer.CtxWithHeaders(peer.CtxWithIdentity(peer.CtxWithPeerId(ctx, "otherDevice"), identity), map[string][]byte{auth.HeaderSyncReceipt: granted})
		require.True(t, node.auth.IsAllow(device, auth.Action{SpaceId: testSpace, Perm: syncWrite}))

		fx.stepAfter(denialRecheck - time.Second)
		assert.False(t, fx.canSync(testSpace), "not asked before its time")
		fx.stepAfter(time.Second)
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("a node that does not enforce refuses nothing", func(t *testing.T) {
		fx := newNodeFixture(t)
		newNode(t, fx, treePeer, fx.networkId, false)
		fx.grant(t, false)
		fx.stepAfter(0)
		fx.WriteDenied(treePeer, syncWrite, testSpace)
		fx.stepAfter(0)
		assert.True(t, fx.canSync(testSpace))
		fx.mu.Lock()
		assert.Empty(t, fx.plan.suspects)
		assert.True(t, fx.plan.checkAt.IsZero())
		fx.mu.Unlock()
	})
	t.Run("a node that does not answer is asked a few times", func(t *testing.T) {
		fx := newNodeFixture(t)
		fx.grant(t, false)
		fx.stepAfter(0)
		silent := &stubPeer{}
		silent.sent.Store(math.MaxUint64)
		fx.pool.connect(treePeer, silent)

		fx.WriteDenied(treePeer, syncWrite, testSpace)
		for range checkAttempts - 1 {
			assert.Equal(t, checkRetry, fx.stepAfter(0))
			fx.clock.add(checkRetry)
		}
		assert.Greater(t, fx.stepAfter(0), time.Hour, "then the signal is dropped")
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("a refusal of a node that has left the configuration ends", func(t *testing.T) {
		fx := newNodeFixture(t)
		newNode(t, fx, treePeer, fx.networkId, true)
		fx.grant(t, false)
		fx.stepAfter(0)
		fx.WriteDenied(treePeer, syncWrite, testSpace)
		fx.stepAfter(0)
		require.False(t, fx.canSync(testSpace))

		// its connection stays open, and it gets no receipt any more
		fx.nodeConf.conf.Nodes = slices.DeleteFunc(fx.nodeConf.conf.Nodes, func(n nodeconf.Node) bool { return n.PeerId == treePeer })
		fx.stepAfter(denialRecheck)
		assert.True(t, fx.canSync(testSpace))
		fx.mu.Lock()
		assert.True(t, fx.plan.checkAt.IsZero(), "nothing is left to ask")
		fx.mu.Unlock()
	})
	t.Run("the pool is given the time of a question", func(t *testing.T) {
		fx := newNodeFixture(t)
		newNode(t, fx, treePeer, fx.networkId, true)
		fx.grant(t, true)
		fx.stepAfter(0)
		fx.WriteDenied(treePeer, syncWrite, testSpace)
		fx.stepAfter(0)
		fx.pool.mu.Lock()
		defer fx.pool.mu.Unlock()
		assert.Greater(t, fx.pool.pickLimit, checkTimeout/2)
		assert.LessOrEqual(t, fx.pool.pickLimit, checkTimeout)
	})
	t.Run("a node without a connection has refused nothing", func(t *testing.T) {
		fx := newNodeFixture(t)
		fx.grant(t, false)
		fx.stepAfter(0)
		fx.WriteDenied(treePeer, syncWrite, testSpace)
		assert.Greater(t, fx.stepAfter(0), time.Hour)
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("a refusal of a write the receipt covers fetches a new receipt", func(t *testing.T) {
		fx := newNodeFixture(t)
		// a node that verifies with another key takes no receipt of this network
		otherKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		newNode(t, fx, treePeer, otherKey.GetPublic().Network(), true)
		fx.grant(t, true, allSpaces(fx.clock.Now().Add(24*time.Hour), syncWrite))
		fx.stepAfter(0)
		require.True(t, fx.canSync(testSpace))
		require.Equal(t, 1, fx.source.called())

		fx.WriteDenied(treePeer, syncWrite, testSpace)
		fx.stepAfter(refetchPause)
		assert.False(t, fx.canSync(testSpace))
		assert.False(t, fx.Refused(syncWrite, testSpace), "the receipt covers the write: the node is behind, or wrong")
		assert.Equal(t, 2, fx.source.called(), "one of the two is behind")
		// and not on every question
		fx.stepAfter(denialRecheck)
		fx.stepAfter(denialRecheck)
		assert.LessOrEqual(t, fx.source.called(), 4)
	})
}

func TestClient_RefusalRounds(t *testing.T) {
	syncWrite := authproto.Permission_SyncWrite

	t.Run("a refusal signalled during a round is asked about at once", func(t *testing.T) {
		fx := newNodeFixture(t)
		newNode(t, fx, treePeer, fx.networkId, true)
		fx.grant(t, false)
		fx.stepAfter(0)

		var once bool
		fx.pool.onPick = func() {
			if !once {
				once = true
				fx.WriteDenied(treePeer, syncWrite, "space2")
			}
		}
		fx.WriteDenied(treePeer, syncWrite, testSpace)
		assert.Equal(t, denialRecheck, fx.stepAfter(0))
		assert.False(t, fx.canSync(testSpace))
		assert.False(t, fx.canSync("space2"))
	})
	t.Run("a node that gives no answer is asked once a round", func(t *testing.T) {
		fx := newNodeFixture(t)
		fx.grant(t, false)
		fx.stepAfter(0)
		silent := &stubPeer{}
		silent.sent.Store(math.MaxUint64)
		fx.pool.connect(treePeer, silent)
		picked := fx.pool.picked(treePeer)

		for _, spaceId := range []string{"a", "b", "c", "d"} {
			fx.WriteDenied(treePeer, syncWrite, spaceId)
		}
		assert.Equal(t, checkRetry, fx.stepAfter(0))
		assert.Equal(t, picked+1, fx.pool.picked(treePeer))
	})
	t.Run("a node that lets a write without a space through is not asked about spaces", func(t *testing.T) {
		fx := newNodeFixture(t)
		open := &stubPeer{resp: &authproto.CheckAuthResponse{Enforced: true, Allowed: true}}
		open.sent.Store(math.MaxUint64)
		fx.pool.connect(treePeer, open)
		fx.grant(t, true, allSpaces(fx.clock.Now().Add(24*time.Hour), syncWrite))
		for _, spaceId := range []string{"a", "b", "c"} {
			fx.WriteDenied(treePeer, syncWrite, spaceId)
		}
		fx.WriteDenied(treePeer, authproto.Permission_FileWrite, "a")
		fx.stepAfter(0)
		assert.Equal(t, int32(2), open.calls.Load(), "the receipt and the other permission")
		fx.mu.Lock()
		assert.Empty(t, fx.plan.suspects)
		fx.mu.Unlock()
	})
	t.Run("a node that is gone has refused nothing", func(t *testing.T) {
		fx := newNodeFixture(t)
		node := newNode(t, fx, treePeer, fx.networkId, true)
		fx.grant(t, false)
		fx.stepAfter(0)
		fx.WriteDenied(treePeer, syncWrite, testSpace)
		fx.stepAfter(0)
		require.False(t, fx.canSync(testSpace))

		require.NoError(t, node.clientSide.Close())
		fx.stepAfter(denialRecheck)
		assert.True(t, fx.canSync(testSpace))
	})
	t.Run("the refusals the client tracks are bounded", func(t *testing.T) {
		fx := newNodeFixture(t)
		fx.grant(t, false)
		fx.stepAfter(0)
		for i := range maxRefusals + 10 {
			fx.WriteDenied(treePeer, syncWrite, strconv.Itoa(i))
		}
		fx.mu.Lock()
		assert.Len(t, fx.plan.suspects, maxRefusals)
		fx.mu.Unlock()
	})
}

// A connected node that has not got the receipt is tried until it has.
func TestClient_PresentsUntilDelivered(t *testing.T) {
	fx := newNodeFixture(t)
	behind := &stubPeer{resp: &authproto.CheckAuthResponse{Enforced: true}}
	fx.pool.connect(treePeer, behind)

	fx.grant(t, true, allSpaces(fx.clock.Now().Add(24*time.Hour), authproto.Permission_SyncWrite))
	for round := range 5 {
		assert.Equal(t, checkRetry, fx.stepAfter(0), round)
		fx.clock.add(checkRetry)
		assert.Equal(t, int32(round+1), behind.calls.Load())
	}
	assert.True(t, fx.canSync(testSpace))

	behind.sent.Store(1)
	assert.Greater(t, fx.stepAfter(0), time.Hour)
	fx.mu.Lock()
	assert.Empty(t, fx.plan.pushes)
	fx.mu.Unlock()
}

// The answer of a node that has not got the current receipt is about the receipt before.
func TestClient_AnswerBeforeTheReceiptIsNoAnswer(t *testing.T) {
	fx := newNodeFixture(t)
	behind := &stubPeer{resp: &authproto.CheckAuthResponse{Enforced: true}}
	fx.pool.connect(treePeer, behind)
	fx.grant(t, true, allSpaces(fx.clock.Now().Add(24*time.Hour), authproto.Permission_SyncWrite))
	fx.stepAfter(0)

	fx.WriteDenied(treePeer, authproto.Permission_SyncWrite, testSpace)
	for range checkAttempts {
		fx.stepAfter(checkRetry)
		assert.True(t, fx.canSync(testSpace))
	}
	fx.mu.Lock()
	assert.Empty(t, fx.plan.suspects, "the signal is dropped")
	fx.mu.Unlock()

	// with the receipt its answer counts
	behind.sent.Store(1)
	fx.WriteDenied(treePeer, authproto.Permission_SyncWrite, testSpace)
	fx.stepAfter(0)
	assert.False(t, fx.canSync(testSpace))
}

// A refusal is older than a receipt that comes after it.
func TestClient_RefusalsAndNewReceipts(t *testing.T) {
	syncWrite, fileWrite := authproto.Permission_SyncWrite, authproto.Permission_FileWrite
	// refused has a write the node refuses; the node then stops answering
	refused := func(t *testing.T) *fixture {
		fx := newNodeFixture(t)
		newNode(t, fx, treePeer, fx.networkId, true)
		fx.grant(t, false)
		fx.stepAfter(0)
		fx.WriteDenied(treePeer, syncWrite, testSpace)
		fx.stepAfter(0)
		require.False(t, fx.canSync(testSpace))
		silent := &stubPeer{}
		silent.sent.Store(math.MaxUint64)
		fx.pool.connect(treePeer, silent)
		return fx
	}
	day := time.Now().Add(24 * time.Hour)

	t.Run("a receipt that covers the write ends it before the node answers", func(t *testing.T) {
		fx := refused(t)
		var seen []bool
		fx.Observe(func(State) { seen = append(seen, fx.canSync(testSpace)) })
		fx.grant(t, false, allSpaces(day, syncWrite))
		fx.Refresh()
		fx.stepAfter(0)
		assert.True(t, fx.canSync(testSpace))
		assert.Equal(t, []bool{true}, seen, "the observers never see the refusal next to the receipt")
	})
	t.Run("one the receipt does not cover stays and is asked about at once", func(t *testing.T) {
		fx := refused(t)
		silent, err := fx.pool.Pick(ctx, treePeer)
		require.NoError(t, err)
		calls := silent.(*stubPeer).calls.Load()
		fx.grant(t, false, allSpaces(day, fileWrite))
		fx.Refresh()
		assert.Equal(t, checkRetry, fx.stepAfter(0))
		assert.False(t, fx.canSync(testSpace))
		assert.Equal(t, calls+1, silent.(*stubPeer).calls.Load())
	})
	t.Run("no receipt at all ends every one", func(t *testing.T) {
		fx := refused(t)
		fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{}, nil)
		fx.Refresh()
		fx.stepAfter(0)
		assert.True(t, fx.canSync(testSpace))
	})
}

func TestClient_FetchErrorIsNoRefusal(t *testing.T) {
	fx := newNodeFixture(t)
	newNode(t, fx, treePeer, fx.networkId, true)
	fx.grant(t, true, allSpaces(fx.clock.Now().Add(24*time.Hour), authproto.Permission_SyncWrite))
	fx.stepAfter(0)
	fx.source.answer(&coordinatorproto.GetSyncReceiptResponse{}, errors.New("no connection"))
	fx.Refresh()
	fx.stepAfter(0)
	assert.True(t, fx.canSync(testSpace))
}
