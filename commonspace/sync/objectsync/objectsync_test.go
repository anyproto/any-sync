package objectsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/kvinterfaces"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/kvinterfaces/mock_kvinterfaces"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/treemanager"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/anyproto/any-sync/commonspace/objectmanager"
	"github.com/anyproto/any-sync/commonspace/objectmanager/mock_objectmanager"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps/mock_syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/pool/mock_pool"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/testutil/anymock"
)

var ctx = context.Background()

type syncGetter struct {
	syncdeps.ObjectSyncHandler
}

func (s syncGetter) Id() string {
	return "objectId"
}

func TestObjectSync_HandleHeadUpdate(t *testing.T) {
	t.Run("handle head update new proto, return request", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.close(t)
		update := &objectmessages.HeadUpdate{
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		ctx = peer.CtxWithProtoVersion(ctx, secureservice.ProtoVersion)
		objHandler := mock_syncdeps.NewMockObjectSyncHandler(fx.ctrl)
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(syncGetter{objHandler}, nil)
		req := &objectmessages.Request{
			Bytes: []byte("byte"),
		}
		objHandler.EXPECT().HandleHeadUpdate(ctx, fx.status, update).Return(req, nil)
		r, err := fx.objectSync.HandleHeadUpdate(ctx, update)
		require.NoError(t, err)
		require.Equal(t, req, r)
	})
	t.Run("handle head update object missing, return request", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.close(t)
		update := &objectmessages.HeadUpdate{
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		ctx = peer.CtxWithProtoVersion(ctx, secureservice.ProtoVersion)
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(nil, fmt.Errorf("no object"))
		r, err := fx.objectSync.HandleHeadUpdate(ctx, update)
		require.NoError(t, err)
		req := synctree.NewRequest(update.Meta.PeerId, update.Meta.SpaceId, update.Meta.ObjectId, nil, nil, nil)
		require.Equal(t, req, r)
	})
	t.Run("handle head update object missing, pull filter declines, update swallowed", func(t *testing.T) {
		root := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("rootChange"),
			Id:        "objectId",
		}
		var gotRoot *treechangeproto.RawTreeChangeWithId
		var gotHeads []string
		fx := newFixtureWithPullFilter(t, func(_ context.Context, objectId string, rootChange *treechangeproto.RawTreeChangeWithId, heads []string) bool {
			require.Equal(t, "objectId", objectId)
			gotRoot = rootChange
			gotHeads = heads
			return false
		})
		defer fx.close(t)
		update := headUpdateWithRoot(t, root, []string{"headId"})
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(nil, fmt.Errorf("no object"))
		r, err := fx.objectSync.HandleHeadUpdate(ctx, update)
		require.NoError(t, err)
		require.Nil(t, r)
		require.Equal(t, root.Id, gotRoot.Id)
		require.Equal(t, root.RawChange, gotRoot.RawChange)
		require.Equal(t, []string{"headId"}, gotHeads)
	})
	t.Run("handle head update object missing, pull filter accepts, return request", func(t *testing.T) {
		root := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("rootChange"),
			Id:        "objectId",
		}
		fx := newFixtureWithPullFilter(t, func(_ context.Context, _ string, _ *treechangeproto.RawTreeChangeWithId, _ []string) bool {
			return true
		})
		defer fx.close(t)
		update := headUpdateWithRoot(t, root, []string{"headId"})
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(nil, fmt.Errorf("no object"))
		r, err := fx.objectSync.HandleHeadUpdate(ctx, update)
		require.NoError(t, err)
		req := synctree.NewRequest("peerId", "spaceId", "objectId", nil, nil, nil)
		require.Equal(t, req, r)
	})
	t.Run("handle head update object missing, no root in update, pull filter skipped, return request", func(t *testing.T) {
		fx := newFixtureWithPullFilter(t, func(_ context.Context, _ string, _ *treechangeproto.RawTreeChangeWithId, _ []string) bool {
			require.Fail(t, "filter must not be consulted without a root change")
			return false
		})
		defer fx.close(t)
		update := &objectmessages.HeadUpdate{
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(nil, fmt.Errorf("no object"))
		r, err := fx.objectSync.HandleHeadUpdate(ctx, update)
		require.NoError(t, err)
		req := synctree.NewRequest("peerId", "spaceId", "objectId", nil, nil, nil)
		require.Equal(t, req, r)
	})
}

