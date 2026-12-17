package synctree

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus/mock_syncstatus"
	"github.com/anyproto/any-sync/net/peer"
)

// headsApplied is what the status is told of the heads of a peer applied to a tree.
type headsApplied struct {
	peerId   string
	heads    []string
	allAdded bool
}

// appliedTree is a tree of this side, stored with some changes of the fixture, and what
// its status is told.
type appliedTree struct {
	fx      *loadFixture
	tree    SyncTree
	status  *mock_syncstatus.MockStatusUpdater
	applied []headsApplied
}

// open stores the tree with the first count changes and opens it as an app does.
func (fx *loadFixture) open(count int) *appliedTree {
	fx.storage.putTree(fx.t, fx, count)
	at := &appliedTree{fx: fx, status: mock_syncstatus.NewMockStatusUpdater(gomock.NewController(fx.t))}
	at.status.EXPECT().HeadsReceive(gomock.Any(), fx.treeId, gomock.Any()).AnyTimes()
	at.status.EXPECT().HeadsApply(gomock.Any(), fx.treeId, gomock.Any(), gomock.Any()).AnyTimes().
		Do(func(peerId, _ string, heads []string, allAdded bool) {
			at.applied = append(at.applied, headsApplied{peerId: peerId, heads: heads, allAdded: allAdded})
		})
	deps := fx.getter.deps
	deps.SyncStatus = at.status
	deps.BuildObjectTree = objecttree.BuildObjectTree
	tree, err := BuildSyncTreeOrGetRemote(fx.responsibleCtx(), fx.treeId, deps)
	require.NoError(fx.t, err)
	at.tree = tree
	return at
}

// read asks the peer for what the tree lacks and gives the tree what the peer answers.
func (at *appliedTree) read(peerId string) {
	at.tree.Lock()
	req, err := at.fx.client.CreateFullSyncRequest(peerId, at.tree)
	at.tree.Unlock()
	require.NoError(at.fx.t, err)
	require.NoError(at.fx.t, at.fx.client.SendTreeRequest(context.Background(), req, at.tree.ResponseCollector()))
}

// headUpdate gives the tree the head update of the tree of the peer, with the changes.
func (at *appliedTree) headUpdate(peerId string, from objecttree.ObjectTree, changes ...*treechangeproto.RawTreeChangeWithId) syncdeps.Request {
	from.Lock()
	sent, err := at.fx.client.CreateHeadUpdate(from, "", changes)
	from.Unlock()
	require.NoError(at.fx.t, err)
	msg, err := sent.ProtoMessage()
	require.NoError(at.fx.t, err)
	update := &objectmessages.HeadUpdate{}
	require.NoError(at.fx.t, update.SetProtoMessage(msg))
	req, err := at.tree.HandleHeadUpdate(peer.CtxWithPeerId(context.Background(), peerId), at.status, update)
	require.NoError(at.fx.t, err)
	return req
}

// requireApplied checks that the status was told of heads applied from the peer, each
// time with allAdded, and the last time of the heads.
func (at *appliedTree) requireApplied(peerId string, heads []string, allAdded bool) {
	require.NotEmpty(at.fx.t, at.applied)
	for _, applied := range at.applied {
		assert.Equal(at.fx.t, peerId, applied.peerId)
		assert.Equal(at.fx.t, allAdded, applied.allAdded, applied.heads)
	}
	assert.ElementsMatch(at.fx.t, heads, at.applied[len(at.applied)-1].heads)
}

