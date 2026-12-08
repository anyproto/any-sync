package list

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/consensus/consensusproto"
)

type aclIterFaultColl struct {
	anystore.Collection
	failAfter int
	iterErr   error
}

func (c *aclIterFaultColl) Find(qry any) anystore.Query {
	return &aclIterFaultQuery{Query: c.Collection.Find(qry), failAfter: c.failAfter, iterErr: c.iterErr}
}

type aclIterFaultQuery struct {
	anystore.Query
	failAfter int
	iterErr   error
}

func (q *aclIterFaultQuery) Sort(fields ...any) anystore.Query {
	return &aclIterFaultQuery{Query: q.Query.Sort(fields...), failAfter: q.failAfter, iterErr: q.iterErr}
}

func (q *aclIterFaultQuery) Iter(ctx context.Context) (anystore.Iterator, error) {
	it, err := q.Query.Iter(ctx)
	if err != nil {
		return nil, err
	}
	return &aclIterFaultIter{Iterator: it, remaining: q.failAfter, iterErr: q.iterErr}, nil
}

type aclIterFaultIter struct {
	anystore.Iterator
	iterErr   error
	remaining int
	failed    bool
}

func (it *aclIterFaultIter) Next() bool {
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

func (it *aclIterFaultIter) Err() error {
	if it.failed {
		return it.iterErr
	}
	return it.Iterator.Err()
}

func TestStorage_GetAfterAndBeforeOrder_FiltersSortsAndPropagatesIterErr(t *testing.T) {
	ctx := context.Background()
	db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "acl.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	hs, err := headstorage.New(ctx, db)
	require.NoError(t, err)

	root := &consensusproto.RawRecordWithId{Id: "z-root", Payload: []byte("root")}
	st, err := CreateStorage(ctx, root, hs, db)
	require.NoError(t, err)

	collectOrders := func(fn func(StorageIterator) error) ([]int, error) {
		var orders []int
		err := fn(func(_ context.Context, rec StorageRecord) (bool, error) {
			orders = append(orders, rec.Order)
			return true, nil
		})
		return orders, err
	}

	// Root-only log has Order=1; GetAfterOrder(2) must return empty.
	orders, err := collectOrders(func(it StorageIterator) error { return st.GetAfterOrder(ctx, 2, it) })
	require.NoError(t, err)
	assert.Empty(t, orders)

	// Insert IDs whose lexical ID order ("c-rec", "a-rec", "b-rec") differs from Order (2, 3, 4).
	require.NoError(t, st.AddAll(ctx, []StorageRecord{
		{Id: "c-rec", Order: 2, PrevId: "z-root", RawRecord: []byte("r2"), ChangeSize: 2},
		{Id: "a-rec", Order: 3, PrevId: "c-rec", RawRecord: []byte("r3"), ChangeSize: 2},
		{Id: "b-rec", Order: 4, PrevId: "a-rec", RawRecord: []byte("r4"), ChangeSize: 2},
	}))

	orders, err = collectOrders(func(it StorageIterator) error { return st.GetAfterOrder(ctx, 2, it) })
	require.NoError(t, err)
	assert.Equal(t, []int{2, 3, 4}, orders)

	orders, err = collectOrders(func(it StorageIterator) error { return st.GetBeforeOrder(ctx, 2, it) })
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2}, orders)

	// Mid-scan Iterator.Err() must propagate.
	rawSt := st.(*storage)
	origColl := rawSt.recordsColl
	injected := errors.New("injected acl iterator error")
	rawSt.recordsColl = &aclIterFaultColl{Collection: origColl, failAfter: 1, iterErr: injected}
	t.Cleanup(func() { rawSt.recordsColl = origColl })

	orders, err = collectOrders(func(it StorageIterator) error { return st.GetAfterOrder(ctx, 2, it) })
	require.ErrorIs(t, err, injected)
	assert.Equal(t, []int{2}, orders)
}
