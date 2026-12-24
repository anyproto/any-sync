package objecttreebuilder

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
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
)

// DeriveTree refuses a child of a derived parent on the device that
// holds the parent; only "not found" lets the derive proceed.
func TestTreeBuilder_DeriveTree_ParentRule(t *testing.T) {
	ctrl := gomock.NewController(t)
	hs := mock_headstorage.NewMockHeadStorage(ctrl)
	st := mock_spacestorage.NewMockSpaceStorage(ctrl)
	st.EXPECT().HeadStorage().Return(hs).AnyTimes()
	tb := &treeBuilder{spaceStorage: st, isClosed: &atomic.Bool{}}
	payload := objecttree.ObjectTreeDerivePayload{SpaceId: "space", ChangeType: "type", ParentId: "parent"}
	ctx := context.Background()

	hs.EXPECT().GetEntry(gomock.Any(), "parent").Return(headstorage.HeadsEntry{Id: "parent", IsDerived: true}, nil)
	_, err := tb.DeriveTree(ctx, payload)
	require.ErrorIs(t, err, objecttree.ErrDerivedParent)

	boom := errors.New("boom")
	hs.EXPECT().GetEntry(gomock.Any(), "parent").Return(headstorage.HeadsEntry{}, boom)
	_, err = tb.DeriveTree(ctx, payload)
	require.ErrorIs(t, err, boom)

	hs.EXPECT().GetEntry(gomock.Any(), "parent").Return(headstorage.HeadsEntry{}, anystore.ErrDocNotFound)
	res, err := tb.DeriveTree(ctx, payload)
	require.NoError(t, err)
	require.Len(t, res.Heads, 1)

	hs.EXPECT().GetEntry(gomock.Any(), "parent").Return(headstorage.HeadsEntry{Id: "parent"}, nil)
	_, err = tb.DeriveTree(ctx, payload)
	require.NoError(t, err)
}

func TestTreeBuilder_BuildHistoryTree_FromRoot(t *testing.T) {
	ctx := context.Background()
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	aclList, err := list.NewInMemoryDerivedAcl("spaceId", keys)
	require.NoError(t, err)

	db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "store.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	changesColl, err := db.Collection(ctx, objecttree.CollName)
	require.NoError(t, err)
	require.NoError(t, changesColl.EnsureIndex(ctx, anystore.IndexInfo{
		Fields: []string{objecttree.TreeKey, objecttree.OrderKey},
		Unique: true,
	}))
	hs, err := headstorage.New(ctx, db)
	require.NoError(t, err)

	root, err := objecttree.CreateObjectTreeRoot(objecttree.ObjectTreeCreatePayload{
		PrivKey:    keys.SignKey,
		ChangeType: "test",
		SpaceId:    "spaceId",
		Seed:       []byte("seed"),
	}, aclList)
	require.NoError(t, err)
	treeSt, err := objecttree.CreateStorage(ctx, root, hs, db)
	require.NoError(t, err)
	var addSeq atomic.Uint64
	treeSt.(interface{ SetAddSeq(*atomic.Uint64) }).SetAddSeq(&addSeq)

	live, err := objecttree.BuildObjectTree(treeSt, aclList)
	require.NoError(t, err)
	var ids []string
	for i := range 4 {
		res, err := live.AddContent(ctx, objecttree.SignableChangeContent{
			Data:       []byte{byte(i)},
			Key:        keys.SignKey,
			IsSnapshot: i == 2,
		})
		require.NoError(t, err)
		require.Len(t, res.Heads, 1)
		ids = append(ids, res.Heads[0])
	}

	ctrl := gomock.NewController(t)
	spaceSt := mock_spacestorage.NewMockSpaceStorage(ctrl)
	spaceSt.EXPECT().TreeStorage(gomock.Any(), root.Id).DoAndReturn(func(ctx context.Context, id string) (objecttree.Storage, error) {
		return objecttree.NewStorage(ctx, id, hs, db)
	}).Times(2)

	tb := &treeBuilder{
		aclList:      aclList,
		spaceStorage: spaceSt,
		isClosed:     &atomic.Bool{},
	}

	fromSnap, err := tb.BuildHistoryTree(ctx, root.Id, HistoryTreeOpts{
		Heads:   []string{ids[3]},
		Include: true,
	})
	require.NoError(t, err)
	assert.Equal(t, ids[2], fromSnap.Root().Id)

	fromRoot, err := tb.BuildHistoryTree(ctx, root.Id, HistoryTreeOpts{
		Heads:    []string{ids[3]},
		Include:  true,
		FromRoot: true,
	})
	require.NoError(t, err)
	assert.Equal(t, root.Id, fromRoot.Root().Id)
	assert.Equal(t, []string{ids[3]}, fromRoot.Heads())
}
