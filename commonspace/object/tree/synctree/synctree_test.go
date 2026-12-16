package synctree

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage/mock_headstorage"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/updatelistener"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/updatelistener/mock_updatelistener"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps/mock_syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus/mock_syncstatus"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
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

func TestSyncTree_SyncFull(t *testing.T) {
	prevBackoff := fullSyncBackoff
	fullSyncBackoff = time.Millisecond
	t.Cleanup(func() { fullSyncBackoff = prevBackoff })
	prevTreeGetter := newTreeGetter
	t.Cleanup(func() { newTreeGetter = prevTreeGetter })

	newTree := func(t *testing.T, configure func(*fixture)) (*fixture, *syncTree) {
		t.Helper()
		fx := newFixture(t)
		newTreeGetter = func(deps BuildDeps, treeId string) treeGetter {
			return testTreeGetter{treeStorage: nil, peerId: ""}
		}
		fx.deps.SpaceId = "spaceId"
		if configure != nil {
			configure(fx)
		}
		fx.objTree.EXPECT().Heads().AnyTimes().Return([]string{"h1"})
		fx.objTree.EXPECT().Id().AnyTimes().Return("treeId")
		fx.objTree.EXPECT().IsDerived().AnyTimes().Return(false)
		fx.listener.EXPECT().Rebuild(gomock.Any())
		res, err := BuildSyncTreeOrGetRemote(ctx, "treeId", fx.deps)
		require.NoError(t, err)
		return fx, res.(*syncTree)
	}

	t.Run("applies streamed response synchronously", func(t *testing.T) {
		fx, tr := newTree(t, nil)
		defer fx.finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		rawChanges := []*treechangeproto.RawTreeChangeWithId{{Id: "c2"}}
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		fx.objTree.EXPECT().HasChanges("h2").Return(false)
		fx.objTree.EXPECT().AddRawChangesWithUpdater(gomock.Any(), gomock.Any(), gomock.Any()).Return(objecttree.AddResult{
			Mode:  objecttree.Append,
			Heads: []string{"h2"},
			Added: []objecttree.StorageChange{{Id: "c2"}},
		}, nil)
		fx.syncClient.EXPECT().CreateHeadUpdate(tr, p.Id(), rawChanges).Return(&objectmessages.HeadUpdate{}, nil)
		fx.syncClient.EXPECT().Broadcast(gomock.Any(), gomock.Any()).Return(nil)
		fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).DoAndReturn(
			func(reqCtx context.Context, _ syncdeps.Request, collector syncdeps.ResponseCollector) error {
				gotPeer, err := peer.CtxPeerId(reqCtx)
				require.NoError(t, err)
				assert.Equal(t, p.Id(), gotPeer)
				return collector.CollectResponse(reqCtx, p.Id(), "treeId", &response.Response{
					SpaceId:  "spaceId",
					ObjectId: "treeId",
					Heads:    []string{"h2"},
					Changes:  rawChanges,
				})
			})
		require.NoError(t, tr.SyncFull(ctx, p))
	})

	t.Run("verifies empty stream EOF with probe and notes peer heads when tracked", func(t *testing.T) {
		var (
			reads *mock_syncdeps.MockPeerReads
			gate  *mock_syncdeps.MockPushGate
		)
		fx, tr := newTree(t, func(fx *fixture) {
			reads = mock_syncdeps.NewMockPeerReads(fx.ctrl)
			gate = mock_syncdeps.NewMockPushGate(fx.ctrl)
			fx.deps.PeerReads = reads
			fx.deps.PushGate = gate
		})
		defer fx.finish()

		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		gate.EXPECT().AllowPush(p.Id(), "spaceId").Return(false)
		fx.objTree.EXPECT().HasChanges("h1").Return(true).Times(2)
		reads.EXPECT().ReadStarted(p.Id(), "treeId").Return("mark")
		reads.EXPECT().PeerHeads(p.Id(), "treeId", []string{"h1"})
		gomock.InOrder(
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(io.EOF),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(reqCtx context.Context, probe syncdeps.Request, collector syncdeps.ResponseCollector) error {
					assert.Equal(t, p.Id(), probe.PeerId())
					assert.Equal(t, "treeId", probe.ObjectId())
					return collector.CollectResponse(reqCtx, p.Id(), "treeId", &response.Response{
						SpaceId:  "spaceId",
						ObjectId: "treeId",
						Heads:    []string{"h1"},
					})
				}),
		)
		require.NoError(t, tr.SyncFull(ctx, p))
	})

	t.Run("rejects wrapped EOF, unverified empty stream EOF, and closed tree during probe", func(t *testing.T) {
		fx, tr := newTree(t, nil)
		defer fx.finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}

		// wrapped io.EOF (e.g. handshake EOF) must not be treated as empty stream
		wrappedEOF := fmt.Errorf("handshake: %w", io.EOF)
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(wrappedEOF)
		require.ErrorIs(t, tr.SyncFull(ctx, p), wrappedEOF)

		// bare io.EOF where probe fails propagates the probe error
		probeErr := net.ErrClosed
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		gomock.InOrder(
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(io.EOF),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).Return(probeErr),
		)
		require.ErrorIs(t, tr.SyncFull(ctx, p), probeErr)

		// bare io.EOF where probe returns nil without calling CollectResponse (or empty Heads) fails
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		gomock.InOrder(
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(io.EOF),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil),
		)
		require.ErrorIs(t, tr.SyncFull(ctx, p), io.ErrUnexpectedEOF)

		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		gomock.InOrder(
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(io.EOF),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(reqCtx context.Context, _ syncdeps.Request, collector syncdeps.ResponseCollector) error {
					return collector.CollectResponse(reqCtx, p.Id(), "treeId", &response.Response{
						SpaceId:  "spaceId",
						ObjectId: "treeId",
					})
				}),
		)
		require.ErrorIs(t, tr.SyncFull(ctx, p), io.ErrUnexpectedEOF)

		// bare io.EOF where probe reports heads we lack fails with io.ErrUnexpectedEOF
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		fx.objTree.EXPECT().HasChanges("h2").Return(false)
		fx.objTree.EXPECT().Root().Return(&objecttree.Change{Id: "treeId"})
		gomock.InOrder(
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(io.EOF),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(reqCtx context.Context, _ syncdeps.Request, collector syncdeps.ResponseCollector) error {
					return collector.CollectResponse(reqCtx, p.Id(), "treeId", &response.Response{
						SpaceId:  "spaceId",
						ObjectId: "treeId",
						Heads:    []string{"h2"},
					})
				}),
		)
		require.ErrorIs(t, tr.SyncFull(ctx, p), io.ErrUnexpectedEOF)

		// bare io.EOF where probe hits ErrDuplicateRequest retries through SyncFull's retry loop
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil).Times(2)
		gomock.InOrder(
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(io.EOF),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).Return(spacesyncproto.ErrDuplicateRequest),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(nil),
		)
		require.NoError(t, tr.SyncFull(ctx, p))

		// tree closed while probe RPC is in flight returns ErrSyncTreeClosed
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		gomock.InOrder(
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(io.EOF),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(reqCtx context.Context, _ syncdeps.Request, collector syncdeps.ResponseCollector) error {
					tr.Lock()
					tr.isClosed = true
					tr.Unlock()
					return collector.CollectResponse(reqCtx, p.Id(), "treeId", &response.Response{
						SpaceId:  "spaceId",
						ObjectId: "treeId",
						Heads:    []string{"h1"},
					})
				}),
		)
		require.ErrorIs(t, tr.SyncFull(ctx, p), ErrSyncTreeClosed)
	})

	t.Run("askPeerHeads skips when not tracked and ignores probe failure after normal stream", func(t *testing.T) {
		var reads *mock_syncdeps.MockPeerReads
		fx, tr := newTree(t, func(fx *fixture) {
			reads = mock_syncdeps.NewMockPeerReads(fx.ctrl)
			fx.deps.PeerReads = reads
		})
		defer fx.finish()

		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		// ReadStarted == "" -> no probe sent
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(nil)
		reads.EXPECT().ReadStarted(p.Id(), "treeId").Return("")
		require.NoError(t, tr.SyncFull(ctx, p))

		// ReadStarted != "" -> probe fails, SyncFull still returns nil
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		reads.EXPECT().ReadStarted(p.Id(), "treeId").Return("mark")
		gomock.InOrder(
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(nil),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).Return(net.ErrClosed),
		)
		require.NoError(t, tr.SyncFull(ctx, p))
	})

	t.Run("retries on duplicate and busy peer errors until success or exhaustion", func(t *testing.T) {
		fx, tr := newTree(t, nil)
		defer fx.finish()
		p := rpctest.MockPeer{}
		req1, req2, req3 := &objectmessages.Request{}, &objectmessages.Request{}, &objectmessages.Request{}
		gomock.InOrder(
			fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req1, nil),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req1, gomock.Any()).Return(spacesyncproto.ErrDuplicateRequest),
			fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req2, nil),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req2, gomock.Any()).Return(spacesyncproto.ErrTooManyRequestsFromPeer),
			fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req3, nil),
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req3, gomock.Any()).Return(nil),
		)
		require.NoError(t, tr.SyncFull(ctx, p))

		for range fullSyncRetries + 1 {
			fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req1, nil)
			fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req1, gomock.Any()).Return(spacesyncproto.ErrDuplicateRequest)
		}
		require.ErrorIs(t, tr.SyncFull(ctx, p), spacesyncproto.ErrDuplicateRequest)
	})

	t.Run("does not retry on non-busy errors, cancelled context, or dead tree", func(t *testing.T) {
		fx, tr := newTree(t, nil)
		defer fx.finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr).Return(req, nil)
		fx.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(net.ErrClosed)
		require.ErrorIs(t, tr.SyncFull(ctx, p), net.ErrClosed)

		// cancel during backoff wait returns ctx.Err()
		synctest.Test(t, func(t *testing.T) {
			fx2, tr2 := newTree(t, nil)
			defer fx2.finish()
			cancelCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			fx2.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), tr2).Return(req, nil)
			fx2.syncClient.EXPECT().SendTreeRequest(gomock.Any(), req, gomock.Any()).Return(spacesyncproto.ErrDuplicateRequest)
			done := make(chan error, 1)
			go func() {
				done <- tr2.SyncFull(cancelCtx, p)
			}()
			synctest.Wait()
			start := time.Now()
			cancel()
			synctest.Wait()
			require.ErrorIs(t, <-done, context.Canceled)
			assert.Zero(t, time.Since(start))
		})

		// closed and deleted trees fail checkAlive
		tr.isClosed = true
		require.ErrorIs(t, tr.SyncFull(ctx, p), ErrSyncTreeClosed)
		require.ErrorIs(t, tr.SyncWithPeer(ctx, p), ErrSyncTreeClosed)
		tr.isClosed = false
		tr.isDeleted = true
		require.ErrorIs(t, tr.SyncFull(ctx, p), ErrSyncTreeDeleted)
		require.ErrorIs(t, tr.SyncWithPeer(ctx, p), ErrSyncTreeDeleted)
	})
}
