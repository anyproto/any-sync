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
	"github.com/anyproto/any-sync/commonspace/object/acl/aclrecordproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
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

	// Callback returning (true, err) must stop iteration and propagate err.
	cbErr := errors.New("callback failed with cont=true")
	err = st.GetAfterOrder(ctx, 1, func(_ context.Context, _ StorageRecord) (bool, error) {
		return true, cbErr
	})
	require.ErrorIs(t, err, cbErr)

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

func TestAclList_RecordsAfterAndBefore_BothBackends(t *testing.T) {
	ctx := context.Background()

	buildBackend := func(t *testing.T, disk bool) (AclList, []string) {
		t.Helper()
		fx := newFixture(t)
		if disk {
			db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "acl-list.db"), nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			hs, err := headstorage.New(ctx, db)
			require.NoError(t, err)
			diskSt, err := CreateStorage(ctx, fx.ownerAcl.Root(), hs, db)
			require.NoError(t, err)
			rebuilt, err := BuildAclListWithIdentity(fx.ownerKeys, diskSt, recordverifier.NewValidateFull())
			require.NoError(t, err)
			fx.ownerAcl = rebuilt.(*aclList)
		}
		rootId := fx.ownerAcl.Root().Id

		// Check root-only contract before appending more records.
		afterRootOnly, err := fx.ownerAcl.RecordsAfter(ctx, rootId)
		require.NoError(t, err)
		assert.Empty(t, afterRootOnly)

		beforeRootOnly, err := fx.ownerAcl.RecordsBefore(ctx, rootId)
		require.NoError(t, err)
		require.Len(t, beforeRootOnly, 1)
		assert.Equal(t, rootId, beforeRootOnly[0].Id)

		fx.inviteAccount(t, AclPermissions(aclrecordproto.AclUserPermissions_Admin))
		_ = addReadKeyChange(t, fx)
		recs := fx.ownerAcl.Records()
		ids := make([]string, len(recs))
		for i, r := range recs {
			ids[i] = r.Id
		}
		return fx.ownerAcl, ids
	}

	idsOf := func(recs []*consensusproto.RawRecordWithId) []string {
		if len(recs) == 0 {
			return nil
		}
		out := make([]string, len(recs))
		for i, r := range recs {
			out[i] = r.Id
		}
		return out
	}

	for _, tc := range []struct {
		name string
		disk bool
	}{
		{name: "in_memory", disk: false},
		{name: "anystore_disk", disk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acl, ids := buildBackend(t, tc.disk)
			require.GreaterOrEqual(t, len(ids), 4)
			rootId, midId, headId := ids[0], ids[1], ids[len(ids)-1]

			got, err := acl.RecordsAfter(ctx, "")
			require.NoError(t, err)
			assert.Equal(t, ids, idsOf(got))

			got, err = acl.RecordsAfter(ctx, rootId)
			require.NoError(t, err)
			assert.Equal(t, ids[1:], idsOf(got))

			got, err = acl.RecordsAfter(ctx, midId)
			require.NoError(t, err)
			assert.Equal(t, ids[2:], idsOf(got))

			got, err = acl.RecordsAfter(ctx, headId)
			require.NoError(t, err)
			assert.Empty(t, got)

			_, err = acl.RecordsAfter(ctx, "unknown-id")
			require.ErrorIs(t, err, ErrNoSuchRecord)

			got, err = acl.RecordsBefore(ctx, rootId)
			require.NoError(t, err)
			assert.Equal(t, ids[:1], idsOf(got))

			got, err = acl.RecordsBefore(ctx, midId)
			require.NoError(t, err)
			assert.Equal(t, ids[:2], idsOf(got))

			got, err = acl.RecordsBefore(ctx, headId)
			require.NoError(t, err)
			assert.Equal(t, ids, idsOf(got))

			got, err = acl.RecordsBefore(ctx, "")
			require.NoError(t, err)
			assert.Equal(t, ids, idsOf(got))

			_, err = acl.RecordsBefore(ctx, "unknown-id")
			require.ErrorIs(t, err, ErrNoSuchRecord)
		})
	}
}
