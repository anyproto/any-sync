package synctree

import (
	"context"
	"errors"
	"slices"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps/mock_syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus/mock_syncstatus"
	"github.com/anyproto/any-sync/net/peer"
)

func TestSyncHandler_HasHeadsBelowSnapshot(t *testing.T) {
	const peerId, objectId, spaceId = "peerId", "objectId", "spaceId"
	peerCtx := peer.CtxWithPeerId(ctx, peerId)
	rootRaw := &treechangeproto.RawTreeChangeWithId{RawChange: []byte("root"), Id: objectId}

	makeEmptyUpdate := func(t *testing.T, heads []string) *objectmessages.HeadUpdate {
		t.Helper()
		marshaled, err := treechangeproto.WrapHeadUpdate(&treechangeproto.TreeHeadUpdate{
			Heads:        heads,
			SnapshotPath: []string{objectId},
		}, rootRaw).MarshalVT()
		require.NoError(t, err)
		return &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta:  objectmessages.ObjectMeta{PeerId: peerId, ObjectId: objectId, SpaceId: spaceId},
		}
	}

	setRefusingPeer := func(fx *syncHandlerFixture) {
		gate := mock_syncdeps.NewMockPushGate(fx.ctrl)
		gate.EXPECT().AllowPush(peerId, spaceId).Return(false)
		fx.syncHandler.refusals = refusals{gate: gate, spaceId: spaceId}
	}

	t.Run("writable peer with head below snapshot sends full sync request and reports not all added", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"oldHead"}
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{"curHead"})
		fx.tree.EXPECT().HasChanges("oldHead").Return(false)
		fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, heads)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, heads, false)
		returnReq := &objectmessages.Request{Bytes: []byte("ask")}
		fx.client.EXPECT().CreateFullSyncRequest(peerId, fx.tree).Return(returnReq, nil)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, makeEmptyUpdate(t, heads))
		require.NoError(t, err)
		assert.Equal(t, returnReq, req)
	})

	t.Run("refusing peer with head below snapshot found in storage sends no request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		setRefusingPeer(fx)
		heads := []string{"oldHead"}
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{"curHead"})
		fx.tree.EXPECT().HasChanges("oldHead").Return(false).Times(2)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId", OrderId: "2"})
		fx.tree.EXPECT().Id().Return(objectId)
		fx.tree.EXPECT().Storage().Return(storage)
		storage.EXPECT().Has(gomock.Any(), "oldHead").Return(true, nil)
		storage.EXPECT().Get(gomock.Any(), "oldHead").Return(objecttree.StorageChange{OrderId: "1"}, nil)
		fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, heads)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, heads, false)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, makeEmptyUpdate(t, heads))
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	t.Run("refusing peer with multiple heads split across loaded tree and storage sends no request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		setRefusingPeer(fx)
		heads := []string{"inTreeHead", "belowSnapHead"}
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{"curHead"})
		fx.tree.EXPECT().HasChanges("inTreeHead", "belowSnapHead").Return(false)
		fx.tree.EXPECT().HasChanges("inTreeHead").Return(true)
		fx.tree.EXPECT().HasChanges("belowSnapHead").Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId", OrderId: "2"})
		fx.tree.EXPECT().Id().Return(objectId)
		fx.tree.EXPECT().Storage().Return(storage)
		storage.EXPECT().Has(gomock.Any(), "belowSnapHead").Return(true, nil)
		storage.EXPECT().Get(gomock.Any(), "belowSnapHead").Return(objecttree.StorageChange{OrderId: "1"}, nil)
		fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, heads)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, heads, false)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, makeEmptyUpdate(t, heads))
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	t.Run("tree loaded from genesis root does not trust storage for unattached head", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		setRefusingPeer(fx)
		heads := []string{"orphanHead"}
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{"curHead"})
		fx.tree.EXPECT().HasChanges("orphanHead").Return(false).Times(2)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: objectId})
		fx.tree.EXPECT().Id().Return(objectId)
		fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, heads)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, heads, false)
		returnReq := &objectmessages.Request{Bytes: []byte("ask")}
		fx.client.EXPECT().CreateFullSyncRequest(peerId, fx.tree).Return(returnReq, nil)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, makeEmptyUpdate(t, heads))
		require.NoError(t, err)
		assert.Equal(t, returnReq, req)
	})

	t.Run("storage lookup error sends full sync request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		setRefusingPeer(fx)
		heads := []string{"oldHead"}
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{"curHead"})
		fx.tree.EXPECT().HasChanges("oldHead").Return(false).Times(2)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId", OrderId: "2"})
		fx.tree.EXPECT().Id().Return(objectId)
		fx.tree.EXPECT().Storage().Return(storage)
		storage.EXPECT().Has(gomock.Any(), "oldHead").Return(false, errors.New("boom"))
		fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, heads)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, heads, false)
		returnReq := &objectmessages.Request{Bytes: []byte("ask")}
		fx.client.EXPECT().CreateFullSyncRequest(peerId, fx.tree).Return(returnReq, nil)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, makeEmptyUpdate(t, heads))
		require.NoError(t, err)
		assert.Equal(t, returnReq, req)
	})

	t.Run("unattached stored head with empty or >= root OrderId sends full sync request", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			orderId string
		}{
			{name: "empty OrderId", orderId: ""},
			{name: "equal to root OrderId", orderId: "2"},
			{name: "greater than root OrderId", orderId: "3"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fx := newSyncHandlerFixture(t)
				defer fx.finish()
				setRefusingPeer(fx)
				heads := []string{"orphanHead"}
				storage := mock_objecttree.NewMockStorage(fx.ctrl)
				fx.tree.EXPECT().Heads().AnyTimes().Return([]string{"curHead"})
				fx.tree.EXPECT().HasChanges("orphanHead").Return(false).Times(2)
				fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId", OrderId: "2"})
				fx.tree.EXPECT().Id().Return(objectId)
				fx.tree.EXPECT().Storage().Return(storage)
				storage.EXPECT().Has(gomock.Any(), "orphanHead").Return(true, nil)
				storage.EXPECT().Get(gomock.Any(), "orphanHead").Return(objecttree.StorageChange{Id: "orphanHead", OrderId: tc.orderId}, nil)
				fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, heads)
				fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, heads, false)
				returnReq := &objectmessages.Request{Bytes: []byte("ask")}
				fx.client.EXPECT().CreateFullSyncRequest(peerId, fx.tree).Return(returnReq, nil)

				req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, makeEmptyUpdate(t, heads))
				require.NoError(t, err)
				assert.Equal(t, returnReq, req)
			})
		}
	})
}

