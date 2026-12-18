package objecttree

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage/mock_headstorage"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/util/crypto"
)

func newTestStore(t *testing.T) anystore.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := anystore.Open(context.Background(), dbPath, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestCreateStorageLateArrivingChild(t *testing.T) {
	StorageChangeBuilder = func(keys crypto.KeyStorage, rootChange *treechangeproto.RawTreeChangeWithId) ChangeBuilder {
		return &nonVerifiableChangeBuilder{
			ChangeBuilder: NewChangeBuilder(newMockKeyStorage(), rootChange),
		}
	}

	t.Run("parent already queued for deletion - child gets queued", func(t *testing.T) {
		ctx := context.Background()
		store := newTestStore(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)

		creator := NewMockChangeCreator(nil)

		// Create non-derived parent tree first
		parentRoot := creator.CreateRoot("parent1", "aclHead")
		_, err = CreateStorage(ctx, parentRoot, hs, store)
		require.NoError(t, err)

		// Mark parent as queued for deletion
		deletedStatus := headstorage.DeletedStatusQueued
		err = hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
			Id:            "parent1",
			DeletedStatus: &deletedStatus,
		})
		require.NoError(t, err)

		// Create child with ParentId pointing to the deleted parent
		childRoot := creator.CreateDerivedRootWithParent("child1", "parent1")
		_, err = CreateStorage(ctx, childRoot, hs, store)
		require.NoError(t, err)

		// Verify child is queued for deletion
		childEntry, err := hs.GetEntry(ctx, "child1")
		require.NoError(t, err)
		require.Equal(t, headstorage.DeletedStatusQueued, childEntry.DeletedStatus)
	})

	t.Run("parent not deleted - child is not queued", func(t *testing.T) {
		ctx := context.Background()
		store := newTestStore(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)

		creator := NewMockChangeCreator(nil)

		// Create non-derived parent tree (not deleted)
		parentRoot := creator.CreateRoot("parent2", "aclHead")
		_, err = CreateStorage(ctx, parentRoot, hs, store)
		require.NoError(t, err)

		// Create child with ParentId pointing to active parent
		childRoot := creator.CreateDerivedRootWithParent("child2", "parent2")
		_, err = CreateStorage(ctx, childRoot, hs, store)
		require.NoError(t, err)

		// Verify child is NOT queued for deletion
		childEntry, err := hs.GetEntry(ctx, "child2")
		require.NoError(t, err)
		require.Equal(t, headstorage.DeletedStatusNotDeleted, childEntry.DeletedStatus)
	})

	t.Run("parent does not exist - child stored with the binding", func(t *testing.T) {
		ctx := context.Background()
		store := newTestStore(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)

		creator := NewMockChangeCreator(nil)

		// The parent may arrive later or from another peer; the child
		// must not wait for it.
		childRoot := creator.CreateDerivedRootWithParent("child3", "later-parent")
		_, err = CreateStorage(ctx, childRoot, hs, store)
		require.NoError(t, err)

		childEntry, err := hs.GetEntry(ctx, "child3")
		require.NoError(t, err)
		require.Equal(t, "later-parent", childEntry.ParentId)
		require.Equal(t, headstorage.DeletedStatusNotDeleted, childEntry.DeletedStatus)

		// The binding is queryable before the parent exists, so a later
		// parent deletion still cascades.
		children, err := hs.GetEntriesByParentId(ctx, "later-parent")
		require.NoError(t, err)
		require.Len(t, children, 1)
		require.Equal(t, "child3", children[0].Id)
	})

	t.Run("parent is derived - stored; the rule is enforced at creation", func(t *testing.T) {
		ctx := context.Background()
		store := newTestStore(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)

		creator := NewMockChangeCreator(nil)

		parentRoot := creator.CreateDerivedRoot("derived-parent", true)
		_, err = CreateStorage(ctx, parentRoot, hs, store)
		require.NoError(t, err)

		// Replication stores what it is given, in any arrival order;
		// objecttreebuilder.DeriveTree refuses this at creation.
		childRoot := creator.CreateDerivedRootWithParent("child4", "derived-parent")
		_, err = CreateStorage(ctx, childRoot, hs, store)
		require.NoError(t, err)

		childEntry, err := hs.GetEntry(ctx, "child4")
		require.NoError(t, err)
		require.Equal(t, "derived-parent", childEntry.ParentId)
		require.Equal(t, headstorage.DeletedStatusNotDeleted, childEntry.DeletedStatus)
	})

	t.Run("parent lookup error - propagates", func(t *testing.T) {
		ctx := context.Background()
		store := newTestStore(t)
		hs := mock_headstorage.NewMockHeadStorage(gomock.NewController(t))
		boom := errors.New("boom")
		hs.EXPECT().GetEntry(gomock.Any(), "child5").Return(headstorage.HeadsEntry{}, anystore.ErrDocNotFound)
		hs.EXPECT().GetEntry(gomock.Any(), "parent5").Return(headstorage.HeadsEntry{}, boom)

		creator := NewMockChangeCreator(nil)

		// Only "not found" means the parent has not arrived; anything
		// else must not be mistaken for it.
		childRoot := creator.CreateDerivedRootWithParent("child5", "parent5")
		_, err := CreateStorage(ctx, childRoot, hs, store)
		require.ErrorIs(t, err, boom)
	})
}

