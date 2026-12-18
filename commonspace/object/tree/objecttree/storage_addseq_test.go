package objecttree

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/anyproto/any-store/anyenc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/util/crypto"
)

func init() {
	StorageChangeBuilder = func(keys crypto.KeyStorage, rootChange *treechangeproto.RawTreeChangeWithId) ChangeBuilder {
		return &nonVerifiableChangeBuilder{
			ChangeBuilder: NewChangeBuilder(newMockKeyStorage(), rootChange),
		}
	}
}

func createTestStorage(t *testing.T, treeId string) (Storage, headstorage.HeadStorage) {
	t.Helper()
	ctx := context.Background()
	store := newTestStore(t)
	hs, err := headstorage.New(ctx, store)
	require.NoError(t, err)

	creator := NewMockChangeCreator(nil)
	root := creator.CreateRoot(treeId, "aclHead")
	st, err := CreateStorage(ctx, root, hs, store)
	require.NoError(t, err)
	return st, hs
}

func TestAddSeq_AddAll(t *testing.T) {
	ctx := context.Background()
	st, _ := createTestStorage(t, "tree1")

	// Set the addSeq counter
	var counter atomic.Uint64
	st.(*storage).SetAddSeq(&counter)

	// First AddAll call - add two changes, both should get seq=1
	changes1 := []StorageChange{
		{Id: "ch1", OrderId: "b", RawChange: []byte("data1"), SnapshotId: "tree1", SnapshotCounter: 1},
		{Id: "ch2", OrderId: "c", RawChange: []byte("data2"), SnapshotId: "tree1", SnapshotCounter: 1},
	}
	err := st.AddAll(ctx, changes1, []string{"ch1", "ch2"}, "tree1")
	require.NoError(t, err)

	// Verify both changes got seq=1
	ch1, err := st.Get(ctx, "ch1")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ch1.AddSeq)

	ch2, err := st.Get(ctx, "ch2")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ch2.AddSeq)

	// Second AddAll call - should get seq=2
	changes2 := []StorageChange{
		{Id: "ch3", OrderId: "d", RawChange: []byte("data3"), SnapshotId: "tree1", SnapshotCounter: 1},
	}
	err = st.AddAll(ctx, changes2, []string{"ch3"}, "tree1")
	require.NoError(t, err)

	ch3, err := st.Get(ctx, "ch3")
	require.NoError(t, err)
	assert.Equal(t, uint64(2), ch3.AddSeq)

	// Counter should be at 2
	assert.Equal(t, uint64(2), counter.Load())
}

func TestAddSeq_AddAllNoError(t *testing.T) {
	ctx := context.Background()
	st, _ := createTestStorage(t, "tree1")

	var counter atomic.Uint64
	st.(*storage).SetAddSeq(&counter)

	// First AddAll call
	changes1 := []StorageChange{
		{Id: "ch1", OrderId: "b", RawChange: []byte("data1"), SnapshotId: "tree1", SnapshotCounter: 1},
	}
	err := st.AddAllNoError(ctx, changes1, []string{"ch1"}, "tree1")
	require.NoError(t, err)

	ch1, err := st.Get(ctx, "ch1")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ch1.AddSeq)

	// Insert duplicate - AddAllNoError should not fail on ErrDocExists
	changes2 := []StorageChange{
		{Id: "ch1", OrderId: "b", RawChange: []byte("data1"), SnapshotId: "tree1", SnapshotCounter: 1},
		{Id: "ch2", OrderId: "c", RawChange: []byte("data2"), SnapshotId: "tree1", SnapshotCounter: 1},
	}
	err = st.AddAllNoError(ctx, changes2, []string{"ch1", "ch2"}, "tree1")
	require.NoError(t, err)

	// seq should have been incremented for the second call
	assert.Equal(t, uint64(2), counter.Load())

	ch2, err := st.Get(ctx, "ch2")
	require.NoError(t, err)
	assert.Equal(t, uint64(2), ch2.AddSeq)
}