func TestSyncTree_AddRawChangesFromPeer_BelowSnapshot(t *testing.T) {
	const peerId, treeId = "peerId", "treeId"
	ctrl := gomock.NewController(t)
	objTree := newTestObjMock(mock_objecttree.NewMockObjectTree(ctrl))
	storage := mock_objecttree.NewMockStorage(ctrl)
	status := mock_syncstatus.NewMockStatusUpdater(ctrl)
	tr := &syncTree{
		ObjectTree: objTree,
		syncClient: mock_synctree.NewMockSyncClient(ctrl),
		syncStatus: status,
	}

	payload := objecttree.RawChangesPayload{
		NewHeads:   []string{"oldHead"},
		RawChanges: []*treechangeproto.RawTreeChangeWithId{{Id: "oldHead", RawChange: []byte("old")}},
	}
	objTree.EXPECT().Heads().AnyTimes().Return([]string{"curHead"})
	objTree.EXPECT().HasChanges("oldHead").Return(false).Times(2)
	objTree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId", OrderId: "2"})
	objTree.EXPECT().Id().AnyTimes().Return(treeId)
	objTree.EXPECT().Storage().Return(storage)
	storage.EXPECT().Has(gomock.Any(), "oldHead").Return(true, nil)
	storage.EXPECT().Get(gomock.Any(), "oldHead").Return(objecttree.StorageChange{OrderId: "1"}, nil)
	status.EXPECT().HeadsApply(peerId, treeId, []string{"curHead"}, false)

	res, err := tr.AddRawChangesFromPeer(context.Background(), peerId, payload)
	require.NoError(t, err)
	assert.Equal(t, objecttree.Nothing, res.Mode)
	assert.Equal(t, []string{"curHead"}, res.Heads)
}

