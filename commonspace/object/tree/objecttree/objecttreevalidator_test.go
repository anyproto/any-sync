package objecttree

import (
	"context"
	"sync/atomic"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
)

type trackedStorageCreator struct {
	store       anystore.DB
	headStorage headstorage.HeadStorage
	addSeq      *atomic.Uint64
}

func (c *trackedStorageCreator) CreateStorageWithDeferredCreation(ctx context.Context, payload treestorage.TreeStorageCreatePayload) (Storage, error) {
	st, err := CreateStorageWithDeferredCreation(ctx, payload.RootRawChange, c.headStorage, c.store)
	if err != nil {
		return nil, err
	}
	st.(*storageDeferredCreation).SetAddSeq(c.addSeq)
	return st, nil
}

func (c *trackedStorageCreator) CreateTreeStorage(ctx context.Context, payload treestorage.TreeStorageCreatePayload) (Storage, error) {
	st, err := CreateStorage(ctx, payload.RootRawChange, c.headStorage, c.store)
	if err != nil {
		return nil, err
	}
	st.(*storage).SetAddSeq(c.addSeq)
	return st, nil
}

func newTrackedStorageCreator(t *testing.T) *trackedStorageCreator {
	t.Helper()
	store := newTestStore(t)
	hs, err := headstorage.New(context.Background(), store)
	require.NoError(t, err)
	return &trackedStorageCreator{
		store:       store,
		headStorage: hs,
		addSeq:      &atomic.Uint64{},
	}
}

func assertTreeNotPersisted(t *testing.T, c *trackedStorageCreator, treeId string) {
	t.Helper()
	ctx := context.Background()
	_, err := c.headStorage.GetEntry(ctx, treeId)
	assert.ErrorIs(t, err, anystore.ErrDocNotFound)
	_, err = NewStorage(ctx, treeId, c.headStorage, c.store)
	assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
	_, err = c.store.OpenCollection(ctx, CollName)
	assert.ErrorIs(t, err, anystore.ErrCollectionNotFound)
	assert.Equal(t, uint64(0), c.addSeq.Load())
}

func useVerifiableEmptyDataDeps(t *testing.T) {
	t.Helper()
	useEmptyDataDeps(t, verifiableEmptyDataTreeDeps)
}

// useEmptyDataDeps overrides emptyDataTreeDeps until the end of the test.
func useEmptyDataDeps(t *testing.T, deps func(*treechangeproto.RawTreeChangeWithId, Storage, list.AclList) objectTreeDeps) {
	t.Helper()
	orig := emptyDataTreeDeps
	emptyDataTreeDeps = deps
	t.Cleanup(func() {
		emptyDataTreeDeps = orig
	})
}

