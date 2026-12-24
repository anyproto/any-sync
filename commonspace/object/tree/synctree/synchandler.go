package synctree

import (
	"context"
	"errors"
	"slices"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/util/slice"
)

var (
	ErrUnexpectedMessageType  = errors.New("unexpected message type")
	ErrUnexpectedRequestType  = errors.New("unexpected request type")
	ErrUnexpectedResponseType = errors.New("unexpected response type")
)

type syncHandler struct {
	tree       SyncTree
	syncClient SyncClient
	refusals   refusals
	spaceId    string
}

var createResponseProducer = response.NewResponseProducer

// NewSyncHandler returns a handler that refuses what the tree it is given refuses.
func NewSyncHandler(tree SyncTree, syncClient SyncClient, spaceId string) syncdeps.ObjectSyncHandler {
	handler := &syncHandler{
		tree:       tree,
		syncClient: syncClient,
		spaceId:    spaceId,
	}
	if st, ok := tree.(*syncTree); ok {
		handler.refusals = st.refusals
	}
	return handler
}

func (s *syncHandler) HandleHeadUpdate(ctx context.Context, statusUpdater syncstatus.StatusUpdater, headUpdate drpc.Message) (req syncdeps.Request, err error) {
	var objectRequest *objectmessages.Request
	defer func() {
		// we mitigate the problem of a nil value being wrapped in an interface
		if err == nil && objectRequest != nil {
			req = objectRequest
		}
	}()
	update, ok := headUpdate.(*objectmessages.HeadUpdate)
	if !ok {
		return nil, ErrUnexpectedResponseType
	}
	peerId, err := peer.CtxPeerId(ctx)
	if err != nil {
		return nil, err
	}
	treeSyncMsg := &treechangeproto.TreeSyncMessage{}
	err = treeSyncMsg.UnmarshalVT(update.Bytes)
	if err != nil {
		return nil, err
	}
	objectmessages.FreeHeadUpdate(update)
	if treeSyncMsg.GetContent().GetHeadUpdate() == nil {
		return nil, ErrUnexpectedMessageType
	}
	contentUpdate := treeSyncMsg.GetContent().GetHeadUpdate()
	statusUpdater.HeadsReceive(peerId, update.ObjectId(), contentUpdate.Heads)
	s.tree.Lock()
	defer s.tree.Unlock()
	log.Debug("got head update",
		zap.String("objectId", update.ObjectId()),
		zap.String("peerId", peerId),
		zap.Strings("theirHeads", contentUpdate.Heads),
		zap.Strings("ourHeads", s.tree.Heads()))
	if len(contentUpdate.Changes) == 0 {
		refuses := s.refusals.refuses(peerId)
		if hasInMemoryHeads(s.tree, contentUpdate.Heads) || (refuses && len(contentUpdate.Heads) != 0 && s.hasChanges(ctx, contentUpdate.Heads)) {
			// the gate is asked once: a peer that refuses has all of the tree only at the
			// same heads, and its heads are noted where reads are kept
			allAdded := !refuses || slice.UnsortedEquals(s.tree.Heads(), contentUpdate.Heads)
			statusUpdater.HeadsApply(peerId, update.ObjectId(), contentUpdate.Heads, allAdded)
			if refuses && s.refusals.reads != nil {
				s.refusals.peerHeads(peerId, s.tree, contentUpdate.Heads)
			}
			return nil, nil
		}
		statusUpdater.HeadsApply(peerId, update.ObjectId(), contentUpdate.Heads, false)
		objectRequest, err = s.syncClient.CreateFullSyncRequest(peerId, s.tree)
		return
	}
	rawChangesPayload := objecttree.RawChangesPayload{
		NewHeads:     contentUpdate.Heads,
		RawChanges:   contentUpdate.Changes,
		SnapshotPath: contentUpdate.SnapshotPath,
	}
	res, err := s.tree.AddRawChangesFromPeer(ctx, peerId, rawChangesPayload)
	if err != nil {
		return nil, err
	}
	if s.refusals.refuses(peerId) && s.hasHeads(ctx, contentUpdate.Heads) {
		// the peer has nothing more to give and would refuse what this side has
		if s.refusals.reads != nil {
			s.refusals.peerHeads(peerId, s.tree, contentUpdate.Heads)
		}
		return nil, nil
	}
	if !slice.UnsortedEquals(res.Heads, contentUpdate.Heads) {
		objectRequest, err = s.syncClient.CreateFullSyncRequest(peerId, s.tree)
		return
	}
	return nil, nil
}