func TestAddSeq_NoopCounter(t *testing.T) {
	ctx := context.Background()
	st, _ := createTestStorage(t, "tree1")

	// Use a zero-valued counter (like objecttreevalidator does for ephemeral storages)
	var noop atomic.Uint64
	st.(*storage).SetAddSeq(&noop)

	changes := []StorageChange{
		{Id: "ch1", OrderId: "b", RawChange: []byte("data1"), SnapshotId: "tree1", SnapshotCounter: 1},
		{Id: "ch2", OrderId: "c", RawChange: []byte("data2"), SnapshotId: "tree1", SnapshotCounter: 1},
	}
	err := st.AddAll(ctx, changes, []string{"ch1", "ch2"}, "tree1")
	require.NoError(t, err)

	// All changes get seq=1 (single Add(1) per batch)
	ch1, err := st.Get(ctx, "ch1")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ch1.AddSeq)

	ch2, err := st.Get(ctx, "ch2")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ch2.AddSeq)
}

func TestAddSeq_GetAfterAddSeq(t *testing.T) {
	ctx := context.Background()
	st, _ := createTestStorage(t, "tree1")

	var counter atomic.Uint64
	st.(*storage).SetAddSeq(&counter)

	// Add changes across three AddAll calls: seq=1, seq=2, seq=3
	err := st.AddAll(ctx, []StorageChange{
		{Id: "ch1", OrderId: "b", RawChange: []byte("d1"), SnapshotId: "tree1", SnapshotCounter: 1},
	}, []string{"ch1"}, "tree1")
	require.NoError(t, err)

	err = st.AddAll(ctx, []StorageChange{
		{Id: "ch2", OrderId: "c", RawChange: []byte("d2"), SnapshotId: "tree1", SnapshotCounter: 1},
		{Id: "ch3", OrderId: "d", RawChange: []byte("d3"), SnapshotId: "tree1", SnapshotCounter: 1},
	}, []string{"ch2", "ch3"}, "tree1")
	require.NoError(t, err)

	err = st.AddAll(ctx, []StorageChange{
		{Id: "ch4", OrderId: "e", RawChange: []byte("d4"), SnapshotId: "tree1", SnapshotCounter: 1},
	}, []string{"ch4"}, "tree1")
	require.NoError(t, err)

	// GetAfterAddSeq(0) should return all changes with seq > 0 (ch1, ch2, ch3, ch4)
	var results []StorageChange
	err = st.GetAfterAddSeq(ctx, 0, func(ctx context.Context, change StorageChange) (bool, error) {
		results = append(results, change)
		return true, nil
	})
	require.NoError(t, err)
	assert.Len(t, results, 4)

	// GetAfterAddSeq(1) should return changes with seq > 1 (ch2, ch3, ch4)
	results = nil
	err = st.GetAfterAddSeq(ctx, 1, func(ctx context.Context, change StorageChange) (bool, error) {
		results = append(results, change)
		return true, nil
	})
	require.NoError(t, err)
	assert.Len(t, results, 3)
	for _, r := range results {
		assert.True(t, r.AddSeq > 1)
	}

	// GetAfterAddSeq(2) should return changes with seq > 2 (ch4 only)
	results = nil
	err = st.GetAfterAddSeq(ctx, 2, func(ctx context.Context, change StorageChange) (bool, error) {
		results = append(results, change)
		return true, nil
	})
	require.NoError(t, err)
	assert.Len(t, results, 1)
	assert.Equal(t, "ch4", results[0].Id)
	assert.Equal(t, uint64(3), results[0].AddSeq)

	// GetAfterAddSeq(3) should return nothing
	results = nil
	err = st.GetAfterAddSeq(ctx, 3, func(ctx context.Context, change StorageChange) (bool, error) {
		results = append(results, change)
		return true, nil
	})
	require.NoError(t, err)
	assert.Len(t, results, 0)
}

