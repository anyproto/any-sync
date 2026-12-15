package synctree

import (
	"context"

	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
)

type fullResponseCollector struct {
	deps       BuildDeps
	heads      []string
	root       *treechangeproto.RawTreeChangeWithId
	changes    []*treechangeproto.RawTreeChangeWithId
	objectTree objecttree.ObjectTree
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
		createPayload := treestorage.TreeStorageCreatePayload{
			RootRawChange: treeResp.Root,
			Changes:       treeResp.Changes,
			Heads:         treeResp.Heads,
		}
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
	r.objectTree.Lock()
	defer r.objectTree.Unlock()
	_, err := r.objectTree.AddRawChanges(ctx, objecttree.RawChangesPayload{
		NewHeads:   treeResp.Heads,
		RawChanges: treeResp.Changes,
	})
	if err != nil {
		return err
	}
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
