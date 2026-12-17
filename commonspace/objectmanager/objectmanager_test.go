package objectmanager

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/syncobjectgetter"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/treemanager/mock_treemanager"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/nodeconf/testconf"
)

const testSpaceId = "spaceId"

type testConf struct {
	*testconf.StubConf
	responsible bool
}

// IsResponsible is asked about a space, not about a tree.
func (c testConf) IsResponsible(spaceId string) bool { return c.responsible && spaceId == testSpaceId }

// testStorage is a space storage with the lookup of a tree only, over a real store.
type testStorage struct {
	spacestorage.SpaceStorage
	store       anystore.DB
	headStorage headstorage.HeadStorage
	// lookups counts the lookups, from their start
	lookups int
	// err, when set, is the result of every lookup
	err error
	// onLookup, when set, runs after a lookup and before its result is returned
	onLookup func()
}

func (s *testStorage) TreeStorage(ctx context.Context, id string) (objecttree.Storage, error) {
	s.lookups++
	if s.err != nil {
		return nil, s.err
	}
	st, err := objecttree.NewStorage(ctx, id, s.headStorage, s.store)
	if s.onLookup != nil {
		s.onLookup()
	}
	return st, err
}

type fixture struct {
	*objectManager
	t           *testing.T
	treeManager *mock_treemanager.MockTreeManager
	storage     *testStorage
	tree        *mock_synctree.MockSyncTree
	treeId      string
}

func newFixture(t *testing.T, responsible bool) *fixture {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	store, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "store.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	headStorage, err := headstorage.New(ctx, store)
	require.NoError(t, err)
	// a space storage has the collection of changes from its creation
	_, err = store.Collection(ctx, objecttree.CollName)
	require.NoError(t, err)
	fx := &fixture{
		t:           t,
		treeManager: mock_treemanager.NewMockTreeManager(ctrl),
		storage:     &testStorage{store: store, headStorage: headStorage},
		tree:        mock_synctree.NewMockSyncTree(ctrl),
		treeId:      "treeId",
	}
	fx.objectManager = &objectManager{
		TreeManager:   fx.treeManager,
		spaceId:       testSpaceId,
		spaceIsClosed: &atomic.Bool{},
		remoteLoads:   spacestate.NewRemoteLoads(),
		spaceStorage:  fx.storage,
		nodeConf:      testConf{StubConf: &testconf.StubConf{}, responsible: responsible},
	}
	return fx
}

// store stores a tree, with its root only, and makes it the tree of the fixture.
func (fx *fixture) store() objecttree.Storage {
	keys, err := accountdata.NewRandom()
	require.NoError(fx.t, err)
	acl, err := list.NewInMemoryDerivedAcl(testSpaceId, keys)
	require.NoError(fx.t, err)
	root, err := objecttree.CreateObjectTreeRoot(objecttree.ObjectTreeCreatePayload{
		PrivKey:    keys.SignKey,
		ChangeType: "type",
		SpaceId:    testSpaceId,
		Seed:       []byte("seed"),
		Timestamp:  1,
	}, acl)
	require.NoError(fx.t, err)
	st, err := objecttree.CreateStorage(context.Background(), root, fx.storage.headStorage, fx.storage.store)
	require.NoError(fx.t, err)
	fx.treeId = root.Id
	return st
}

func (fx *fixture) mark(status headstorage.DeletedStatus) {
	require.NoError(fx.t, fx.storage.headStorage.UpdateEntry(context.Background(), headstorage.HeadsUpdate{
		Id:            fx.treeId,
		DeletedStatus: &status,
	}))
}

// served expects the lookup of the tree to reach the tree manager once.
func (fx *fixture) served() {
	fx.treeManager.EXPECT().GetTree(gomock.Any(), testSpaceId, fx.treeId).Return(fx.tree, nil)
}

