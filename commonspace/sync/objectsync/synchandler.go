package objectsync

import (
	"context"
	"errors"
	"fmt"
	"google.golang.org/protobuf/proto"
	"io"

	"go.uber.org/zap"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/kvinterfaces"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/treemanager"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/anyproto/any-sync/commonspace/objectmanager"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
)

var ErrUnexpectedHeadUpdateType = errors.New("unexpected head update type")

var log = logger.NewNamed(syncdeps.CName)

type objectSync struct {
	spaceId    string
	pool       pool.Service
	manager    objectmanager.ObjectManager
	status     syncstatus.StatusUpdater
	keyValue   kvinterfaces.KeyValueService
	pullFilter treesyncer.PullFilter
	// writeGate is nil where every peer may write
	writeGate syncdeps.WriteGate
	// reads is nil where nobody asks what was read from a peer
	reads syncdeps.PeerReads
}

func New() syncdeps.SyncHandler {
	return &objectSync{}
}

func (o *objectSync) Init(a *app.App) (err error) {
	o.manager = a.MustComponent(treemanager.CName).(objectmanager.ObjectManager)
	o.pool = a.MustComponent(pool.CName).(pool.Service)
	o.keyValue = a.MustComponent(kvinterfaces.CName).(kvinterfaces.KeyValueService)
	o.status = a.MustComponent(syncstatus.CName).(syncstatus.StatusUpdater)
	o.spaceId = a.MustComponent(spacestate.CName).(*spacestate.SpaceState).SpaceId
	// optional extension of the registered tree syncer
	o.pullFilter, _ = a.Component(treesyncer.CName).(treesyncer.PullFilter)
	if o.writeGate, err = syncdeps.WriteGateOf(a); err != nil {
		return err
	}
	o.reads, _ = a.Component(syncdeps.CNamePeerReads).(syncdeps.PeerReads)
	return
}

func (o *objectSync) Name() (name string) {
	return syncdeps.CName
}

func (o *objectSync) HandleHeadUpdate(ctx context.Context, headUpdate drpc.Message) (syncdeps.Request, error) {
	update, ok := headUpdate.(*objectmessages.HeadUpdate)
	if !ok {
		return nil, ErrUnexpectedHeadUpdateType
	}
	if update.ObjectType() == spacesyncproto.ObjectType_KeyValue {
		return nil, o.keyValue.HandleMessage(ctx, update)
	}
	peerId, err := peer.CtxPeerId(ctx)
	if err != nil {
		return nil, err
	}
	obj, err := o.manager.GetObject(context.Background(), update.Meta.ObjectId)
	if err != nil {
		if o.pullFilter != nil && !o.shouldPull(ctx, update) {
			return nil, nil
		}
		return synctree.NewRequest(peerId, update.Meta.SpaceId, update.Meta.ObjectId, nil, nil, nil), nil
	}
	objHandler, ok := obj.(syncdeps.ObjectSyncHandler)
	if !ok {
		return nil, fmt.Errorf("object %s does not support sync", obj.Id())
	}
	return objHandler.HandleHeadUpdate(ctx, o.status, update)
}

// shouldPull consults the pull filter for a locally-missing tree. Head
// updates carry the tree's raw root change, so the filter can classify the
// tree without fetching anything. Malformed updates default to pull.
func (o *objectSync) shouldPull(ctx context.Context, update *objectmessages.HeadUpdate) bool {
	treeSyncMsg := &treechangeproto.TreeSyncMessage{}
	if err := treeSyncMsg.UnmarshalVT(update.Bytes); err != nil {
		return true
	}
	contentUpdate := treeSyncMsg.GetContent().GetHeadUpdate()
	if contentUpdate == nil || treeSyncMsg.RootChange == nil {
		return true
	}
	return o.pullFilter.ShouldPull(ctx, update.Meta.ObjectId, treeSyncMsg.RootChange, contentUpdate.Heads)
}

