package objecttree

import (
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
)

func TestEmptyDataObjectTree_IterateAfterAddSeqAndClearData(t *testing.T) {
	useVerifiableEmptyDataDeps(t)

	runCase := func(t *testing.T, build BuildObjectTreeFunc) {
		aclList, keys := prepareAclList(t)
		root, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
			PrivKey:     keys.SignKey,
			ChangeType:  "changeType",
			SpaceId:     "spaceId",
			IsEncrypted: true,
		}, aclList)
		require.NoError(t, err)

		store := createStore(ctx, t)
		changesColl, err := store.Collection(ctx, CollName)
		require.NoError(t, err)
		require.NoError(t, changesColl.EnsureIndex(ctx, anystore.IndexInfo{
			Fields: []string{TreeKey, OrderKey},
			Unique: true,
		}))
		heads, err := headstorage.New(ctx, store)
		require.NoError(t, err)
		st, err := CreateStorage(ctx, root, heads, store)
		require.NoError(t, err)
		initTestAddSeq(st)

		tree, err := build(st, aclList)
		require.NoError(t, err)

		tree.Lock()
		encRes, err := tree.AddContent(ctx, SignableChangeContent{
			Data:              []byte("encrypted-msg"),
			Key:               keys.SignKey,
			ShouldBeEncrypted: true,
			DataType:          mockDataType,
		})
		require.NoError(t, err)
		plainRes, err := tree.AddContent(ctx, SignableChangeContent{
			Data:              []byte("plaintext-msg"),
			Key:               keys.SignKey,
			ShouldBeEncrypted: false,
			DataType:          mockDataType,
		})
		require.NoError(t, err)

		assertAttachedDataCleared := func(tr ObjectTree) {
			ot := tr.(*objectTree)
			for _, id := range []string{encRes.Added[0].Id, plainRes.Added[0].Id} {
				ch, exists := ot.tree.attached[id]
				require.True(t, exists)
				assert.Nil(t, ch.Data, "empty-data tree must not retain change payload for %s", id)
				gotCh, gErr := tr.GetChange(id)
				require.NoError(t, gErr)
				assert.Nil(t, gotCh.Data, "GetChange must return nil Data for %s", id)
			}
		}
		assertAttachedDataCleared(tree)
		tree.Unlock()

		reopened, err := build(st, aclList)
		require.NoError(t, err)
		reopened.Lock()
		defer reopened.Unlock()
		assertAttachedDataCleared(reopened)

		var payloads []string
		err = reopened.IterateAfterAddSeq(ctx, 0, func(_ *Change, decrypted []byte) (any, error) {
			return string(decrypted), nil
		}, func(ch *Change) bool {
			assert.Nil(t, ch.Data)
			payloads = append(payloads, ch.Model.(string))
			return true
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"encrypted-msg", "plaintext-msg"}, payloads)

		var rawIds []string
		err = reopened.IterateAfterAddSeq(ctx, 0, nil, func(ch *Change) bool {
			assert.Nil(t, ch.Data)
			rawIds = append(rawIds, ch.Id)
			return true
		})
		require.NoError(t, err)
		assert.Equal(t, []string{encRes.Added[0].Id, plainRes.Added[0].Id}, rawIds)

		// Inbound AddRawChanges from a peer must also leave attached ch.Data == nil.
		peerStore := createStore(ctx, t)
		peerColl, err := peerStore.Collection(ctx, CollName)
		require.NoError(t, err)
		require.NoError(t, peerColl.EnsureIndex(ctx, anystore.IndexInfo{
			Fields: []string{TreeKey, OrderKey},
			Unique: true,
		}))
		peerHeads, err := headstorage.New(ctx, peerStore)
		require.NoError(t, err)
		peerSt, err := CreateStorage(ctx, root, peerHeads, peerStore)
		require.NoError(t, err)
		initTestAddSeq(peerSt)
		peerTree, err := build(peerSt, aclList)
		require.NoError(t, err)
		peerTree.Lock()
		peerRes, err := peerTree.AddContent(ctx, SignableChangeContent{
			Data:              []byte("peer-msg"),
			Key:               keys.SignKey,
			ShouldBeEncrypted: true,
			DataType:          mockDataType,
		})
		peerTree.Unlock()
		require.NoError(t, err)

		addRes, err := reopened.AddRawChanges(ctx, RawChangesPayload{
			NewHeads:   peerRes.Heads,
			RawChanges: peerRes.RawChanges(),
		})
		require.NoError(t, err)
		require.Len(t, addRes.Added, 1)
		peerAttached, exists := reopened.(*objectTree).tree.attached[addRes.Added[0].Id]
		require.True(t, exists)
		assert.Nil(t, peerAttached.Data)

		// Snapshot writes via AddContent must also clear ch.Data on the new root.
		snapRes, err := reopened.AddContent(ctx, SignableChangeContent{
			Data:              []byte("snapshot-msg"),
			Key:               keys.SignKey,
			ShouldBeEncrypted: true,
			IsSnapshot:        true,
			DataType:          mockDataType,
		})
		require.NoError(t, err)
		snapAttached, exists := reopened.(*objectTree).tree.attached[snapRes.Added[0].Id]
		require.True(t, exists)
		assert.Nil(t, snapAttached.Data)
		gotSnap, err := reopened.GetChange(snapRes.Added[0].Id)
		require.NoError(t, err)
		assert.Nil(t, gotSnap.Data)

		// Positive cursor (> 0) replay on empty-data trees must also decode encrypted changes via UnmarshallData.
		var afterPayloads []string
		err = reopened.IterateAfterAddSeq(ctx, plainRes.Added[0].AddSeq, func(_ *Change, decrypted []byte) (any, error) {
			return string(decrypted), nil
		}, func(ch *Change) bool {
			assert.Nil(t, ch.Data)
			afterPayloads = append(afterPayloads, ch.Model.(string))
			return true
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"peer-msg", "snapshot-msg"}, afterPayloads)
	}

	t.Run("BuildEmptyDataObjectTree", func(t *testing.T) {
		runCase(t, BuildEmptyDataObjectTree)
	})
	t.Run("BuildEmptyDataTestableTree", func(t *testing.T) {
		runCase(t, BuildEmptyDataTestableTree)
	})
}

