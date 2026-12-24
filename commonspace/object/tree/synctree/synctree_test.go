package synctree

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage/mock_headstorage"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/updatelistener"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/updatelistener/mock_updatelistener"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps/mock_syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus/mock_syncstatus"
)

type syncTreeMatcher struct {
	objTree  objecttree.ObjectTree
	client   SyncClient
	listener updatelistener.UpdateListener
}

func (s syncTreeMatcher) Matches(x interface{}) bool {
	t, ok := x.(*syncTree)
	if !ok {
		return false
	}
	return s.objTree == t.ObjectTree && t.syncClient == s.client && t.listener == s.listener
}

type testObjMock struct {
	*mock_objecttree.MockObjectTree
}

func newTestObjMock(obj *mock_objecttree.MockObjectTree) *testObjMock {
	return &testObjMock{MockObjectTree: obj}
}

func (t *testObjMock) Lock() {
}

func (t *testObjMock) Unlock() {
}

func (s syncTreeMatcher) String() string {
	return ""
}

type testTreeGetter struct {
	treeStorage objecttree.Storage
	peerId      string
}

func (t testTreeGetter) getTree(ctx context.Context) (treeStorage objecttree.Storage, peerId string, err error) {
	return t.treeStorage, t.peerId, nil
}

type fixture struct {
	ctrl           *gomock.Controller
	syncClient     *mock_synctree.MockSyncClient
	objTree        *testObjMock
	listener       *mock_updatelistener.MockUpdateListener
	headNotifiable *mock_synctree.MockHeadNotifiable
	headStorage    *mock_headstorage.MockHeadStorage
	syncStatus     *mock_syncstatus.MockStatusUpdater
	spaceStorage   *mock_spacestorage.MockSpaceStorage
	deps           BuildDeps
}

func (fx *fixture) finish() {
	fx.ctrl.Finish()
}

func newFixture(t *testing.T) *fixture {
	ctrl := gomock.NewController(t)
	syncClient := mock_synctree.NewMockSyncClient(ctrl)
	objTree := newTestObjMock(mock_objecttree.NewMockObjectTree(ctrl))
	listener := mock_updatelistener.NewMockUpdateListener(ctrl)
	headNotifiable := mock_synctree.NewMockHeadNotifiable(ctrl)
	syncStatus := mock_syncstatus.NewMockStatusUpdater(ctrl)
	spaceStorage := mock_spacestorage.NewMockSpaceStorage(ctrl)
	headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
	deps := BuildDeps{
		SyncClient:     syncClient,
		Listener:       listener,
		HeadNotifiable: headNotifiable,
		BuildObjectTree: func(objecttree.Storage, list.AclList) (objecttree.ObjectTree, error) {
			return objTree, nil
		},
		SyncStatus:   syncStatus,
		SpaceStorage: spaceStorage,
	}
	return &fixture{
		ctrl:           ctrl,
		syncClient:     syncClient,
		objTree:        objTree,
		listener:       listener,
		headNotifiable: headNotifiable,
		syncStatus:     syncStatus,
		spaceStorage:   spaceStorage,
		headStorage:    headStorage,
		deps:           deps,
	}
}

var ctx = context.Background()

