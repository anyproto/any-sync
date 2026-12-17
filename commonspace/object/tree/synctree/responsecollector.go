package synctree

import (
	"context"
	"slices"

	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
)

type fullResponseCollector struct {
	deps       BuildDeps
	objectTree objecttree.ObjectTree
	held       *treestorage.TreeStorageCreatePayload
}

func newFullResponseCollector(deps BuildDeps) *fullResponseCollector {
	return &fullResponseCollector{
		deps: deps,
	}
}

func (r *fullResponseCollector) CollectResponse(ctx context.Context, peerId, objectId string, resp syncdeps.Response) error {
	treeResp, ok := resp.(*response.Response)
	if !ok {
		return ErrUnexpectedResponseType
	}
	if r.objectTree == nil {
		if r.held == nil {
			if isRootOnlyBatch(treeResp) {
				r.held = &treestorage.TreeStorageCreatePayload{
					RootRawChange: treeResp.Root,
					Changes:       slices.Clone(treeResp.Changes),
					Heads:         slices.Clone(treeResp.Heads),
				}
				return nil
			}
			return r.validate(treestorage.TreeStorageCreatePayload{
				RootRawChange: treeResp.Root,
				Changes:       treeResp.Changes,
				Heads:         treeResp.Heads,
			})
		}
		if len(treeResp.Changes) == 0 {
			return nil
		}
		held := r.held
		r.held = nil
		return r.validate(treestorage.TreeStorageCreatePayload{
			RootRawChange: held.RootRawChange,
			Changes:       slices.Concat(held.Changes, treeResp.Changes),
			Heads:         treeResp.Heads,
		})
	}
	r.objectTree.Lock()
	defer r.objectTree.Unlock()
	_, err := r.objectTree.AddRawChanges(ctx, objecttree.RawChangesPayload{
		NewHeads:   treeResp.Heads,
		RawChanges: treeResp.Changes,
	})
	return err
}

func (r *fullResponseCollector) finish() error {
	if r.held == nil {
		return nil
	}
	held := r.held
	r.held = nil
	return r.validate(*held)
}

func (r *fullResponseCollector) resetHeld() {
	r.held = nil
}

func (r *fullResponseCollector) validate(createPayload treestorage.TreeStorageCreatePayload) error {
	validator := r.deps.ValidateObjectTree
	if validator == nil {
		validator = objecttree.ValidateRawTreeDefault
	}
	objTree, err := validator(createPayload, r.deps.SpaceStorage, r.deps.AclList)
	if err != nil {
		return err
	}
	r.objectTree = objTree
	return nil
}

func (r *fullResponseCollector) NewResponse() syncdeps.Response {
	return &response.Response{}
}

type responseCollector struct {
	handler  syncdeps.ObjectSyncHandler
	spaceId  string
	objectId string
}

func newResponseCollector(handler syncdeps.ObjectSyncHandler, spaceId, objectId string) *responseCollector {
	return &responseCollector{handler: handler, spaceId: spaceId, objectId: objectId}
}

// HeadsRequest returns the request for the heads the peer has of the tree.
func (r *responseCollector) HeadsRequest(peerId string) syncdeps.Request {
	return NewProbeRequest(peerId, r.spaceId, r.objectId)
}

func (r *responseCollector) CollectResponse(ctx context.Context, peerId, objectId string, resp syncdeps.Response) error {
	return r.handler.HandleResponse(ctx, peerId, objectId, resp)
}

func (r *responseCollector) NewResponse() syncdeps.Response {
	return &response.Response{}
}

func isRootOnlyBatch(treeResp *response.Response) bool {
	return treeResp.Root != nil &&
		len(treeResp.Changes) == 1 &&
		treeResp.Changes[0] != nil &&
		treeResp.Changes[0].Id == treeResp.Root.Id
}