func headUpdateWithRoot(t *testing.T, root *treechangeproto.RawTreeChangeWithId, heads []string) *objectmessages.HeadUpdate {
	treeHeadUpdate := &treechangeproto.TreeHeadUpdate{
		Heads:        heads,
		SnapshotPath: []string{root.Id},
	}
	wrapped := treechangeproto.WrapHeadUpdate(treeHeadUpdate, root)
	marshaled, err := wrapped.MarshalVT()
	require.NoError(t, err)
	return &objectmessages.HeadUpdate{
		Bytes: marshaled,
		Meta: objectmessages.ObjectMeta{
			PeerId:   "peerId",
			ObjectId: "objectId",
			SpaceId:  "spaceId",
		},
	}
}

func TestObjectSync_HandleStreamRequest(t *testing.T) {
	t.Run("handle stream request, object not found, return error", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.close(t)
		fullSyncReq := &treechangeproto.TreeFullSyncRequest{
			Heads: []string{"headId"},
		}
		rootCh := &treechangeproto.RawTreeChangeWithId{
			Id: "objectId",
		}
		treeSyncMsg := treechangeproto.WrapFullRequest(fullSyncReq, rootCh)
		payload, err := treeSyncMsg.MarshalVT()
		require.NoError(t, err)
		sendResponse := func(resp proto.Message) error {
			return nil
		}
		byteReq := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", payload)
		expectedReq := synctree.NewRequest("peerId", "spaceId", "objectId", nil, nil, nil)
		fx.objectManager.EXPECT().GetStoredObject(context.Background(), "objectId").Return(nil, fmt.Errorf("no object"))
		r, err := fx.objectSync.HandleStreamRequest(ctx, byteReq, nil, sendResponse)
		require.Equal(t, treechangeproto.ErrGetTree, err)
		require.Equal(t, expectedReq, r)
	})
	t.Run("handle stream request, object found, handle on object level, return no request", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.close(t)
		fullSyncReq := &treechangeproto.TreeFullSyncRequest{
			Heads: []string{"headId"},
		}
		rootCh := &treechangeproto.RawTreeChangeWithId{
			Id: "objectId",
		}
		treeSyncMsg := treechangeproto.WrapFullRequest(fullSyncReq, rootCh)
		payload, err := treeSyncMsg.MarshalVT()
		require.NoError(t, err)
		sendResponse := func(resp proto.Message) error {
			return nil
		}
		byteReq := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", payload)
		objHandler := mock_syncdeps.NewMockObjectSyncHandler(fx.ctrl)
		fx.objectManager.EXPECT().GetStoredObject(context.Background(), "objectId").Return(syncGetter{objHandler}, nil)
		objHandler.EXPECT().HandleStreamRequest(ctx, byteReq, nil, gomock.Any()).Return(nil, nil)
		r, err := fx.objectSync.HandleStreamRequest(ctx, byteReq, nil, sendResponse)
		require.NoError(t, err)
		require.Nil(t, r)
	})
	for name, lookupErr := range map[string]error{
		"not stored":         objectmanager.ErrObjectNotStored,
		"loading from peers": objectmanager.ErrObjectLoading,
	} {
		t.Run("handle stream request, object "+name+", requester has heads: missing and asked back", func(t *testing.T) {
			fx := newFixture(t)
			defer fx.close(t)
			treeSyncMsg := treechangeproto.WrapFullRequest(&treechangeproto.TreeFullSyncRequest{Heads: []string{"headId"}}, &treechangeproto.RawTreeChangeWithId{Id: "objectId"})
			payload, err := treeSyncMsg.MarshalVT()
			require.NoError(t, err)
			byteReq := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", payload)
			fx.objectManager.EXPECT().GetStoredObject(context.Background(), "objectId").Return(nil, lookupErr)
			r, err := fx.objectSync.HandleStreamRequest(ctx, byteReq, nil, func(proto.Message) error { return nil })
			require.Equal(t, treechangeproto.ErrGetTree, err)
			require.Equal(t, synctree.NewRequest("peerId", "spaceId", "objectId", nil, nil, nil), r)
		})
		t.Run("handle stream request, object "+name+", requester has nothing: missing", func(t *testing.T) {
			fx := newFixture(t)
			defer fx.close(t)
			treeSyncMsg := treechangeproto.WrapFullRequest(&treechangeproto.TreeFullSyncRequest{}, nil)
			payload, err := treeSyncMsg.MarshalVT()
			require.NoError(t, err)
			byteReq := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", payload)
			fx.objectManager.EXPECT().GetStoredObject(context.Background(), "objectId").Return(nil, lookupErr)
			r, err := fx.objectSync.HandleStreamRequest(ctx, byteReq, nil, func(proto.Message) error { return nil })
			require.Equal(t, treechangeproto.ErrGetTree, err)
			require.Nil(t, r)
		})
	}
}

