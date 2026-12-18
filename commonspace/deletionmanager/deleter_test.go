package deletionmanager

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/deletionstate"
	"github.com/anyproto/any-sync/commonspace/deletionstate/mock_deletionstate"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage/mock_headstorage"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/object/treemanager"
	"github.com/anyproto/any-sync/commonspace/object/treemanager/mock_treemanager"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
)

func TestDeleter_Delete(t *testing.T) {
	ctrl := gomock.NewController(t)
	treeManager := mock_treemanager.NewMockTreeManager(ctrl)
	st := mock_spacestorage.NewMockSpaceStorage(ctrl)
	delState := mock_deletionstate.NewMockObjectDeletionState(ctrl)
	headStorage := mock_headstorage.NewMockHeadStorage(ctrl)

	deleter := newDeleter(st, delState, treeManager, log)

	t.Run("deleter delete mark deleted success", func(t *testing.T) {
		id := "id"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{id})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), id).Return(nil, treestorage.ErrUnknownTreeId)
		treeManager.EXPECT().MarkTreeDeleted(gomock.Any(), spaceId, id).Return(nil)
		delState.EXPECT().Delete(id).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), id).Return(nil, nil)

		deleter.Delete(context.Background())
	})

	t.Run("deleter delete mark deleted other error", func(t *testing.T) {
		id := "id"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{id})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), id).Return(nil, fmt.Errorf("unknown error"))

		deleter.Delete(context.Background())
	})

	t.Run("deleter delete mark deleted fail", func(t *testing.T) {
		id := "id"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{id})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), id).Return(nil, treestorage.ErrUnknownTreeId)
		treeManager.EXPECT().MarkTreeDeleted(gomock.Any(), spaceId, id).Return(fmt.Errorf("mark error"))

		deleter.Delete(context.Background())
	})

	t.Run("deleter delete success", func(t *testing.T) {
		id := "id"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{id})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), id).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, id).Return(nil)
		delState.EXPECT().Delete(id).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), id).Return(nil, nil)

		deleter.Delete(context.Background())
	})

	t.Run("deleter delete error", func(t *testing.T) {
		id := "id"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{id})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), id).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, id).Return(fmt.Errorf("some error"))

		deleter.Delete(context.Background())
	})

	t.Run("delete bound children happy path", func(t *testing.T) {
		parentId := "parent"
		childId := "child1"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{parentId})
		st.EXPECT().Id().Return(spaceId)
		// parent deletion
		st.EXPECT().TreeStorage(gomock.Any(), parentId).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, parentId).Return(nil)
		// children lookup
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), parentId).Return([]headstorage.HeadsEntry{
			{Id: childId, DeletedStatus: headstorage.DeletedStatusNotDeleted},
		}, nil)
		// child queued before parent retirement and child deletion
		gomock.InOrder(
			delState.EXPECT().Exists(childId).Return(false),
			delState.EXPECT().Add(map[string]struct{}{childId: {}}),
			delState.EXPECT().Exists(childId).Return(true),
			delState.EXPECT().Delete(parentId).Return(nil),
			st.EXPECT().TreeStorage(gomock.Any(), childId).Return(nil, nil),
			treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, childId).Return(nil),
			delState.EXPECT().Delete(childId).Return(nil),
		)

		deleter.Delete(context.Background())
	})

	t.Run("delete bound children skips already deleted", func(t *testing.T) {
		parentId := "parent"
		childId := "child-deleted"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{parentId})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), parentId).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, parentId).Return(nil)
		delState.EXPECT().Delete(parentId).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), parentId).Return([]headstorage.HeadsEntry{
			{Id: childId, DeletedStatus: headstorage.DeletedStatusDeleted},
		}, nil)
		// no child deletion calls expected

		deleter.Delete(context.Background())
	})

	t.Run("delete bound children GetEntriesByParentId error", func(t *testing.T) {
		parentId := "parent"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{parentId})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), parentId).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, parentId).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), parentId).Return(nil, fmt.Errorf("db error"))

		deleter.Delete(context.Background())
	})

	t.Run("delete bound children tryMarkDeleted failure", func(t *testing.T) {
		parentId := "parent"
		childId := "child-mark-fail"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{parentId})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), parentId).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, parentId).Return(nil)
		delState.EXPECT().Delete(parentId).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), parentId).Return([]headstorage.HeadsEntry{
			{Id: childId, DeletedStatus: headstorage.DeletedStatusNotDeleted},
		}, nil)
		// child tryMarkDeleted returns non-tree-storage error
		gomock.InOrder(
			delState.EXPECT().Exists(childId).Return(false),
			delState.EXPECT().Add(map[string]struct{}{childId: {}}),
			delState.EXPECT().Exists(childId).Return(true),
			st.EXPECT().TreeStorage(gomock.Any(), childId).Return(nil, fmt.Errorf("unexpected error")),
		)

		deleter.Delete(context.Background())
	})

	t.Run("delete bound children DeleteTree failure", func(t *testing.T) {
		parentId := "parent"
		childId := "child-del-fail"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{parentId})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), parentId).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, parentId).Return(nil)
		delState.EXPECT().Delete(parentId).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), parentId).Return([]headstorage.HeadsEntry{
			{Id: childId, DeletedStatus: headstorage.DeletedStatusNotDeleted},
		}, nil)
		gomock.InOrder(
			delState.EXPECT().Exists(childId).Return(false),
			delState.EXPECT().Add(map[string]struct{}{childId: {}}),
			delState.EXPECT().Exists(childId).Return(true),
			st.EXPECT().TreeStorage(gomock.Any(), childId).Return(nil, nil),
			treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, childId).Return(fmt.Errorf("delete tree error")),
		)

		deleter.Delete(context.Background())
	})

	t.Run("delete bound children state.Delete failure", func(t *testing.T) {
		parentId := "parent"
		childId := "child-state-fail"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{parentId})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), parentId).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, parentId).Return(nil)
		delState.EXPECT().Delete(parentId).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), parentId).Return([]headstorage.HeadsEntry{
			{Id: childId, DeletedStatus: headstorage.DeletedStatusNotDeleted},
		}, nil)
		gomock.InOrder(
			delState.EXPECT().Exists(childId).Return(false),
			delState.EXPECT().Add(map[string]struct{}{childId: {}}),
			delState.EXPECT().Exists(childId).Return(true),
			st.EXPECT().TreeStorage(gomock.Any(), childId).Return(nil, nil),
			treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, childId).Return(nil),
			delState.EXPECT().Delete(childId).Return(fmt.Errorf("state delete error")),
		)

		deleter.Delete(context.Background())
	})

	t.Run("delete bound children skips removal when queue write fails", func(t *testing.T) {
		parentId := "parent"
		childId := "child-queue-fail"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{parentId})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), parentId).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, parentId).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), parentId).Return([]headstorage.HeadsEntry{
			{Id: childId, DeletedStatus: headstorage.DeletedStatusNotDeleted},
		}, nil)
		gomock.InOrder(
			delState.EXPECT().Exists(childId).Return(false),
			delState.EXPECT().Add(map[string]struct{}{childId: {}}),
			delState.EXPECT().Exists(childId).Return(false),
		)

		deleter.Delete(context.Background())
	})

	t.Run("delete bound children already queued in state skips Add", func(t *testing.T) {
		parentId := "parent"
		childId := "child-queued"
		spaceId := "spaceId"
		delState.EXPECT().GetQueued().Return([]string{parentId})
		st.EXPECT().Id().Return(spaceId)
		st.EXPECT().TreeStorage(gomock.Any(), parentId).Return(nil, nil)
		treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, parentId).Return(nil)
		delState.EXPECT().Delete(parentId).Return(nil)
		st.EXPECT().HeadStorage().Return(headStorage)
		headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), parentId).Return([]headstorage.HeadsEntry{
			{Id: childId, DeletedStatus: headstorage.DeletedStatusQueued},
		}, nil)
		gomock.InOrder(
			delState.EXPECT().Exists(childId).Return(true),
			delState.EXPECT().Exists(childId).Return(true),
			st.EXPECT().TreeStorage(gomock.Any(), childId).Return(nil, nil),
			treeManager.EXPECT().DeleteTree(gomock.Any(), spaceId, childId).Return(nil),
			delState.EXPECT().Delete(childId).Return(nil),
		)

		deleter.Delete(context.Background())
	})
}

