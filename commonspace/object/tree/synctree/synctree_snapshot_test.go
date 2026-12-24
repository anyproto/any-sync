package synctree

import (
	"context"
	"slices"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus/mock_syncstatus"
)

// openStored opens the tree the storage of the fixture already has.
func openStored(fx *loadFixture) *appliedTree {
	at := &appliedTree{fx: fx, status: mock_syncstatus.NewMockStatusUpdater(gomock.NewController(fx.t))}
	at.status.EXPECT().HeadsChange(gomock.Any(), gomock.Any()).AnyTimes()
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

// An unattached row with a normal order id at or above a later snapshot must not be
// trusted as applied, so a peer holding the missing parent can repair the tree.
func TestSyncTree_OrderedOrphanIsRepaired(t *testing.T) {
	const node = "node"
	ctx := context.Background()
	fx := newLoadFixture(t, node)
	coll, err := fx.storage.store.Collection(ctx, objecttree.CollName)
	require.NoError(t, err)
	require.NoError(t, coll.EnsureIndex(ctx, anystore.IndexInfo{
		Fields: []string{objecttree.TreeKey, objecttree.OrderKey},
		Unique: true,
	}))

	nodeTree := newLoadStorage(t).putTree(t, fx, 1)
	fx.nextSize = 100
	parent := fx.addChange(nodeTree, false)
	fx.nextSize = 100
	orphan := fx.addChange(nodeTree, false)
	fx.serves(node, nodeTree, loadServe{})

	local := fx.storage.putTree(t, fx, 1)
	row, err := nodeTree.Storage().Get(ctx, orphan.Id)
	require.NoError(t, err)
	require.NotEmpty(t, row.OrderId)
	row.RawChange = slices.Clone(orphan.RawChange)
	require.NoError(t, local.Storage().AddAll(ctx, []objecttree.StorageChange{row}, []string{orphan.Id}, fx.treeId))

	at := openStored(fx)
	fx.nextSize = 100
	snap := fx.addChange(at.tree, true)
	require.Equal(t, snap.Id, at.tree.Root().Id)
	require.False(t, at.tree.HasChanges(orphan.Id))

	req := at.headUpdate(node, nodeTree)
	require.NotNil(t, req, "the parent is missing: the node must be asked")
	require.NoError(t, fx.client.SendTreeRequest(ctx, req, at.tree.ResponseCollector()))
	at.tree.Lock()
	defer at.tree.Unlock()
	assert.True(t, at.tree.HasChanges(parent.Id, orphan.Id))
}

// A writable node that missed our snapshot and sends its old head must not be noted
// as having our head, and must learn that it is behind.
func TestSyncTree_NodeBelowSnapshotLearnsItIsBehind(t *testing.T) {
	const node = "node"
	for name, withChange := range map[string]bool{"heads only": false, "with the old change": true} {
		t.Run(name, func(t *testing.T) {
			fx := newLoadFixture(t, node)
			nodeTree := newLoadStorage(t).putTree(t, fx, 1)
			fx.storage.putTree(t, fx, 1)
			at := openStored(fx)
			ours := fx.addChange(at.tree, true)

			var changes []*treechangeproto.RawTreeChangeWithId
			if withChange {
				changes = fx.changes[:1]
			}
			req := at.headUpdate(node, nodeTree, changes...)
			for _, applied := range at.applied {
				assert.False(t, applied.allAdded, "the node lacks %s", ours.Id)
			}
			require.NotNil(t, req, "the node must be asked")

			msg, err := req.Proto()
			require.NoError(t, err)
			incoming := objectmessages.NewByteRequest("us", loadSpaceId, fx.treeId, msg.(*spacesyncproto.ObjectSyncMessage).Payload)
			nodeHandler := &syncHandler{tree: &syncTree{ObjectTree: nodeTree}, syncClient: fx.client, spaceId: loadSpaceId}
			back, err := nodeHandler.HandleStreamRequest(context.Background(), incoming, noQueueSize{}, func(proto.Message) error { return nil })
			require.NoError(t, err)
			assert.NotNil(t, back, "the node must ask back")
		})
	}
}

func TestSyncHandler_HandleStreamRequest_EqualHeadsSkipsLoader(t *testing.T) {
	const peerId = "peer-1"
	fx := newLoadFixture(t, peerId)
	at := fx.open(2)
	at.status.EXPECT().HeadsChange(fx.treeId, gomock.Any()).AnyTimes()
	_ = fx.addChange(at.tree, true)
	_ = fx.addChange(at.tree, false)

	forbidResponseProducer(t)

	at.tree.Lock()
	wantHeads := slices.Clone(at.tree.Heads())
	wantSnapPath, err := at.tree.SnapshotPath()
	require.NoError(t, err)
	wantRoot := at.tree.Header()
	at.tree.Unlock()

	wrapped := treechangeproto.WrapFullRequest(&treechangeproto.TreeFullSyncRequest{
		Heads:        wantHeads,
		SnapshotPath: wantSnapPath,
	}, nil)
	marshaled, err := wrapped.MarshalVT()
	require.NoError(t, err)
	reqMsg := objectmessages.NewByteRequest(peerId, loadSpaceId, fx.treeId, marshaled)

	var sent []*spacesyncproto.ObjectSyncMessage
	returnReq, err := at.tree.HandleStreamRequest(context.Background(), reqMsg, testUpdater{}, func(resp proto.Message) error {
		msg, ok := resp.(*spacesyncproto.ObjectSyncMessage)
		require.True(t, ok)
		sent = append(sent, msg)
		return nil
	})
	require.NoError(t, err)
	assert.Nil(t, returnReq)
	require.Len(t, sent, 1)

	treeMsg := &treechangeproto.TreeSyncMessage{}
	require.NoError(t, treeMsg.UnmarshalVT(sent[0].Payload))
	fullResp := treeMsg.GetContent().GetFullSyncResponse()
	require.NotNil(t, fullResp)
	assert.Equal(t, wantHeads, fullResp.Heads)
	assert.Equal(t, wantSnapPath, fullResp.SnapshotPath)
	assert.Empty(t, fullResp.Changes)
	require.NotNil(t, treeMsg.RootChange)
	assert.Equal(t, wantRoot.Id, treeMsg.RootChange.Id)
}

func regressionOrderIndex(t *testing.T, s *loadStorage) {
	coll, err := s.store.Collection(context.Background(), objecttree.CollName)
	require.NoError(t, err)
	require.NoError(t, coll.EnsureIndex(context.Background(), anystore.IndexInfo{
		Fields: []string{objecttree.TreeKey, objecttree.OrderKey},
		Unique: true,
	}))
}

func regressionRow(t *testing.T, tr objecttree.ObjectTree, ch *treechangeproto.RawTreeChangeWithId) objecttree.StorageChange {
	row, err := tr.Storage().Get(context.Background(), ch.Id)
	require.NoError(t, err)
	row.RawChange = slices.Clone(ch.RawChange)
	return row
}

// When a change is missing its parent below the loaded snapshot, the peer holding the parent must
// still be asked so the tree repairs.
func TestSyncTree_OrphanBelowSnapshotIsRepaired(t *testing.T) {
	const node = "node"
	ctx := context.Background()
	for name, refuses := range map[string]bool{"node accepts writes": false, "node refuses writes": true} {
		t.Run(name, func(t *testing.T) {
			fx := newLoadFixture(t, node)
			if refuses {
				fx.refuse(node)
			}
			regressionOrderIndex(t, fx.storage)
			nodeTree := newLoadStorage(t).putTree(t, fx, 1)
			fx.nextSize = 100
			parent := fx.addChange(nodeTree, false)
			fx.nextSize = 100
			orphan := fx.addChange(nodeTree, false)
			fx.serves(node, nodeTree, loadServe{})

			// a tree with all changes gives the orders that this side stored
			full := newLoadStorage(t).putTree(t, fx, 1)
			full.Lock()
			_, err := full.AddRawChanges(ctx, objecttree.RawChangesPayload{
				NewHeads:   []string{orphan.Id},
				RawChanges: []*treechangeproto.RawTreeChangeWithId{parent, orphan},
			})
			full.Unlock()
			require.NoError(t, err)
			fx.nextSize = 100
			snap := fx.addChange(full, true)
			rows := []objecttree.StorageChange{regressionRow(t, full, orphan), regressionRow(t, full, snap)}
			require.Less(t, rows[0].OrderId, rows[1].OrderId)
			local := fx.storage.putTree(t, fx, 1)
			require.NoError(t, local.Storage().AddAll(ctx, rows, []string{snap.Id}, snap.Id))

			at := openStored(fx)
			require.Equal(t, []string{snap.Id}, at.tree.Heads())
			req := at.headUpdate(node, nodeTree)
			require.NotNil(t, req, "the parent is missing: the node must be asked")
			require.NoError(t, fx.client.SendTreeRequest(ctx, req, at.tree.ResponseCollector()))
			has, err := at.tree.Storage().Has(ctx, parent.Id)
			require.NoError(t, err)
			assert.True(t, has, "the node sent the missing parent")
		})
	}
}

// A peer that asks back whenever heads differ must not enter an endless request loop when this
// side stores an unattached change on the loaded snapshot.
func TestSyncTree_StoredOrphanDoesNotLoopWithOldPeer(t *testing.T) {
	const old = "old"
	ctx := context.Background()
	fx := newLoadFixture(t, old)
	regressionOrderIndex(t, fx.storage)
	oldTree := newLoadStorage(t).putTree(t, fx, 1)
	fx.nextSize = 100
	snap := fx.addChange(oldTree, true)
	fx.nextSize = 100
	fx.addChange(oldTree, false)
	fx.nextSize = 100
	orphan := fx.addChange(oldTree, false)

	local := fx.storage.putTree(t, fx, 1)
	local.Lock()
	_, err := local.AddRawChanges(ctx, objecttree.RawChangesPayload{
		NewHeads:   []string{snap.Id},
		RawChanges: []*treechangeproto.RawTreeChangeWithId{snap},
	})
	local.Unlock()
	require.NoError(t, err)
	require.NoError(t, local.Storage().AddAll(ctx, []objecttree.StorageChange{regressionRow(t, oldTree, orphan)}, []string{orphan.Id}, snap.Id))
	at := openStored(fx)
	require.Equal(t, []string{snap.Id}, at.tree.Heads())

	oldHandler := &syncHandler{tree: &syncTree{ObjectTree: oldTree}, syncClient: fx.client, spaceId: loadSpaceId}
	incoming := func(req syncdeps.Request, from string) *objectmessages.Request {
		msg, err := req.(*objectmessages.Request).Proto()
		require.NoError(t, err)
		return objectmessages.NewByteRequest(from, loadSpaceId, fx.treeId, msg.(*spacesyncproto.ObjectSyncMessage).Payload)
	}
	const limit = 5
	rounds := 0
	for ; rounds < limit; rounds++ {
		oldTree.Lock()
		req, err := fx.client.CreateFullSyncRequest("us", oldTree)
		oldTree.Unlock()
		require.NoError(t, err)
		back, err := at.tree.HandleStreamRequest(ctx, incoming(req, old), noQueueSize{}, func(proto.Message) error { return nil })
		require.NoError(t, err)
		if back == nil {
			break
		}
		_, err = oldHandler.HandleStreamRequest(ctx, incoming(back, "us"), noQueueSize{}, func(msg proto.Message) error {
			resp := &response.Response{}
			if err := resp.SetProtoMessage(msg.(*spacesyncproto.ObjectSyncMessage)); err != nil {
				return err
			}
			// the add can fail: the peer asks again in any case
			_ = at.tree.HandleResponse(ctx, old, fx.treeId, resp)
			return nil
		})
		require.NoError(t, err)
	}
	assert.Less(t, rounds, limit, "the requests do not end")
}

func TestSyncTree_OldChangeBelowSnapshot(t *testing.T) {
	ctx := context.Background()
	fx := newLoadFixture(t, "node")
	fx.getter.deps.OnClose = func(string) {}
	fx.storage.putTree(t, fx, 1)
	at := openStored(fx)
	snap := fx.addChange(at.tree, true)
	payload := objecttree.RawChangesPayload{NewHeads: fx.head(1), RawChanges: fx.changes[:1]}

	at.tree.Lock()
	res, err := at.tree.AddRawChangesFromPeer(ctx, "node", payload)
	require.NoError(t, err)
	res.OldHeads[0] = "changed by the caller"
	assert.Equal(t, []string{snap.Id}, slices.Clone(at.tree.Heads()), "the result must not share the heads of the tree")
	res.OldHeads[0] = snap.Id
	at.tree.Unlock()

	require.NoError(t, at.tree.Close())
	at.tree.Lock()
	defer at.tree.Unlock()
	_, err = at.tree.AddRawChangesFromPeer(ctx, "node", payload)
	require.ErrorIs(t, err, ErrSyncTreeClosed)
}