func TestSyncTree_RefusedPeerHeads(t *testing.T) {
	const node = "node"
	// nodeTree returns the tree of a node with the first change, which the node refused
	// the next ones of
	nodeTree := func(fx *loadFixture) objecttree.ObjectTree {
		tree := newLoadStorage(fx.t).putTree(fx.t, fx, 1)
		fx.serves(node, tree, loadServe{})
		return tree
	}

	t.Run("a read of a tree that has a change the node refused: the node does not have all", func(t *testing.T) {
		fx := newLoadFixture(t, node)
		fx.refuse(node)
		nodeTree(fx)
		at := fx.open(2)

		at.read(node)
		at.requireApplied(node, fx.head(2), false)
		assert.Equal(t, fx.head(2), at.tree.Heads())
	})
	t.Run("a read that gives a change of the node to a tree that has a change the node refused: the node does not have all", func(t *testing.T) {
		fx := newLoadFixture(t, node)
		fx.refuse(node)
		ofNode := fx.addChange(nodeTree(fx), false)
		at := fx.open(2)

		at.read(node)
		heads := []string{fx.changes[1].Id, ofNode.Id}
		at.requireApplied(node, heads, false)
		assert.ElementsMatch(t, heads, at.tree.Heads())
	})
	t.Run("the node gives a change to a tree that has a change the node refused: the node does not have all", func(t *testing.T) {
		fx := newLoadFixture(t, node)
		fx.refuse(node)
		tree := nodeTree(fx)
		ofNode := fx.addChange(tree, false)
		at := fx.open(2)

		req := at.headUpdate(node, tree, ofNode)
		assert.Nil(t, req)
		heads := []string{fx.changes[1].Id, ofNode.Id}
		at.requireApplied(node, heads, false)
		assert.ElementsMatch(t, heads, at.tree.Heads())
	})
	t.Run("the node tells its heads to a tree that has a change the node refused: the node does not have all", func(t *testing.T) {
		fx := newLoadFixture(t, node)
		fx.refuse(node)
		tree := nodeTree(fx)
		at := fx.open(2)

		req := at.headUpdate(node, tree)
		assert.Nil(t, req)
		at.requireApplied(node, fx.head(1), false)
	})
	t.Run("a read that brings the tree to the heads of a node that refuses: the node has all", func(t *testing.T) {
		fx := newLoadFixture(t, node)
		fx.refuse(node)
		fx.has(node, loadServe{count: loadChanges})
		at := fx.open(0)

		at.read(node)
		// a batch for each change
		want := make([]headsApplied, loadChanges)
		for i := range want {
			want[i] = headsApplied{peerId: node, heads: fx.head(i + 1), allAdded: true}
		}
		assert.Equal(t, want, at.applied)
		assert.Equal(t, fx.head(loadChanges), at.tree.Heads())
	})
	t.Run("a node that refuses gives a change to a tree at its heads: the node has all", func(t *testing.T) {
		fx := newLoadFixture(t, node)
		fx.refuse(node)
		tree := nodeTree(fx)
		ofNode := fx.addChange(tree, false)
		at := fx.open(1)

		req := at.headUpdate(node, tree, ofNode)
		assert.Nil(t, req)
		at.requireApplied(node, []string{ofNode.Id}, true)
	})
	t.Run("a node that refuses gives its two heads in a batch each: the node has all when it tells its heads", func(t *testing.T) {
		fx := newLoadFixture(t, node)
		fx.refuse(node)
		tree := nodeTree(fx)
		other := newLoadStorage(t).putTree(t, fx, 1)
		first, second := fx.addChange(tree, false), fx.addChange(other, false)
		heads := []string{first.Id, second.Id}
		tree.Lock()
		_, err := tree.AddRawChanges(context.Background(), objecttree.RawChangesPayload{
			NewHeads:   heads,
			RawChanges: []*treechangeproto.RawTreeChangeWithId{second},
		})
		tree.Unlock()
		require.NoError(t, err)
		at := fx.open(1)

		at.read(node)
		require.ElementsMatch(t, heads, at.tree.Heads())
		// the last batch has one of the two heads
		last := at.applied[len(at.applied)-1]
		assert.ElementsMatch(t, heads, last.heads)
		assert.False(t, last.allAdded)

		at.applied = nil
		assert.Nil(t, at.headUpdate(node, tree))
		at.requireApplied(node, heads, true)
	})
	for name, refuse := range map[string]func(fx *loadFixture){
		"a node that takes writes": func(fx *loadFixture) { fx.refuse() },
		"no push gate":             func(fx *loadFixture) {},
	} {
		t.Run(name+": a read of a tree that has a change the node lacks tells that the node has all", func(t *testing.T) {
			fx := newLoadFixture(t, node)
			refuse(fx)
			nodeTree(fx)
			at := fx.open(2)

			at.read(node)
			at.requireApplied(node, fx.head(2), true)
		})
		t.Run(name+": a change of the node given to a tree that has a change the node lacks tells that the node has all", func(t *testing.T) {
			fx := newLoadFixture(t, node)
			refuse(fx)
			tree := nodeTree(fx)
			ofNode := fx.addChange(tree, false)
			at := fx.open(2)

			at.headUpdate(node, tree, ofNode)
			at.requireApplied(node, []string{fx.changes[1].Id, ofNode.Id}, true)
		})
	}
}