func TestDeleter_BoundChildQueuedBeforeRowRemoval(t *testing.T) {
	t.Run("load between row removal and final status does not ask peers", func(t *testing.T) {
		ctx := context.Background()
		fx := newRealBoundChildFixture(t, nil)
		ctrl := gomock.NewController(t)
		treeManager := mock_treemanager.NewMockTreeManager(ctrl)
		syncClient := mock_synctree.NewMockSyncClient(ctrl)
		remoteLoads := &spacestate.RemoteLoads{}

		treeManager.EXPECT().DeleteTree(gomock.Any(), fx.spStore.Id(), fx.parentId).DoAndReturn(func(ctx context.Context, _, treeId string) error {
			trSt, err := fx.spStore.TreeStorage(ctx, treeId)
			require.NoError(t, err)
			return trSt.Delete(ctx)
		})
		treeManager.EXPECT().DeleteTree(gomock.Any(), fx.spStore.Id(), fx.childId).DoAndReturn(func(ctx context.Context, _, treeId string) error {
			entry, err := fx.spStore.HeadStorage().GetEntry(ctx, treeId)
			require.NoError(t, err)
			assert.Equal(t, headstorage.DeletedStatusQueued, entry.DeletedStatus)

			trSt, err := fx.spStore.TreeStorage(ctx, treeId)
			require.NoError(t, err)
			require.NoError(t, trSt.Delete(ctx))

			_, err = fx.spStore.TreeStorage(ctx, treeId)
			require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
			entry, err = fx.spStore.HeadStorage().GetEntry(ctx, treeId)
			require.NoError(t, err)
			assert.Equal(t, headstorage.DeletedStatusQueued, entry.DeletedStatus)

			loadCtx := peer.CtxWithPeerId(ctx, "peerB")
			_, loadErr := synctree.BuildSyncTreeOrGetRemote(loadCtx, treeId, synctree.BuildDeps{
				SpaceId:      fx.spStore.Id(),
				SpaceStorage: fx.spStore,
				SyncClient:   syncClient,
				RemoteLoads:  remoteLoads,
			})
			require.ErrorIs(t, loadErr, spacestorage.ErrTreeStorageAlreadyDeleted)
			assert.False(t, remoteLoads.Has(treeId))
			return nil
		})

		d := newDeleter(fx.spStore, fx.delState, treeManager, log)
		d.Delete(ctx)

		for _, id := range []string{fx.parentId, fx.childId} {
			entry, err := fx.spStore.HeadStorage().GetEntry(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, headstorage.DeletedStatusDeleted, entry.DeletedStatus)
			_, err = fx.spStore.TreeStorage(ctx, id)
			require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		}
		assert.Empty(t, fx.delState.GetQueued())
	})

	t.Run("transient storage.Delete failure on cached SyncTree retries and deletes rows", func(t *testing.T) {
		ctx := context.Background()
		fx := newRealBoundChildFixture(t, nil)
		wrappedStore := &failOnceTreeDeleteSpaceStorage{
			SpaceStorage: fx.spStore,
			targetId:     fx.childId,
			err:          errors.New("transient storage delete error"),
		}
		treeManager := &cachingSyncTreeManager{
			spStore: wrappedStore,
			acl:     fx.acl,
			cache:   map[string]synctree.SyncTree{},
		}

		d := newDeleter(fx.spStore, fx.delState, treeManager, log)
		d.Delete(ctx)

		parentEntry, err := fx.spStore.HeadStorage().GetEntry(ctx, fx.parentId)
		require.NoError(t, err)
		assert.Equal(t, headstorage.DeletedStatusDeleted, parentEntry.DeletedStatus)
		_, err = fx.spStore.TreeStorage(ctx, fx.parentId)
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)

		childEntry, err := fx.spStore.HeadStorage().GetEntry(ctx, fx.childId)
		require.NoError(t, err)
		assert.Equal(t, headstorage.DeletedStatusQueued, childEntry.DeletedStatus)
		assert.Equal(t, []string{fx.childId}, fx.delState.GetQueued())
		cachedTree, cached := treeManager.cache[fx.childId]
		require.True(t, cached)
		_, err = fx.spStore.TreeStorage(ctx, fx.childId)
		require.NoError(t, err)

		d.Delete(ctx)

		childEntry, err = fx.spStore.HeadStorage().GetEntry(ctx, fx.childId)
		require.NoError(t, err)
		assert.Equal(t, headstorage.DeletedStatusDeleted, childEntry.DeletedStatus)
		_, err = fx.spStore.TreeStorage(ctx, fx.childId)
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		assert.Empty(t, fx.delState.GetQueued())
		assert.Empty(t, treeManager.cache)
		assert.Equal(t, 2, wrappedStore.deleteCalls)
		assert.Equal(t, 1, treeManager.builds[fx.childId])
		_, err = cachedTree.GetChange(fx.childId)
		require.ErrorIs(t, err, objecttree.ErrDeleted)
	})

	t.Run("failed Queued write leaves parent queued and retries cascade via MarkTreeDeleted", func(t *testing.T) {
		ctx := context.Background()
		var queueHead *failOnceQueueHeadStorage
		fx := newRealBoundChildFixture(t, func(spStore spacestorage.SpaceStorage, childId string) spacestorage.SpaceStorage {
			queueHead = &failOnceQueueHeadStorage{
				HeadStorage: spStore.HeadStorage(),
				targetId:    childId,
				err:         errors.New("transient queue write error"),
			}
			return &overrideHeadSpaceStorage{
				SpaceStorage: spStore,
				headStorage:  queueHead,
			}
		})
		ctrl := gomock.NewController(t)
		treeManager := mock_treemanager.NewMockTreeManager(ctrl)

		gomock.InOrder(
			treeManager.EXPECT().DeleteTree(gomock.Any(), fx.spStore.Id(), fx.parentId).DoAndReturn(func(ctx context.Context, _, treeId string) error {
				trSt, err := fx.spStore.TreeStorage(ctx, treeId)
				require.NoError(t, err)
				return trSt.Delete(ctx)
			}),
			treeManager.EXPECT().MarkTreeDeleted(gomock.Any(), fx.spStore.Id(), fx.parentId).Return(nil),
			treeManager.EXPECT().DeleteTree(gomock.Any(), fx.spStore.Id(), fx.childId).DoAndReturn(func(ctx context.Context, _, treeId string) error {
				trSt, err := fx.spStore.TreeStorage(ctx, treeId)
				require.NoError(t, err)
				return trSt.Delete(ctx)
			}),
		)

		d := newDeleter(fx.spStore, fx.delState, treeManager, log)
		d.Delete(ctx)

		require.True(t, queueHead.failed)
		parentEntry, err := fx.spStore.HeadStorage().GetEntry(ctx, fx.parentId)
		require.NoError(t, err)
		assert.Equal(t, headstorage.DeletedStatusQueued, parentEntry.DeletedStatus)
		assert.Equal(t, []string{fx.parentId}, fx.delState.GetQueued())
		_, err = fx.spStore.TreeStorage(ctx, fx.parentId)
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)

		childEntry, err := fx.spStore.HeadStorage().GetEntry(ctx, fx.childId)
		require.NoError(t, err)
		assert.Equal(t, headstorage.DeletedStatusNotDeleted, childEntry.DeletedStatus)
		_, err = fx.spStore.TreeStorage(ctx, fx.childId)
		require.NoError(t, err)

		d.Delete(ctx)

		for _, id := range []string{fx.parentId, fx.childId} {
			entry, err := fx.spStore.HeadStorage().GetEntry(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, headstorage.DeletedStatusDeleted, entry.DeletedStatus)
			_, err = fx.spStore.TreeStorage(ctx, id)
			require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		}
		assert.Empty(t, fx.delState.GetQueued())
	})
}