func TestValidateRawTreeDefault_DoesNotPersistOnFailure(t *testing.T) {
	useVerifiableEmptyDataDeps(t)
	ctx := context.Background()

	t.Run("heads mismatch leaves no storage or head entry", func(t *testing.T) {
		exec := list.NewAclExecutor("spaceId")
		require.NoError(t, exec.Execute("a.init::a"))
		acc := exec.ActualAccounts()["a"]

		root, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
			PrivKey:     acc.Keys.SignKey,
			ChangeType:  "changeType",
			SpaceId:     "spaceId",
			IsEncrypted: true,
		}, acc.Acl)
		require.NoError(t, err)

		srcStore := newTestStore(t)
		srcHeads, err := headstorage.New(ctx, srcStore)
		require.NoError(t, err)
		srcTreeSt, err := CreateStorage(ctx, root, srcHeads, srcStore)
		require.NoError(t, err)
		initTestAddSeq(srcTreeSt)
		srcTree, err := BuildObjectTree(srcTreeSt, acc.Acl)
		require.NoError(t, err)

		srcTree.Lock()
		res, err := srcTree.AddContent(ctx, SignableChangeContent{
			Data:              []byte("first"),
			Key:               acc.Keys.SignKey,
			ShouldBeEncrypted: true,
			DataType:          mockDataType,
		})
		srcTree.Unlock()
		require.NoError(t, err)
		changes := []*treechangeproto.RawTreeChangeWithId{root, res.Added[0].RawTreeChangeWithId()}

		target := newTrackedStorageCreator(t)
		_, err = ValidateRawTreeDefault(treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       changes,
			Heads:         []string{res.Heads[0], "missing-head"},
		}, target, acc.Acl)
		require.ErrorIs(t, err, ErrHasInvalidChanges)
		assertTreeNotPersisted(t, target, root.Id)

		// A subsequent valid payload on the same storage succeeds.
		validTree, err := ValidateRawTreeDefault(treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       changes,
			Heads:         res.Heads,
		}, target, acc.Acl)
		require.NoError(t, err)
		assert.Equal(t, res.Heads, validTree.Heads())
		assert.Greater(t, target.addSeq.Load(), uint64(0))
	})

	t.Run("empty derived tree leaves no storage or head entry", func(t *testing.T) {
		exec := list.NewAclExecutor("spaceId")
		require.NoError(t, exec.Execute("a.init::a"))
		acc := exec.ActualAccounts()["a"]

		root, err := DeriveObjectTreeRoot(ObjectTreeDerivePayload{
			ChangeType:  "changeType",
			SpaceId:     "spaceId",
			IsEncrypted: true,
		}, acc.Acl)
		require.NoError(t, err)

		target := newTrackedStorageCreator(t)
		_, err = ValidateRawTreeDefault(treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       []*treechangeproto.RawTreeChangeWithId{root},
			Heads:         []string{root.Id},
		}, target, acc.Acl)
		require.ErrorIs(t, err, ErrDerived)
		assertTreeNotPersisted(t, target, root.Id)

		// Build a valid change on the derived root and validate on the same target storage.
		srcStore := newTestStore(t)
		srcHeads, err := headstorage.New(ctx, srcStore)
		require.NoError(t, err)
		srcTreeSt, err := CreateStorage(ctx, root, srcHeads, srcStore)
		require.NoError(t, err)
		initTestAddSeq(srcTreeSt)
		srcTree, err := BuildObjectTree(srcTreeSt, acc.Acl)
		require.NoError(t, err)

		srcTree.Lock()
		res, err := srcTree.AddContent(ctx, SignableChangeContent{
			Data:              []byte("initial"),
			Key:               acc.Keys.SignKey,
			ShouldBeEncrypted: true,
			DataType:          mockDataType,
		})
		srcTree.Unlock()
		require.NoError(t, err)

		validTree, err := ValidateRawTreeDefault(treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       []*treechangeproto.RawTreeChangeWithId{root, res.Added[0].RawTreeChangeWithId()},
			Heads:         res.Heads,
		}, target, acc.Acl)
		require.NoError(t, err)
		assert.Equal(t, res.Heads, validTree.Heads())
		assert.Greater(t, target.addSeq.Load(), uint64(0))
	})

	t.Run("compacted snapshot payload validates on match and leaves no storage on heads mismatch", func(t *testing.T) {
		exec := list.NewAclExecutor("spaceId")
		require.NoError(t, exec.Execute("a.init::a"))
		acc := exec.ActualAccounts()["a"]

		root, err := DeriveObjectTreeRoot(ObjectTreeDerivePayload{
			ChangeType:  "changeType",
			SpaceId:     "spaceId",
			IsEncrypted: true,
		}, acc.Acl)
		require.NoError(t, err)

		srcStore := newTestStore(t)
		srcHeads, err := headstorage.New(ctx, srcStore)
		require.NoError(t, err)
		srcTreeSt, err := CreateStorage(ctx, root, srcHeads, srcStore)
		require.NoError(t, err)
		initTestAddSeq(srcTreeSt)
		srcTree, err := BuildObjectTree(srcTreeSt, acc.Acl)
		require.NoError(t, err)

		srcTree.Lock()
		res1, err := srcTree.AddContent(ctx, SignableChangeContent{
			Data:              []byte("first"),
			Key:               acc.Keys.SignKey,
			ShouldBeEncrypted: true,
			DataType:          mockDataType,
		})
		srcTree.Unlock()
		require.NoError(t, err)

		srcTree.Lock()
		res2, err := srcTree.AddContent(ctx, SignableChangeContent{
			Data:              []byte("snapshot"),
			Key:               acc.Keys.SignKey,
			IsSnapshot:        true,
			ShouldBeEncrypted: true,
			DataType:          mockDataType,
		})
		srcTree.Unlock()
		require.NoError(t, err)

		changes := []*treechangeproto.RawTreeChangeWithId{
			root,
			res1.Added[0].RawTreeChangeWithId(),
			res2.Added[0].RawTreeChangeWithId(),
		}

		// Heads mismatch after snapshot reduction (Mode == Rebuild) leaves nothing persisted.
		target := newTrackedStorageCreator(t)
		_, err = ValidateRawTreeDefault(treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       changes,
			Heads:         []string{res2.Heads[0], "missing-head"},
		}, target, acc.Acl)
		require.ErrorIs(t, err, ErrHasInvalidChanges)
		assertTreeNotPersisted(t, target, root.Id)

		// Matching heads persist the compacted snapshot root on the same target storage.
		validTree, err := ValidateRawTreeDefault(treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       changes,
			Heads:         res2.Heads,
		}, target, acc.Acl)
		require.NoError(t, err)
		assert.Equal(t, res2.Heads, validTree.Heads())
		assert.Equal(t, res2.Heads[0], validTree.Root().Id)
		assert.False(t, IsEmptyDerivedTree(validTree))
		entry, err := target.headStorage.GetEntry(ctx, root.Id)
		require.NoError(t, err)
		assert.Equal(t, res2.Heads[0], entry.CommonSnapshot)
		assert.Greater(t, target.addSeq.Load(), uint64(0))
	})
}