func TestStorage_Has(t *testing.T) {
	StorageChangeBuilder = func(keys crypto.KeyStorage, rootChange *treechangeproto.RawTreeChangeWithId) ChangeBuilder {
		return &nonVerifiableChangeBuilder{
			ChangeBuilder: NewChangeBuilder(newMockKeyStorage(), rootChange),
		}
	}

	t.Run("change of another tree in the same store is not found", func(t *testing.T) {
		// given
		ctx := context.Background()
		store := newTestStore(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)
		creator := NewMockChangeCreator(nil)
		tree1, err := CreateStorage(ctx, creator.CreateRoot("tree1", "aclHead"), hs, store)
		require.NoError(t, err)
		tree2, err := CreateStorage(ctx, creator.CreateRoot("tree2", "aclHead"), hs, store)
		require.NoError(t, err)
		initTestAddSeq(tree1)
		initTestAddSeq(tree2)
		err = tree1.AddAll(ctx, []StorageChange{
			{Id: "edit1", OrderId: "b", RawChange: []byte("data1"), PrevIds: []string{"tree1"}, SnapshotId: "tree1"},
		}, []string{"edit1"}, "tree1")
		require.NoError(t, err)
		err = tree2.AddAll(ctx, []StorageChange{
			{Id: "edit2", OrderId: "b", RawChange: []byte("data2"), PrevIds: []string{"tree2"}, SnapshotId: "tree2"},
		}, []string{"edit2"}, "tree2")
		require.NoError(t, err)

		// when
		hasOwn, err := tree1.Has(ctx, "edit1")
		require.NoError(t, err)
		hasOther, err := tree1.Has(ctx, "edit2")
		require.NoError(t, err)
		hasUnknown, err := tree1.Has(ctx, "unknown")
		require.NoError(t, err)

		// then
		require.True(t, hasOwn)
		require.False(t, hasOther)
		require.False(t, hasUnknown)
	})
}

