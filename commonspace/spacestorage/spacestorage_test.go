package spacestorage

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/consensus/consensusproto"
)

func TestSpaceStorage_CreateTreeRefusesDeletedMarker(t *testing.T) {
	assert.Equal(t, treestorage.ErrTreeStorageAlreadyDeleted, ErrTreeStorageAlreadyDeleted)
	assert.ErrorIs(t, treestorage.ErrTreeStorageAlreadyDeleted, ErrTreeStorageAlreadyDeleted)
	assert.ErrorIs(t, ErrTreeStorageAlreadyDeleted, treestorage.ErrTreeStorageAlreadyDeleted)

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
	spStore, err := Create(ctx, db, SpaceStorageCreatePayload{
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

	docRoot, err := objecttree.CreateObjectTreeRoot(objecttree.ObjectTreeCreatePayload{
		PrivKey:     acc.Keys.SignKey,
		ChangeType:  "doc",
		SpaceId:     "spaceId",
		IsEncrypted: true,
	}, acc.Acl)
	require.NoError(t, err)

	deleted := headstorage.DeletedStatusDeleted
	require.NoError(t, spStore.HeadStorage().UpdateEntry(ctx, headstorage.HeadsUpdate{
		Id:            docRoot.Id,
		DeletedStatus: &deleted,
	}))

	payload := treestorage.TreeStorageCreatePayload{
		RootRawChange: docRoot,
		Heads:         []string{docRoot.Id},
	}

	_, err = spStore.CreateTreeStorage(ctx, payload)
	require.ErrorIs(t, err, ErrTreeStorageAlreadyDeleted)
	assert.Equal(t, ErrTreeStorageAlreadyDeleted, err)

	_, err = spStore.CreateStorageWithDeferredCreation(ctx, payload)
	require.ErrorIs(t, err, ErrTreeStorageAlreadyDeleted)
	assert.Equal(t, ErrTreeStorageAlreadyDeleted, err)

	_, err = spStore.TreeStorage(ctx, docRoot.Id)
	assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)

	// Stored tree marked queued must still return ErrTreeExists.
	docRoot2, err := objecttree.CreateObjectTreeRoot(objecttree.ObjectTreeCreatePayload{
		PrivKey:     acc.Keys.SignKey,
		ChangeType:  "doc2",
		SpaceId:     "spaceId",
		IsEncrypted: true,
	}, acc.Acl)
	require.NoError(t, err)
	payload2 := treestorage.TreeStorageCreatePayload{
		RootRawChange: docRoot2,
		Heads:         []string{docRoot2.Id},
	}
	_, err = spStore.CreateTreeStorage(ctx, payload2)
	require.NoError(t, err)
	queued := headstorage.DeletedStatusQueued
	require.NoError(t, spStore.HeadStorage().UpdateEntry(ctx, headstorage.HeadsUpdate{
		Id:            docRoot2.Id,
		DeletedStatus: &queued,
	}))

	_, err = spStore.CreateTreeStorage(ctx, payload2)
	require.ErrorIs(t, err, treestorage.ErrTreeExists)
	_, err = spStore.CreateStorageWithDeferredCreation(ctx, payload2)
	require.ErrorIs(t, err, treestorage.ErrTreeExists)
}

type ensureIndexCountingDB struct {
	anystore.DB
	ensureCalls int
}

func (d *ensureIndexCountingDB) OpenCollection(ctx context.Context, name string) (anystore.Collection, error) {
	coll, err := d.DB.OpenCollection(ctx, name)
	if err != nil {
		return nil, err
	}
	return &ensureIndexCountingColl{Collection: coll, parent: d}, nil
}

type ensureIndexCountingColl struct {
	anystore.Collection
	parent *ensureIndexCountingDB
}

func (c *ensureIndexCountingColl) EnsureIndex(ctx context.Context, info ...anystore.IndexInfo) error {
	c.parent.ensureCalls++
	return c.Collection.EnsureIndex(ctx, info...)
}

func TestSpaceStorage_EnsureAddSeqIndex(t *testing.T) {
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

	dbPath := filepath.Join(t.TempDir(), "space.db")
	db, err := anystore.Open(ctx, dbPath, nil)
	require.NoError(t, err)

	// Missing changes collection surfaces ErrCollectionNotFound.
	require.ErrorIs(t, EnsureAddSeqIndex(ctx, db), anystore.ErrCollectionNotFound)

	aclRoot := acc.Acl.Root()
	_, err = Create(ctx, db, SpaceStorageCreatePayload{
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

	hasAddSeqIdx := func(store anystore.DB) bool {
		coll, cErr := store.OpenCollection(ctx, objecttree.CollName)
		require.NoError(t, cErr)
		return slices.ContainsFunc(coll.GetIndexes(), func(idx anystore.Index) bool {
			info := idx.Info()
			return info.Unique && !info.Sparse && slices.Equal(info.Fields, []string{"t", "q", "o"})
		})
	}

	assert.False(t, hasAddSeqIdx(db), "Create must not add the client-only AddSeq index")

	_, err = New(ctx, "spaceId", db)
	require.NoError(t, err)
	assert.False(t, hasAddSeqIdx(db), "New must not add the client-only AddSeq index")

	countingDB := &ensureIndexCountingDB{DB: db}
	require.NoError(t, EnsureAddSeqIndex(ctx, countingDB))
	assert.True(t, hasAddSeqIdx(db))
	assert.Equal(t, 1, countingDB.ensureCalls)

	// Second call must hit the in-memory GetIndexes pre-check without invoking EnsureIndex.
	require.NoError(t, EnsureAddSeqIndex(ctx, countingDB))
	assert.Equal(t, 1, countingDB.ensureCalls)

	// Reopening from disk must reload index metadata and still skip EnsureIndex.
	require.NoError(t, db.Close())
	reopened, err := anystore.Open(ctx, dbPath, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	reopenedCounting := &ensureIndexCountingDB{DB: reopened}
	require.NoError(t, EnsureAddSeqIndex(ctx, reopenedCounting))
	assert.Equal(t, 0, reopenedCounting.ensureCalls)
	assert.True(t, hasAddSeqIdx(reopened))

	// A pre-existing index with the same name/fields but mismatched flags must return an ErrIndexExists conflict.
	conflictPath := filepath.Join(t.TempDir(), "conflict.db")
	conflictDB, err := anystore.Open(ctx, conflictPath, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conflictDB.Close() })
	conflictColl, err := conflictDB.Collection(ctx, objecttree.CollName)
	require.NoError(t, err)
	require.NoError(t, conflictColl.EnsureIndex(ctx, anystore.IndexInfo{
		Fields: []string{"t", "q", "o"},
		Unique: false,
	}))
	require.ErrorIs(t, EnsureAddSeqIndex(ctx, conflictDB), anystore.ErrIndexExists)
}