func TestSyncTree_RealSnapshottedLaggingPeer(t *testing.T) {
	const peerId = "lagging-peer"
	fx := newLoadFixture(t, peerId)
	lagging := newLoadStorage(t).putTree(t, fx, 1)
	laggingChange := fx.changes[0]

	at := fx.open(2)
	at.status.EXPECT().HeadsChange(fx.treeId, gomock.Any()).AnyTimes()
	// Advance local tree with a snapshot and a follow-up change so lagging's head lies below CommonSnapshot.
	snap := fx.addChange(at.tree, true)
	_ = fx.addChange(at.tree, false)

	at.tree.Lock()
	assert.Equal(t, snap.Id, at.tree.Root().Id)
	assert.False(t, at.tree.HasChanges(laggingChange.Id))
	assert.False(t, hasTreeHeads(context.Background(), at.tree, nil))
	assert.False(t, hasTreeHeads(context.Background(), at.tree, []string{}))
	headsBefore := slices.Clone(at.tree.Heads())
	at.tree.Unlock()

	// Empty head update from a writable lagging peer asks back so it learns it is behind.
	req := at.headUpdate(peerId, lagging)
	assert.NotNil(t, req)

	// Non-empty head update repeating pre-snapshot change skips rebuilding and asks back.
	req = at.headUpdate(peerId, lagging, laggingChange)
	assert.NotNil(t, req)

	for _, applied := range at.applied {
		assert.False(t, applied.allAdded)
	}

	at.tree.Lock()
	assert.Equal(t, snap.Id, at.tree.Root().Id)
	assert.Equal(t, headsBefore, at.tree.Heads())
	at.tree.Unlock()
}

func TestSyncTree_RealSnapshottedUnattachedRowNotTrusted(t *testing.T) {
	const peerId = "peer"
	fx := newLoadFixture(t, peerId)
	fx.makeChanges(1) // fx.changes[1] is a snapshot
	peerTree := newLoadStorage(t).putTree(t, fx, 3)
	parent := fx.addChange(peerTree, false)
	orphan := fx.addChange(peerTree, false)

	at := fx.open(3)
	at.status.EXPECT().HeadsChange(fx.treeId, gomock.Any()).AnyTimes()
	at.tree.Lock()
	require.Equal(t, fx.changes[1].Id, at.tree.Root().Id)
	headsBefore := slices.Clone(at.tree.Heads())
	require.NoError(t, at.tree.Storage().AddAll(context.Background(), []objecttree.StorageChange{{
		Id:              orphan.Id,
		TreeId:          fx.treeId,
		RawChange:       orphan.RawChange,
		SnapshotId:      fx.changes[1].Id,
		SnapshotCounter: 3,
		OrderId:         "",
	}}, headsBefore, fx.changes[1].Id))
	at.tree.Unlock()

	makeUpdate := func(changes ...*treechangeproto.RawTreeChangeWithId) *objectmessages.HeadUpdate {
		peerTree.Lock()
		sent, err := fx.client.CreateHeadUpdate(peerTree, "", changes)
		peerTree.Unlock()
		require.NoError(t, err)
		msg, err := sent.ProtoMessage()
		require.NoError(t, err)
		update := &objectmessages.HeadUpdate{}
		require.NoError(t, update.SetProtoMessage(msg))
		return update
	}

	// Empty head update referencing the unattached row must ask back instead of reporting applied.
	req, err := at.tree.HandleHeadUpdate(peer.CtxWithPeerId(context.Background(), peerId), at.status, makeUpdate())
	require.NoError(t, err)
	assert.NotNil(t, req)
	require.Len(t, at.applied, 1)
	assert.False(t, at.applied[0].allAdded)

	// Non-empty head update sending parent and orphan must not short-circuit as already applied.
	req, err = at.tree.HandleHeadUpdate(peer.CtxWithPeerId(context.Background(), peerId), at.status, makeUpdate(parent, orphan))
	require.ErrorIs(t, err, anystore.ErrDocExists)
	assert.Nil(t, req)
	assert.Len(t, at.applied, 1)

	at.tree.Lock()
	assert.Equal(t, headsBefore, at.tree.Heads())
	at.tree.Unlock()
}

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