func TestObjectSync_ApplyRequest(t *testing.T) {
	t.Run("apply request, no error", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.close(t)
		requestSender := mock_syncdeps.NewMockRequestSender(fx.ctrl)
		objHandler := mock_syncdeps.NewMockObjectSyncHandler(fx.ctrl)
		responseCollector := mock_syncdeps.NewMockResponseCollector(fx.ctrl)

		rq := synctree.NewRequest("peerId", "spaceId", "objectId", nil, nil, nil)
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(syncGetter{objHandler}, nil)
		objHandler.EXPECT().ResponseCollector().Return(responseCollector)
		peerCtx := peer.CtxWithPeerId(ctx, "peerId")
		requestSender.EXPECT().SendRequest(peerCtx, rq, responseCollector).Return(nil)
		err := fx.objectSync.ApplyRequest(ctx, rq, requestSender)
		require.NoError(t, err)
	})
	t.Run("apply request, manager error", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.close(t)
		requestSender := mock_syncdeps.NewMockRequestSender(fx.ctrl)
		rq := synctree.NewRequest("peerId", "spaceId", "objectId", nil, nil, nil)
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(nil, fmt.Errorf("no object"))
		peerCtx := peer.CtxWithPeerId(ctx, "peerId")
		fx.objectManager.EXPECT().GetObject(peerCtx, "objectId").Return(nil, nil)
		err := fx.objectSync.ApplyRequest(ctx, rq, requestSender)
		require.NoError(t, err)
	})
}

// headsCollector is a response collector that asks a peer for its heads with rq.
type headsCollector struct {
	*mock_syncdeps.MockResponseCollector
	rq syncdeps.Request
	// peers are the peers a request was made for
	peers []string
}

func (c *headsCollector) HeadsRequest(peerId string) syncdeps.Request {
	c.peers = append(c.peers, peerId)
	return c.rq
}

