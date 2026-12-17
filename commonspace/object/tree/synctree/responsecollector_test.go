package synctree

import (
	"errors"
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
)

func TestFullResponseCollector_CollectResponse(t *testing.T) {
	t.Run("no object tree", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		testPayload := treestorage.TreeStorageCreatePayload{
			RootRawChange: &treechangeproto.RawTreeChangeWithId{Id: "root"},
			Changes:       []*treechangeproto.RawTreeChangeWithId{{Id: "change"}},
			Heads:         []string{"head"},
		}
		resp := &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "objectId",
			Heads:    testPayload.Heads,
			Changes:  testPayload.Changes,
			Root:     testPayload.RootRawChange,
		}
		var validator objecttree.ValidatorFunc = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (ret objecttree.ObjectTree, err error) {
			require.Equal(t, testPayload, payload)
			return objTree, nil
		}
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: validator,
		})
		err := coll.CollectResponse(nil, "peerId", "objectId", resp)
		require.NoError(t, err)
		require.Equal(t, objTree, coll.objectTree)
	})
	t.Run("object tree exists", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		testPayload := treestorage.TreeStorageCreatePayload{
			RootRawChange: &treechangeproto.RawTreeChangeWithId{Id: "root"},
			Changes:       []*treechangeproto.RawTreeChangeWithId{{Id: "change"}},
			Heads:         []string{"head"},
		}
		resp := &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "objectId",
			Heads:    testPayload.Heads,
			Changes:  testPayload.Changes,
			Root:     testPayload.RootRawChange,
		}
		coll := newFullResponseCollector(BuildDeps{})
		coll.objectTree = objTree
		objTree.EXPECT().Lock()
		objTree.EXPECT().Unlock()
		objTree.EXPECT().AddRawChanges(nil, objecttree.RawChangesPayload{
			NewHeads:   testPayload.Heads,
			RawChanges: testPayload.Changes,
		}).Return(objecttree.AddResult{}, nil)
		err := coll.CollectResponse(nil, "peerId", "objectId", resp)
		require.NoError(t, err)
	})

	t.Run("root-only first batch held until next batch", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := &treechangeproto.RawTreeChangeWithId{Id: "root"}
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

		err := coll.CollectResponse(nil, "peerId", "root", &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "root",
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{root},
			Heads:    []string{"root"},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, calls)
		assert.Nil(t, coll.objectTree)

		err = coll.CollectResponse(nil, "peerId", "root", &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "root",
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
		require.NoError(t, coll.finish())
		assert.Equal(t, 1, calls)
	})

	t.Run("root-only stream validated on finish", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := &treechangeproto.RawTreeChangeWithId{Id: "root"}

		var calls int
		var gotPayload treestorage.TreeStorageCreatePayload
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
				calls++
				gotPayload = payload
				return objTree, nil
			},
		})

		err := coll.CollectResponse(nil, "peerId", "root", &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "root",
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{root},
			Heads:    []string{"root"},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, calls)

		require.NoError(t, coll.finish())
		assert.Equal(t, 1, calls)
		assert.Equal(t, objTree, coll.objectTree)
		assert.Equal(t, treestorage.TreeStorageCreatePayload{
			RootRawChange: root,
			Changes:       []*treechangeproto.RawTreeChangeWithId{root},
			Heads:         []string{"root"},
		}, gotPayload)
	})

	t.Run("probe with empty changes validates immediately", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := &treechangeproto.RawTreeChangeWithId{Id: "root"}

		var calls int
		coll := newFullResponseCollector(BuildDeps{
			Probe: true,
			ValidateObjectTree: func(payload treestorage.TreeStorageCreatePayload, _ objecttree.TreeStorageCreator, _ list.AclList) (objecttree.ObjectTree, error) {
				calls++
				assert.Empty(t, payload.Changes)
				return objTree, nil
			},
		})

		err := coll.CollectResponse(nil, "peerId", "root", &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "root",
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
		root := &treechangeproto.RawTreeChangeWithId{Id: "root"}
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

		err := coll.CollectResponse(nil, "peerId", "root", &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "root",
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{root},
			Heads:    []string{"root"},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, calls)

		err = coll.CollectResponse(nil, "peerId", "root", &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "root",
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
		root := &treechangeproto.RawTreeChangeWithId{Id: "root"}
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

			require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
				Root:    root,
				Changes: []*treechangeproto.RawTreeChangeWithId{root},
				Heads:   []string{"root"},
			}))
			require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
				Root:  root,
				Heads: []string{"ignored"},
			}))
			assert.Equal(t, 0, calls)

			require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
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

			require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
				Root:    root,
				Changes: []*treechangeproto.RawTreeChangeWithId{root},
				Heads:   []string{"root"},
			}))
			require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
				Root:  root,
				Heads: []string{"ignored"},
			}))
			require.NoError(t, coll.finish())
			assert.Equal(t, 1, calls)
			assert.Equal(t, treestorage.TreeStorageCreatePayload{
				RootRawChange: root,
				Changes:       []*treechangeproto.RawTreeChangeWithId{root},
				Heads:         []string{"root"},
			}, gotPayload)
		})
	})

	t.Run("batch 2 validation error clears held state", func(t *testing.T) {
		root := &treechangeproto.RawTreeChangeWithId{Id: "root"}
		firstChange := &treechangeproto.RawTreeChangeWithId{Id: "change1"}
		valErr := errors.New("validation failed")

		var calls int
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				calls++
				return nil, valErr
			},
		})

		require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{root},
			Heads:   []string{"root"},
		}))
		err := coll.CollectResponse(nil, "peerId", "root", &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{firstChange},
			Heads:   []string{"change1"},
		})
		require.ErrorIs(t, err, valErr)
		assert.Equal(t, 1, calls)
		require.NoError(t, coll.finish())
		assert.Equal(t, 1, calls)
	})

	t.Run("three-batch sequence merges first two then adds third", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objTree := mock_objecttree.NewMockObjectTree(ctrl)
		defer ctrl.Finish()
		root := &treechangeproto.RawTreeChangeWithId{Id: "root"}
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

		require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{root},
			Heads:   []string{"root"},
		}))
		require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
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
		require.NoError(t, coll.CollectResponse(nil, "peerId", "root", &response.Response{
			Root:    root,
			Changes: []*treechangeproto.RawTreeChangeWithId{c2},
			Heads:   []string{"c2"},
		}))
		assert.Equal(t, 1, calls)
	})

	t.Run("resetHeld clears held root-only batch", func(t *testing.T) {
		root := &treechangeproto.RawTreeChangeWithId{Id: "root"}
		var calls int
		coll := newFullResponseCollector(BuildDeps{
			ValidateObjectTree: func(treestorage.TreeStorageCreatePayload, objecttree.TreeStorageCreator, list.AclList) (objecttree.ObjectTree, error) {
				calls++
				return nil, nil
			},
		})

		err := coll.CollectResponse(nil, "peerId", "root", &response.Response{
			SpaceId:  "spaceId",
			ObjectId: "root",
			Root:     root,
			Changes:  []*treechangeproto.RawTreeChangeWithId{root},
			Heads:    []string{"root"},
		})
		require.NoError(t, err)
		coll.resetHeld()
		require.NoError(t, coll.finish())
		assert.Equal(t, 0, calls)
		assert.Nil(t, coll.objectTree)
	})
}