type failOnceDeleteObjectStorage struct {
	objecttree.Storage
	failed      *bool
	deleteCalls *int
	err         error
}

func (s *failOnceDeleteObjectStorage) Delete(ctx context.Context) error {
	*s.deleteCalls++
	if !*s.failed {
		*s.failed = true
		return s.err
	}
	return s.Storage.Delete(ctx)
}

type failOnceTreeDeleteSpaceStorage struct {
	spacestorage.SpaceStorage
	targetId    string
	err         error
	deleteCalls int
	failed      bool
}

func (s *failOnceTreeDeleteSpaceStorage) TreeStorage(ctx context.Context, id string) (objecttree.Storage, error) {
	st, err := s.SpaceStorage.TreeStorage(ctx, id)
	if err != nil || id != s.targetId {
		return st, err
	}
	return &failOnceDeleteObjectStorage{
		Storage:     st,
		failed:      &s.failed,
		deleteCalls: &s.deleteCalls,
		err:         s.err,
	}, nil
}

type cachingSyncTreeManager struct {
	treemanager.TreeManager
	spStore spacestorage.SpaceStorage
	acl     list.AclList
	cache   map[string]synctree.SyncTree
	builds  map[string]int
}

func (m *cachingSyncTreeManager) DeleteTree(ctx context.Context, spaceId, treeId string) error {
	tr, ok := m.cache[treeId]
	if !ok {
		var err error
		tr, err = synctree.BuildSyncTreeOrGetRemote(ctx, treeId, synctree.BuildDeps{
			SpaceId:         spaceId,
			SpaceStorage:    m.spStore,
			AclList:         m.acl,
			BuildObjectTree: objecttree.BuildEmptyDataObjectTree,
			OnClose:         func(string) {},
		})
		if err != nil {
			return err
		}
		if m.builds == nil {
			m.builds = map[string]int{}
		}
		m.builds[treeId]++
		m.cache[treeId] = tr
	}
	if err := tr.Delete(); err != nil {
		return err
	}
	delete(m.cache, treeId)
	_ = tr.Close()
	return nil
}