func TestObjectSync_ApplyRequest_PeerReads(t *testing.T) {
	rq := synctree.NewRequest("peerId", "spaceId", "objectId", nil, nil, nil)
	headsRq := synctree.NewProbeRequest("peerId", "spaceId", "objectId")
	peerCtx := peer.CtxWithPeerId(ctx, "peerId")
	failed := fmt.Errorf("failed")
	// sent returns a fixture, with the reads of the space when reads is set, whose
	// request for an object ends with sendErr
	sent := func(t *testing.T, reads bool, sendErr error) (*fixture, *mock_syncdeps.MockRequestSender, *headsCollector) {
		fx := newFixture(t)
		if reads {
			fx = newFixtureWithReads(t)
		}
		requestSender := mock_syncdeps.NewMockRequestSender(fx.ctrl)
		objHandler := mock_syncdeps.NewMockObjectSyncHandler(fx.ctrl)
		collector := &headsCollector{MockResponseCollector: mock_syncdeps.NewMockResponseCollector(fx.ctrl), rq: headsRq}
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(syncGetter{objHandler}, nil)
		objHandler.EXPECT().ResponseCollector().Return(collector)
		requestSender.EXPECT().SendRequest(peerCtx, rq, collector).Return(sendErr)
		return fx, requestSender, collector
	}

	for _, tc := range []struct {
		name    string
		sendErr error
	}{
		{name: "a request with responses", sendErr: nil},
		{name: "a request with no response", sendErr: io.EOF},
	} {
		t.Run("the peer is asked for its heads while head sync waits for the object after "+tc.name, func(t *testing.T) {
			fx, requestSender, collector := sent(t, true, tc.sendErr)
			defer fx.close(t)
			gomock.InOrder(
				fx.reads.EXPECT().ReadStarted("peerId", "objectId").Return("mark"),
				requestSender.EXPECT().SendRequest(peerCtx, headsRq, collector).Return(nil),
			)
			require.ErrorIs(t, fx.objectSync.ApplyRequest(ctx, rq, requestSender), tc.sendErr)
			assert.Equal(t, []string{"peerId"}, collector.peers)
		})
	}
	t.Run("a failure to ask for the heads does not fail the request", func(t *testing.T) {
		fx, requestSender, collector := sent(t, true, nil)
		defer fx.close(t)
		fx.reads.EXPECT().ReadStarted("peerId", "objectId").Return("mark")
		requestSender.EXPECT().SendRequest(peerCtx, headsRq, collector).Return(failed)
		require.NoError(t, fx.objectSync.ApplyRequest(ctx, rq, requestSender))
	})
	t.Run("the peer is not asked for its heads of an object nobody waits for", func(t *testing.T) {
		fx, requestSender, collector := sent(t, true, nil)
		defer fx.close(t)
		fx.reads.EXPECT().ReadStarted("peerId", "objectId").Return("")
		require.NoError(t, fx.objectSync.ApplyRequest(ctx, rq, requestSender))
		assert.Empty(t, collector.peers)
	})
	t.Run("the peer is not asked for its heads after a request that has failed", func(t *testing.T) {
		fx, requestSender, collector := sent(t, true, failed)
		defer fx.close(t)
		require.ErrorIs(t, fx.objectSync.ApplyRequest(ctx, rq, requestSender), failed)
		assert.Empty(t, collector.peers)
	})
	t.Run("the peer is not asked for its heads in a space without reads", func(t *testing.T) {
		fx, requestSender, collector := sent(t, false, nil)
		defer fx.close(t)
		require.NoError(t, fx.objectSync.ApplyRequest(ctx, rq, requestSender))
		assert.Empty(t, collector.peers)
	})
	t.Run("an object whose collector cannot ask for heads is left as it is", func(t *testing.T) {
		fx := newFixtureWithReads(t)
		defer fx.close(t)
		requestSender := mock_syncdeps.NewMockRequestSender(fx.ctrl)
		objHandler := mock_syncdeps.NewMockObjectSyncHandler(fx.ctrl)
		collector := mock_syncdeps.NewMockResponseCollector(fx.ctrl)
		fx.objectManager.EXPECT().GetObject(context.Background(), "objectId").Return(syncGetter{objHandler}, nil)
		objHandler.EXPECT().ResponseCollector().Return(collector)
		requestSender.EXPECT().SendRequest(peerCtx, rq, collector).Return(nil)
		require.NoError(t, fx.objectSync.ApplyRequest(ctx, rq, requestSender))
	})
}

