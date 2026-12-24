package objecttree

import (
	"context"
	"errors"
	"fmt"
)

var ErrLoadBeforeRoot = errors.New("can't load before root")

type HistoryTree interface {
	ReadableObjectTree
}

type historyTree struct {
	*objectTree
}

func (h *historyTree) rebuildFromStorage(params HistoryTreeParams) (err error) {
	err = h.rebuild(params)
	if err != nil {
		return
	}
	h.aclList.RLock()
	defer h.aclList.RUnlock()
	state := h.aclList.AclState()

	return h.readKeysFromAclState(state)
}

func (h *historyTree) rebuild(params HistoryTreeParams) (err error) {
	switch len(params.Heads) {
	case 0:
		h.tree, err = h.treeBuilder.BuildFull()
		return err
	case 1:
		if params.Heads[0] == "" {
			if params.FromRoot {
				heads, err := h.storage.Heads(context.Background())
				if err != nil {
					return err
				}
				return h.rebuildFromHeads(heads, true)
			}
			return h.rebuildCurrent()
		}
		if !params.IncludeBeforeId {
			return h.rebuildFromPrevious(params.Heads[0], params.FromRoot)
		}
		fallthrough
	default:
		return h.rebuildFromHeads(params.Heads, params.FromRoot)
	}
}

func (h *historyTree) rebuildFromHeads(heads []string, fromRoot bool) (err error) {
	if fromRoot {
		h.tree, err = h.treeBuilder.build(treeBuilderOpts{
			full:        true,
			trimToHeads: true,
			ourHeads:    heads,
		})
		return
	}
	h.tree, err = h.treeBuilder.build(treeBuilderOpts{
		useHeadsSnapshot: true,
		ourHeads:         heads,
	})
	return
}

func (h *historyTree) rebuildCurrent() (err error) {
	h.tree, err = h.treeBuilder.build(treeBuilderOpts{})
	return
}

func (h *historyTree) rebuildFromPrevious(beforeId string, fromRoot bool) (err error) {
	ctx := context.Background()
	change, err := h.storage.Get(ctx, beforeId)
	if err != nil {
		return err
	}
	if has, err := h.storage.Has(ctx, beforeId); err != nil {
		return err
	} else if !has {
		return fmt.Errorf("%w: %s", ErrNoChangeInTree, beforeId)
	}
	if len(change.PrevIds) == 0 {
		if change.Id != h.storage.Id() {
			return fmt.Errorf("%w: %s", ErrNoChangeInTree, beforeId)
		}
		return ErrLoadBeforeRoot
	}
	return h.rebuildFromHeads(change.PrevIds, fromRoot)
}
