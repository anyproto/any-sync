package synctree

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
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

	t.Run("no object tree: the root alone of another tree is not held", func(t *testing.T) {
		root := testRoot(t)
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				require.Fail(t, "the validator must not see a bad root")
				return nil, nil
			},
		})
		bad := &treechangeproto.RawTreeChangeWithId{Id: root.Id, RawChange: []byte("another")}

		err := coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{
			Root:    bad,
			Changes: []*treechangeproto.RawTreeChangeWithId{bad},
			Heads:   []string{root.Id},
		})
		require.ErrorIs(t, err, errBadRoot)
		assert.Nil(t, coll.held)
		assert.Zero(t, coll.gave)
	})
	t.Run("no object tree: a held root gives nothing until it makes a tree, then the peer has given", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		root := testRoot(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				return objTree, nil
			},
		})
		rootOnly := &response.Response{Root: root, Changes: []*treechangeproto.RawTreeChangeWithId{root}, Heads: []string{root.Id}}

		require.NoError(t, coll.CollectResponse(ctx, "a", root.Id, rootOnly))
		assert.Zero(t, coll.gave)
		assert.Empty(t, coll.peerId)

		// the stream of the peer fails: the next peer starts anew, and its end makes the tree
		coll.resetHeld()
		require.NoError(t, coll.CollectResponse(ctx, "b", root.Id, rootOnly))
		require.NoError(t, coll.finish("b", root.Id))
		assert.Equal(t, 1, coll.gave)
		assert.Equal(t, "b", coll.holder())
		assert.Equal(t, []string{root.Id}, coll.peerHeads)
		assert.False(t, coll.mixed)
	})
	t.Run("no object tree: a response of another tree after a held root makes no tree", func(t *testing.T) {
		root := testRoot(t)
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				require.Fail(t, "the validator must not see a bad root")
				return nil, nil
			},
		})
		bad := &treechangeproto.RawTreeChangeWithId{Id: root.Id, RawChange: []byte("another")}

		require.NoError(t, coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{
			Root: root, Changes: []*treechangeproto.RawTreeChangeWithId{root}, Heads: []string{root.Id},
		}))
		err := coll.CollectResponse(ctx, "peerId", root.Id, &response.Response{Root: bad, Changes: changes, Heads: heads})
		require.ErrorIs(t, err, errBadRoot)
		assert.Nil(t, coll.objectTree)
	})
	t.Run("root-only first batch held until next batch", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		firstChange := &treechangeproto.RawTreeChangeWithId{Id: "change1"}

		var calls int
		var gotPayload treestorage.TreeStorageCreatePayload
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
				calls++
				gotPayload = payload
				return objTree, nil
			},
		})

		err := coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			SpaceId:  "spaceId",
			ObjectId: root.Id,
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{root},
			Heads:    []string{root.Id},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, calls)
		assert.Nil(t, coll.objectTree)

		err = coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			SpaceId:  "spaceId",
			ObjectId: root.Id,
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{firstChange},
			Heads:    []string{"change1"},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
		assert.Equal(t, objTree, coll.objectTree)
		assert.Equal(t, treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       []*treechangeproto.RawTreeChangeWithId{root, firstChange},
			Heads:         []string{"change1"},
		}, gotPayload)
		require.NoError(t, coll.finish("peerId", root.Id))
		assert.Equal(t, 1, calls)
	})

	t.Run("root-only stream validated on finish", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)

		var calls int
		var gotPayload treestorage.TreeStorageCreatePayload
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
				calls++
				gotPayload = payload
				return objTree, nil
			},
		})

		err := coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			SpaceId:  "spaceId",
			ObjectId: root.Id,
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{root},
			Heads:    []string{root.Id},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, calls)

		require.NoError(t, coll.finish("peerId", root.Id))
		assert.Equal(t, 1, calls)
		assert.Equal(t, objTree, coll.objectTree)
		assert.Equal(t, treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       []*treechangeproto.RawTreeChangeWithId{root},
			Heads:         []string{root.Id},
		}, gotPayload)
	})

	t.Run("probe with empty changes validates immediately", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)

		var calls int
		coll := newFullResponseCollector(BuildDeps{
			Probe: true,
			ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
				calls++
				assert.Empty(t, payload.Changes)
				return objTree, nil
			},
		})

		err := coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			SpaceId:  "spaceId",
			ObjectId: root.Id,
			Root:     root,
			Heads:    []string{"head"},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
		assert.Equal(t, objTree, coll.objectTree)
	})

	t.Run("probe against old responder holds root-only batch until next batch", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		firstChange := &treechangeproto.RawTreeChangeWithId{Id: "change1"}

		var calls int
		var gotPayload treestorage.TreeStorageCreatePayload
		coll := newFullResponseCollector(BuildDeps{
			Probe: true,
			ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
				calls++
				gotPayload = payload
				return objTree, nil
			},
		})

		err := coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			SpaceId:  "spaceId",
			ObjectId: root.Id,
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{root},
			Heads:    []string{root.Id},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, calls)

		err = coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			SpaceId:  "spaceId",
			ObjectId: root.Id,
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{firstChange},
			Heads:    []string{"change1"},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
		assert.Equal(t, treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       []*treechangeproto.RawTreeChangeWithId{root, firstChange},
			Heads:         []string{"change1"},
		}, gotPayload)
	})

	t.Run("empty batch after held root keeps held until changes or finish", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		firstChange := &treechangeproto.RawTreeChangeWithId{Id: "change1"}

		t.Run("followed by non-empty batch", func(t *testing.T) {
			var calls int
			var gotPayload treestorage.TreeStorageCreatePayload
			coll := newFullResponseCollector(BuildDeps{
				ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
					calls++
					gotPayload = payload
					return objTree, nil
				},
			})

			require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
				Root:    root,
				Changes: []*treechangeproto.RawTreeChangeWithId{root},
				Heads:   []string{root.Id},
			}))
			require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
				Root:  root,
				Heads: []string{"ignored"},
			}))
			assert.Equal(t, 0, calls)

			require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
				Root:    root,
				Changes: []*treechangeproto.RawTreeChangeWithId{firstChange},
				Heads:   []string{"change1"},
			}))
			assert.Equal(t, 1, calls)
			assert.Equal(t, treestorage.TreeStorageCreatePayload{
				RootRawChange: root,
				Changes:       []*treechangeproto.RawTreeChangeWithId{root, firstChange},
				Heads:         []string{"change1"},
			}, gotPayload)
		})

		t.Run("followed by finish", func(t *testing.T) {
			var calls int
			var gotPayload treestorage.TreeStorageCreatePayload
			coll := newFullResponseCollector(BuildDeps{
				ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
					calls++
					gotPayload = payload
					return objTree, nil
				},
			})

			require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
				Root:    root,
				Changes: []*treechangeproto.RawTreeChangeWithId{root},
				Heads:   []string{root.Id},
			}))
			require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
				Root:  root,
				Heads: []string{"ignored"},
			}))
			require.NoError(t, coll.finish("peerId", root.Id))
			assert.Equal(t, 1, calls)
			assert.Equal(t, treestorage.TreeStorageCreatePayload{
				RootRawChange: root,
				Changes:       []*treechangeproto.RawTreeChangeWithId{root},
				Heads:         []string{root.Id},
			}, gotPayload)
		})
	})

	t.Run("batch 2 validation error clears held state", func(t *testing.T) {
		root := testRoot(t)
		firstChange := &treechangeproto.RawTreeChangeWithId{Id: "change1"}
		valErr := errors.New("validation failed")

		var calls int
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				calls++
				return nil, valErr
			},
		})

		require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{root},
			Heads:   []string{root.Id},
		}))
		err := coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{firstChange},
			Heads:   []string{"change1"},
		})
		require.ErrorIs(t, err, valErr)
		assert.Equal(t, 1, calls)
		require.NoError(t, coll.finish("peerId", root.Id))
		assert.Equal(t, 1, calls)
	})

	t.Run("three-batch sequence merges first two then adds third", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := testRoot(t)
		c1 := &treechangeproto.RawTreeChangeWithId{Id: "c1"}
		c2 := &treechangeproto.RawTreeChangeWithId{Id: "c2"}

		var calls int
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
				calls++
				assert.Equal(t, []*treechangeproto.RawTreeChangeWithId{root, c1}, payload.Changes)
				return objTree, nil
			},
		})

		require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{root},
			Heads:   []string{root.Id},
		}))
		require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{c1},
			Heads:   []string{"c1"},
		}))
		objTree.EXPECT().Lock()
		objTree.EXPECT().AddRawChanges(nil, objecttree.RawChangesPayload{
			NewHeads:   []string{"c2"},
			RawChanges: []*treechangeproto.RawTreeChangeWithId{c2},
		}).Return(objecttree.AddResult{}, nil)
		objTree.EXPECT().Unlock()
		require.NoError(t, coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{c2},
			Heads:   []string{"c2"},
		}))
		assert.Equal(t, 1, calls)
	})

	t.Run("resetHeld clears held root-only batch", func(t *testing.T) {
		root := testRoot(t)
		var calls int
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				calls++
				return nil, nil
			},
		})

		err := coll.CollectResponse(nil, "peerId", root.Id, &response.Response{
			SpaceId:  "spaceId",
			ObjectId: root.Id,
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{root},
			Heads:    []string{root.Id},
		})
		require.NoError(t, err)
		coll.resetHeld()
		require.NoError(t, coll.finish("peerId", root.Id))
		assert.Equal(t, 0, calls)
		assert.Nil(t, coll.objectTree)
	})
}