func Test_BuildSyncTree(t *testing.T) {
	t.Run("build from peer ok", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish()
		newTreeGetter = func(deps BuildDeps, treeId string) treeGetter {
			return testTreeGetter{treeStorage: nil, peerId: "peerId"}
		}
		fx.objTree.EXPECT().Heads().AnyTimes().Return([]string{"headId"})
		fx.objTree.EXPECT().Id().AnyTimes().Return("id")
		fx.objTree.EXPECT().IsDerived().AnyTimes().Return(false)
		fx.objTree.EXPECT().Len().AnyTimes().Return(2) // Not empty tree
		fx.listener.EXPECT().Rebuild(gomock.Any())
		headUpdate := &objectmessages.HeadUpdate{
			Bytes: []byte("bytes"),
		}
		fx.syncClient.EXPECT().CreateHeadUpdate(gomock.Any(), "", nil).Return(headUpdate, nil)
		fx.syncClient.EXPECT().Broadcast(gomock.Any(), headUpdate)
		fx.syncStatus.EXPECT().ObjectReceive("peerId", "id", []string{"headId"})
		res, err := BuildSyncTreeOrGetRemote(ctx, "id", fx.deps)
		require.NoError(t, err)
		require.NotNil(t, res)
	})
	t.Run("build from storage = empty peer", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish()
		newTreeGetter = func(deps BuildDeps, treeId string) treeGetter {
			return testTreeGetter{treeStorage: nil, peerId: ""}
		}
		fx.objTree.EXPECT().Heads().AnyTimes().Return([]string{"headId"})
		fx.objTree.EXPECT().Id().AnyTimes().Return("id")
		fx.objTree.EXPECT().IsDerived().AnyTimes().Return(false)
		fx.listener.EXPECT().Rebuild(gomock.Any())
		res, err := BuildSyncTreeOrGetRemote(ctx, "id", fx.deps)
		require.NoError(t, err)
		require.NotNil(t, res)
	})
	t.Run("the handler of the tree has the push gate and the reads of the deps", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish()
		newTreeGetter = func(deps BuildDeps, treeId string) treeGetter {
			return testTreeGetter{treeStorage: nil, peerId: ""}
		}
		gate := mock_syncdeps.NewMockPushGate(fx.ctrl)
		reads := mock_syncdeps.NewMockPeerReads(fx.ctrl)
		fx.deps.PushGate = gate
		fx.deps.PeerReads = reads
		fx.deps.SpaceId = "spaceId"
		fx.objTree.EXPECT().Heads().AnyTimes().Return([]string{"headId"})
		fx.objTree.EXPECT().Id().AnyTimes().Return("id")
		fx.objTree.EXPECT().IsDerived().AnyTimes().Return(false)
		fx.listener.EXPECT().Rebuild(gomock.Any())
		res, err := BuildSyncTreeOrGetRemote(ctx, "id", fx.deps)
		require.NoError(t, err)
		handler, ok := res.(*syncTree).ObjectSyncHandler.(*syncHandler)
		require.True(t, ok)
		require.Equal(t, &syncHandler{
			tree:       res,
			syncClient: fx.syncClient,
			refusals:   refusals{gate: gate, reads: reads, spaceId: "spaceId"},
			spaceId:    "spaceId",
		}, handler)
		require.Equal(t, handler.refusals, res.(*syncTree).refusals)
	})
}

func Test_PutSyncTree(t *testing.T) {
	t.Run("put sync tree ok", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish()
		fx.spaceStorage.EXPECT().CreateTreeStorage(gomock.Any(), gomock.Any()).Return(nil, nil)
		fx.objTree.EXPECT().Heads().AnyTimes().Return([]string{"headId"})
		fx.objTree.EXPECT().Id().AnyTimes().Return("id")
		fx.objTree.EXPECT().IsDerived().AnyTimes().Return(false)
		fx.objTree.EXPECT().Len().AnyTimes().Return(2) // Not empty tree
		fx.listener.EXPECT().Rebuild(gomock.Any())
		headUpdate := &objectmessages.HeadUpdate{
			Bytes: []byte("bytes"),
		}
		fx.syncClient.EXPECT().CreateHeadUpdate(gomock.Any(), "", nil).Return(headUpdate, nil)
		fx.syncClient.EXPECT().Broadcast(gomock.Any(), headUpdate)
		fx.spaceStorage.EXPECT().HeadStorage().Return(fx.headStorage)
		fx.headStorage.EXPECT().GetEntry(gomock.Any(), "id").Return(headstorage.HeadsEntry{}, nil)
		res, err := PutSyncTree(ctx, treestorage.TreeStorageCreatePayload{
			RootRawChange: &treechangeproto.RawTreeChangeWithId{
				Id: "id",
			},
		}, fx.deps)
		require.NoError(t, err)
		require.NotNil(t, res)
	})
	t.Run("put sync tree derived, one change", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish()
		fx.spaceStorage.EXPECT().CreateTreeStorage(gomock.Any(), gomock.Any()).Return(nil, nil)
		fx.objTree.EXPECT().Heads().AnyTimes().Return([]string{"id"})
		fx.objTree.EXPECT().Id().AnyTimes().Return("id")
		fx.objTree.EXPECT().Root().AnyTimes().Return(&objecttree.Change{Id: "id"})
		fx.objTree.EXPECT().IsDerived().AnyTimes().Return(true)
		fx.objTree.EXPECT().Len().AnyTimes().Return(1)
		fx.listener.EXPECT().Rebuild(gomock.Any())
		fx.spaceStorage.EXPECT().HeadStorage().Return(fx.headStorage)
		fx.headStorage.EXPECT().GetEntry(gomock.Any(), "id").Return(headstorage.HeadsEntry{}, nil)
		res, err := PutSyncTree(ctx, treestorage.TreeStorageCreatePayload{
			RootRawChange: &treechangeproto.RawTreeChangeWithId{
				Id: "id",
			},
		}, fx.deps)
		require.NoError(t, err)
		require.NotNil(t, res)
	})
	t.Run("put sync tree already deleted", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish()
		fx.spaceStorage.EXPECT().HeadStorage().Return(fx.headStorage)
		fx.headStorage.EXPECT().GetEntry(gomock.Any(), "id").Return(headstorage.HeadsEntry{DeletedStatus: headstorage.DeletedStatusDeleted}, nil)
		res, err := PutSyncTree(ctx, treestorage.TreeStorageCreatePayload{
			RootRawChange: &treechangeproto.RawTreeChangeWithId{
				Id: "id",
			},
		}, fx.deps)
		require.Equal(t, spacestorage.ErrTreeStorageAlreadyDeleted, err)
		require.Nil(t, res)
	})
}