func TestAddSeq_GetAfterAddSeq_Empty(t *testing.T) {
	ctx := context.Background()
	st, _ := createTestStorage(t, "tree1")

	var counter atomic.Uint64
	st.(*storage).SetAddSeq(&counter)

	// No additional changes added (only root with seq=0)
	// Query for seq > 0 should return nothing since root was created without addSeq
	var results []StorageChange
	err := st.GetAfterAddSeq(ctx, 0, func(ctx context.Context, change StorageChange) (bool, error) {
		results = append(results, change)
		return true, nil
	})
	require.NoError(t, err)
	assert.Len(t, results, 0)

	// Query for seq > 100 on an empty store should also return nothing
	results = nil
	err = st.GetAfterAddSeq(ctx, 100, func(ctx context.Context, change StorageChange) (bool, error) {
		results = append(results, change)
		return true, nil
	})
	require.NoError(t, err)
	assert.Len(t, results, 0)
}

func TestAddSeq_Parallel(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	hs, err := headstorage.New(ctx, store)
	require.NoError(t, err)

	var counter atomic.Uint64
	creator := NewMockChangeCreator(nil)

	const numGoroutines = 10

	// Create separate tree storages, each sharing the same counter
	storages := make([]Storage, numGoroutines)
	for i := 0; i < numGoroutines; i++ {
		treeId := fmt.Sprintf("tree-%d", i)
		root := creator.CreateRoot(treeId, "aclHead")
		st, err := CreateStorage(ctx, root, hs, store)
		require.NoError(t, err)
		st.(*storage).SetAddSeq(&counter)
		storages[i] = st
	}

	// Each goroutine does one AddAll call
	var wg sync.WaitGroup
	wg.Add(numGoroutines)
	for i := 0; i < numGoroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			treeId := fmt.Sprintf("tree-%d", idx)
			changeId := fmt.Sprintf("change-%d", idx)
			changes := []StorageChange{
				{Id: changeId, OrderId: "b", RawChange: []byte("data"), SnapshotId: treeId, SnapshotCounter: 1},
			}
			err := storages[idx].AddAll(ctx, changes, []string{changeId}, treeId)
			assert.NoError(t, err)
		}(i)
	}
	wg.Wait()

	// Final counter value should equal number of AddAll calls
	assert.Equal(t, uint64(numGoroutines), counter.Load())

	// Collect all assigned seq values
	seqSet := make(map[uint64]bool)
	for i := 0; i < numGoroutines; i++ {
		changeId := fmt.Sprintf("change-%d", i)
		ch, err := storages[i].Get(ctx, changeId)
		require.NoError(t, err)
		assert.True(t, ch.AddSeq > 0, "expected seq > 0, got %d", ch.AddSeq)
		seqSet[ch.AddSeq] = true
	}

	// No duplicate seq values
	assert.Len(t, seqSet, numGoroutines, "expected all seq values to be unique")
}

func TestAddSeq_DeferredCreation(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	hs, err := headstorage.New(ctx, store)
	require.NoError(t, err)

	creator := NewMockChangeCreator(nil)
	root := creator.CreateRoot("deferred-tree", "aclHead")

	st, err := CreateStorageWithDeferredCreation(ctx, root, hs, store)
	require.NoError(t, err)

	// Set addSeq on the deferred storage
	var counter atomic.Uint64
	st.(*storageDeferredCreation).SetAddSeq(&counter)

	// AddAll should trigger actual creation and propagate addSeq
	changes := []StorageChange{
		{Id: "ch1", OrderId: "b", RawChange: []byte("data1"), SnapshotId: "deferred-tree", SnapshotCounter: 1},
	}
	err = st.AddAll(ctx, changes, []string{"ch1"}, "deferred-tree")
	require.NoError(t, err)

	// Counter should be incremented
	assert.Equal(t, uint64(1), counter.Load())

	// The change should have the correct seq
	ch1, err := st.Get(ctx, "ch1")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ch1.AddSeq)

	// Verify that the underlying storage now exists and has addSeq set
	// by doing another AddAll (which goes directly to the underlying storage)
	changes2 := []StorageChange{
		{Id: "ch2", OrderId: "c", RawChange: []byte("data2"), SnapshotId: "deferred-tree", SnapshotCounter: 1},
	}
	err = st.AddAll(ctx, changes2, []string{"ch2"}, "deferred-tree")
	require.NoError(t, err)

	assert.Equal(t, uint64(2), counter.Load())

	ch2, err := st.Get(ctx, "ch2")
	require.NoError(t, err)
	assert.Equal(t, uint64(2), ch2.AddSeq)
}

