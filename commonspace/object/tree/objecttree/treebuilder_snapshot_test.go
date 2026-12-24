package objecttree

import (
	"context"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
)

func TestTreeBuilder_CommonSnapshot(t *testing.T) {
	t.Run("sibling snapshots return their shared parent", func(t *testing.T) {
		aclList, _ := prepareAclList(t)
		mc := NewMockChangeCreator(func() anystore.DB { return createStore(ctx, t) })
		st := mc.CreateNewTreeStorage(t, "0", aclList.Head().Id, false)
		tree, err := BuildTestableTree(st, aclList)
		require.NoError(t, err)

		h := aclList.Head().Id
		raw := []*treechangeproto.RawTreeChangeWithId{
			mc.CreateRaw("sn2", h, "0", true, "0"),
			mc.CreateRaw("sn3", h, "sn2", true, "sn2"),
			mc.CreateRaw("sn4", h, "sn2", true, "sn2"),
			mc.CreateRaw("c3", h, "sn3", false, "sn3"),
			mc.CreateRaw("c4", h, "sn4", false, "sn4"),
		}
		_, err = tree.AddRawChanges(ctx, RawChangesPayload{NewHeads: []string{"c3", "c4"}, RawChanges: raw})
		require.NoError(t, err)

		tb := newTreeBuilder(st, nil)
		tb.ctx = context.Background()
		cs, err := tb.commonSnapshot([]string{"sn3", "sn4"})
		require.NoError(t, err)
		assert.Equal(t, "sn2", cs)

		root, err := st.Root(ctx)
		require.NoError(t, err)
		cb := &nonVerifiableChangeBuilder{
			ChangeBuilder: NewChangeBuilder(newMockKeyStorage(), root.RawTreeChangeWithId()),
		}
		deps := objectTreeDeps{
			changeBuilder: cb,
			treeBuilder:   newTreeBuilder(st, cb),
			storage:       st,
			validator:     &noOpTreeValidator{},
			aclList:       aclList,
		}
		ht, err := buildHistoryTree(deps, HistoryTreeParams{
			Heads:           []string{"c3", "c4"},
			IncludeBeforeId: true,
		})
		require.NoError(t, err)
		assert.Equal(t, "sn2", ht.Root().Id)
		assert.ElementsMatch(t, []string{"c3", "c4"}, ht.Heads())
		assert.True(t, ht.HasChanges("c3", "c4"))
	})

	t.Run("multi-level branching snapshots converge to common ancestor", func(t *testing.T) {
		aclList, _ := prepareAclList(t)
		mc := NewMockChangeCreator(func() anystore.DB { return createStore(ctx, t) })
		st := mc.CreateNewTreeStorage(t, "0", aclList.Head().Id, false)
		tree, err := BuildTestableTree(st, aclList)
		require.NoError(t, err)

		h := aclList.Head().Id
		pairs := [][2]string{
			{"sn2", "0"},
			{"sn3", "sn2"},
			{"sn4", "sn2"},
			{"sn5", "sn3"},
			{"sn6", "sn4"},
			{"sn7", "sn4"},
			{"sn8", "sn5"},
		}
		raw := make([]*treechangeproto.RawTreeChangeWithId, 0, len(pairs))
		for _, p := range pairs {
			raw = append(raw, mc.CreateRaw(p[0], h, p[1], true, p[1]))
		}
		_, err = tree.AddRawChanges(ctx, RawChangesPayload{NewHeads: []string{"sn6", "sn7", "sn8"}, RawChanges: raw})
		require.NoError(t, err)

		tb := newTreeBuilder(st, nil)
		tb.ctx = context.Background()
		cs, err := tb.commonSnapshot([]string{"sn8", "sn6", "sn7"})
		require.NoError(t, err)
		assert.Equal(t, "sn2", cs)
	})

	t.Run("empty or unknown snapshots return error without looping", func(t *testing.T) {
		aclList, _ := prepareAclList(t)
		mc := NewMockChangeCreator(func() anystore.DB { return createStore(ctx, t) })
		st := mc.CreateNewTreeStorage(t, "0", aclList.Head().Id, false)

		for _, tc := range []struct {
			name string
			ids  []string
		}{
			{name: "nil", ids: nil},
			{name: "empty", ids: []string{}},
			{name: "unknown", ids: []string{"missing-1", "missing-2"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				done := make(chan error, 1)
				go func() {
					tb := newTreeBuilder(st, nil)
					tb.ctx = context.Background()
					_, err := tb.commonSnapshot(tc.ids)
					done <- err
				}()
				select {
				case err := <-done:
					require.Error(t, err)
				case <-time.After(2 * time.Second):
					require.Fail(t, "commonSnapshot did not return")
				}
			})
		}
	})

	t.Run("empty parent snapshot id or non-decreasing counter returns error without looping", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			changes map[string]StorageChange
			ids     []string
		}{
			{
				name: "empty parent snapshot id during equalization",
				changes: map[string]StorageChange{
					"snA": {Id: "snA", SnapshotCounter: 1, SnapshotId: ""},
					"snB": {Id: "snB", SnapshotCounter: 3, SnapshotId: ""},
				},
				ids: []string{"snA", "snB"},
			},
			{
				name: "non-decreasing counter during equalization",
				changes: map[string]StorageChange{
					"snA": {Id: "snA", SnapshotCounter: 1, SnapshotId: ""},
					"snB": {Id: "snB", SnapshotCounter: 3, SnapshotId: "snC"},
					"snC": {Id: "snC", SnapshotCounter: 3, SnapshotId: "snB"},
				},
				ids: []string{"snA", "snB"},
			},
			{
				name: "empty parent snapshot id during convergence",
				changes: map[string]StorageChange{
					"rootA": {Id: "rootA", SnapshotCounter: 1, SnapshotId: ""},
					"rootB": {Id: "rootB", SnapshotCounter: 1, SnapshotId: ""},
				},
				ids: []string{"rootA", "rootB"},
			},
			{
				name: "non-decreasing counter during convergence",
				changes: map[string]StorageChange{
					"snA": {Id: "snA", SnapshotCounter: 2, SnapshotId: "snB"},
					"snB": {Id: "snB", SnapshotCounter: 2, SnapshotId: "snA"},
				},
				ids: []string{"snA", "snB"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				done := make(chan error, 1)
				go func() {
					tb := newTreeBuilder(mapGetStorage{changes: tc.changes}, nil)
					tb.ctx = context.Background()
					_, err := tb.commonSnapshot(tc.ids)
					done <- err
				}()
				select {
				case err := <-done:
					require.Error(t, err)
				case <-time.After(2 * time.Second):
					require.Fail(t, "commonSnapshot did not return")
				}
			})
		}
	})
}

type mapGetStorage struct {
	Storage
	changes map[string]StorageChange
}

func (m mapGetStorage) Get(_ context.Context, id string) (StorageChange, error) {
	ch, ok := m.changes[id]
	if !ok {
		return StorageChange{}, anystore.ErrDocNotFound
	}
	return ch, nil
}
