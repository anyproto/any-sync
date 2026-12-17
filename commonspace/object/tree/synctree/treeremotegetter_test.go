package synctree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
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

func setCollector(t *testing.T, coll *fullResponseCollector) {
	prev := createCollector
	createCollector = func(deps BuildDeps) *fullResponseCollector {
		return coll
	}
	t.Cleanup(func() { createCollector = prev })
}

func TestTreeRemoteGetter(t *testing.T) {
	origCreateCollector := createCollector
	t.Cleanup(func() {
		createCollector = origCreateCollector
	})
	ctx := context.Background()
	peerId := "peerId"
	treeRequest := &objectmessages.Request{}
	errProbed := errors.New("probed")

	t.Run("responsible peers", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		mockPeer := mock_peer.NewMockPeer(fx.ctrl)
		coll := newFullResponseCollector(BuildDeps{})
		setCollector(t, coll)
		tCtx := peer.CtxWithPeerId(ctx, "*")
		mockPeer.EXPECT().Id().AnyTimes().Return(peerId)
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return([]peer.Peer{mockPeer}, nil)
		fx.syncClientMock.EXPECT().CreateNewTreeRequest("peerId", "treeId").Return(treeRequest)
		fx.syncClientMock.EXPECT().SendTreeRequest(gomock.Any(), treeRequest, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ syncdeps.Request, collector syncdeps.ResponseCollector) error {
				require.Same(t, coll, collector)
				// the peer gives the tree
				coll.objectTree = mock_objecttree.NewMockObjectTree(fx.ctrl)
				coll.peerId = peerId
				coll.gave++
				return nil
			})
		retColl, final, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.NoError(t, err)
		require.False(t, final)
		require.Same(t, coll, retColl)
		require.Equal(t, peerId, retColl.holder())
	})

	t.Run("request fails", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		mockPeer := mock_peer.NewMockPeer(fx.ctrl)
		coll := newFullResponseCollector(BuildDeps{})
		setCollector(t, coll)
		tCtx := peer.CtxWithPeerId(ctx, "*")
		mockPeer.EXPECT().Id().AnyTimes().Return(peerId)
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return([]peer.Peer{mockPeer}, nil)
		fx.syncClientMock.EXPECT().CreateNewTreeRequest("peerId", "treeId").Return(treeRequest)
		fx.syncClientMock.EXPECT().SendTreeRequest(gomock.Any(), treeRequest, gomock.Any()).Return(fmt.Errorf("error"))
		_, final, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.Error(t, err)
		require.False(t, final)
	})

	t.Run("no responsible peers", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		tCtx := peer.CtxWithPeerId(ctx, "*")
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return(nil, nil)
		_, final, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.ErrorIs(t, err, ErrNoResponsiblePeers)
		require.False(t, final)
	})

	t.Run("probe deps send a probe request instead of a full one", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		fx.treeGetter.deps.Probe = true
		coll := newFullResponseCollector(BuildDeps{})
		setCollector(t, coll)
		tCtx := peer.CtxWithPeerId(ctx, peerId)
		fx.syncClientMock.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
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
				// the peer answers, and the validator of a probe ends the load with its error
				coll.validateErr = errProbed
				return errProbed
			})
		retColl, final, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.ErrorIs(t, err, errProbed)
		require.True(t, final)
		require.Same(t, coll, retColl)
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