func TestObjectSync_SendStreamRequest_WriteGate(t *testing.T) {
	rq := synctree.NewRequest("peerId", "spaceId", "objectId", nil, nil, nil)
	// receiver counts the messages it takes from a response
	receiver := func(received *int) func(stream drpc.Stream) error {
		return func(stream drpc.Stream) error {
			for {
				err := stream.MsgRecv(&spacesyncproto.ObjectSyncMessage{}, nil)
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return err
				}
				*received++
			}
		}
	}
	t.Run("no gate", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.close(t)
		pr, _ := pullPeer(t, 3)
		fx.pool.EXPECT().GetOneOf(ctx, []string{"peerId"}).Return(pr, nil)
		var received int
		require.NoError(t, fx.SendStreamRequest(ctx, rq, receiver(&received)))
		assert.Equal(t, 3, received)
	})
	t.Run("an allowed peer is asked about before the request and for every message", func(t *testing.T) {
		fx := newGatedFixture(t)
		defer fx.close(t)
		pr, server := pullPeer(t, 3)
		fx.pool.EXPECT().GetOneOf(ctx, []string{"peerId"}).Return(pr, nil)
		// the context of the connection, not the caller's
		fx.writeGate.EXPECT().AllowPeerWrite(pr.Context(), "spaceId", syncdeps.WritePull).Return(true).Times(4)
		var received int
		require.NoError(t, fx.SendStreamRequest(ctx, rq, receiver(&received)))
		assert.Equal(t, 3, received)
		assert.Equal(t, int32(1), server.requests.Load())
	})
	t.Run("a refused peer gets no request", func(t *testing.T) {
		fx := newGatedFixture(t)
		defer fx.close(t)
		pr, server := pullPeer(t, 3)
		fx.pool.EXPECT().GetOneOf(ctx, []string{"peerId"}).Return(pr, nil)
		fx.writeGate.EXPECT().AllowPeerWrite(pr.Context(), "spaceId", syncdeps.WritePull).Return(false)
		var received int
		err := fx.SendStreamRequest(ctx, rq, receiver(&received))
		require.ErrorIs(t, err, syncdeps.ErrPeerWriteDenied)
		assert.Zero(t, received)
		assert.Zero(t, server.requests.Load())
	})
	t.Run("a peer refused in the middle of a response gives no more of it", func(t *testing.T) {
		fx := newGatedFixture(t)
		defer fx.close(t)
		pr, _ := pullPeer(t, 3)
		fx.pool.EXPECT().GetOneOf(ctx, []string{"peerId"}).Return(pr, nil)
		gomock.InOrder(
			fx.writeGate.EXPECT().AllowPeerWrite(pr.Context(), "spaceId", syncdeps.WritePull).Return(true).Times(2),
			fx.writeGate.EXPECT().AllowPeerWrite(pr.Context(), "spaceId", syncdeps.WritePull).Return(false),
		)
		var received int
		err := fx.SendStreamRequest(ctx, rq, receiver(&received))
		require.ErrorIs(t, err, syncdeps.ErrPeerWriteDenied)
		assert.Equal(t, 1, received)
	})
	t.Run("a response left unread gives its sub conn back", func(t *testing.T) {
		fx := newGatedFixture(t)
		defer fx.close(t)
		pr, _ := pullPeer(t, 100)
		// the one sub conn of the peer, so the request takes it
		conn, err := pr.AcquireDrpcConn(ctx)
		require.NoError(t, err)
		pr.ReleaseDrpcConn(ctx, conn)

		fx.pool.EXPECT().GetOneOf(ctx, []string{"peerId"}).Return(pr, nil)
		gomock.InOrder(
			fx.writeGate.EXPECT().AllowPeerWrite(pr.Context(), "spaceId", syncdeps.WritePull).Return(true).Times(2),
			fx.writeGate.EXPECT().AllowPeerWrite(pr.Context(), "spaceId", syncdeps.WritePull).Return(false),
		)
		var received int
		require.ErrorIs(t, fx.SendStreamRequest(ctx, rq, receiver(&received)), syncdeps.ErrPeerWriteDenied)

		again, err := pr.AcquireDrpcConn(ctx)
		require.NoError(t, err)
		assert.Same(t, conn, again)
	})
}

// pullServer answers every object sync request with a number of messages.
type pullServer struct {
	spacesyncproto.DRPCSpaceSyncUnimplementedServer
	messages int
	requests atomic.Int32
}

func (s *pullServer) ObjectSyncRequestStream(_ *spacesyncproto.ObjectSyncMessage, stream spacesyncproto.DRPCSpaceSync_ObjectSyncRequestStreamStream) error {
	s.requests.Add(1)
	for range s.messages {
		if err := stream.Send(&spacesyncproto.ObjectSyncMessage{ObjectId: "objectId"}); err != nil {
			return err
		}
	}
	return nil
}

// pullPeer returns the peer "peerId" and the server that answers its requests.
func pullPeer(t *testing.T, messages int) (pr peer.Peer, server *pullServer) {
	server = &pullServer{messages: messages}
	ts := rpctest.NewTestServer()
	require.NoError(t, spacesyncproto.DRPCRegisterSpaceSync(ts, server))
	local, remote := rpctest.MultiConnPair("peerId", "localId")
	pr, err := peer.NewPeer(local, rpctest.NewTestServer())
	require.NoError(t, err)
	remotePeer, err := peer.NewPeer(remote, ts)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = pr.Close()
		_ = remotePeer.Close()
	})
	return pr, server
}

type fixture struct {
	*objectSync
	objectManager *mock_objectmanager.MockObjectManager
	writeGate     *mock_syncdeps.MockWriteGate
	reads         *mock_syncdeps.MockPeerReads
	keyValue      *mock_kvinterfaces.MockKeyValueService
	pool          *mock_pool.MockService
	a             *app.App
	ctrl          *gomock.Controller
}