func TestCreateStorage_RefusesDeletedMarker(t *testing.T) {
	origBuilder := StorageChangeBuilder
	StorageChangeBuilder = func(keys crypto.KeyStorage, rootChange *treechangeproto.RawTreeChangeWithId) ChangeBuilder {
		return &nonVerifiableChangeBuilder{
			ChangeBuilder: NewChangeBuilder(newMockKeyStorage(), rootChange),
		}
	}
	t.Cleanup(func() {
		StorageChangeBuilder = origBuilder
	})

	newTestStoreWithChanges := func(t *testing.T) (anystore.DB, anystore.Collection) {
		t.Helper()
		store := newTestStore(t)
		coll, err := store.Collection(context.Background(), CollName)
		require.NoError(t, err)
		return store, coll
	}

	statuses := []struct {
		name   string
		status headstorage.DeletedStatus
	}{
		{name: "queued", status: headstorage.DeletedStatusQueued},
		{name: "deleted", status: headstorage.DeletedStatusDeleted},
	}

	for _, tc := range statuses {
		t.Run("CreateStorage refuses "+tc.name+" marker", func(t *testing.T) {
			ctx := context.Background()
			store, changesColl := newTestStoreWithChanges(t)
			hs, err := headstorage.New(ctx, store)
			require.NoError(t, err)
			creator := NewMockChangeCreator(nil)

			status := tc.status
			require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
				Id:            "tree1",
				DeletedStatus: &status,
			}))

			root := creator.CreateRoot("tree1", "aclHead")
			_, err = CreateStorage(ctx, root, hs, store)
			require.ErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)
			assert.Equal(t, treestorage.ErrTreeStorageAlreadyDeleted, err)

			_, err = changesColl.FindId(ctx, "tree1")
			assert.ErrorIs(t, err, anystore.ErrDocNotFound)
			_, err = NewStorage(ctx, "tree1", hs, store)
			assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)

			entry, err := hs.GetEntry(ctx, "tree1")
			require.NoError(t, err)
			assert.Equal(t, tc.status, entry.DeletedStatus)
			assert.Empty(t, entry.Heads)
		})

		t.Run("CreateStorageTx inside caller tx refuses "+tc.name+" marker", func(t *testing.T) {
			ctx := context.Background()
			store, changesColl := newTestStoreWithChanges(t)
			hs, err := headstorage.New(ctx, store)
			require.NoError(t, err)
			creator := NewMockChangeCreator(nil)

			status := tc.status
			require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
				Id:            "tree1",
				DeletedStatus: &status,
			}))

			tx, err := store.WriteTx(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			root := creator.CreateRoot("tree1", "aclHead")
			_, err = CreateStorageTx(tx.Context(), root, hs, store)
			require.ErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)
			assert.Equal(t, treestorage.ErrTreeStorageAlreadyDeleted, err)
			require.NoError(t, tx.Commit())

			_, err = changesColl.FindId(ctx, "tree1")
			assert.ErrorIs(t, err, anystore.ErrDocNotFound)
			_, err = NewStorage(ctx, "tree1", hs, store)
			assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		})

		t.Run("CreateStorageWithDeferredCreation refuses "+tc.name+" marker upfront", func(t *testing.T) {
			ctx := context.Background()
			store, changesColl := newTestStoreWithChanges(t)
			hs, err := headstorage.New(ctx, store)
			require.NoError(t, err)
			creator := NewMockChangeCreator(nil)

			status := tc.status
			require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
				Id:            "tree1",
				DeletedStatus: &status,
			}))

			root := creator.CreateRoot("tree1", "aclHead")
			_, err = CreateStorageWithDeferredCreation(ctx, root, hs, store)
			require.ErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)
			assert.Equal(t, treestorage.ErrTreeStorageAlreadyDeleted, err)

			_, err = changesColl.FindId(ctx, "tree1")
			assert.ErrorIs(t, err, anystore.ErrDocNotFound)
			_, err = NewStorage(ctx, "tree1", hs, store)
			assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		})

		t.Run("deferred AddAll, AddAllNoError, and Delete refuse "+tc.name+" marker set after init", func(t *testing.T) {
			ops := []struct {
				name string
				run  func(ctx context.Context, st Storage) error
			}{
				{
					name: "AddAll",
					run: func(ctx context.Context, st Storage) error {
						return st.AddAll(ctx, []StorageChange{
							{Id: "c1", OrderId: "b", RawChange: []byte("data"), PrevIds: []string{"tree1"}, SnapshotId: "tree1"},
						}, []string{"c1"}, "tree1")
					},
				},
				{
					name: "AddAllNoError",
					run: func(ctx context.Context, st Storage) error {
						return st.AddAllNoError(ctx, []StorageChange{
							{Id: "c1", OrderId: "b", RawChange: []byte("data"), PrevIds: []string{"tree1"}, SnapshotId: "tree1"},
						}, []string{"c1"}, "tree1")
					},
				},
				{
					name: "Delete",
					run: func(ctx context.Context, st Storage) error {
						return st.Delete(ctx)
					},
				},
			}

			for _, op := range ops {
				t.Run(op.name, func(t *testing.T) {
					ctx := context.Background()
					store, changesColl := newTestStoreWithChanges(t)
					hs, err := headstorage.New(ctx, store)
					require.NoError(t, err)
					creator := NewMockChangeCreator(nil)

					root := creator.CreateRoot("tree1", "aclHead")
					st, err := CreateStorageWithDeferredCreation(ctx, root, hs, store)
					require.NoError(t, err)
					var seq atomic.Uint64
					st.(*storageDeferredCreation).SetAddSeq(&seq)

					status := tc.status
					require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
						Id:            "tree1",
						DeletedStatus: &status,
					}))

					err = op.run(ctx, st)
					require.ErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)
					assert.Equal(t, uint64(0), seq.Load())

					_, err = changesColl.FindId(ctx, "tree1")
					assert.ErrorIs(t, err, anystore.ErrDocNotFound)
					_, err = NewStorage(ctx, "tree1", hs, store)
					assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
					entry, err := hs.GetEntry(ctx, "tree1")
					require.NoError(t, err)
					assert.Equal(t, tc.status, entry.DeletedStatus)
					assert.Empty(t, entry.Heads)
				})
			}
		})

		t.Run("ErrTreeExists takes precedence over "+tc.name+" marker when root is stored", func(t *testing.T) {
			ctx := context.Background()
			store, _ := newTestStoreWithChanges(t)
			hs, err := headstorage.New(ctx, store)
			require.NoError(t, err)
			creator := NewMockChangeCreator(nil)

			root := creator.CreateRoot("tree1", "aclHead")
			// Prepare deferred handles before the tree is stored to cover AddAll, AddAllNoError, and Delete races.
			deferredAddAll, err := CreateStorageWithDeferredCreation(ctx, root, hs, store)
			require.NoError(t, err)
			initTestAddSeq(deferredAddAll)

			deferredAddAllNoErr, err := CreateStorageWithDeferredCreation(ctx, root, hs, store)
			require.NoError(t, err)
			initTestAddSeq(deferredAddAllNoErr)

			deferredDelete, err := CreateStorageWithDeferredCreation(ctx, root, hs, store)
			require.NoError(t, err)
			initTestAddSeq(deferredDelete)

			_, err = CreateStorage(ctx, root, hs, store)
			require.NoError(t, err)
			status := tc.status
			require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
				Id:            "tree1",
				DeletedStatus: &status,
			}))

			_, err = CreateStorage(ctx, root, hs, store)
			require.ErrorIs(t, err, treestorage.ErrTreeExists)
			assert.NotErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)

			_, err = CreateStorageWithDeferredCreation(ctx, root, hs, store)
			require.ErrorIs(t, err, treestorage.ErrTreeExists)
			assert.NotErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)

			err = deferredAddAll.AddAll(ctx, []StorageChange{
				{Id: "c1", OrderId: "b", RawChange: []byte("data"), PrevIds: []string{"tree1"}, SnapshotId: "tree1"},
			}, []string{"c1"}, "tree1")
			require.ErrorIs(t, err, treestorage.ErrTreeExists)
			assert.NotErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)

			err = deferredAddAllNoErr.AddAllNoError(ctx, []StorageChange{
				{Id: "c1", OrderId: "b", RawChange: []byte("data"), PrevIds: []string{"tree1"}, SnapshotId: "tree1"},
			}, []string{"c1"}, "tree1")
			require.ErrorIs(t, err, treestorage.ErrTreeExists)
			assert.NotErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)

			err = deferredDelete.Delete(ctx)
			require.ErrorIs(t, err, treestorage.ErrTreeExists)
			assert.NotErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)
		})
	}

	t.Run("CreateStorageWithDeferredCreation preserves ErrTreeExists under concurrent store and mark", func(t *testing.T) {
		ctx := context.Background()
		store, _ := newTestStoreWithChanges(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)
		creator := NewMockChangeCreator(nil)
		root := creator.CreateRoot("tree1", "aclHead")

		// Simulate a concurrent writer storing root and marking it queued just as GetEntry returns.
		mockHS := mock_headstorage.NewMockHeadStorage(gomock.NewController(t))
		mockHS.EXPECT().GetEntry(gomock.Any(), "tree1").DoAndReturn(func(callCtx context.Context, _ string) (headstorage.HeadsEntry, error) {
			_, createErr := CreateStorage(callCtx, root, hs, store)
			require.NoError(t, createErr)
			queued := headstorage.DeletedStatusQueued
			require.NoError(t, hs.UpdateEntry(callCtx, headstorage.HeadsUpdate{
				Id:            "tree1",
				DeletedStatus: &queued,
			}))
			return headstorage.HeadsEntry{Id: "tree1", DeletedStatus: queued}, nil
		})

		_, err = CreateStorageWithDeferredCreation(ctx, root, mockHS, store)
		require.ErrorIs(t, err, treestorage.ErrTreeExists)
		assert.NotErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)
	})

	t.Run("heads-only stub with DeletedStatusNotDeleted can be created", func(t *testing.T) {
		ctx := context.Background()
		store, _ := newTestStoreWithChanges(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)
		creator := NewMockChangeCreator(nil)

		// Write heads-only entries with DeletedStatusNotDeleted and zero rows in changes.
		for _, id := range []string{"stub1", "stub2"} {
			snap := id
			require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
				Id:             id,
				Heads:          []string{id},
				CommonSnapshot: &snap,
			}))
		}

		root1 := creator.CreateRoot("stub1", "aclHead")
		_, err = CreateStorage(ctx, root1, hs, store)
		require.NoError(t, err)
		st1, err := NewStorage(ctx, "stub1", hs, store)
		require.NoError(t, err)
		assert.Equal(t, "stub1", st1.Id())

		root2 := creator.CreateRoot("stub2", "aclHead")
		deferred, err := CreateStorageWithDeferredCreation(ctx, root2, hs, store)
		require.NoError(t, err)
		initTestAddSeq(deferred)
		require.NoError(t, deferred.AddAll(ctx, nil, []string{"stub2"}, "stub2"))
		st2, err := NewStorage(ctx, "stub2", hs, store)
		require.NoError(t, err)
		assert.Equal(t, "stub2", st2.Id())
	})

	t.Run("deleted child of queued parent is refused without downgrading DeletedStatusDeleted", func(t *testing.T) {
		ctx := context.Background()
		store, changesColl := newTestStoreWithChanges(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)
		creator := NewMockChangeCreator(nil)

		queued := headstorage.DeletedStatusQueued
		require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
			Id:            "parent1",
			DeletedStatus: &queued,
		}))
		deleted := headstorage.DeletedStatusDeleted
		require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
			Id:            "child1",
			DeletedStatus: &deleted,
		}))

		childRoot := creator.CreateDerivedRootWithParent("child1", "parent1")
		_, err = CreateStorage(ctx, childRoot, hs, store)
		require.ErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)

		_, err = changesColl.FindId(ctx, "child1")
		assert.ErrorIs(t, err, anystore.ErrDocNotFound)
		_, err = NewStorage(ctx, "child1", hs, store)
		assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		entry, err := hs.GetEntry(ctx, "child1")
		require.NoError(t, err)
		assert.Equal(t, headstorage.DeletedStatusDeleted, entry.DeletedStatus)
	})

	t.Run("fresh store without changes collection is not poisoned on refusal", func(t *testing.T) {
		ctx := context.Background()
		store := newTestStore(t)
		hs, err := headstorage.New(ctx, store)
		require.NoError(t, err)
		creator := NewMockChangeCreator(nil)

		deleted := headstorage.DeletedStatusDeleted
		require.NoError(t, hs.UpdateEntry(ctx, headstorage.HeadsUpdate{
			Id:            "tree1",
			DeletedStatus: &deleted,
		}))

		root1 := creator.CreateRoot("tree1", "aclHead")
		_, err = CreateStorage(ctx, root1, hs, store)
		require.ErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)

		_, err = CreateStorageWithDeferredCreation(ctx, root1, hs, store)
		require.ErrorIs(t, err, treestorage.ErrTreeStorageAlreadyDeleted)

		_, err = store.OpenCollection(ctx, CollName)
		assert.ErrorIs(t, err, anystore.ErrCollectionNotFound)

		// Creating a non-deleted tree afterward on the same store must still succeed.
		root2 := creator.CreateRoot("tree2", "aclHead")
		_, err = CreateStorage(ctx, root2, hs, store)
		require.NoError(t, err)
		st2, err := NewStorage(ctx, "tree2", hs, store)
		require.NoError(t, err)
		assert.Equal(t, "tree2", st2.Id())
	})

	t.Run("head lookup error propagates without poisoning fresh store", func(t *testing.T) {
		ctx := context.Background()
		store := newTestStore(t)
		boom := errors.New("head lookup failed")
		creator := NewMockChangeCreator(nil)
		root := creator.CreateRoot("tree1", "aclHead")

		hs1 := mock_headstorage.NewMockHeadStorage(gomock.NewController(t))
		hs1.EXPECT().GetEntry(gomock.Any(), "tree1").Return(headstorage.HeadsEntry{}, boom)
		_, err := CreateStorage(ctx, root, hs1, store)
		require.ErrorIs(t, err, boom)

		hs2 := mock_headstorage.NewMockHeadStorage(gomock.NewController(t))
		hs2.EXPECT().GetEntry(gomock.Any(), "tree1").Return(headstorage.HeadsEntry{}, boom)
		_, err = CreateStorageWithDeferredCreation(ctx, root, hs2, store)
		require.ErrorIs(t, err, boom)

		hsReal, err := headstorage.New(ctx, store)
		require.NoError(t, err)
		_, err = CreateStorage(ctx, root, hsReal, store)
		require.NoError(t, err)
	})
}