func (m *cachingSyncTreeManager) MarkTreeDeleted(ctx context.Context, spaceId, treeId string) error {
	return nil
}

type failOnceQueueHeadStorage struct {
	headstorage.HeadStorage
	targetId string
	err      error
	failed   bool
}

func (h *failOnceQueueHeadStorage) UpdateEntry(ctx context.Context, update headstorage.HeadsUpdate) error {
	if !h.failed && update.Id == h.targetId && update.DeletedStatus != nil && *update.DeletedStatus == headstorage.DeletedStatusQueued {
		h.failed = true
		return h.err
	}
	return h.HeadStorage.UpdateEntry(ctx, update)
}

type overrideHeadSpaceStorage struct {
	spacestorage.SpaceStorage
	headStorage headstorage.HeadStorage
}

func (s *overrideHeadSpaceStorage) HeadStorage() headstorage.HeadStorage {
	return s.headStorage
}

type realBoundChildFixture struct {
	spStore  spacestorage.SpaceStorage
	delState deletionstate.ObjectDeletionState
	acl      list.AclList
	parentId string
	childId  string
}

func newRealBoundChildFixture(t *testing.T, wrapStore func(spStore spacestorage.SpaceStorage, childId string) spacestorage.SpaceStorage) realBoundChildFixture {
	t.Helper()
	ctx := context.Background()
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

	db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "space.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	aclRoot := acc.Acl.Root()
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

	parentRoot, err := objecttree.CreateObjectTreeRoot(objecttree.ObjectTreeCreatePayload{
		PrivKey:     acc.Keys.SignKey,
		ChangeType:  "parent",
		SpaceId:     "spaceId",
		IsEncrypted: true,
	}, acc.Acl)
	require.NoError(t, err)
	_, err = spStore.CreateTreeStorage(ctx, treestorage.TreeStorageCreatePayload{
		RootRawChange: parentRoot,
		Heads:         []string{parentRoot.Id},
	})
	require.NoError(t, err)

	childRoot, err := objecttree.DeriveObjectTreeRoot(objecttree.ObjectTreeDerivePayload{
		ChangeType:  "child",
		SpaceId:     "spaceId",
		IsEncrypted: true,
		ParentId:    parentRoot.Id,
	}, acc.Acl)
	require.NoError(t, err)
	_, err = spStore.CreateTreeStorage(ctx, treestorage.TreeStorageCreatePayload{
		RootRawChange: childRoot,
		Heads:         []string{childRoot.Id},
	})
	require.NoError(t, err)

	if wrapStore != nil {
		spStore = wrapStore(spStore, childRoot.Id)
	}

	delState := deletionstate.New()
	a := &app.App{}
	a.Register(spStore).Register(delState)
	require.NoError(t, a.Start(ctx))
	t.Cleanup(func() { _ = a.Close(context.Background()) })

	delState.Add(map[string]struct{}{parentRoot.Id: {}})

	childEntry, err := spStore.HeadStorage().GetEntry(ctx, childRoot.Id)
	require.NoError(t, err)
	require.Equal(t, headstorage.DeletedStatusNotDeleted, childEntry.DeletedStatus)
	require.Equal(t, parentRoot.Id, childEntry.ParentId)

	return realBoundChildFixture{
		spStore:  spStore,
		delState: delState,
		acl:      acc.Acl,
		parentId: parentRoot.Id,
		childId:  childRoot.Id,
	}
}