func (s *syncHandler) HandleStreamRequest(ctx context.Context, rq syncdeps.Request, updater syncdeps.QueueSizeUpdater, send func(resp proto.Message) error) (syncdeps.Request, error) {
	req, ok := rq.(*objectmessages.Request)
	if !ok {
		return nil, ErrUnexpectedRequestType
	}
	treeSyncMsg := &treechangeproto.TreeSyncMessage{}
	err := treeSyncMsg.UnmarshalVT(req.Bytes)
	if err != nil {
		return nil, err
	}
	request := treeSyncMsg.GetContent().GetFullSyncRequest()
	if request == nil {
		return nil, ErrUnexpectedRequestType
	}
	if request.Probe {
		// A probe declares nothing about the requester's state, so no
		// counter-request — just root + current heads, no change bodies.
		s.tree.Lock()
		heads := slices.Clone(s.tree.Heads())
		snapshotPath, err := s.tree.SnapshotPath()
		root := s.tree.Header()
		s.tree.Unlock()
		if err != nil {
			return nil, err
		}
		resp := &response.Response{
			SpaceId:      s.spaceId,
			ObjectId:     req.ObjectId(),
			Heads:        heads,
			SnapshotPath: snapshotPath,
			Root:         root,
		}
		protoResp, err := resp.ProtoMessage()
		if err != nil {
			return nil, err
		}
		return nil, send(protoResp)
	}
	s.tree.Lock()
	curHeads := slices.Clone(s.tree.Heads())
	log.Debug("got stream request",
		zap.String("objectId", req.ObjectId()),
		zap.String("peerId", rq.PeerId()),
		zap.Strings("theirHeads", request.Heads),
		zap.Strings("ourHeads", curHeads))
	var returnReq syncdeps.Request
	sameHeads := slice.UnsortedEquals(curHeads, request.Heads)
	if sameHeads || (len(request.Heads) > len(curHeads) && slice.ContainsSorted(slices.Clone(request.Heads), slices.Clone(curHeads))) {
		// ask back unless every extra head is a duplicate or still attached in
		// the loaded tree; a redundant head below our snapshot still gets asked
		if !sameHeads && !s.tree.HasChanges(request.Heads...) {
			returnReq, err = s.syncClient.CreateFullSyncRequest(rq.PeerId(), s.tree)
			if err != nil {
				s.tree.Unlock()
				return nil, err
			}
		}
		snapshotPath, err := s.tree.SnapshotPath()
		if err != nil {
			s.tree.Unlock()
			return nil, err
		}
		root := s.tree.Header()
		s.tree.Unlock()
		resp := &response.Response{
			SpaceId:      s.spaceId,
			ObjectId:     req.ObjectId(),
			Heads:        curHeads,
			SnapshotPath: snapshotPath,
			Root:         root,
		}
		protoResp, err := resp.ProtoMessage()
		if err != nil {
			return nil, err
		}
		return returnReq, send(protoResp)
	}
	producer, err := createResponseProducer(s.spaceId, s.tree, request.Heads, request.SnapshotPath)
	if err != nil {
		s.tree.Unlock()
		return nil, err
	}
	// Ask back only if the requester may hold changes we lack. If we have
	// every head it sent, asking gains nothing, and a requester that cannot
	// apply our changes would answer with the same request at once, forever.
	if len(request.Heads) != 0 && !hasStoredChanges(ctx, s.tree, request.Heads) {
		returnReq, err = s.syncClient.CreateFullSyncRequest(rq.PeerId(), s.tree)
		if err != nil {
			s.tree.Unlock()
			return nil, err
		}
	}
	s.tree.Unlock()
	for {
		batch, err := producer.NewResponse(batchSize)
		if err != nil {
			return nil, err
		}
		if len(batch.Changes) == 0 {
			break
		}
		size := batch.MsgSize()
		updater.UpdateQueueSize(size, syncdeps.MsgTypeSentResponse, true)
		protoBatch, err := batch.ProtoMessage()
		if err != nil {
			updater.UpdateQueueSize(size, syncdeps.MsgTypeSentResponse, false)
			return nil, err
		}
		err = send(protoBatch)
		updater.UpdateQueueSize(size, syncdeps.MsgTypeSentResponse, false)
		if err != nil {
			return nil, err
		}
	}
	return returnReq, nil
}

func (s *syncHandler) HandleResponse(ctx context.Context, peerId, objectId string, resp syncdeps.Response) error {
	rsp, ok := resp.(*response.Response)
	if !ok {
		return ErrUnexpectedResponseType
	}
	// reads tells that what the tree has read from the peer is noted
	reads := s.refusals.noted(peerId)
	if len(rsp.Changes) == 0 && !reads {
		return nil
	}
	s.tree.Lock()
	defer s.tree.Unlock()
	if len(rsp.Changes) != 0 {
		rawChangesPayload := objecttree.RawChangesPayload{
			NewHeads:     rsp.Heads,
			RawChanges:   rsp.Changes,
			SnapshotPath: rsp.SnapshotPath,
		}
		if _, err := s.tree.AddRawChangesFromPeer(ctx, peerId, rawChangesPayload); err != nil {
			return err
		}
	}
	// the heads of a peer that is behind may lie below the snapshot the tree is loaded from
	if reads && len(rsp.Heads) != 0 && s.hasChanges(ctx, rsp.Heads) {
		s.refusals.peerHeads(peerId, s.tree, rsp.Heads)
	}
	return nil
}