type iterFaultCollection struct {
	anystore.Collection
	failAfter int
	iterErr   error
}

func (c *iterFaultCollection) Find(qry any) anystore.Query {
	return &iterFaultQuery{Query: c.Collection.Find(qry), failAfter: c.failAfter, iterErr: c.iterErr}
}

type iterFaultQuery struct {
	anystore.Query
	failAfter int
	iterErr   error
}

func (q *iterFaultQuery) Sort(fields ...any) anystore.Query {
	return &iterFaultQuery{Query: q.Query.Sort(fields...), failAfter: q.failAfter, iterErr: q.iterErr}
}

func (q *iterFaultQuery) Iter(ctx context.Context) (anystore.Iterator, error) {
	it, err := q.Query.Iter(ctx)
	if err != nil {
		return nil, err
	}
	return &iterFaultIterator{Iterator: it, remaining: q.failAfter, iterErr: q.iterErr}, nil
}

type iterFaultIterator struct {
	anystore.Iterator
	remaining int
	iterErr   error
	failed    bool
}

func (it *iterFaultIterator) Next() bool {
	if it.failed {
		return false
	}
	if it.remaining <= 0 {
		it.failed = true
		return false
	}
	it.remaining--
	return it.Iterator.Next()
}

func (it *iterFaultIterator) Err() error {
	if it.failed {
		return it.iterErr
	}
	return it.Iterator.Err()
}

type explainRecordColl struct {
	anystore.Collection
	explains []anystore.Explain
}

func (c *explainRecordColl) Find(qry any) anystore.Query {
	return &explainRecordQuery{Query: c.Collection.Find(qry), out: &c.explains}
}

type explainRecordQuery struct {
	anystore.Query
	out *[]anystore.Explain
}

func (q *explainRecordQuery) Sort(fields ...any) anystore.Query {
	return &explainRecordQuery{Query: q.Query.Sort(fields...), out: q.out}
}

func (q *explainRecordQuery) Iter(ctx context.Context) (anystore.Iterator, error) {
	ex, err := q.Query.Explain(ctx)
	if err != nil {
		return nil, err
	}
	*q.out = append(*q.out, ex)
	return q.Query.Iter(ctx)
}

func usedIndexNames(ex anystore.Explain) []string {
	var used []string
	for _, idx := range ex.Indexes {
		if idx.Used {
			used = append(used, idx.Name)
		}
	}
	return used
}

