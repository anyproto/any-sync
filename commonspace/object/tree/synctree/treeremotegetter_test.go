package synctree

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/peermanager/mock_peermanager"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peer/mock_peer"
)

type treeRemoteGetterFixture struct {
	ctrl *gomock.Controller

	treeGetter     treeRemoteGetter
	syncClientMock *mock_synctree.MockSyncClient
	peerGetterMock *mock_peermanager.MockPeerManager
}

func newTreeRemoteGetterFixture(t *testing.T) *treeRemoteGetterFixture {
	ctrl := gomock.NewController(t)
	syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
	peerGetterMock := mock_peermanager.NewMockPeerManager(ctrl)
	treeGetter := treeRemoteGetter{
		deps: BuildDeps{
			SyncClient: syncClientMock,
			PeerGetter: peerGetterMock,
		},
		treeId: "treeId",
	}
	return &treeRemoteGetterFixture{
		ctrl:           ctrl,
		treeGetter:     treeGetter,
		syncClientMock: syncClientMock,
		peerGetterMock: peerGetterMock,
	}
}

func (fx *treeRemoteGetterFixture) stop() {
	fx.ctrl.Finish()
}

func TestTreeRemoteGetter(t *testing.T) {
	origCreateCollector := createCollector
	t.Cleanup(func() {
		createCollector = origCreateCollector
	})
	ctx := context.Background()
	peerId := "peerId"
	treeRequest := &objectmessages.Request{}

	t.Run("responsible peers", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		mockPeer := mock_peer.NewMockPeer(fx.ctrl)
		coll := newFullResponseCollector(BuildDeps{})
		createCollector = func(deps BuildDeps) *fullResponseCollector {
			return coll
		}
		tCtx := peer.CtxWithPeerId(ctx, "*")
		mockPeer.EXPECT().Id().AnyTimes().Return(peerId)
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return([]peer.Peer{mockPeer}, nil)
		fx.syncClientMock.EXPECT().CreateNewTreeRequest("peerId", "treeId").Return(treeRequest)
		fx.syncClientMock.EXPECT().SendTreeRequest(tCtx, treeRequest, coll).Return(nil)
		retColl, pId, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.NoError(t, err)
		require.Equal(t, "peerId", pId)
		require.Equal(t, coll, retColl)
	})

	t.Run("request fails", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		mockPeer := mock_peer.NewMockPeer(fx.ctrl)
		coll := newFullResponseCollector(BuildDeps{})
		createCollector = func(deps BuildDeps) *fullResponseCollector {
			return coll
		}
		tCtx := peer.CtxWithPeerId(ctx, "*")
		mockPeer.EXPECT().Id().AnyTimes().Return(peerId)
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return([]peer.Peer{mockPeer}, nil)
		fx.syncClientMock.EXPECT().CreateNewTreeRequest("peerId", "treeId").Return(treeRequest)
		fx.syncClientMock.EXPECT().SendTreeRequest(tCtx, treeRequest, coll).Return(fmt.Errorf("error"))
		_, _, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.Error(t, err)
	})

	t.Run("no responsible peers", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		mockPeer := mock_peer.NewMockPeer(fx.ctrl)
		coll := newFullResponseCollector(BuildDeps{})
		createCollector = func(deps BuildDeps) *fullResponseCollector {
			return coll
		}
		tCtx := peer.CtxWithPeerId(ctx, "*")
		mockPeer.EXPECT().Id().AnyTimes().Return(peerId)
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return([]peer.Peer{mockPeer}, nil)
		fx.syncClientMock.EXPECT().CreateNewTreeRequest("peerId", "treeId").Return(treeRequest)
		fx.syncClientMock.EXPECT().SendTreeRequest(tCtx, treeRequest, coll).Return(fmt.Errorf("error"))
		_, _, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.Error(t, err)
	})

	t.Run("probe deps send a probe request instead of a full one", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		fx.treeGetter.deps.Probe = true
		coll := newFullResponseCollector(BuildDeps{})
		createCollector = func(deps BuildDeps) *fullResponseCollector {
			return coll
		}
		tCtx := peer.CtxWithPeerId(ctx, peerId)
		fx.syncClientMock.EXPECT().SendTreeRequest(tCtx, gomock.Any(), coll).DoAndReturn(
			func(_ context.Context, rq any, _ any) error {
				req, ok := rq.(*objectmessages.Request)
				require.True(t, ok)
				protoMsg, err := req.Proto()
				require.NoError(t, err)
				treeMsg := &treechangeproto.TreeSyncMessage{}
				require.NoError(t, treeMsg.UnmarshalVT(protoMsg.(*spacesyncproto.ObjectSyncMessage).Payload))
				fullReq := treeMsg.GetContent().GetFullSyncRequest()
				require.NotNil(t, fullReq)
				require.True(t, fullReq.Probe)
				return nil
			})
		retColl, pId, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.NoError(t, err)
		require.Equal(t, peerId, pId)
		require.Equal(t, coll, retColl)
	})
}