func (s *syncHandler) ResponseCollector() syncdeps.ResponseCollector {
	return newResponseCollector(s, s.spaceId, s.tree.Id())
}

func (s *syncHandler) hasHeads(ctx context.Context, heads []string) bool {
	return hasTreeHeads(ctx, s.tree, heads)
}

func (s *syncHandler) hasChanges(ctx context.Context, ids []string) bool {
	return hasTreeHistory(ctx, s.tree, ids)
}

// refusals tell a tree which peers would refuse the changes of this account, and keep
// what the tree has read from them.
type refusals struct {
	// gate is nil where every peer takes every change
	gate syncdeps.PushGate
	// reads is nil where nobody asks what was read
	reads   syncdeps.PeerReads
	spaceId string
}

// refuses reports whether the peer would refuse the changes of this account.
func (r refusals) refuses(peerId string) bool {
	return r.gate != nil && !r.gate.AllowPush(peerId, r.spaceId)
}

// hasAll reports whether the peer has every change of a tree at ourHeads, which has all
// of theirHeads. A peer that refuses has them only at the same heads: what the tree has
// above its heads may be what it refused.
func (r refusals) hasAll(peerId string, ourHeads, theirHeads []string) bool {
	return !r.refuses(peerId) || slice.UnsortedEquals(ourHeads, theirHeads)
}

// noted reports whether what the tree has read from the peer is kept.
func (r refusals) noted(peerId string) bool {
	return r.reads != nil && r.refuses(peerId)
}

// peerHeads notes that the peer has the tree at heads and the tree has them all. A tree
// at the heads of the peer does not differ: it is noted only while head sync waits for
// it to be read. The peer is a noted one.
func (r refusals) peerHeads(peerId string, tree objecttree.ObjectTree, heads []string) {
	if slice.UnsortedEquals(tree.Heads(), heads) && r.reads.ReadStarted(peerId, tree.Id()) == "" {
		return
	}
	r.reads.PeerHeads(peerId, tree.Id(), heads)
}

// hasInMemoryHeads reports whether ot already has every head in heads inside the loaded tree.
func hasInMemoryHeads(ot objecttree.ObjectTree, heads []string) bool {
	return len(heads) != 0 && (slice.UnsortedEquals(ot.Heads(), heads) || ot.HasChanges(heads...))
}

// hasTreeHeads reports whether ot already has every head in heads with all changes before it.
func hasTreeHeads(ctx context.Context, ot objecttree.ObjectTree, heads []string) bool {
	return len(heads) != 0 && (slice.UnsortedEquals(ot.Heads(), heads) || hasTreeHistory(ctx, ot, heads))
}

// hasTreeChanges reports whether ot stores every change in ids. HasChanges sees
// only the loaded tree, which starts at the latest common snapshot, so if that
// snapshot is not the tree root, a change below it is looked up in storage.
// Everything below the snapshot has a lower order than it: a change with a higher one
// that is not in the loaded tree was stored without its parent.
func hasTreeChanges(ctx context.Context, ot objecttree.ObjectTree, ids []string) bool {
	return storedInTree(ctx, ot, ids, false)
}

// hasTreeHistory is hasTreeChanges that also requires all changes before ids, down to the tree
// root. An order below the snapshot does not prove it: the parent of such a change can be missing.
func hasTreeHistory(ctx context.Context, ot objecttree.ObjectTree, ids []string) bool {
	return storedInTree(ctx, ot, ids, true)
}

func storedInTree(ctx context.Context, ot objecttree.ObjectTree, ids []string, withHistory bool) bool {
	var (
		st        objecttree.Storage
		rootOrder string
		queue     = slices.Clone(ids)
		seen      = make(map[string]struct{}, len(ids))
	)
	for i := 0; i < len(queue); i++ {
		id := queue[i]
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if ot.HasChanges(id) {
			continue
		}
		if st == nil {
			root := ot.Root()
			if root == nil || root.Id == ot.Id() {
				return false
			}
			rootOrder = root.OrderId
			st = ot.Storage()
			if st == nil {
				return false
			}
		}
		if has, err := st.Has(ctx, id); err != nil || !has {
			return false
		}
		ch, err := st.Get(ctx, id)
		if err != nil || ch.OrderId == "" || ch.OrderId >= rootOrder {
			return false
		}
		if withHistory {
			queue = append(queue, ch.PrevIds...)
		}
	}
	return true
}

// hasStoredChanges reports whether every change in ids has a row in storage, attached or not.
// Asking back for a stored change cannot end if this side fails to attach it.
func hasStoredChanges(ctx context.Context, ot objecttree.ObjectTree, ids []string) bool {
	var st objecttree.Storage
	for _, id := range ids {
		if ot.HasChanges(id) {
			continue
		}
		if st == nil {
			if root := ot.Root(); root == nil || root.Id == ot.Id() {
				return false
			}
			st = ot.Storage()
			if st == nil {
				return false
			}
		}
		if has, err := st.Has(ctx, id); err != nil || !has {
			return false
		}
	}
	return true
}