func TestTreeRemoteGetter_LargeFirstChangeRootOnlyBatch(t *testing.T) {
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

	newSpaceStorage := func(t *testing.T, name string) spacestorage.SpaceStorage {
		t.Helper()
		db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), name), nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		aclRoot := acc.Acl.Root()
		st, err := spacestorage.Create(ctx, db, spacestorage.SpaceStorageCreatePayload{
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
		return st
	}

	buildSourceTree := func(t *testing.T, spStore spacestorage.SpaceStorage, derived bool, payloads ...[]byte) objecttree.ObjectTree {
		t.Helper()
		var (
			root *treechangeproto.RawTreeChangeWithId
			err  error
		)
		if derived {
			root, err = objecttree.DeriveObjectTreeRoot(objecttree.ObjectTreeDerivePayload{
				ChangeType:  "doc",
				SpaceId:     "spaceId",
				IsEncrypted: true,
			}, acc.Acl)
		} else {
			root, err = objecttree.CreateObjectTreeRoot(objecttree.ObjectTreeCreatePayload{
				PrivKey:     acc.Keys.SignKey,
				ChangeType:  "doc",
				SpaceId:     "spaceId",
				IsEncrypted: true,
			}, acc.Acl)
		}
		require.NoError(t, err)
		treeSt, err := spStore.CreateTreeStorage(ctx, treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Heads:         []string{root.Id},
		})
		require.NoError(t, err)
		tree, err := objecttree.BuildObjectTree(treeSt, acc.Acl)
		require.NoError(t, err)
		for _, payload := range payloads {
			tree.Lock()
			_, err = tree.AddContent(ctx, objecttree.SignableChangeContent{
				Data:              payload,
				Key:               acc.Keys.SignKey,
				ShouldBeEncrypted: true,
				DataType:          "doc",
			})
			tree.Unlock()
			require.NoError(t, err)
		}
		return tree
	}

	streamViaProducer := func(t *testing.T, srcTree objecttree.ObjectTree, peerId string) (func(context.Context, syncdeps.Request, syncdeps.ResponseCollector) error, *[]int) {
		t.Helper()
		var batchSizes []int
		fn := func(reqCtx context.Context, _ syncdeps.Request, coll syncdeps.ResponseCollector) error {
			srcTree.Lock()
			producer, err := response.NewResponseProducer("spaceId", srcTree, nil, nil)
			srcTree.Unlock()
			if err != nil {
				return err
			}
			for {
				rsp, err := producer.NewResponse(1024 * 1024)
				if err != nil {
					return err
				}
				if len(rsp.Changes) == 0 {
					return nil
				}
				batchSizes = append(batchSizes, len(rsp.Changes))
				if err := coll.CollectResponse(reqCtx, peerId, srcTree.Id(), rsp); err != nil {
					return err
				}
			}
		}
		return fn, &batchSizes
	}

	// First change payload >= 1 MiB forces ResponseProducer to emit [root] alone in batch 1.
	largePayload := bytes.Repeat([]byte("a"), 1024*1024)

	cases := []struct {
		name            string
		derived         bool
		payloads        [][]byte
		validator       objecttree.ValidatorFunc
		expectedBatches []int
	}{
		{
			name:            "ValidateFilterRawTree non-derived",
			derived:         false,
			payloads:        [][]byte{largePayload},
			validator:       objecttree.ValidateFilterRawTree,
			expectedBatches: []int{1, 1},
		},
		{
			name:            "ValidateRawTreeDefault non-derived",
			derived:         false,
			payloads:        [][]byte{largePayload},
			validator:       objecttree.ValidateRawTreeDefault,
			expectedBatches: []int{1, 1},
		},
		{
			name:            "ValidateRawTreeDefault derived",
			derived:         true,
			payloads:        [][]byte{largePayload},
			validator:       objecttree.ValidateRawTreeDefault,
			expectedBatches: []int{1, 1},
		},
		{
			name:            "three-batch linear tree after large first change",
			derived:         false,
			payloads:        [][]byte{largePayload, []byte("tail")},
			validator:       objecttree.ValidateFilterRawTree,
			expectedBatches: []int{1, 1, 1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srcStore := newSpaceStorage(t, "src.db")
			dstStore := newSpaceStorage(t, "dst.db")
			srcTree := buildSourceTree(t, srcStore, tc.derived, tc.payloads...)

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
			peerId := "peer-1"
			req := &objectmessages.Request{}
			tCtx := peer.CtxWithPeerId(ctx, peerId)
			sendFn, batchSizes := streamViaProducer(t, srcTree, peerId)

			syncClientMock.EXPECT().CreateNewTreeRequest(peerId, srcTree.Id()).Return(req)
			syncClientMock.EXPECT().SendTreeRequest(tCtx, req, gomock.Any()).DoAndReturn(sendFn)

			getter := treeRemoteGetter{
				deps: BuildDeps{
					SpaceId:            "spaceId",
					SyncClient:         syncClientMock,
					AclList:            acc.Acl,
					SpaceStorage:       dstStore,
					ValidateObjectTree: tc.validator,
				},
				treeId: srcTree.Id(),
			}

			st, gotPeerId, err := getter.getTree(tCtx)
			require.NoError(t, err)
			assert.Equal(t, peerId, gotPeerId)
			assert.Equal(t, tc.expectedBatches, *batchSizes)
			heads, err := st.Heads(ctx)
			require.NoError(t, err)
			assert.ElementsMatch(t, srcTree.Heads(), heads)
		})
	}

	t.Run("branching tree with large first branch", func(t *testing.T) {
		srcStore := newSpaceStorage(t, "src.db")
		branchStore := newSpaceStorage(t, "branch.db")
		dstStore := newSpaceStorage(t, "dst.db")

		srcTree := buildSourceTree(t, srcStore, false, largePayload)
		// Create a sibling branch directly off root in a separate store and merge it into srcTree.
		branchSt, err := branchStore.CreateTreeStorage(ctx, treestorage.TreeStorageCreatePayload{
			RootRawChange: srcTree.Header(),
			Heads:         []string{srcTree.Id()},
		})
		require.NoError(t, err)
		branchTree, err := objecttree.BuildObjectTree(branchSt, acc.Acl)
		require.NoError(t, err)
		branchTree.Lock()
		branchRes, err := branchTree.AddContent(ctx, objecttree.SignableChangeContent{
			Data:              bytes.Repeat([]byte("b"), 1024*1024),
			Key:               acc.Keys.SignKey,
			ShouldBeEncrypted: true,
			DataType:          "doc",
		})
		branchTree.Unlock()
		require.NoError(t, err)

		srcTree.Lock()
		_, err = srcTree.AddRawChanges(ctx, objecttree.RawChangesPayload{
			NewHeads:   branchRes.Heads,
			RawChanges: []*treechangeproto.RawTreeChangeWithId{branchRes.Added[0].RawTreeChangeWithId()},
		})
		srcTree.Unlock()
		require.NoError(t, err)
		require.Len(t, srcTree.Heads(), 2)

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
		peerId := "peer-1"
		req := &objectmessages.Request{}
		tCtx := peer.CtxWithPeerId(ctx, peerId)
		sendFn, batchSizes := streamViaProducer(t, srcTree, peerId)

		syncClientMock.EXPECT().CreateNewTreeRequest(peerId, srcTree.Id()).Return(req)
		syncClientMock.EXPECT().SendTreeRequest(tCtx, req, gomock.Any()).DoAndReturn(sendFn)

		getter := treeRemoteGetter{
			deps: BuildDeps{
				SpaceId:            "spaceId",
				SyncClient:         syncClientMock,
				AclList:            acc.Acl,
				SpaceStorage:       dstStore,
				ValidateObjectTree: objecttree.ValidateFilterRawTree,
			},
			treeId: srcTree.Id(),
		}

		st, gotPeerId, err := getter.getTree(tCtx)
		require.NoError(t, err)
		assert.Equal(t, peerId, gotPeerId)
		assert.Equal(t, []int{1, 1, 1}, *batchSizes)
		heads, err := st.Heads(ctx)
		require.NoError(t, err)
		assert.ElementsMatch(t, srcTree.Heads(), heads)
	})

	t.Run("probe against old responder streams derived tree with large first change", func(t *testing.T) {
		srcStore := newSpaceStorage(t, "src.db")
		dstStore := newSpaceStorage(t, "dst.db")
		srcTree := buildSourceTree(t, srcStore, true, largePayload)

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
		peerId := "peer-1"
		tCtx := peer.CtxWithPeerId(ctx, peerId)
		sendFn, batchSizes := streamViaProducer(t, srcTree, peerId)

		// Old responder ignores Probe=true and streams via ResponseProducer.
		syncClientMock.EXPECT().SendTreeRequest(tCtx, gomock.Any(), gomock.Any()).DoAndReturn(sendFn)

		// Selective-sync probe validator: when changes arrive from an old responder, validate full tree.
		selectiveValidator := func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (objecttree.ObjectTree, error) {
			if len(payload.Changes) == 0 {
				return nil, errors.New("probe-selected-type")
			}
			return objecttree.ValidateRawTreeDefault(payload, storageCreator, aclList)
		}

		getter := treeRemoteGetter{
			deps: BuildDeps{
				SpaceId:            "spaceId",
				SyncClient:         syncClientMock,
				AclList:            acc.Acl,
				SpaceStorage:       dstStore,
				ValidateObjectTree: selectiveValidator,
				Probe:              true,
			},
			treeId: srcTree.Id(),
		}

		st, gotPeerId, err := getter.getTree(tCtx)
		require.NoError(t, err)
		assert.Equal(t, peerId, gotPeerId)
		assert.Equal(t, []int{1, 1}, *batchSizes)
		heads, err := st.Heads(ctx)
		require.NoError(t, err)
		assert.ElementsMatch(t, srcTree.Heads(), heads)
	})

	t.Run("root-only non-derived tree at EOF", func(t *testing.T) {
		t.Run("ValidateRawTreeDefault succeeds and persists", func(t *testing.T) {
			srcStore := newSpaceStorage(t, "src.db")
			dstStore := newSpaceStorage(t, "dst.db")
			srcTree := buildSourceTree(t, srcStore, false)

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
			peerId := "peer-1"
			req := &objectmessages.Request{}
			tCtx := peer.CtxWithPeerId(ctx, peerId)
			sendFn, batchSizes := streamViaProducer(t, srcTree, peerId)

			syncClientMock.EXPECT().CreateNewTreeRequest(peerId, srcTree.Id()).Return(req)
			syncClientMock.EXPECT().SendTreeRequest(tCtx, req, gomock.Any()).DoAndReturn(sendFn)

			getter := treeRemoteGetter{
				deps: BuildDeps{
					SpaceId:      "spaceId",
					SyncClient:   syncClientMock,
					AclList:      acc.Acl,
					SpaceStorage: dstStore,
				},
				treeId: srcTree.Id(),
			}

			st, gotPeerId, err := getter.getTree(tCtx)
			require.NoError(t, err)
			assert.Equal(t, peerId, gotPeerId)
			assert.Equal(t, []int{1}, *batchSizes)
			heads, err := st.Heads(ctx)
			require.NoError(t, err)
			assert.Equal(t, []string{srcTree.Id()}, heads)
		})

		t.Run("ValidateFilterRawTree rejects without persisting", func(t *testing.T) {
			srcStore := newSpaceStorage(t, "src.db")
			dstStore := newSpaceStorage(t, "dst.db")
			srcTree := buildSourceTree(t, srcStore, false)

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
			peerId := "peer-1"
			req := &objectmessages.Request{}
			tCtx := peer.CtxWithPeerId(ctx, peerId)
			sendFn, batchSizes := streamViaProducer(t, srcTree, peerId)

			syncClientMock.EXPECT().CreateNewTreeRequest(peerId, srcTree.Id()).Return(req)
			syncClientMock.EXPECT().SendTreeRequest(tCtx, req, gomock.Any()).DoAndReturn(sendFn)

			getter := treeRemoteGetter{
				deps: BuildDeps{
					SpaceId:            "spaceId",
					SyncClient:         syncClientMock,
					AclList:            acc.Acl,
					SpaceStorage:       dstStore,
					ValidateObjectTree: objecttree.ValidateFilterRawTree,
				},
				treeId: srcTree.Id(),
			}

			_, _, err := getter.getTree(tCtx)
			require.ErrorIs(t, err, objecttree.ErrNoChangeInTree)
			assert.Equal(t, []int{1}, *batchSizes)
			_, err = dstStore.TreeStorage(ctx, srcTree.Id())
			assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
			_, err = dstStore.HeadStorage().GetEntry(ctx, srcTree.Id())
			assert.ErrorIs(t, err, anystore.ErrDocNotFound)
		})
	})

	t.Run("empty derived tree still rejected at EOF without persisting", func(t *testing.T) {
		srcStore := newSpaceStorage(t, "src.db")
		dstStore := newSpaceStorage(t, "dst.db")
		srcTree := buildSourceTree(t, srcStore, true)

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
		peerId := "peer-1"
		req := &objectmessages.Request{}
		tCtx := peer.CtxWithPeerId(ctx, peerId)
		sendFn, batchSizes := streamViaProducer(t, srcTree, peerId)

		syncClientMock.EXPECT().CreateNewTreeRequest(peerId, srcTree.Id()).Return(req)
		syncClientMock.EXPECT().SendTreeRequest(tCtx, req, gomock.Any()).DoAndReturn(sendFn)

		getter := treeRemoteGetter{
			deps: BuildDeps{
				SpaceId:      "spaceId",
				SyncClient:   syncClientMock,
				AclList:      acc.Acl,
				SpaceStorage: dstStore,
			},
			treeId: srcTree.Id(),
		}

		_, _, err := getter.getTree(tCtx)
		require.ErrorIs(t, err, objecttree.ErrDerived)
		assert.Equal(t, []int{1}, *batchSizes)
		_, err = dstStore.TreeStorage(ctx, srcTree.Id())
		assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		_, err = dstStore.HeadStorage().GetEntry(ctx, srcTree.Id())
		assert.ErrorIs(t, err, anystore.ErrDocNotFound)
	})

	t.Run("stream error after root-only batch returns transport error without validating", func(t *testing.T) {
		srcStore := newSpaceStorage(t, "src.db")
		dstStore := newSpaceStorage(t, "dst.db")
		srcTree := buildSourceTree(t, srcStore, false, largePayload)

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
		peerId := "peer-1"
		req := &objectmessages.Request{}
		tCtx := peer.CtxWithPeerId(ctx, peerId)
		transportErr := errors.New("stream reset")

		syncClientMock.EXPECT().CreateNewTreeRequest(peerId, srcTree.Id()).Return(req)
		syncClientMock.EXPECT().SendTreeRequest(tCtx, req, gomock.Any()).DoAndReturn(
			func(reqCtx context.Context, _ syncdeps.Request, coll syncdeps.ResponseCollector) error {
				srcTree.Lock()
				producer, err := response.NewResponseProducer("spaceId", srcTree, nil, nil)
				srcTree.Unlock()
				require.NoError(t, err)
				batch1, err := producer.NewResponse(1024 * 1024)
				require.NoError(t, err)
				require.Len(t, batch1.Changes, 1)
				require.NoError(t, coll.CollectResponse(reqCtx, peerId, srcTree.Id(), batch1))
				return transportErr
			})

		getter := treeRemoteGetter{
			deps: BuildDeps{
				SpaceId:            "spaceId",
				SyncClient:         syncClientMock,
				AclList:            acc.Acl,
				SpaceStorage:       dstStore,
				ValidateObjectTree: objecttree.ValidateFilterRawTree,
			},
			treeId: srcTree.Id(),
		}

		_, _, err := getter.getTree(tCtx)
		require.ErrorIs(t, err, transportErr)
		_, err = dstStore.TreeStorage(ctx, srcTree.Id())
		assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		_, err = dstStore.HeadStorage().GetEntry(ctx, srcTree.Id())
		assert.ErrorIs(t, err, anystore.ErrDocNotFound)
	})
}