func Test_SyncTree(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	updateListenerMock := mock_updatelistener.NewMockUpdateListener(ctrl)
	syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
	objTreeMock := newTestObjMock(mock_objecttree.NewMockObjectTree(ctrl))
	objTreeMock.EXPECT().Id().AnyTimes().Return("id")
	objTreeMock.EXPECT().Root().AnyTimes().Return(&objecttree.Change{Id: "id"})
	syncStatusMock := mock_syncstatus.NewMockStatusUpdater(ctrl)

	tr := &syncTree{
		ObjectTree: objTreeMock,
		syncClient: syncClientMock,
		listener:   updateListenerMock,
		isClosed:   false,
		syncStatus: syncStatusMock,
	}

	headUpdate := &objectmessages.HeadUpdate{}
	t.Run("AddRawChangesFromPeer update", func(t *testing.T) {
		changes := []objecttree.StorageChange{{Id: "some"}}
		rawChanges := []*treechangeproto.RawTreeChangeWithId{{Id: "some"}}
		payload := objecttree.RawChangesPayload{
			NewHeads:   []string{"headId1"},
			RawChanges: rawChanges,
		}
		expectedRes := objecttree.AddResult{
			Added:    changes,
			OldHeads: []string{"headId"},
			Heads:    []string{"headId1"},
			Mode:     objecttree.Append,
		}
		objTreeMock.EXPECT().Heads().Return([]string{"headId"}).Times(2)
		objTreeMock.EXPECT().Heads().Return([]string{"headId1"}).Times(1)
		objTreeMock.EXPECT().HasChanges(gomock.Any()).AnyTimes().Return(false)
		objTreeMock.EXPECT().AddRawChangesWithUpdater(gomock.Any(), gomock.Eq(payload), gomock.Any()).
			DoAndReturn(func(ctx context.Context, changes objecttree.RawChangesPayload, updater objecttree.Updater) (addResult objecttree.AddResult, err error) {
				err = updater(objTreeMock, objecttree.Append)
				if err != nil {
					return objecttree.AddResult{}, err
				}
				return expectedRes, nil
			})
		updateListenerMock.EXPECT().Update(tr).Return(nil)

		syncClientMock.EXPECT().CreateHeadUpdate(gomock.Eq(tr), "peerId", gomock.Eq(rawChanges)).Return(headUpdate, nil)
		syncClientMock.EXPECT().Broadcast(gomock.Any(), gomock.Eq(headUpdate))
		syncStatusMock.EXPECT().HeadsApply("peerId", "id", []string{"headId1"}, true)
		res, err := tr.AddRawChangesFromPeer(ctx, "peerId", payload)
		require.NoError(t, err)
		require.Equal(t, expectedRes, res)
	})
	t.Run("AddRawChangesFromPeer rebuild", func(t *testing.T) {
		rawChanges := []*treechangeproto.RawTreeChangeWithId{{Id: "some"}}
		payload := objecttree.RawChangesPayload{
			NewHeads:   []string{"headId1"},
			RawChanges: rawChanges,
		}
		changes := []objecttree.StorageChange{{Id: "some"}}
		expectedRes := objecttree.AddResult{
			Added:    changes,
			OldHeads: []string{"headId"},
			Heads:    []string{"headId1"},
			Mode:     objecttree.Rebuild,
		}
		objTreeMock.EXPECT().Heads().Return([]string{"headId"}).Times(2)
		objTreeMock.EXPECT().Heads().Return([]string{"headId1"}).Times(1)
		objTreeMock.EXPECT().HasChanges(gomock.Any()).AnyTimes().Return(false)
		objTreeMock.EXPECT().AddRawChangesWithUpdater(gomock.Any(), gomock.Eq(payload), gomock.Any()).
			DoAndReturn(func(ctx context.Context, changes objecttree.RawChangesPayload, updater objecttree.Updater) (addResult objecttree.AddResult, err error) {
				err = updater(objTreeMock, objecttree.Rebuild)
				if err != nil {
					return objecttree.AddResult{}, err
				}
				return expectedRes, nil
			})
		updateListenerMock.EXPECT().Rebuild(tr).Return(nil)

		syncClientMock.EXPECT().CreateHeadUpdate(gomock.Eq(tr), "peerId", gomock.Eq(rawChanges)).Return(headUpdate, nil)
		syncClientMock.EXPECT().Broadcast(gomock.Any(), gomock.Eq(headUpdate))
		syncStatusMock.EXPECT().HeadsApply("peerId", "id", []string{"headId1"}, true)
		res, err := tr.AddRawChangesFromPeer(ctx, "peerId", payload)
		require.NoError(t, err)
		require.Equal(t, expectedRes, res)
	})
	t.Run("AddRawChangesFromPeer hasHeads nothing", func(t *testing.T) {
		rawChanges := []*treechangeproto.RawTreeChangeWithId{{Id: "some"}}
		payload := objecttree.RawChangesPayload{
			NewHeads:   []string{"headId"},
			RawChanges: rawChanges,
		}
		expectedRes := objecttree.AddResult{
			OldHeads: []string{"headId"},
			Heads:    []string{"headId"},
			Mode:     objecttree.Nothing,
		}
		objTreeMock.EXPECT().Heads().AnyTimes().Return([]string{"headId"})
		syncStatusMock.EXPECT().HeadsApply("peerId", "id", []string{"headId"}, true)
		objTreeMock.EXPECT().HasChanges(gomock.Any()).AnyTimes().Return(true)
		objTreeMock.EXPECT().Id().Return("id").AnyTimes()
		res, err := tr.AddRawChangesFromPeer(ctx, "peerId", payload)
		require.NoError(t, err)
		require.Equal(t, expectedRes, res)
	})
	t.Run("AddRawChangesFromPeer nothing", func(t *testing.T) {
		changes := []*treechangeproto.RawTreeChangeWithId{{Id: "some"}}
		payload := objecttree.RawChangesPayload{
			NewHeads:   []string{"headId2"},
			RawChanges: changes,
		}
		expectedRes := objecttree.AddResult{
			OldHeads: []string{"headId"},
			Heads:    []string{"headId"},
			Mode:     objecttree.Nothing,
		}
		objTreeMock.EXPECT().Heads().Return([]string{"headId"}).AnyTimes()
		objTreeMock.EXPECT().HasChanges(gomock.Any()).AnyTimes().Return(false)
		objTreeMock.EXPECT().AddRawChangesWithUpdater(gomock.Any(), gomock.Eq(payload), gomock.Any()).
			DoAndReturn(func(ctx context.Context, changes objecttree.RawChangesPayload, updater objecttree.Updater) (addResult objecttree.AddResult, err error) {
				err = updater(objTreeMock, objecttree.Nothing)
				if err != nil {
					return objecttree.AddResult{}, err
				}
				return expectedRes, nil
			})
		res, err := tr.AddRawChangesFromPeer(ctx, "peerId", payload)
		require.NoError(t, err)
		require.Equal(t, expectedRes, res)
	})

	t.Run("AddContent", func(t *testing.T) {
		changes := []objecttree.StorageChange{{Id: "some"}}
		rawChanges := []*treechangeproto.RawTreeChangeWithId{{Id: "some"}}
		content := objecttree.SignableChangeContent{
			Data: []byte("abcde"),
		}
		expectedRes := objecttree.AddResult{
			Added: changes,
			Mode:  objecttree.Append,
			Heads: []string{"headId"},
		}
		objTreeMock.EXPECT().Id().Return("id").AnyTimes()
		objTreeMock.EXPECT().AddContentWithValidator(gomock.Any(), gomock.Eq(content), gomock.Any()).
			Return(expectedRes, nil)
		syncStatusMock.EXPECT().HeadsChange("id", []string{"headId"})
		syncClientMock.EXPECT().CreateHeadUpdate(gomock.Eq(tr), "", gomock.Eq(rawChanges)).Return(headUpdate, nil)
		syncClientMock.EXPECT().Broadcast(gomock.Any(), gomock.Eq(headUpdate))
		res, err := tr.AddContent(ctx, content)
		require.NoError(t, err)
		require.Equal(t, expectedRes, res)
	})
}