func TestStorage_GetAfterAddSeqAndOrder_PropagateIteratorErr(t *testing.T) {
	ctx := context.Background()
	st, _ := createTestStorage(t, "tree-iter-err")
	rawSt := st.(*storage)

	var counter atomic.Uint64
	rawSt.SetAddSeq(&counter)

	batch1 := []StorageChange{
		{Id: "ch1", OrderId: "b", RawChange: []byte("d1"), SnapshotId: "tree-iter-err", SnapshotCounter: 1},
		{Id: "ch2", OrderId: "c", RawChange: []byte("d2"), SnapshotId: "tree-iter-err", SnapshotCounter: 1},
	}
	require.NoError(t, st.AddAll(ctx, batch1, []string{"ch2"}, "tree-iter-err"))
	batch2 := []StorageChange{
		{Id: "ch3", OrderId: "d", RawChange: []byte("d3"), SnapshotId: "tree-iter-err", SnapshotCounter: 1},
		{Id: "ch4", OrderId: "e", RawChange: []byte("d4"), SnapshotId: "tree-iter-err", SnapshotCounter: 1},
	}
	require.NoError(t, st.AddAll(ctx, batch2, []string{"ch4"}, "tree-iter-err"))

	origColl := rawSt.changesColl
	injected := errors.New("injected mid-scan iterator failure")
	t.Cleanup(func() { rawSt.changesColl = origColl })

	// GetAfterAddSeq(0) seeks past root.OrderId on (t, o), yielding ch1 before failing.
	rawSt.changesColl = &iterFaultCollection{
		Collection: origColl,
		failAfter:  1,
		iterErr:    injected,
	}
	var gotAddSeqZero []string
	err := st.GetAfterAddSeq(ctx, 0, func(_ context.Context, ch StorageChange) (bool, error) {
		gotAddSeqZero = append(gotAddSeqZero, ch.Id)
		return true, nil
	})
	require.ErrorIs(t, err, injected)
	assert.Equal(t, []string{"ch1"}, gotAddSeqZero)

	var gotAddSeqPos []string
	err = st.GetAfterAddSeq(ctx, 1, func(_ context.Context, ch StorageChange) (bool, error) {
		gotAddSeqPos = append(gotAddSeqPos, ch.Id)
		return true, nil
	})
	require.ErrorIs(t, err, injected)
	assert.Equal(t, []string{"ch3"}, gotAddSeqPos)

	var gotOrder []string
	err = st.GetAfterOrder(ctx, "b", func(_ context.Context, ch StorageChange) (bool, error) {
		gotOrder = append(gotOrder, ch.Id)
		return true, nil
	})
	require.ErrorIs(t, err, injected)
	assert.Equal(t, []string{"ch1"}, gotOrder)
}