func TestIterateAfterAddSeq_CustomChangeBuilderFallback(t *testing.T) {
	aclList, keys := prepareAclList(t)
	root, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
		PrivKey:     keys.SignKey,
		ChangeType:  "changeType",
		SpaceId:     "spaceId",
		IsEncrypted: true,
	}, aclList)
	require.NoError(t, err)

	store := createStore(ctx, t)
	changesColl, err := store.Collection(ctx, CollName)
	require.NoError(t, err)
	require.NoError(t, changesColl.EnsureIndex(ctx, anystore.IndexInfo{
		Fields: []string{TreeKey, OrderKey},
		Unique: true,
	}))
	heads, err := headstorage.New(ctx, store)
	require.NoError(t, err)
	st, err := CreateStorage(ctx, root, heads, store)
	require.NoError(t, err)
	initTestAddSeq(st)

	tree, err := BuildObjectTree(st, aclList)
	require.NoError(t, err)
	ot := tree.(*objectTree)
	ot.changeBuilder = minimalChangeBuilder{inner: ot.changeBuilder}

	tree.Lock()
	defer tree.Unlock()
	_, err = tree.AddContent(ctx, SignableChangeContent{
		Data:              []byte("custom-builder-payload"),
		Key:               keys.SignKey,
		ShouldBeEncrypted: true,
		DataType:          mockDataType,
	})
	require.NoError(t, err)

	var got []string
	err = tree.IterateAfterAddSeq(ctx, 0, func(_ *Change, decrypted []byte) (any, error) {
		return string(decrypted), nil
	}, func(ch *Change) bool {
		got = append(got, ch.Model.(string))
		return true
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"custom-builder-payload"}, got)
}

// The buffer encrypted payloads are decrypted into must not be the payload of a
// plaintext change.
func TestIterateAfterAddSeq_PlaintextPayloadIsNotReused(t *testing.T) {
	aclList, keys := prepareAclList(t)
	root, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
		PrivKey:     keys.SignKey,
		ChangeType:  "changeType",
		SpaceId:     "spaceId",
		IsEncrypted: true,
	}, aclList)
	require.NoError(t, err)

	store := createStore(ctx, t)
	heads, err := headstorage.New(ctx, store)
	require.NoError(t, err)
	st, err := CreateStorage(ctx, root, heads, store)
	require.NoError(t, err)
	initTestAddSeq(st)
	tree, err := BuildObjectTree(st, aclList)
	require.NoError(t, err)

	tree.Lock()
	defer tree.Unlock()
	contents := []SignableChangeContent{
		{Data: []byte("a plaintext payload longer than the next one")},
		{Data: []byte("encrypted"), ShouldBeEncrypted: true},
	}
	for _, content := range contents {
		content.Key = keys.SignKey
		content.DataType = mockDataType
		_, err = tree.AddContent(ctx, content)
		require.NoError(t, err)
	}

	var plaintext []byte
	var payloads []string
	err = tree.IterateAfterAddSeq(ctx, 0, func(ch *Change, decrypted []byte) (any, error) {
		if ch.ReadKeyId == "" {
			plaintext = ch.Data
		}
		return string(decrypted), nil
	}, func(ch *Change) bool {
		payloads = append(payloads, ch.Model.(string))
		return true
	})
	require.NoError(t, err)
	assert.Equal(t, []string{string(contents[0].Data), string(contents[1].Data)}, payloads)
	assert.Equal(t, string(contents[0].Data), string(plaintext))
}
