package spacestorage

import (
	"context"
	"path/filepath"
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