func TestAddSeq_WithAddSeqIndex(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	changesColl, err := store.Collection(ctx, CollName)
	require.NoError(t, err)
	// Start with only (t, o), mirroring an existing store before upgrade.
	require.NoError(t, changesColl.EnsureIndex(ctx,
		anystore.IndexInfo{Fields: []string{TreeKey, OrderKey}, Unique: true},
	))

	hs, err := headstorage.New(ctx, store)
	require.NoError(t, err)
	creator := NewMockChangeCreator(nil)
	root := creator.CreateRoot("tree-idx", "aclHead")
	st, err := CreateStorage(ctx, root, hs, store)
	require.NoError(t, err)
	rawSt := st.(*storage)

	var counter atomic.Uint64
	rawSt.SetAddSeq(&counter)

	// Insert multiple legacy rows without q and initial sequenced batches BEFORE adding (t, q, o)
	// so the test exercises production upgrade backfill across mixed legacy and sequenced rows.
	arena := &anyenc.Arena{}
	for _, legacy := range []StorageChange{
		{Id: "leg1", TreeId: "tree-idx", OrderId: "a1", RawChange: []byte("l1"), SnapshotId: "tree-idx", SnapshotCounter: 1},
		{Id: "leg2", TreeId: "tree-idx", OrderId: "a2", RawChange: []byte("l2"), SnapshotId: "tree-idx", SnapshotCounter: 1},
	} {
		require.NoError(t, changesColl.Insert(ctx, newStorageChangeValue(legacy, arena)))
		arena.Reset()
	}

	// Batch 1 (seq=1): multi-row batch at orders b and e.
	require.NoError(t, st.AddAll(ctx, []StorageChange{
		{Id: "ch1", OrderId: "b", RawChange: []byte("d1"), SnapshotId: "tree-idx", SnapshotCounter: 1},
		{Id: "ch2", OrderId: "e", RawChange: []byte("d2"), SnapshotId: "tree-idx", SnapshotCounter: 1},
	}, []string{"ch2"}, "tree-idx"))

	// Batch 2 (seq=2): inserts orders c and d between batch 1's b and e, plus an unattached row with OrderId == "".
	require.NoError(t, st.AddAll(ctx, []StorageChange{
		{Id: "unattached", OrderId: "", RawChange: []byte("u1"), SnapshotId: "tree-idx", SnapshotCounter: 1},
		{Id: "ch3", OrderId: "c", RawChange: []byte("d3"), SnapshotId: "tree-idx", SnapshotCounter: 1},
		{Id: "ch4", OrderId: "d", RawChange: []byte("d4"), SnapshotId: "tree-idx", SnapshotCounter: 1},
	}, []string{"ch2", "ch4"}, "tree-idx"))

	// Backfill (t, q, o) over existing legacy and sequenced rows.
	require.NoError(t, changesColl.EnsureIndex(ctx,
		anystore.IndexInfo{Fields: []string{TreeKey, AddSeqKey, OrderKey}, Unique: true},
	))

	// Batch 3 (seq=3): inserts order b2 (before batch 2's c and d to verify OrderId sorting on q > 0)
	// with (t, q, o) active.
	require.NoError(t, st.AddAll(ctx, []StorageChange{
		{Id: "ch5", OrderId: "b2", RawChange: []byte("d5"), SnapshotId: "tree-idx", SnapshotCounter: 1},
	}, []string{"ch5"}, "tree-idx"))

	origColl := rawSt.changesColl
	rec := &explainRecordColl{Collection: origColl}
	rawSt.changesColl = rec
	t.Cleanup(func() { rawSt.changesColl = origColl })

	collectIds := func(afterSeq uint64) ([]string, anystore.Explain) {
		rec.explains = rec.explains[:0]
		var ids []string
		err := st.GetAfterAddSeq(ctx, afterSeq, func(_ context.Context, ch StorageChange) (bool, error) {
			ids = append(ids, ch.Id)
			return true, nil
		})
		require.NoError(t, err)
		require.Len(t, rec.explains, 1)
		return ids, rec.explains[0]
	}

	ids0, ex0 := collectIds(0)
	assert.Equal(t, []string{"ch1", "ch5", "ch3", "ch4", "ch2"}, ids0)
	assert.Equal(t, []string{"t,o"}, usedIndexNames(ex0))
	assert.Contains(t, ex0.Sql, "_changes_t,o_idx", "GetAfterAddSeq(0) must select (t, o)")
	assert.NotContains(t, ex0.Sql, "_changes_t,q,o_idx", "GetAfterAddSeq(0) must not join (t, q, o)")

	ids1, ex1 := collectIds(1)
	assert.Equal(t, []string{"ch5", "ch3", "ch4"}, ids1)
	assert.Equal(t, []string{"t,q,o"}, usedIndexNames(ex1))
	assert.Contains(t, ex1.Sql, "_changes_t,q,o_idx", "GetAfterAddSeq(>0) must select (t, q, o)")
	assert.NotContains(t, ex1.Sql, "_changes_t,o_idx", "GetAfterAddSeq(>0) must not dual-join (t, o)")

	ids2, ex2 := collectIds(2)
	assert.Equal(t, []string{"ch5"}, ids2)
	assert.Equal(t, []string{"t,q,o"}, usedIndexNames(ex2))

	ids3, ex3 := collectIds(3)
	assert.Empty(t, ids3)
	assert.Equal(t, []string{"t,q,o"}, usedIndexNames(ex3))

	rec.explains = rec.explains[:0]
	var orderIds []string
	err = st.GetAfterOrder(ctx, "", func(_ context.Context, ch StorageChange) (bool, error) {
		orderIds = append(orderIds, ch.Id)
		return true, nil
	})
	require.NoError(t, err)
	assert.NotEmpty(t, orderIds)
	require.Len(t, rec.explains, 1)
	assert.Equal(t, []string{"t,o"}, usedIndexNames(rec.explains[0]))
	assert.Contains(t, rec.explains[0].Sql, "_changes_t,o_idx", "GetAfterOrder must select (t, o)")
	assert.NotContains(t, rec.explains[0].Sql, "_changes_t,q,o_idx", "GetAfterOrder must not join (t, q, o)")
}