// gatedTree is a tree over mocks, with a push gate or without.
type gatedTree struct {
	tree    *syncTree
	objTree *testObjMock
	client  *mock_synctree.MockSyncClient
	status  *mock_syncstatus.MockStatusUpdater
}

func Test_SyncTree_HeadsApply_PushGate(t *testing.T) {
	const peerId, treeId, spaceId = "peerId", "id", "spaceId"
	one, two := []string{"their"}, []string{"a", "b"}
	ahead := []string{"their", "local"}
	cases := []struct {
		name       string
		gate       bool
		allow      bool
		theirHeads []string
		ourHeads   []string
		// lacking is set when the tree is without a head of the peer
		lacking  bool
		allAdded bool
	}{
		{name: "a peer that refuses and a tree with more than its heads", gate: true, theirHeads: one, ourHeads: ahead},
		{name: "a peer that refuses and a tree at its heads", gate: true, theirHeads: one, ourHeads: one, allAdded: true},
		{name: "a peer that refuses and a tree at its heads in another order", gate: true, theirHeads: two, ourHeads: []string{"b", "a"}, allAdded: true},
		{name: "a peer that refuses and a tree without a head of it", gate: true, theirHeads: one, ourHeads: []string{"local"}, lacking: true},
		{name: "a peer that takes writes", gate: true, allow: true, theirHeads: one, ourHeads: ahead, allAdded: true},
		{name: "a peer that takes writes and a tree without a head of it", gate: true, allow: true, theirHeads: two, ourHeads: []string{"a", "local"}, lacking: true},
		{name: "no push gate", theirHeads: one, ourHeads: ahead, allAdded: true},
		{name: "no push gate and a tree without a head of the peer", theirHeads: two, ourHeads: []string{"a", "local"}, lacking: true},
	}
	// gated returns a tree with the push gate of the case
	gated := func(t *testing.T, gate, allow bool) gatedTree {
		ctrl := gomock.NewController(t)
		fx := gatedTree{
			objTree: newTestObjMock(mock_objecttree.NewMockObjectTree(ctrl)),
			client:  mock_synctree.NewMockSyncClient(ctrl),
			status:  mock_syncstatus.NewMockStatusUpdater(ctrl),
		}
		fx.objTree.EXPECT().Id().AnyTimes().Return(treeId)
		fx.tree = &syncTree{ObjectTree: fx.objTree, syncClient: fx.client, syncStatus: fx.status}
		if gate {
			pushGate := mock_syncdeps.NewMockPushGate(ctrl)
			pushGate.EXPECT().AllowPush(peerId, spaceId).MaxTimes(1).Return(allow)
			fx.tree.refusals = refusals{gate: pushGate, spaceId: spaceId}
		}
		return fx
	}
	for _, tc := range cases {
		if tc.lacking {
			continue
		}
		t.Run("the tree has the heads of the peer: "+tc.name, func(t *testing.T) {
			fx := gated(t, tc.gate, tc.allow)
			fx.objTree.EXPECT().Heads().AnyTimes().Return(tc.ourHeads)
			fx.objTree.EXPECT().HasChanges(tc.theirHeads).AnyTimes().Return(true)
			fx.status.EXPECT().HeadsApply(peerId, treeId, tc.ourHeads, tc.allAdded)

			res, err := fx.tree.AddRawChangesFromPeer(ctx, peerId, objecttree.RawChangesPayload{NewHeads: tc.theirHeads})
			require.NoError(t, err)
			require.Equal(t, objecttree.Nothing, res.Mode)
		})
	}
	for _, tc := range cases {
		t.Run("the changes of the peer are added: "+tc.name, func(t *testing.T) {
			fx := gated(t, tc.gate, tc.allow)
			payload := objecttree.RawChangesPayload{NewHeads: tc.theirHeads}
			fx.objTree.EXPECT().Heads().Return([]string{"prev"}).Times(2)
			fx.objTree.EXPECT().Heads().Return(tc.ourHeads)
			fx.objTree.EXPECT().HasChanges(tc.theirHeads).Return(false)
			fx.objTree.EXPECT().HasChanges(tc.theirHeads[0]).Return(false)
			fx.objTree.EXPECT().Root().Return(&objecttree.Change{Id: treeId})
			fx.objTree.EXPECT().AddRawChangesWithUpdater(gomock.Any(), payload, gomock.Any()).
				Return(objecttree.AddResult{Heads: tc.ourHeads, Mode: objecttree.Append}, nil)
			headUpdate := &objectmessages.HeadUpdate{}
			fx.client.EXPECT().CreateHeadUpdate(fx.tree, peerId, gomock.Any()).Return(headUpdate, nil)
			fx.client.EXPECT().Broadcast(gomock.Any(), headUpdate)
			fx.status.EXPECT().HeadsApply(peerId, treeId, tc.ourHeads, tc.allAdded)

			_, err := fx.tree.AddRawChangesFromPeer(ctx, peerId, payload)
			require.NoError(t, err)
		})
	}
}
