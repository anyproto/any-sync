package synctree

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/util/cidutil"
)

func testRoot(t *testing.T) *treechangeproto.RawTreeChangeWithId {
	raw := []byte("root")
	id, err := cidutil.NewCidFromBytes(raw)
	require.NoError(t, err)
	return &treechangeproto.RawTreeChangeWithId{Id: id, RawChange: raw}
}

func TestFullResponseCollector_CollectResponse(t *testing.T) {
	ctx := context.Background()
	changes := []*treechangeproto.RawTreeChangeWithId{{Id: "change"}}
	heads := []string{"head"}
	t.Run("no object tree", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		testPayload := treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       changes,
			Heads:         heads,
		}
		resp := &response.Response{
			SpaceId:  "spaceId",
			ObjectId: root.Id,
			Heads:    heads,
			Changes:  changes,
			Root:     root,
		}
		var validator objecttree.ValidatorFunc = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (ret objecttree.ObjectTree, err error) {
			require.Equal(t, testPayload, payload)
			return objTree, nil
		}
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: validator,
		})
		err := coll.CollectResponse(ctx, "peerId", root.Id, resp)
		require.NoError(t, err)
		require.Equal(t, objTree, coll.objectTree)
		require.Equal(t, "peerId", coll.peerId)
		require.NoError(t, coll.validateErr)
	})
	t.Run("no object tree: a bad root does not reach the validator", func(t *testing.T) {
		root := testRoot(t)
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				require.Fail(t, "validator called")
				return nil, nil
			},
		})
		for _, bad := range []*treechangeproto.RawTreeChangeWithId{
			nil,
			{Id: "other", RawChange: root.RawChange},
			{Id: root.Id, RawChange: []byte("forged")},
		} {
			err := coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{Root: bad, Changes: changes, Heads: heads})
			require.ErrorIs(t, err, errBadRoot)
			require.Nil(t, coll.objectTree)
			require.Empty(t, coll.peerId)
			require.NoError(t, coll.validateErr)
		}
	})
	t.Run("no object tree: the error of the validator is kept", func(t *testing.T) {
		root := testRoot(t)
		errRejected := errors.New("rejected")
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				return nil, errRejected
			},
		})
		err := coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{Root: root})
		require.Equal(t, errRejected, err)
		require.Equal(t, errRejected, coll.validateErr)
		require.False(t, coll.storedMeanwhile())
		require.Empty(t, coll.peerId)

		coll.deps.ValidateObjectTree = func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
			return nil, fmt.Errorf("create: %w", treestorage.ErrTreeExists)
		}
		err = coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{Root: root})
		require.ErrorIs(t, err, treestorage.ErrTreeExists)
		require.True(t, coll.storedMeanwhile())
	})
	t.Run("object tree exists: the snapshot path goes with the changes", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		resp := &response.Response{
			SpaceId:      "spaceId",
			ObjectId:     root.Id,
			Heads:        heads,
			Changes:      changes,
			SnapshotPath: []string{"snapshot", root.Id},
			Root:         root,
		}
		coll := newFullResponseCollector(BuildDeps{})
		coll.objectTree = objTree
		coll.peerId = "first"
		objTree.EXPECT().Lock()
		objTree.EXPECT().Unlock()
		objTree.EXPECT().AddRawChanges(ctx, objecttree.RawChangesPayload{
			NewHeads:     heads,
			RawChanges:   changes,
			SnapshotPath: []string{"snapshot", root.Id},
		}).Return(objecttree.AddResult{Added: []objecttree.StorageChange{{Id: "change"}}}, nil)
		err := coll.CollectResponse(ctx, "peerId", root.Id, resp)
		require.NoError(t, err)
		require.Equal(t, "peerId", coll.peerId)
		require.Equal(t, 1, coll.gave)
	})
	t.Run("object tree exists: a response with no changes does not touch the tree", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		coll := newFullResponseCollector(BuildDeps{})
		coll.objectTree = objTree
		coll.peerId = "first"
		err := coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{Heads: heads, Root: root})
		require.NoError(t, err)
		require.Equal(t, "first", coll.peerId)
		require.Zero(t, coll.gave)
	})
	t.Run("object tree exists: a rebuild with nothing new leaves the peer as it was", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		coll := newFullResponseCollector(BuildDeps{})
		coll.objectTree = objTree
		coll.peerId = "first"
		objTree.EXPECT().Lock()
		objTree.EXPECT().Unlock()
		objTree.EXPECT().AddRawChanges(ctx, gomock.Any()).Return(objecttree.AddResult{Mode: objecttree.Rebuild}, nil)
		err := coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{Heads: heads, Changes: changes})
		require.NoError(t, err)
		require.Equal(t, "first", coll.peerId)
		require.Zero(t, coll.gave)
	})
	t.Run("object tree exists: changes that do not apply leave the peer as it was", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		coll := newFullResponseCollector(BuildDeps{})
		coll.objectTree = objTree
		coll.peerId = "first"
		objTree.EXPECT().Lock()
		objTree.EXPECT().Unlock()
		objTree.EXPECT().AddRawChanges(ctx, gomock.Any()).Return(objecttree.AddResult{}, objecttree.ErrHasInvalidChanges)
		err := coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{Heads: heads, Changes: changes})
		require.ErrorIs(t, err, objecttree.ErrHasInvalidChanges)
		require.Equal(t, "first", coll.peerId)
		require.NoError(t, coll.validateErr)
	})
	t.Run("object tree exists: a bad root adds nothing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		coll := newFullResponseCollector(BuildDeps{})
		coll.objectTree = objTree
		err := coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{
			Root:    &treechangeproto.RawTreeChangeWithId{Id: "other", RawChange: root.RawChange},
			Heads:   heads,
			Changes: changes,
		})
		require.ErrorIs(t, err, errBadRoot)
		require.NoError(t, coll.validateErr)
	})
}
