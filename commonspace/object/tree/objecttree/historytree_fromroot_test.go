package objecttree

import (
	"context"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
)

type countingOrderStorage struct {
	Storage
	visited []string
}

func (c *countingOrderStorage) GetAfterOrder(ctx context.Context, orderId string, iter StorageIterator) error {
	return c.Storage.GetAfterOrder(ctx, orderId, func(ctx context.Context, ch StorageChange) (bool, error) {
		c.visited = append(c.visited, ch.Id)
		return iter(ctx, ch)
	})
}

func collectTreeIds(t *testing.T, tr ReadableObjectTree) []string {
	t.Helper()
	var ids []string
	err := tr.IterateFrom(tr.Root().Id, nil, func(ch *Change) bool {
		ids = append(ids, ch.Id)
		return true
	})
	require.NoError(t, err)
	return ids
}

func TestHistoryTree_FromRoot(t *testing.T) {
	setupSnapshotted := func(t *testing.T) (objectTreeDeps, Storage) {
		t.Helper()
		aclList, _ := prepareAclList(t)
		mc, deps := prepareHistoryTreeDeps(t, aclList)
		h := aclList.Head().Id
		// DAG: 0 -> sn1 (snap) -> c2 -> sn3 (snap) -> c4
		//                       \-> c5 (concurrent branch off c2)
		raw := []*treechangeproto.RawTreeChangeWithId{
			mc.CreateRaw("sn1", h, "0", true, "0"),
			mc.CreateRaw("c2", h, "sn1", false, "sn1"),
			mc.CreateRaw("sn3", h, "sn1", true, "c2"),
			mc.CreateRaw("c4", h, "sn3", false, "sn3"),
			mc.CreateRaw("c5", h, "sn1", false, "c2"),
		}
		live, err := BuildTestableTree(deps.storage, deps.aclList)
		require.NoError(t, err)
		_, err = live.AddRawChanges(ctx, RawChangesPayload{NewHeads: []string{"c4", "c5"}, RawChanges: raw})
		require.NoError(t, err)
		return deps, deps.storage
	}

	t.Run("include head stops at snapshot by default and loads from root with FromRoot", func(t *testing.T) {
		deps, _ := setupSnapshotted(t)

		fromSnap, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:           []string{"c4"},
			IncludeBeforeId: true,
		})
		require.NoError(t, err)
		assert.Equal(t, "sn3", fromSnap.Root().Id)
		assert.Equal(t, []string{"sn3", "c4"}, collectTreeIds(t, fromSnap))

		fromRoot, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:           []string{"c4"},
			IncludeBeforeId: true,
			FromRoot:        true,
		})
		require.NoError(t, err)
		assert.Equal(t, "0", fromRoot.Root().Id)
		assert.Equal(t, []string{"c4"}, fromRoot.Heads())
		assert.Equal(t, []string{"0", "sn1", "c2", "sn3", "c4"}, collectTreeIds(t, fromRoot))
		assert.False(t, fromRoot.HasChanges("c5"))
	})

	t.Run("multiple concurrent heads with FromRoot", func(t *testing.T) {
		deps, _ := setupSnapshotted(t)
		ht, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:           []string{"c4", "c5"},
			IncludeBeforeId: true,
			FromRoot:        true,
		})
		require.NoError(t, err)
		assert.Equal(t, "0", ht.Root().Id)
		assert.ElementsMatch(t, []string{"c4", "c5"}, ht.Heads())
		assert.ElementsMatch(t, []string{"0", "sn1", "c2", "sn3", "c4", "c5"}, collectTreeIds(t, ht))
	})

	t.Run("IncludeBeforeId false excludes target head and returns ErrLoadBeforeRoot at root", func(t *testing.T) {
		deps, _ := setupSnapshotted(t)

		ht, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:           []string{"c4"},
			IncludeBeforeId: false,
			FromRoot:        true,
		})
		require.NoError(t, err)
		assert.Equal(t, "0", ht.Root().Id)
		assert.Equal(t, []string{"sn3"}, ht.Heads())
		assert.Equal(t, []string{"0", "sn1", "c2", "sn3"}, collectTreeIds(t, ht))

		for _, fromRoot := range []bool{false, true} {
			_, err = buildHistoryTree(deps, HistoryTreeParams{
				Heads:           []string{"0"},
				IncludeBeforeId: false,
				FromRoot:        fromRoot,
			})
			require.ErrorIs(t, err, ErrLoadBeforeRoot)
		}
	})

	t.Run("empty head string and empty heads slice", func(t *testing.T) {
		deps, _ := setupSnapshotted(t)

		cur, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:    []string{""},
			FromRoot: false,
		})
		require.NoError(t, err)
		assert.Equal(t, "sn1", cur.Root().Id)
		assert.ElementsMatch(t, []string{"c4", "c5"}, cur.Heads())

		fullEmptyStr, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:    []string{""},
			FromRoot: true,
		})
		require.NoError(t, err)
		assert.Equal(t, "0", fullEmptyStr.Root().Id)
		assert.ElementsMatch(t, []string{"c4", "c5"}, fullEmptyStr.Heads())
		assert.ElementsMatch(t, []string{"0", "sn1", "c2", "sn3", "c4", "c5"}, collectTreeIds(t, fullEmptyStr))

		fullNil, err := buildHistoryTree(deps, HistoryTreeParams{
			FromRoot: true,
		})
		require.NoError(t, err)
		assert.Equal(t, "0", fullNil.Root().Id)
		assert.ElementsMatch(t, []string{"0", "sn1", "c2", "sn3", "c4", "c5"}, collectTreeIds(t, fullNil))
	})

	t.Run("unknown head returns error and early head stops scan at head OrderId", func(t *testing.T) {
		deps, st := setupSnapshotted(t)

		_, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:           []string{"no-such-head"},
			IncludeBeforeId: true,
			FromRoot:        true,
		})
		require.ErrorIs(t, err, anystore.ErrDocNotFound)

		counting := &countingOrderStorage{Storage: st}
		deps.storage = counting
		deps.treeBuilder = newTreeBuilder(counting, deps.changeBuilder)

		ht, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:           []string{"sn1"},
			IncludeBeforeId: true,
			FromRoot:        true,
		})
		require.NoError(t, err)
		assert.Equal(t, "0", ht.Root().Id)
		assert.Equal(t, []string{"sn1"}, ht.Heads())
		assert.Equal(t, []string{"0", "sn1"}, collectTreeIds(t, ht))
		assert.NotContains(t, counting.visited, "sn3")
		assert.NotContains(t, counting.visited, "c4")
	})

	t.Run("current version with a missing parent returns ErrNoChangeInTree", func(t *testing.T) {
		prevDeps := defaultObjectTreeDeps
		defaultObjectTreeDeps = verifiableTreeDeps
		t.Cleanup(func() { defaultObjectTreeDeps = prevDeps })

		aclList, keys := prepareAclList(t)
		db := createStore(ctx, t)
		hs, err := headstorage.New(ctx, db)
		require.NoError(t, err)
		root, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
			PrivKey:    keys.SignKey,
			ChangeType: "test",
			SpaceId:    "spaceId",
			Seed:       []byte("tree"),
		}, aclList)
		require.NoError(t, err)
		st, err := CreateStorage(ctx, root, hs, db)
		require.NoError(t, err)
		initTestAddSeq(st)
		live, err := BuildObjectTree(st, aclList)
		require.NoError(t, err)
		var ids []string
		for i, isSnapshot := range []bool{false, false, true} {
			res, err := live.AddContent(ctx, SignableChangeContent{Data: []byte{byte(i)}, Key: keys.SignKey, IsSnapshot: isSnapshot})
			require.NoError(t, err)
			ids = append(ids, res.Heads[0])
		}
		current := HistoryTreeParams{Storage: st, AclList: aclList, Heads: []string{""}, FromRoot: true}
		ht, err := BuildNonVerifiableHistoryTree(current)
		require.NoError(t, err)
		assert.Equal(t, append([]string{root.Id}, ids...), collectTreeIds(t, ht))

		changesColl, err := db.Collection(ctx, CollName)
		require.NoError(t, err)
		require.NoError(t, changesColl.DeleteId(ctx, ids[0]))
		_, err = BuildNonVerifiableHistoryTree(current)
		require.ErrorIs(t, err, ErrNoChangeInTree)
	})

	t.Run("foreign or unattached head in storage returns ErrNoChangeInTree", func(t *testing.T) {
		prevDeps := defaultObjectTreeDeps
		defaultObjectTreeDeps = verifiableTreeDeps
		t.Cleanup(func() { defaultObjectTreeDeps = prevDeps })

		aclList, keys := prepareAclList(t)
		db := createStore(ctx, t)
		changesColl, err := db.Collection(ctx, CollName)
		require.NoError(t, err)
		require.NoError(t, changesColl.EnsureIndex(ctx, anystore.IndexInfo{
			Fields: []string{TreeKey, OrderKey},
			Unique: true,
		}))
		hs, err := headstorage.New(ctx, db)
		require.NoError(t, err)

		rootA, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
			PrivKey:    keys.SignKey,
			ChangeType: "test",
			SpaceId:    "spaceId",
			Seed:       []byte("tree-a"),
		}, aclList)
		require.NoError(t, err)
		stA, err := CreateStorage(ctx, rootA, hs, db)
		require.NoError(t, err)
		initTestAddSeq(stA)
		liveA, err := BuildObjectTree(stA, aclList)
		require.NoError(t, err)
		resA1, err := liveA.AddContent(ctx, SignableChangeContent{Data: []byte("a1"), Key: keys.SignKey, IsSnapshot: true})
		require.NoError(t, err)
		resA2, err := liveA.AddContent(ctx, SignableChangeContent{Data: []byte("a2"), Key: keys.SignKey})
		require.NoError(t, err)
		validHead := resA2.Heads[0]

		// Second tree sharing the same changes collection.
		rootB, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
			PrivKey:    keys.SignKey,
			ChangeType: "test",
			SpaceId:    "spaceId",
			Seed:       []byte("tree-b"),
		}, aclList)
		require.NoError(t, err)
		stB, err := CreateStorage(ctx, rootB, hs, db)
		require.NoError(t, err)
		initTestAddSeq(stB)
		liveB, err := BuildObjectTree(stB, aclList)
		require.NoError(t, err)
		resB1, err := liveB.AddContent(ctx, SignableChangeContent{Data: []byte("b1"), Key: keys.SignKey})
		require.NoError(t, err)
		foreignHead := resB1.Heads[0]

		// Insert an unattached row belonging to tree A with empty OrderId.
		orphanChange := StorageChange{
			Id:              "orphan-in-a",
			TreeId:          rootA.Id,
			RawChange:       resA1.Added[0].RawChange,
			SnapshotId:      rootA.Id,
			SnapshotCounter: 1,
			OrderId:         "",
		}
		require.NoError(t, stA.AddAll(ctx, []StorageChange{orphanChange}, liveA.Heads(), resA1.Heads[0]))

		for _, tc := range []struct {
			name            string
			heads           []string
			includeBeforeId bool
			fromRoot        bool
		}{
			{name: "foreign head alone with FromRoot", heads: []string{foreignHead}, includeBeforeId: true, fromRoot: true},
			{name: "valid plus foreign head with FromRoot", heads: []string{validHead, foreignHead}, includeBeforeId: true, fromRoot: true},
			{name: "foreign head alone without FromRoot", heads: []string{foreignHead}, includeBeforeId: true, fromRoot: false},
			{name: "valid plus foreign head without FromRoot", heads: []string{validHead, foreignHead}, includeBeforeId: true, fromRoot: false},
			{name: "foreign root with IncludeBeforeId false", heads: []string{rootB.Id}, includeBeforeId: false, fromRoot: true},
			{name: "unattached row with FromRoot", heads: []string{orphanChange.Id}, includeBeforeId: true, fromRoot: true},
			{name: "valid plus unattached row with FromRoot", heads: []string{validHead, orphanChange.Id}, includeBeforeId: true, fromRoot: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := BuildNonVerifiableHistoryTree(HistoryTreeParams{
					Storage:         stA,
					AclList:         aclList,
					Heads:           tc.heads,
					IncludeBeforeId: tc.includeBeforeId,
					FromRoot:        tc.fromRoot,
				})
				require.ErrorIs(t, err, ErrNoChangeInTree)
			})
		}

		tb := newTreeBuilder(stA, nil)
		tb.ctx = ctx
		_, err = tb.maxHeadsOrder(nil)
		require.Error(t, err)
	})

	t.Run("BuildNonVerifiableHistoryTree and BuildHistoryTree honor FromRoot", func(t *testing.T) {
		prevDeps := defaultObjectTreeDeps
		defaultObjectTreeDeps = verifiableTreeDeps
		t.Cleanup(func() { defaultObjectTreeDeps = prevDeps })

		aclList, keys := prepareAclList(t)
		root, err := CreateObjectTreeRoot(ObjectTreeCreatePayload{
			PrivKey:     keys.SignKey,
			ChangeType:  "test",
			SpaceId:     "spaceId",
			IsEncrypted: true,
			Seed:        []byte("seed"),
		}, aclList)
		require.NoError(t, err)

		db := createStore(ctx, t)
		changesColl, err := db.Collection(ctx, CollName)
		require.NoError(t, err)
		require.NoError(t, changesColl.EnsureIndex(ctx, anystore.IndexInfo{
			Fields: []string{TreeKey, OrderKey},
			Unique: true,
		}))
		hs, err := headstorage.New(ctx, db)
		require.NoError(t, err)
		st, err := CreateStorage(ctx, root, hs, db)
		require.NoError(t, err)
		initTestAddSeq(st)

		live, err := BuildObjectTree(st, aclList)
		require.NoError(t, err)

		var ids []string
		for i := range 6 {
			res, err := live.AddContent(ctx, SignableChangeContent{
				Data:              []byte{byte(i)},
				Key:               keys.SignKey,
				IsSnapshot:        i == 3,
				ShouldBeEncrypted: true,
			})
			require.NoError(t, err)
			require.Len(t, res.Heads, 1)
			ids = append(ids, res.Heads[0])
		}

		for _, tc := range []struct {
			name  string
			build func(HistoryTreeParams) (HistoryTree, error)
		}{
			{name: "verifiable", build: BuildHistoryTree},
			{name: "non-verifiable", build: BuildNonVerifiableHistoryTree},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ht, err := tc.build(HistoryTreeParams{
					Storage:         st,
					AclList:         aclList,
					Heads:           []string{ids[4]},
					IncludeBeforeId: true,
					FromRoot:        true,
				})
				require.NoError(t, err)
				assert.Equal(t, root.Id, ht.Root().Id)
				assert.Equal(t, []string{ids[4]}, ht.Heads())
				got := collectTreeIds(t, ht)
				assert.Equal(t, append([]string{root.Id}, ids[:5]...), got)
			})
		}
	})
}
