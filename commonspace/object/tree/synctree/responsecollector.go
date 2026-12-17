package synctree

import (
	"context"
	"errors"
	"slices"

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
	// held is a first response of a peer with the root only. It is kept until the next
	// response of that peer or the end of its stream: a tree is validated with the changes
	// that follow its root, and only a stream that ends there is a tree of the root alone.
	held *treestorage.TreeStorageCreatePayload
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
		var held bool
		if held, err = r.newTree(objectId, treeResp); held {
			// nothing is given until what is held makes a tree
			return nil
		}
	} else {
		added, err = r.addChanges(ctx, objectId, treeResp)
	}
	if err != nil {
		return
	}
	r.given(peerId, added, treeResp.Heads)
	return
}

// given notes that the peer gave a response with heads; added tells whether it had
// changes the tree lacked.
func (r *fullResponseCollector) given(peerId string, added bool, heads []string) {
	if added {
		r.mixed = r.mixed || (r.peerId != "" && r.peerId != peerId)
		r.peerId = peerId
		r.gave++
	}
	if peerId == r.peerId {
		r.peerHeads = heads
	}
}

// newTree takes a response for a tree this side has nothing of. held reports that the
// response made no tree yet: it is the root only, or adds nothing to a held root.
func (r *fullResponseCollector) newTree(treeId string, treeResp *response.Response) (held bool, err error) {
	if r.held == nil {
		// the root is checked before it is held: what is held is of this tree
		if !isTreeRoot(treeResp.Root, treeId) {
			return false, errBadRoot
		}
		payload := treestorage.TreeStorageCreatePayload{
			RootRawChange: treeResp.Root,
			Changes:       treeResp.Changes,
			Heads:         treeResp.Heads,
		}
		if isRootOnlyBatch(treeResp) {
			payload.Changes, payload.Heads = slices.Clone(treeResp.Changes), slices.Clone(treeResp.Heads)
			r.held = &payload
			return true, nil
		}
		return false, r.createTree(treeId, payload)
	}
	if treeResp.Root != nil && !isTreeRoot(treeResp.Root, treeId) {
		return false, errBadRoot
	}
	if len(treeResp.Changes) == 0 {
		return true, nil
	}
	first := r.held
	r.held = nil
	return false, r.createTree(treeId, treestorage.TreeStorageCreatePayload{
		RootRawChange: first.RootRawChange,
		Changes:       slices.Concat(first.Changes, treeResp.Changes),
		Heads:         treeResp.Heads,
	})
}

// finish ends the stream of a peer that ended with no error: a root that is still held
// is a tree of the root alone, and the peer gave it.
func (r *fullResponseCollector) finish(peerId, treeId string) error {
	if r.held == nil {
		return nil
	}
	held := r.held
	r.held = nil
	if err := r.createTree(treeId, *held); err != nil {
		return err
	}
	r.given(peerId, true, held.Heads)
	return nil
}

// resetHeld drops what is held of a peer whose stream failed: the next peer starts anew.
func (r *fullResponseCollector) resetHeld() {
	r.held = nil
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

func (r *fullResponseCollector) createTree(treeId string, createPayload treestorage.TreeStorageCreatePayload) error {
	if !isTreeRoot(createPayload.RootRawChange, treeId) {
		return errBadRoot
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

func isRootOnlyBatch(treeResp *response.Response) bool {
	return treeResp.Root != nil &&
		len(treeResp.Changes) == 1 &&
		treeResp.Changes[0] != nil &&
		treeResp.Changes[0].Id == treeResp.Root.Id
}
