package synctree

import (
	"context"
	"errors"

	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/util/cidutil"
	"github.com/anyproto/any-sync/util/slice"
)

var errBadRoot = errors.New("response has no root of the tree")

// fullResponseCollector builds a tree this side lacks from the responses of the peers
// asked for it, one after another.
type fullResponseCollector struct {
	deps       BuildDeps
	objectTree objecttree.ObjectTree
	// peerId is the last peer that gave changes the tree lacked
	peerId string
	// gave counts the responses with changes the tree lacked
	gave int
	// peerHeads are the heads in the last response of peerId
	peerHeads []string
	// mixed is set when more than one peer gave changes the tree lacked
	mixed bool
	// validateErr is what the validator said of a tree with a verified root
	validateErr error
}

func newFullResponseCollector(deps BuildDeps) *fullResponseCollector {
	return &fullResponseCollector{
		deps: deps,
	}
}

func (r *fullResponseCollector) CollectResponse(ctx context.Context, peerId, objectId string, resp syncdeps.Response) (err error) {
	treeResp, ok := resp.(*response.Response)
	if !ok {
		return ErrUnexpectedResponseType
	}
	added := true
	if r.objectTree == nil {
		err = r.createTree(objectId, treeResp)
	} else {
		added, err = r.addChanges(ctx, objectId, treeResp)
	}
	if err != nil {
		return
	}
	if added {
		r.mixed = r.mixed || (r.peerId != "" && r.peerId != peerId)
		r.peerId = peerId
		r.gave++
	}
	if peerId == r.peerId {
		r.peerHeads = treeResp.Heads
	}
	return
}

// holder returns the peer that has every head of the loaded tree: the only peer that
// gave changes, or the last one if the heads it reported are those of the tree. A tree
// of the changes of several peers may be one that none of them has: then the result is
// peer.CtxResponsiblePeers, the tree is told to the peers and received from none.
func (r *fullResponseCollector) holder() string {
	if !r.mixed {
		return r.peerId
	}
	r.objectTree.Lock()
	defer r.objectTree.Unlock()
	if slice.UnsortedEquals(r.peerHeads, r.objectTree.Heads()) {
		return r.peerId
	}
	return peer.CtxResponsiblePeers
}

func (r *fullResponseCollector) createTree(treeId string, treeResp *response.Response) error {
	if !isTreeRoot(treeResp.Root, treeId) {
		return errBadRoot
	}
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
		r.validateErr = err
		return err
	}
	r.objectTree = objTree
	return nil
}

// addChanges reports whether the response had changes the tree lacked.
func (r *fullResponseCollector) addChanges(ctx context.Context, treeId string, treeResp *response.Response) (added bool, err error) {
	if treeResp.Root != nil && !isTreeRoot(treeResp.Root, treeId) {
		return false, errBadRoot
	}
	// adding no changes would still write the heads of the tree to the storage
	if len(treeResp.Changes) == 0 {
		return false, nil
	}
	r.objectTree.Lock()
	defer r.objectTree.Unlock()
	res, err := r.objectTree.AddRawChanges(ctx, objecttree.RawChangesPayload{
		NewHeads:     treeResp.Heads,
		RawChanges:   treeResp.Changes,
		SnapshotPath: treeResp.SnapshotPath,
	})
	return err == nil && len(res.Added) > 0, err
}

// storedMeanwhile reports whether the validator found the tree in the storage already.
func (r *fullResponseCollector) storedMeanwhile() bool {
	return errors.Is(r.validateErr, treestorage.ErrTreeExists)
}

func isTreeRoot(root *treechangeproto.RawTreeChangeWithId, treeId string) bool {
	return root != nil && root.Id == treeId && cidutil.VerifyCid(root.RawChange, treeId)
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