func TestValidateFilterRawTree_DoesNotPersistOnEmptyFilteredTree(t *testing.T) {
	useVerifiableEmptyDataDeps(t)
	ctx := context.Background()

	exec := list.NewAclExecutor("spaceId")
	for _, cmd := range []string{
		"a.init::a",
		"a.invite::invId",
		"b.join::invId",
		"a.approve::b,r",
	} {
		require.NoError(t, exec.Execute(cmd), cmd)
	}
	aAccount := exec.ActualAccounts()["a"]
	bAccount := exec.ActualAccounts()["b"]

	root, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
		PrivKey:     aAccount.Keys.SignKey,
		ChangeType:  "changeType",
		SpaceId:     "spaceId",
		IsEncrypted: true,
	}, aAccount.Acl)
	require.NoError(t, err)

	// Prepare a readable change created while b still has the read key, then a second
	// branch after b is removed so b filters out every non-root change.
	readableStore := newTestStore(t)
	readableHeads, err := headstorage.New(ctx, readableStore)
	require.NoError(t, err)
	readableTreeSt, err := CreateStorage(ctx, root, readableHeads, readableStore)
	require.NoError(t, err)
	initTestAddSeq(readableTreeSt)
	readableTree, err := BuildKeyFilterableObjectTree(readableTreeSt, aAccount.Acl)
	require.NoError(t, err)
	readableTree.Lock()
	readableRes, err := readableTree.AddContent(ctx, SignableChangeContent{
		Data:              []byte("readable"),
		Key:               aAccount.Keys.SignKey,
		ShouldBeEncrypted: true,
		DataType:          mockDataType,
	})
	readableTree.Unlock()
	require.NoError(t, err)

	require.NoError(t, exec.Execute("a.remove::b"))

	unreadableStore := newTestStore(t)
	unreadableHeads, err := headstorage.New(ctx, unreadableStore)
	require.NoError(t, err)
	unreadableTreeSt, err := CreateStorage(ctx, root, unreadableHeads, unreadableStore)
	require.NoError(t, err)
	initTestAddSeq(unreadableTreeSt)
	unreadableTree, err := BuildKeyFilterableObjectTree(unreadableTreeSt, aAccount.Acl)
	require.NoError(t, err)
	unreadableTree.Lock()
	unreadableRes, err := unreadableTree.AddContent(ctx, SignableChangeContent{
		Data:              []byte("after-removal"),
		Key:               aAccount.Keys.SignKey,
		ShouldBeEncrypted: true,
		DataType:          mockDataType,
	})
	unreadableTree.Unlock()
	require.NoError(t, err)

	target := newTrackedStorageCreator(t)
	_, err = ValidateFilterRawTree(treestorage.TreeStorageCreatePayload{
		RootRawChange: root,
		Changes:       []*treechangeproto.RawTreeChangeWithId{root, unreadableRes.Added[0].RawTreeChangeWithId()},
		Heads:         unreadableRes.Heads,
	}, target, bAccount.Acl)
	require.ErrorIs(t, err, ErrNoChangeInTree)
	assertTreeNotPersisted(t, target, root.Id)

	// A subsequent readable payload on the same storage succeeds.
	validTree, err := ValidateFilterRawTree(treestorage.TreeStorageCreatePayload{
		RootRawChange: root,
		Changes:       []*treechangeproto.RawTreeChangeWithId{root, readableRes.Added[0].RawTreeChangeWithId()},
		Heads:         readableRes.Heads,
	}, target, bAccount.Acl)
	require.NoError(t, err)
	assert.Equal(t, readableRes.Heads, validTree.Heads())
	assert.Greater(t, target.addSeq.Load(), uint64(0))
}