func TestTreeRemoteGetter_RejectedTreeNotPersistedAcrossCalls(t *testing.T) {
	ctx := context.Background()
	origCreateCollector := createCollector
	createCollector = newFullResponseCollector
	t.Cleanup(func() {
		createCollector = origCreateCollector
	})

	exec := list.NewAclExecutor("spaceId")
	require.NoError(t, exec.Execute("a.init::a"))
	acc := exec.ActualAccounts()["a"]

	settingsRoot, err := objecttree.CreateObjectTreeRoot(objecttree.ObjectTreeCreatePayload{
		PrivKey:     acc.Keys.SignKey,
		ChangeType:  "settings",
		SpaceId:     "spaceId",
		IsEncrypted: true,
	}, acc.Acl)
	require.NoError(t, err)

	aclRoot := acc.Acl.Root()
	db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "space.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	spStore, err := spacestorage.Create(ctx, db, spacestorage.SpaceStorageCreatePayload{
		AclWithId: &consensusproto.RawRecordWithId{
			Id:      aclRoot.Id,
			Payload: aclRoot.Payload,
		},
		SpaceHeaderWithId: &spacesyncproto.RawSpaceHeaderWithId{
			Id:        "spaceId",
			RawHeader: []byte("header"),
		},
		SpaceSettingsWithId: settingsRoot,
	})
	require.NoError(t, err)

	derivedRoot, err := objecttree.DeriveObjectTreeRoot(objecttree.ObjectTreeDerivePayload{
		ChangeType:  "doc",
		SpaceId:     "spaceId",
		IsEncrypted: true,
	}, acc.Acl)
	require.NoError(t, err)

	// Produce a valid initial change for Call 2 in an isolated store.
	srcDb, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "src.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srcDb.Close() })
	srcSpStore, err := spacestorage.Create(ctx, srcDb, spacestorage.SpaceStorageCreatePayload{
		AclWithId: &consensusproto.RawRecordWithId{
			Id:      aclRoot.Id,
			Payload: aclRoot.Payload,
		},
		SpaceHeaderWithId: &spacesyncproto.RawSpaceHeaderWithId{
			Id:        "spaceId",
			RawHeader: []byte("header"),
		},
		SpaceSettingsWithId: settingsRoot,
	})
	require.NoError(t, err)
	srcTreeSt, err := srcSpStore.CreateTreeStorage(ctx, treestorage.TreeStorageCreatePayload{
		RootRawChange: derivedRoot,
		Heads:         []string{derivedRoot.Id},
	})
	require.NoError(t, err)
	srcTree, err := objecttree.BuildObjectTree(srcTreeSt, acc.Acl)
	require.NoError(t, err)
	srcTree.Lock()
	res, err := srcTree.AddContent(ctx, objecttree.SignableChangeContent{
		Data:              []byte("hello"),
		Key:               acc.Keys.SignKey,
		ShouldBeEncrypted: true,
		DataType:          "doc",
	})
	srcTree.Unlock()
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
	peerId := "peer-1"
	req := &objectmessages.Request{}
	tCtx := peer.CtxWithPeerId(ctx, peerId)

	getter := treeRemoteGetter{
		deps: BuildDeps{
			SpaceId:      "spaceId",
			SyncClient:   syncClientMock,
			AclList:      acc.Acl,
			SpaceStorage: spStore,
		},
		treeId: derivedRoot.Id,
	}

	// Call 1: remote delivers an empty derived tree -> rejected without persisting.
	gomock.InOrder(
		syncClientMock.EXPECT().CreateNewTreeRequest(peerId, derivedRoot.Id).Return(req),
		syncClientMock.EXPECT().SendTreeRequest(tCtx, req, gomock.Any()).DoAndReturn(
			func(reqCtx context.Context, _ syncdeps.Request, coll syncdeps.ResponseCollector) error {
				return coll.CollectResponse(reqCtx, peerId, derivedRoot.Id, &response.Response{
					SpaceId:  "spaceId",
					ObjectId: derivedRoot.Id,
					Root:     derivedRoot,
					Changes:  []*treechangeproto.RawTreeChangeWithId{derivedRoot},
					Heads:    []string{derivedRoot.Id},
				})
			}),
		// Call 2: storage must still be absent so getTree fetches remotely again and succeeds.
		syncClientMock.EXPECT().CreateNewTreeRequest(peerId, derivedRoot.Id).Return(req),
		syncClientMock.EXPECT().SendTreeRequest(tCtx, req, gomock.Any()).DoAndReturn(
			func(reqCtx context.Context, _ syncdeps.Request, coll syncdeps.ResponseCollector) error {
				return coll.CollectResponse(reqCtx, peerId, derivedRoot.Id, &response.Response{
					SpaceId:  "spaceId",
					ObjectId: derivedRoot.Id,
					Root:     derivedRoot,
					Changes:  []*treechangeproto.RawTreeChangeWithId{derivedRoot, res.Added[0].RawTreeChangeWithId()},
					Heads:    res.Heads,
				})
			}),
	)

	_, _, err = getter.getTree(tCtx)
	require.ErrorIs(t, err, objecttree.ErrDerived)

	_, err = spStore.TreeStorage(ctx, derivedRoot.Id)
	assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
	_, err = spStore.HeadStorage().GetEntry(ctx, derivedRoot.Id)
	assert.ErrorIs(t, err, anystore.ErrDocNotFound)
	changesColl, err := spStore.AnyStore().OpenCollection(ctx, objecttree.CollName)
	require.NoError(t, err)
	_, err = changesColl.FindId(ctx, derivedRoot.Id)
	assert.ErrorIs(t, err, anystore.ErrDocNotFound)

	st, gotPeerId, err := getter.getTree(tCtx)
	require.NoError(t, err)
	assert.Equal(t, peerId, gotPeerId)
	heads, err := st.Heads(ctx)
	require.NoError(t, err)
	assert.Equal(t, res.Heads, heads)
}