func newFixture(t *testing.T) *fixture {
	return newFixtureWithPullFilter(t, nil)
}

// newGatedFixture is a fixture with a write gate in the app.
func newGatedFixture(t *testing.T) *fixture {
	return newFixtureWith(t, nil, true)
}

// filteringTreeSyncer is a minimal TreeSyncer that also implements the
// optional treesyncer.PullFilter extension.
type filteringTreeSyncer struct {
	shouldPull func(ctx context.Context, objectId string, rootChange *treechangeproto.RawTreeChangeWithId, heads []string) bool
}

func (f *filteringTreeSyncer) Init(a *app.App) error           { return nil }
func (f *filteringTreeSyncer) Name() string                    { return treesyncer.CName }
func (f *filteringTreeSyncer) Run(ctx context.Context) error   { return nil }
func (f *filteringTreeSyncer) Close(ctx context.Context) error { return nil }
func (f *filteringTreeSyncer) StartSync()                      {}
func (f *filteringTreeSyncer) StopSync()                       {}
func (f *filteringTreeSyncer) ShouldSync(string) bool          { return true }
func (f *filteringTreeSyncer) SyncAll(ctx context.Context, p peer.Peer, existing, missing []string) error {
	return nil
}

func (f *filteringTreeSyncer) ShouldPull(ctx context.Context, objectId string, rootChange *treechangeproto.RawTreeChangeWithId, heads []string) bool {
	return f.shouldPull(ctx, objectId, rootChange, heads)
}

func newFixtureWithPullFilter(t *testing.T, shouldPull func(ctx context.Context, objectId string, rootChange *treechangeproto.RawTreeChangeWithId, heads []string) bool) *fixture {
	return newFixtureWith(t, shouldPull, false)
}

// newFixtureWithReads is a fixture with the reads of a space in the app.
func newFixtureWithReads(t *testing.T) *fixture {
	fx := &fixture{a: &app.App{}, ctrl: gomock.NewController(t)}
	fx.reads = mock_syncdeps.NewMockPeerReads(fx.ctrl)
	anymock.ExpectComp(fx.reads.EXPECT(), syncdeps.CNamePeerReads)
	fx.a.Register(fx.reads)
	return fx.start(t, nil)
}

func newFixtureWith(t *testing.T, shouldPull func(ctx context.Context, objectId string, rootChange *treechangeproto.RawTreeChangeWithId, heads []string) bool, gated bool) *fixture {
	fx := &fixture{
		a: &app.App{},
	}
	fx.ctrl = gomock.NewController(t)
	if gated {
		fx.writeGate = mock_syncdeps.NewMockWriteGate(fx.ctrl)
		anymock.ExpectComp(fx.writeGate.EXPECT(), syncdeps.CNameWriteGate)
		fx.a.Register(fx.writeGate)
	}
	return fx.start(t, shouldPull)
}

// start registers the components of the fixture besides those its app has, and starts the app.
func (fx *fixture) start(t *testing.T, shouldPull func(ctx context.Context, objectId string, rootChange *treechangeproto.RawTreeChangeWithId, heads []string) bool) *fixture {
	fx.objectManager = mock_objectmanager.NewMockObjectManager(fx.ctrl)
	fx.pool = mock_pool.NewMockService(fx.ctrl)
	fx.keyValue = mock_kvinterfaces.NewMockKeyValueService(fx.ctrl)
	anymock.ExpectComp(fx.objectManager.EXPECT(), treemanager.CName)
	anymock.ExpectComp(fx.pool.EXPECT(), pool.CName)
	anymock.ExpectComp(fx.keyValue.EXPECT(), kvinterfaces.CName)
	fx.objectSync = &objectSync{}
	spaceState := &spacestate.SpaceState{SpaceId: "spaceId"}
	fx.a.Register(fx.objectManager).
		Register(spaceState).
		Register(fx.pool).
		Register(fx.keyValue).
		Register(syncstatus.NewNoOpSyncStatus()).
		Register(fx.objectSync)
	if shouldPull != nil {
		fx.a.Register(&filteringTreeSyncer{shouldPull: shouldPull})
	}
	require.NoError(t, fx.a.Start(context.Background()))
	return fx
}

func (fx *fixture) close(t *testing.T) {
	err := fx.a.Close(context.Background())
	require.NoError(t, err)
	fx.ctrl.Finish()
}