func (o *objectSync) HandleStreamRequest(ctx context.Context, rq syncdeps.Request, updater syncdeps.QueueSizeUpdater, sendResponse func(resp proto.Message) error) (syncdeps.Request, error) {
	// the peer waits for the answer and its own load may wait for this side: a tree that
	// is not here, or is being loaded from peers, is answered as missing at once
	obj, err := o.manager.GetStoredObject(context.Background(), rq.ObjectId())
	if err != nil {
		log.Debug("handle stream request no object", zap.String("spaceId", o.spaceId), zap.String("peerId", rq.PeerId()), zap.String("objectId", rq.ObjectId()), zap.Error(err))
		req, ok := rq.(*objectmessages.Request)
		if !ok {
			return nil, treechangeproto.ErrGetTree
		}
		treeSyncMsg := &treechangeproto.TreeSyncMessage{}
		err := treeSyncMsg.UnmarshalVT(req.Bytes)
		if err != nil {
			return nil, treechangeproto.ErrGetTree
		}
		request := treeSyncMsg.GetContent().GetFullSyncRequest()
		if request == nil || len(request.Heads) == 0 {
			return nil, treechangeproto.ErrGetTree
		}
		return synctree.NewRequest(rq.PeerId(), o.spaceId, rq.ObjectId(), nil, nil, nil), treechangeproto.ErrGetTree
	}
	objHandler, ok := obj.(syncdeps.ObjectSyncHandler)
	if !ok {
		return nil, fmt.Errorf("object %s does not support sync", obj.Id())
	}
	return objHandler.HandleStreamRequest(ctx, rq, updater, sendResponse)
}

func (o *objectSync) ApplyRequest(ctx context.Context, rq syncdeps.Request, requestSender syncdeps.RequestSender) error {
	ctx = peer.CtxWithPeerId(ctx, rq.PeerId())
	obj, err := o.manager.GetObject(context.Background(), rq.ObjectId())
	// if tree or acl exists locally
	if err == nil {
		objHandler, ok := obj.(syncdeps.ObjectSyncHandler)
		if !ok {
			return fmt.Errorf("object %s does not support sync", obj.Id())
		}
		collector := objHandler.ResponseCollector()
		err = requestSender.SendRequest(ctx, rq, collector)
		// a stream that ends with no response ends with io.EOF
		if o.reads != nil && (err == nil || errors.Is(err, io.EOF)) {
			o.askHeads(ctx, rq, requestSender, collector)
		}
		return err
	}
	_, err = o.manager.GetObject(ctx, rq.ObjectId())
	return err
}

// askHeads asks the peer for its heads of the object when head sync still waits for
// the object to be read after a request to the peer has ended. The answer to a request
// does not always tell all the heads of the peer, and the end of its stream tells
// nothing: a connection that breaks may end it the same way.
func (o *objectSync) askHeads(ctx context.Context, rq syncdeps.Request, sender syncdeps.RequestSender, collector syncdeps.ResponseCollector) {
	asker, ok := collector.(syncdeps.PeerHeadsAsker)
	if !ok || o.reads.ReadStarted(rq.PeerId(), rq.ObjectId()) == "" {
		return
	}
	if err := sender.SendRequest(ctx, asker.HeadsRequest(rq.PeerId()), collector); err != nil {
		log.Debug("failed to ask the peer for its heads", zap.String("objectId", rq.ObjectId()), zap.Error(err))
	}
}

func (o *objectSync) SendStreamRequest(ctx context.Context, rq syncdeps.Request, receive func(stream drpc.Stream) error) (err error) {
	pr, err := o.pool.GetOneOf(ctx, []string{rq.PeerId()})
	if err != nil {
		return err
	}
	// every request to a peer goes through here, and what comes back is the peer's write.
	// ctx may be a worker's; the connection holds the account and the headers of the peer.
	allowed := func() bool {
		return o.writeGate == nil || o.writeGate.AllowPeerWrite(pr.Context(), o.spaceId, syncdeps.WritePull)
	}
	if !allowed() {
		return syncdeps.ErrPeerWriteDenied
	}
	err = pr.DoDrpc(ctx, func(conn drpc.Conn) error {
		cl := spacesyncproto.NewDRPCSpaceSyncClient(conn)
		res, err := rq.Proto()
		if err != nil {
			return err
		}
		msg, ok := res.(*spacesyncproto.ObjectSyncMessage)
		if !ok {
			return fmt.Errorf("unexpected message type %T", res)
		}
		stream, err := cl.ObjectSyncRequestStream(ctx, msg)
		if err != nil {
			return err
		}
		// a response left unread, as a refused one is, would hold the sub conn until it is
		// torn down; closing tells the peer to stop and gives the sub conn back at once
		defer func() { _ = stream.Close() }()
		if o.writeGate != nil {
			return receive(gatedStream{Stream: stream, allowed: allowed})
		}
		return receive(stream)
	})
	if err != nil {
		err = rpcerr.Unwrap(err)
		return
	}
	return
}

// gatedStream asks again for every message of a response, before the receiver applies it:
// a long response does not outlive the right to write.
type gatedStream struct {
	drpc.Stream
	allowed func() bool
}

func (s gatedStream) MsgRecv(msg drpc.Message, enc drpc.Encoding) error {
	if err := s.Stream.MsgRecv(msg, enc); err != nil {
		return err
	}
	if !s.allowed() {
		return syncdeps.ErrPeerWriteDenied
	}
	return nil
}