// The tree manager mock fails the test on any call that is not expected: a case with no
// call of served proves the tree manager is not asked.
func TestObjectManager_GetStoredObject(t *testing.T) {
	ctx := context.Background()
	t.Run("a stored tree comes from the tree manager", func(t *testing.T) {
		fx := newFixture(t, false)
		fx.store()
		fx.served()

		obj, err := fx.GetStoredObject(ctx, fx.treeId)
		require.NoError(t, err)
		require.Same(t, syncobjectgetter.SyncObject(fx.tree), obj)
	})
	t.Run("a tree with no entry is not stored: the tree manager is not asked", func(t *testing.T) {
		fx := newFixture(t, false)

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.ErrorIs(t, err, ErrObjectNotStored)
	})
	t.Run("an entry with no root is not a stored tree: the tree manager is not asked", func(t *testing.T) {
		fx := newFixture(t, false)
		// an app may keep the heads of a tree it did not fetch
		require.NoError(t, fx.storage.headStorage.UpdateEntry(ctx, headstorage.HeadsUpdate{Id: fx.treeId, Heads: []string{"head"}}))

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.ErrorIs(t, err, ErrObjectNotStored)
	})
	t.Run("a deleted tree whose changes are gone is not stored: the tree manager is not asked", func(t *testing.T) {
		fx := newFixture(t, false)
		require.NoError(t, fx.store().Delete(ctx))
		fx.mark(headstorage.DeletedStatusDeleted)

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.ErrorIs(t, err, ErrObjectNotStored)
	})
	t.Run("a tree queued for deletion that is still stored comes from the tree manager", func(t *testing.T) {
		fx := newFixture(t, false)
		fx.store()
		fx.mark(headstorage.DeletedStatusQueued)
		fx.served()

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.NoError(t, err)
	})
	t.Run("a storage that fails: its error, and the tree manager is not asked", func(t *testing.T) {
		fx := newFixture(t, false)
		fx.store()
		fx.storage.err = errors.New("storage failed")

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.ErrorIs(t, err, fx.storage.err)
	})
	t.Run("a tree with a part stored whose load asks peers: the tree manager is not asked", func(t *testing.T) {
		fx := newFixture(t, false)
		fx.store()
		end := fx.remoteLoads.Begin(fx.treeId)

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.ErrorIs(t, err, ErrObjectLoading)

		// the load asks no more: what is left of it is a local build
		end()
		fx.served()
		_, err = fx.GetStoredObject(ctx, fx.treeId)
		require.NoError(t, err)
	})
	t.Run("a load that starts and stores during the lookup: the mark is read after the storage", func(t *testing.T) {
		fx := newFixture(t, false)
		fx.store()
		// a load marks the tree before it stores: a lookup that finds its part finds its mark
		var end func()
		fx.storage.onLookup = func() { end = fx.remoteLoads.Begin(fx.treeId) }

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.ErrorIs(t, err, ErrObjectLoading)
		end()
	})
	t.Run("a marked tree is not looked up in the storage", func(t *testing.T) {
		fx := newFixture(t, false)
		fx.store()
		defer fx.remoteLoads.Begin(fx.treeId)()

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.ErrorIs(t, err, ErrObjectLoading)
		require.Zero(t, fx.storage.lookups)
	})
	t.Run("a reserved object is served with no lookup", func(t *testing.T) {
		fx := newFixture(t, false)
		fx.tree.EXPECT().Id().Return(fx.treeId).AnyTimes()
		fx.AddObject(fx.tree)
		defer fx.remoteLoads.Begin(fx.treeId)()

		obj, err := fx.GetStoredObject(ctx, fx.treeId)
		require.NoError(t, err)
		require.Same(t, syncobjectgetter.SyncObject(fx.tree), obj)
		require.Zero(t, fx.storage.lookups)
	})
	t.Run("a responsible node asks the tree manager as GetObject does", func(t *testing.T) {
		fx := newFixture(t, true)
		defer fx.remoteLoads.Begin(fx.treeId)()
		fx.served()

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.NoError(t, err)
		require.Zero(t, fx.storage.lookups)
	})
	t.Run("a closed space", func(t *testing.T) {
		fx := newFixture(t, false)
		fx.spaceIsClosed.Store(true)

		_, err := fx.GetStoredObject(ctx, fx.treeId)
		require.ErrorIs(t, err, ErrSpaceClosed)
	})
}
