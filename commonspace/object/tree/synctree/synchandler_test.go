package synctree

import (
	"errors"
	"google.golang.org/protobuf/proto"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response/mock_response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps/mock_syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus/mock_syncstatus"
	"github.com/anyproto/any-sync/net/peer"
)

type testUpdater struct {
}

func (t testUpdater) UpdateQueueSize(size uint64, msgType int, add bool) {
}

func TestSyncHandler_HeadUpdate(t *testing.T) {
	t.Run("head update ok, everything added, we don't send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		rawCh := objecttree.StorageChange{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		heads := []string{rawCh.Id}
		changes := []*treechangeproto.RawTreeChangeWithId{rawCh.RawTreeChangeWithId()}
		treeHeadUpdate := &treechangeproto.TreeHeadUpdate{
			Changes:      changes,
			Heads:        heads,
			SnapshotPath: []string{rawCh.Id},
		}
		wrapped := treechangeproto.WrapHeadUpdate(treeHeadUpdate, rawCh.RawTreeChangeWithId())
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		headUpdate := &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		fx.syncStatus.EXPECT().HeadsReceive("peerId", "objectId", heads)
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{rawCh.Id})
		fx.tree.EXPECT().AddRawChangesFromPeer(ctx, "peerId", objecttree.RawChangesPayload{
			NewHeads:     heads,
			RawChanges:   changes,
			SnapshotPath: []string{rawCh.Id},
		}).Return(objecttree.AddResult{
			OldHeads: []string{"head"},
			Heads:    heads,
			Added:    []objecttree.StorageChange{rawCh},
			Mode:     objecttree.Append,
		}, nil)
		req, err := fx.syncHandler.HandleHeadUpdate(ctx, fx.syncStatus, headUpdate)
		require.NoError(t, err)
		require.Nil(t, req)
	})
	t.Run("head update different heads after add, we send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		rawCh := objecttree.StorageChange{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		heads := []string{rawCh.Id}
		changes := []*treechangeproto.RawTreeChangeWithId{rawCh.RawTreeChangeWithId()}
		treeHeadUpdate := &treechangeproto.TreeHeadUpdate{
			Changes:      changes,
			Heads:        heads,
			SnapshotPath: []string{rawCh.Id},
		}
		wrapped := treechangeproto.WrapHeadUpdate(treeHeadUpdate, rawCh.RawTreeChangeWithId())
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		headUpdate := &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		fx.syncStatus.EXPECT().HeadsReceive("peerId", "objectId", heads)
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{rawCh.Id})
		fx.tree.EXPECT().AddRawChangesFromPeer(ctx, "peerId", objecttree.RawChangesPayload{
			NewHeads:     heads,
			RawChanges:   changes,
			SnapshotPath: []string{rawCh.Id},
		}).Return(objecttree.AddResult{
			OldHeads: []string{"head"},
			Heads:    []string{"other"},
			Added:    []objecttree.StorageChange{rawCh},
			Mode:     objecttree.Append,
		}, nil)
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcd"),
		}
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		req, err := fx.syncHandler.HandleHeadUpdate(ctx, fx.syncStatus, headUpdate)
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
	})
	t.Run("head update no changes, same heads, we don't send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		rawCh := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		heads := []string{rawCh.Id}
		treeHeadUpdate := &treechangeproto.TreeHeadUpdate{
			Heads:        heads,
			SnapshotPath: []string{rawCh.Id},
		}
		wrapped := treechangeproto.WrapHeadUpdate(treeHeadUpdate, rawCh)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		headUpdate := &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{rawCh.Id})
		fx.syncStatus.EXPECT().HeadsReceive("peerId", "objectId", heads)
		fx.syncStatus.EXPECT().HeadsApply("peerId", "objectId", heads, true)
		req, err := fx.syncHandler.HandleHeadUpdate(ctx, fx.syncStatus, headUpdate)
		require.NoError(t, err)
		require.Nil(t, req)
	})
	t.Run("head update no changes, different heads, we send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		rawCh := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		heads := []string{rawCh.Id}
		treeHeadUpdate := &treechangeproto.TreeHeadUpdate{
			Heads:        heads,
			SnapshotPath: []string{rawCh.Id},
		}
		wrapped := treechangeproto.WrapHeadUpdate(treeHeadUpdate, rawCh)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		headUpdate := &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{"otherIds"})
		fx.tree.EXPECT().HasChanges(gomock.Any()).Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "objectId"})
		fx.tree.EXPECT().Id().Return("objectId")
		fx.syncStatus.EXPECT().HeadsReceive("peerId", "objectId", heads)
		fx.syncStatus.EXPECT().HeadsApply("peerId", "objectId", heads, false)
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcd"),
		}
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		req, err := fx.syncHandler.HandleHeadUpdate(ctx, fx.syncStatus, headUpdate)
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
	})
}

func TestSyncHandler_HeadUpdate_PushGate(t *testing.T) {
	const peerId, objectId, spaceId = "peerId", "objectId", "spaceId"
	rawCh := objecttree.StorageChange{RawChange: []byte("abcd"), Id: "chId"}
	theirHeads := []string{rawCh.Id}
	changes := []*treechangeproto.RawTreeChangeWithId{rawCh.RawTreeChangeWithId()}
	// gated returns a handler with a push gate that answers allow, and a head update of
	// the peer after which the tree has ourHeads
	gated := func(t *testing.T, allow bool, ourHeads []string) (*syncHandlerFixture, *objectmessages.HeadUpdate) {
		fx := newSyncHandlerFixture(t)
		gate := mock_syncdeps.NewMockPushGate(fx.ctrl)
		gate.EXPECT().AllowPush(peerId, spaceId).Return(allow)
		fx.syncHandler.refusals = refusals{gate: gate, spaceId: spaceId}
		wrapped := treechangeproto.WrapHeadUpdate(&treechangeproto.TreeHeadUpdate{
			Changes:      changes,
			Heads:        theirHeads,
			SnapshotPath: []string{rawCh.Id},
		}, rawCh.RawTreeChangeWithId())
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, theirHeads)
		fx.tree.EXPECT().Heads().AnyTimes().Return(ourHeads)
		fx.tree.EXPECT().AddRawChangesFromPeer(gomock.Any(), peerId, gomock.Any()).Return(objecttree.AddResult{
			Heads: ourHeads,
			Added: []objecttree.StorageChange{rawCh},
			Mode:  objecttree.Append,
		}, nil)
		return fx, &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta:  objectmessages.ObjectMeta{PeerId: peerId, ObjectId: objectId, SpaceId: spaceId},
		}
	}
	peerCtx := peer.CtxWithPeerId(ctx, peerId)

	t.Run("the peer would refuse what only this side has, and has nothing more: no request", func(t *testing.T) {
		fx, headUpdate := gated(t, false, []string{rawCh.Id, "local"})
		defer fx.finish()
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, headUpdate)
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	t.Run("the peer would refuse writes, and has a head this side lacks: it is asked", func(t *testing.T) {
		fx, headUpdate := gated(t, false, []string{"local"})
		defer fx.finish()
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: objectId})
		fx.tree.EXPECT().Id().Return(objectId)
		returnReq := &objectmessages.Request{Bytes: []byte("abcd")}
		fx.client.EXPECT().CreateFullSyncRequest(peerId, fx.tree).Return(returnReq, nil)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, headUpdate)
		require.NoError(t, err)
		assert.Equal(t, returnReq, req)
	})

	t.Run("the peer takes writes: it is asked, so that it asks back", func(t *testing.T) {
		fx, headUpdate := gated(t, true, []string{rawCh.Id, "local"})
		defer fx.finish()
		returnReq := &objectmessages.Request{Bytes: []byte("abcd")}
		fx.client.EXPECT().CreateFullSyncRequest(peerId, fx.tree).Return(returnReq, nil)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, headUpdate)
		require.NoError(t, err)
		assert.Equal(t, returnReq, req)
	})
}

func TestSyncHandler_HeadUpdate_PushGate_HeadsApply(t *testing.T) {
	const peerId, objectId, spaceId = "peerId", "objectId", "spaceId"
	one := []string{"their"}
	ahead := []string{"their", "local"}
	peerCtx := peer.CtxWithPeerId(ctx, peerId)
	cases := []struct {
		name       string
		gate       bool
		allow      bool
		theirHeads []string
		ourHeads   []string
		allAdded   bool
	}{
		{name: "a peer that refuses and a tree with more than its heads", gate: true, theirHeads: one, ourHeads: ahead},
		{name: "a peer that refuses and a tree at its heads", gate: true, theirHeads: one, ourHeads: one, allAdded: true},
		{name: "a peer that refuses and a tree at its heads in another order", gate: true, theirHeads: []string{"a", "b"}, ourHeads: []string{"b", "a"}, allAdded: true},
		{name: "a peer that takes writes", gate: true, allow: true, theirHeads: one, ourHeads: ahead, allAdded: true},
		{name: "no push gate", theirHeads: one, ourHeads: ahead, allAdded: true},
	}
	for _, tc := range cases {
		t.Run("a head update without changes, the tree has its heads: "+tc.name, func(t *testing.T) {
			fx := newSyncHandlerFixture(t)
			defer fx.finish()
			if tc.gate {
				gate := mock_syncdeps.NewMockPushGate(fx.ctrl)
				gate.EXPECT().AllowPush(peerId, spaceId).Return(tc.allow)
				fx.syncHandler.refusals = refusals{gate: gate, spaceId: spaceId}
			}
			root := &treechangeproto.RawTreeChangeWithId{RawChange: []byte("abcd"), Id: "root"}
			marshaled, err := treechangeproto.WrapHeadUpdate(&treechangeproto.TreeHeadUpdate{Heads: tc.theirHeads}, root).MarshalVT()
			require.NoError(t, err)
			fx.tree.EXPECT().Heads().AnyTimes().Return(tc.ourHeads)
			fx.tree.EXPECT().HasChanges(tc.theirHeads).AnyTimes().Return(true)
			fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, tc.theirHeads)
			fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, tc.theirHeads, tc.allAdded)

			req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, &objectmessages.HeadUpdate{
				Bytes: marshaled,
				Meta:  objectmessages.ObjectMeta{PeerId: peerId, ObjectId: objectId, SpaceId: spaceId},
			})
			require.NoError(t, err)
			assert.Nil(t, req)
		})
	}
}

func TestNewSyncHandler_Refusals(t *testing.T) {
	const peerId, treeId, spaceId = "peerId", "id", "spaceId"
	theirHeads := []string{"their"}
	ahead := []string{"their", "local"}
	root := &treechangeproto.RawTreeChangeWithId{RawChange: []byte("abcd"), Id: treeId}
	peerCtx := peer.CtxWithPeerId(ctx, peerId)
	for name, changes := range map[string][]*treechangeproto.RawTreeChangeWithId{
		"without changes":           nil,
		"with changes the tree has": {{RawChange: []byte("abcd"), Id: "their"}},
	} {
		t.Run("a head update "+name+" of a peer the tree refuses: the peer does not have all", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			objTree := newTestObjMock(mock_objecttree.NewMockObjectTree(ctrl))
			objTree.EXPECT().Id().AnyTimes().Return(treeId)
			objTree.EXPECT().Heads().AnyTimes().Return(ahead)
			objTree.EXPECT().HasChanges(theirHeads).AnyTimes().Return(true)
			gate := mock_syncdeps.NewMockPushGate(ctrl)
			gate.EXPECT().AllowPush(peerId, spaceId).AnyTimes().Return(false)
			status := mock_syncstatus.NewMockStatusUpdater(ctrl)
			tree := &syncTree{
				ObjectTree: objTree,
				syncStatus: status,
				refusals:   refusals{gate: gate, spaceId: spaceId},
			}
			handler := NewSyncHandler(tree, mock_synctree.NewMockSyncClient(ctrl), spaceId)
			marshaled, err := treechangeproto.WrapHeadUpdate(&treechangeproto.TreeHeadUpdate{Heads: theirHeads, Changes: changes}, root).MarshalVT()
			require.NoError(t, err)
			status.EXPECT().HeadsReceive(peerId, treeId, theirHeads)
			status.EXPECT().HeadsApply(peerId, treeId, gomock.Any(), false)

			req, err := handler.HandleHeadUpdate(peerCtx, status, &objectmessages.HeadUpdate{
				Bytes: marshaled,
				Meta:  objectmessages.ObjectMeta{PeerId: peerId, ObjectId: treeId, SpaceId: spaceId},
			})
			require.NoError(t, err)
			assert.Nil(t, req)
		})
	}
}

func TestSyncHandler_HandleStreamRequest(t *testing.T) {
	t.Cleanup(func() { createResponseProducer = response.NewResponseProducer })
	t.Run("heads are different, we send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"peerHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"root"},
		}
		rawCh := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		producer := mock_response.NewMockResponseProducer(fx.ctrl)
		createResponseProducer = func(spaceId string, tree objecttree.ObjectTree, theirHeads, theirSnapshotPath []string) (response.ResponseProducer, error) {
			return producer, nil
		}
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcde"),
		}
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().HasChanges("peerHead").Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId"})
		fx.tree.EXPECT().Id().Return("objectId")
		fx.tree.EXPECT().Storage().Return(storage)
		storage.EXPECT().Has(gomock.Any(), "peerHead").Return(false, nil)
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		resp := &response.Response{
			Heads:    heads,
			ObjectId: "objectId",
			Changes: []*treechangeproto.RawTreeChangeWithId{
				rawCh,
			},
		}
		producer.EXPECT().NewResponse(gomock.Any()).Times(2).Return(resp, nil)
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{}, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		callCount := 0
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			require.NotNil(t, resp)
			callCount++
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
		require.Equal(t, 2, callCount)
	})
	t.Run("heads are different, we have all their heads, we don't send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"peerHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"root"},
		}
		rawCh := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		producer := mock_response.NewMockResponseProducer(fx.ctrl)
		setResponseProducer(t, producer, heads, fullRequest.SnapshotPath)
		fx.tree.EXPECT().HasChanges("peerHead").Return(true)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		resp := &response.Response{
			Heads:    []string{"curHead"},
			ObjectId: "objectId",
			Changes:  []*treechangeproto.RawTreeChangeWithId{rawCh},
		}
		producer.EXPECT().NewResponse(gomock.Any()).Return(resp, nil)
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{}, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		var sent []*treechangeproto.TreeFullSyncResponse
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			sent = append(sent, decodeFullSyncResponse(t, resp))
			return nil
		})
		require.NoError(t, err)
		require.Nil(t, req)
		require.Len(t, sent, 1)
		assert.Equal(t, []string{"curHead"}, sent[0].Heads)
		require.Len(t, sent[0].Changes, 1)
		assert.Equal(t, "chId", sent[0].Changes[0].Id)
		assert.Equal(t, []byte("abcd"), sent[0].Changes[0].RawChange)
	})
	t.Run("heads are different, we store their heads below our root snapshot, we don't send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"inTreeHead", "belowRootHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"root"},
		}
		rawCh := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		producer := mock_response.NewMockResponseProducer(fx.ctrl)
		setResponseProducer(t, producer, heads, fullRequest.SnapshotPath)
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().HasChanges("inTreeHead").Return(true)
		fx.tree.EXPECT().HasChanges("belowRootHead").Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId"})
		fx.tree.EXPECT().Id().Return("objectId")
		fx.tree.EXPECT().Storage().Return(storage)
		storage.EXPECT().Has(gomock.Any(), "belowRootHead").Return(true, nil)
		storage.EXPECT().Get(gomock.Any(), "belowRootHead").Return(objecttree.StorageChange{OrderId: "1"}, nil)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		resp := &response.Response{
			Heads:    []string{"curHead"},
			ObjectId: "objectId",
			Changes:  []*treechangeproto.RawTreeChangeWithId{rawCh},
		}
		producer.EXPECT().NewResponse(gomock.Any()).Return(resp, nil)
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{}, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		callCount := 0
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			require.NotNil(t, resp)
			callCount++
			return nil
		})
		require.NoError(t, err)
		require.Nil(t, req)
		require.Equal(t, 1, callCount)
	})
	t.Run("heads are different, one head below our root snapshot and one unknown, we send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"storedEdit", "unknownEdit"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"root"},
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		producer := mock_response.NewMockResponseProducer(fx.ctrl)
		setResponseProducer(t, producer, heads, fullRequest.SnapshotPath)
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcde"),
		}
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().HasChanges("storedEdit").Return(false)
		fx.tree.EXPECT().HasChanges("unknownEdit").Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId"}).AnyTimes()
		fx.tree.EXPECT().Id().Return("objectId").AnyTimes()
		fx.tree.EXPECT().Storage().Return(storage).AnyTimes()
		storage.EXPECT().Has(gomock.Any(), "storedEdit").Return(true, nil)
		storage.EXPECT().Get(gomock.Any(), "storedEdit").Return(objecttree.StorageChange{OrderId: "1"}, nil)
		storage.EXPECT().Has(gomock.Any(), "unknownEdit").Return(false, nil)
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{}, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
	})
	t.Run("heads are different, storage lookup fails, we send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"peerHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"root"},
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		producer := mock_response.NewMockResponseProducer(fx.ctrl)
		setResponseProducer(t, producer, heads, fullRequest.SnapshotPath)
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcde"),
		}
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().HasChanges("peerHead").Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshotId"})
		fx.tree.EXPECT().Id().Return("objectId")
		fx.tree.EXPECT().Storage().Return(storage)
		storage.EXPECT().Has(gomock.Any(), "peerHead").Return(false, errors.New("storage failed"))
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{}, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
	})
	t.Run("heads are different, tree loaded from its root, their head only in storage, we send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"storedHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"objectId"},
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		producer := mock_response.NewMockResponseProducer(fx.ctrl)
		setResponseProducer(t, producer, heads, fullRequest.SnapshotPath)
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcde"),
		}
		// the store holds storedHead, but without its parent, so it is not attached
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().HasChanges("storedHead").Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "objectId"})
		fx.tree.EXPECT().Id().Return("objectId")
		fx.tree.EXPECT().Storage().Return(storage).AnyTimes()
		storage.EXPECT().Has(gomock.Any(), "storedHead").Return(true, nil).AnyTimes()
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{}, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
	})
	t.Run("heads partly different, they have a head we lack, we send our head and request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"headA", "headC"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"objectId"},
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		producer := mock_response.NewMockResponseProducer(fx.ctrl)
		setResponseProducer(t, producer, heads, fullRequest.SnapshotPath)
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcde"),
		}
		fx.tree.EXPECT().HasChanges("headA").Return(true).AnyTimes()
		fx.tree.EXPECT().HasChanges("headC").Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "objectId"})
		fx.tree.EXPECT().Id().Return("objectId")
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		fx.tree.EXPECT().Heads().Return([]string{"headA", "headB"})
		rawB := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("changeB"),
			Id:        "headB",
		}
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{
			Heads:    []string{"headA", "headB"},
			ObjectId: "objectId",
			Changes:  []*treechangeproto.RawTreeChangeWithId{rawB},
		}, nil)
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{}, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		var sent []*treechangeproto.TreeFullSyncResponse
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			sent = append(sent, decodeFullSyncResponse(t, resp))
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
		require.Len(t, sent, 1)
		assert.Equal(t, []string{"headA", "headB"}, sent[0].Heads)
		require.Len(t, sent[0].Changes, 1)
		assert.Equal(t, "headB", sent[0].Changes[0].Id)
		assert.Equal(t, []byte("changeB"), sent[0].Changes[0].RawChange)
	})
	t.Run("request has no heads = peer doesn't have tree, we don't send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"peerHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{}
		rawCh := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		producer := mock_response.NewMockResponseProducer(fx.ctrl)
		createResponseProducer = func(spaceId string, tree objecttree.ObjectTree, theirHeads, theirSnapshotPath []string) (response.ResponseProducer, error) {
			return producer, nil
		}
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		resp := &response.Response{
			Heads:    heads,
			ObjectId: "objectId",
			Changes: []*treechangeproto.RawTreeChangeWithId{
				rawCh,
			},
		}
		producer.EXPECT().NewResponse(gomock.Any()).Times(2).Return(resp, nil)
		producer.EXPECT().NewResponse(gomock.Any()).Return(&response.Response{}, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		callCount := 0
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			require.NotNil(t, resp)
			callCount++
			return nil
		})
		require.NoError(t, err)
		require.Nil(t, req)
		require.Equal(t, 2, callCount)
	})
	t.Run("they have our heads and more, we send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"peerHead", "curHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads: heads,
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		forbidResponseProducer(t)
		root := &treechangeproto.RawTreeChangeWithId{Id: "objectId", RawChange: []byte("root")}
		fx.tree.EXPECT().HasChanges(gomock.InAnyOrder(heads)).Return(false)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		fx.tree.EXPECT().SnapshotPath().Return([]string{"root"}, nil)
		fx.tree.EXPECT().Header().Return(root)
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcde"),
		}
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		callCount := 0
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			require.NotNil(t, resp)
			callCount++
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
		require.Equal(t, 1, callCount)
	})
	t.Run("they have our heads and a head in our tree, we don't send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"treeHead", "curHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"root"},
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		forbidResponseProducer(t)
		root := &treechangeproto.RawTreeChangeWithId{Id: "objectId", RawChange: []byte("root")}
		fx.tree.EXPECT().HasChanges(gomock.InAnyOrder(heads)).Return(true)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		fx.tree.EXPECT().SnapshotPath().Return([]string{"root"}, nil)
		fx.tree.EXPECT().Header().Return(root)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		var sent []*treechangeproto.TreeFullSyncResponse
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			sent = append(sent, decodeFullSyncResponse(t, resp))
			return nil
		})
		require.NoError(t, err)
		require.Nil(t, req)
		require.Len(t, sent, 1)
		assert.Equal(t, []string{"curHead"}, sent[0].Heads)
		assert.Equal(t, []string{"root"}, sent[0].SnapshotPath)
		assert.Empty(t, sent[0].Changes)
	})
	t.Run("they have our heads and a head only in our storage, we send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"storedHead", "curHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads:        heads,
			SnapshotPath: []string{"root"},
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		forbidResponseProducer(t)
		root := &treechangeproto.RawTreeChangeWithId{Id: "objectId", RawChange: []byte("root")}
		// no Storage() expectation: a stored head may be an orphan whose parent we lack
		fx.tree.EXPECT().HasChanges(gomock.InAnyOrder(heads)).Return(false)
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		fx.tree.EXPECT().SnapshotPath().Return([]string{"root"}, nil)
		fx.tree.EXPECT().Header().Return(root)
		returnReq := &objectmessages.Request{
			Bytes: []byte("abcde"),
		}
		fx.client.EXPECT().CreateFullSyncRequest("peerId", fx.tree).Return(returnReq, nil)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, returnReq, req)
	})
	t.Run("we have exactly same heads, we don't send request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"curHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads: heads,
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		forbidResponseProducer(t)
		root := &treechangeproto.RawTreeChangeWithId{Id: "objectId", RawChange: []byte("root")}
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		fx.tree.EXPECT().SnapshotPath().Return([]string{"root"}, nil)
		fx.tree.EXPECT().Header().Return(root)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		var sent []*treechangeproto.TreeFullSyncResponse
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			sent = append(sent, decodeFullSyncResponse(t, resp))
			return nil
		})
		require.NoError(t, err)
		require.Nil(t, req)
		require.Len(t, sent, 1)
		assert.Equal(t, heads, sent[0].Heads)
		assert.Equal(t, []string{"root"}, sent[0].SnapshotPath)
		assert.Empty(t, sent[0].Changes)
	})
	t.Run("same heads returns error when SnapshotPath fails", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		heads := []string{"curHead"}
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Heads: heads,
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		forbidResponseProducer(t)
		snapErr := errors.New("snapshot path failed")
		fx.tree.EXPECT().Heads().Return([]string{"curHead"})
		fx.tree.EXPECT().SnapshotPath().Return(nil, snapErr)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			require.Fail(t, "send must not be called on SnapshotPath error")
			return nil
		})
		require.ErrorIs(t, err, snapErr)
		assert.Nil(t, req)
	})
}

func forbidResponseProducer(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { createResponseProducer = response.NewResponseProducer })
	createResponseProducer = func(spaceId string, tree objecttree.ObjectTree, theirHeads, theirSnapshotPath []string) (response.ResponseProducer, error) {
		require.Fail(t, "createResponseProducer must not be called when heads match or are a subset")
		return nil, nil
	}
}

// setResponseProducer makes the handler use producer and checks that it is built
// for the requester's heads and snapshot path.
func setResponseProducer(t *testing.T, producer response.ResponseProducer, wantHeads, wantSnapshotPath []string) {
	createResponseProducer = func(spaceId string, tree objecttree.ObjectTree, theirHeads, theirSnapshotPath []string) (response.ResponseProducer, error) {
		assert.Equal(t, wantHeads, theirHeads)
		assert.Equal(t, wantSnapshotPath, theirSnapshotPath)
		return producer, nil
	}
}

func decodeFullSyncResponse(t *testing.T, resp proto.Message) *treechangeproto.TreeFullSyncResponse {
	t.Helper()
	msg, ok := resp.(*spacesyncproto.ObjectSyncMessage)
	require.True(t, ok)
	treeMsg := &treechangeproto.TreeSyncMessage{}
	require.NoError(t, treeMsg.UnmarshalVT(msg.Payload))
	fullResp := treeMsg.GetContent().GetFullSyncResponse()
	require.NotNil(t, fullResp)
	return fullResp
}

func TestSyncHandler_HandleStreamRequest_Probe(t *testing.T) {
	t.Run("probe request, we send root and heads without changes, no request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		fullRequest := &treechangeproto.TreeFullSyncRequest{
			Probe: true,
		}
		wrapped := treechangeproto.WrapFullRequest(fullRequest, nil)
		marshaled, err := wrapped.MarshalVT()
		require.NoError(t, err)
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		root := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("rootChange"),
			Id:        "objectId",
		}
		fx.tree.EXPECT().Heads().AnyTimes().Return([]string{"curHead"})
		fx.tree.EXPECT().SnapshotPath().Return([]string{"objectId"}, nil)
		fx.tree.EXPECT().Header().Return(root)
		ctx = peer.CtxWithPeerId(ctx, "peerId")
		callCount := 0
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testUpdater{}, func(resp proto.Message) error {
			callCount++
			msg, ok := resp.(*spacesyncproto.ObjectSyncMessage)
			require.True(t, ok)
			treeMsg := &treechangeproto.TreeSyncMessage{}
			require.NoError(t, treeMsg.UnmarshalVT(msg.Payload))
			fullResp := treeMsg.GetContent().GetFullSyncResponse()
			require.NotNil(t, fullResp)
			require.Equal(t, []string{"curHead"}, fullResp.Heads)
			require.Empty(t, fullResp.Changes)
			require.Equal(t, root.Id, treeMsg.RootChange.Id)
			require.Equal(t, root.RawChange, treeMsg.RootChange.RawChange)
			return nil
		})
		require.NoError(t, err)
		require.Nil(t, req)
		require.Equal(t, 1, callCount)
	})
}

func TestNewProbeRequest(t *testing.T) {
	req := NewProbeRequest("peerId", "spaceId", "objectId")
	protoMsg, err := req.Proto()
	require.NoError(t, err)
	msg, ok := protoMsg.(*spacesyncproto.ObjectSyncMessage)
	require.True(t, ok)
	treeMsg := &treechangeproto.TreeSyncMessage{}
	require.NoError(t, treeMsg.UnmarshalVT(msg.Payload))
	fullReq := treeMsg.GetContent().GetFullSyncRequest()
	require.NotNil(t, fullReq)
	require.True(t, fullReq.Probe)
	require.Empty(t, fullReq.Heads)
	require.Empty(t, fullReq.Changes)
}

func TestSyncHandler_HandleResponse(t *testing.T) {
	t.Run("handle response with changes", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.finish()
		rawCh := &treechangeproto.RawTreeChangeWithId{
			RawChange: []byte("abcd"),
			Id:        "chId",
		}
		resp := &response.Response{
			Heads: []string{"abcd"},
			Changes: []*treechangeproto.RawTreeChangeWithId{
				rawCh,
			},
		}
		payload := objecttree.RawChangesPayload{
			NewHeads:   resp.Heads,
			RawChanges: resp.Changes,
		}
		fx.tree.EXPECT().AddRawChangesFromPeer(ctx, "peerId", payload).Return(objecttree.AddResult{}, nil)
		err := fx.syncHandler.HandleResponse(ctx, "peerId", "objectId", resp)
		require.NoError(t, err)
	})
}

func TestSyncHandler_PeerReads(t *testing.T) {
	const peerId, objectId, spaceId = "peerId", "objectId", "spaceId"
	rawCh := objecttree.StorageChange{RawChange: []byte("abcd"), Id: "chId"}
	theirHeads := []string{rawCh.Id}
	ahead := []string{rawCh.Id, "local"}
	changes := []*treechangeproto.RawTreeChangeWithId{rawCh.RawTreeChangeWithId()}
	peerCtx := peer.CtxWithPeerId(ctx, peerId)
	// noted returns a handler of a tree at ourHeads, with a push gate that answers allow
	// and the reads of the space
	noted := func(t *testing.T, allow bool, ourHeads []string) (*syncHandlerFixture, *mock_syncdeps.MockPeerReads) {
		fx := newSyncHandlerFixture(t)
		gate := mock_syncdeps.NewMockPushGate(fx.ctrl)
		gate.EXPECT().AllowPush(peerId, spaceId).AnyTimes().Return(allow)
		reads := mock_syncdeps.NewMockPeerReads(fx.ctrl)
		fx.syncHandler.refusals = refusals{gate: gate, reads: reads, spaceId: spaceId}
		fx.tree.EXPECT().Heads().AnyTimes().Return(ourHeads)
		fx.tree.EXPECT().Id().AnyTimes().Return(objectId)
		return fx, reads
	}
	// headUpdate returns a head update of the peer at theirHeads, with changes or without
	headUpdate := func(t *testing.T, fx *syncHandlerFixture, withChanges bool) *objectmessages.HeadUpdate {
		update := &treechangeproto.TreeHeadUpdate{Heads: theirHeads, SnapshotPath: []string{rawCh.Id}}
		if withChanges {
			update.Changes = changes
		}
		marshaled, err := treechangeproto.WrapHeadUpdate(update, rawCh.RawTreeChangeWithId()).MarshalVT()
		require.NoError(t, err)
		fx.syncStatus.EXPECT().HeadsReceive(peerId, objectId, theirHeads)
		return &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta:  objectmessages.ObjectMeta{PeerId: peerId, ObjectId: objectId, SpaceId: spaceId},
		}
	}
	added := func(fx *syncHandlerFixture, ourHeads []string) {
		fx.tree.EXPECT().AddRawChangesFromPeer(gomock.Any(), peerId, gomock.Any()).Return(objecttree.AddResult{
			Heads: ourHeads,
			Added: []objecttree.StorageChange{rawCh},
			Mode:  objecttree.Append,
		}, nil)
	}

	t.Run("a head update without changes: the heads of a peer that refuses are noted when the tree is ahead", func(t *testing.T) {
		fx, reads := noted(t, false, ahead)
		defer fx.finish()
		update := headUpdate(t, fx, false)
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, theirHeads, false)
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	for name, allow := range map[string]bool{"refuses": false, "allows": true} {
		t.Run("a head update without changes: the push gate is asked once about a peer it "+name, func(t *testing.T) {
			fx := newSyncHandlerFixture(t)
			defer fx.finish()
			gate := mock_syncdeps.NewMockPushGate(fx.ctrl)
			gate.EXPECT().AllowPush(peerId, spaceId).Times(1).Return(allow)
			reads := mock_syncdeps.NewMockPeerReads(fx.ctrl)
			fx.syncHandler.refusals = refusals{gate: gate, reads: reads, spaceId: spaceId}
			fx.tree.EXPECT().Heads().AnyTimes().Return(ahead)
			fx.tree.EXPECT().Id().AnyTimes().Return(objectId)
			update := headUpdate(t, fx, false)
			fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
			fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, theirHeads, allow)
			if !allow {
				reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)
			}

			_, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
			require.NoError(t, err)
		})
	}

	t.Run("a head update without changes: a tree at the heads of the peer is noted only while head sync waits for it", func(t *testing.T) {
		fx, reads := noted(t, false, theirHeads)
		defer fx.finish()
		update := headUpdate(t, fx, false)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, theirHeads, true)
		reads.EXPECT().ReadStarted(peerId, objectId).Return("")

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)

		update = headUpdate(t, fx, false)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, theirHeads, true)
		reads.EXPECT().ReadStarted(peerId, objectId).Return("mark")
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		req, err = fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	t.Run("a head update without changes: nothing is noted of a peer that takes writes", func(t *testing.T) {
		fx, _ := noted(t, true, ahead)
		defer fx.finish()
		update := headUpdate(t, fx, false)
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, theirHeads, true)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	t.Run("a head update with changes: the heads of a peer that refuses are noted when the tree is ahead after it", func(t *testing.T) {
		fx, reads := noted(t, false, ahead)
		defer fx.finish()
		update := headUpdate(t, fx, true)
		added(fx, ahead)
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	t.Run("a head update with changes the tree has: the heads of a peer that refuses are noted when the tree is ahead", func(t *testing.T) {
		fx, reads := noted(t, false, ahead)
		defer fx.finish()
		update := headUpdate(t, fx, true)
		fx.tree.EXPECT().AddRawChangesFromPeer(gomock.Any(), peerId, gomock.Any()).Return(objecttree.AddResult{
			OldHeads: theirHeads,
			Heads:    theirHeads,
			Mode:     objecttree.Nothing,
		}, nil)
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	t.Run("a head update with changes: a tree at the heads of the peer after it is noted only while head sync waits for it", func(t *testing.T) {
		fx, reads := noted(t, false, theirHeads)
		defer fx.finish()
		update := headUpdate(t, fx, true)
		added(fx, theirHeads)
		reads.EXPECT().ReadStarted(peerId, objectId).Return("")

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)

		update = headUpdate(t, fx, true)
		added(fx, theirHeads)
		reads.EXPECT().ReadStarted(peerId, objectId).Return("mark")
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		req, err = fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)
	})

	t.Run("a head update with changes: nothing is noted while the peer has a head the tree lacks", func(t *testing.T) {
		fx, _ := noted(t, false, []string{"local"})
		defer fx.finish()
		update := headUpdate(t, fx, true)
		added(fx, []string{"local"})
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: objectId})
		returnReq := &objectmessages.Request{Bytes: []byte("abcd")}
		fx.client.EXPECT().CreateFullSyncRequest(peerId, fx.tree).Return(returnReq, nil)

		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Equal(t, returnReq, req)
	})

	t.Run("a response with changes: the heads of a peer that refuses are noted when the tree has them", func(t *testing.T) {
		fx, reads := noted(t, false, ahead)
		defer fx.finish()
		added(fx, ahead)
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads, Changes: changes}))
	})

	t.Run("a response with changes: nothing is noted before the last part of it", func(t *testing.T) {
		fx, _ := noted(t, false, []string{"local"})
		defer fx.finish()
		added(fx, []string{"local"})
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(false)
		// the tree is loaded from its root: nothing lies below it
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: objectId})

		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads, Changes: changes}))
	})

	t.Run("a response with changes that the tree refuses: nothing is noted", func(t *testing.T) {
		fx, _ := noted(t, false, ahead)
		defer fx.finish()
		refused := errors.New("refused")
		fx.tree.EXPECT().AddRawChangesFromPeer(gomock.Any(), peerId, gomock.Any()).Return(objecttree.AddResult{}, refused)

		err := fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads, Changes: changes})
		require.ErrorIs(t, err, refused)
	})

	t.Run("a response without changes: the heads of a peer that refuses are noted when the tree has them", func(t *testing.T) {
		fx, reads := noted(t, false, ahead)
		defer fx.finish()
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads}))
	})

	t.Run("a response without changes: heads below the snapshot of the tree are looked up in its storage", func(t *testing.T) {
		fx, reads := noted(t, false, ahead)
		defer fx.finish()
		storage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: "snapshot"})
		fx.tree.EXPECT().Storage().Return(storage)
		storage.EXPECT().Has(gomock.Any(), rawCh.Id).Return(true, nil)
		storage.EXPECT().Get(gomock.Any(), rawCh.Id).Return(objecttree.StorageChange{OrderId: "1"}, nil)
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads}))
	})

	t.Run("a response without changes: nothing is noted of heads the tree lacks, of no heads, of a tree at the heads that nobody waits for", func(t *testing.T) {
		fx, reads := noted(t, false, ahead)
		defer fx.finish()
		fx.tree.EXPECT().HasChanges("other").Return(false)
		fx.tree.EXPECT().Root().Return(&objecttree.Change{Id: objectId})
		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: []string{"other"}}))
		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{}))

		fx.tree.EXPECT().HasChanges(ahead[0]).Return(true)
		fx.tree.EXPECT().HasChanges(ahead[1]).Return(true)
		reads.EXPECT().ReadStarted(peerId, objectId).Return("")
		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: ahead}))
	})

	t.Run("a response without changes: a tree at the heads of the peer is noted while head sync waits for it", func(t *testing.T) {
		fx, reads := noted(t, false, theirHeads)
		defer fx.finish()
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		reads.EXPECT().ReadStarted(peerId, objectId).Return("mark")
		reads.EXPECT().PeerHeads(peerId, objectId, theirHeads)

		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads}))
	})

	t.Run("the collector of the responses asks a peer for its heads of the tree only", func(t *testing.T) {
		fx, _ := noted(t, false, ahead)
		defer fx.finish()
		asker, ok := fx.syncHandler.ResponseCollector().(syncdeps.PeerHeadsAsker)
		require.True(t, ok)
		req := asker.HeadsRequest(peerId)
		assert.Equal(t, peerId, req.PeerId())
		assert.Equal(t, objectId, req.ObjectId())
		msg, err := req.Proto()
		require.NoError(t, err)
		syncMsg := msg.(*spacesyncproto.ObjectSyncMessage)
		assert.Equal(t, spaceId, syncMsg.SpaceId)
		treeMsg := &treechangeproto.TreeSyncMessage{}
		require.NoError(t, treeMsg.UnmarshalVT(syncMsg.Payload))
		fullReq := treeMsg.GetContent().GetFullSyncRequest()
		require.NotNil(t, fullReq)
		assert.True(t, fullReq.Probe)
		assert.Empty(t, fullReq.Heads)
	})

	t.Run("a response of a peer that takes writes: nothing is noted, and the tree is left alone without changes", func(t *testing.T) {
		fx, _ := noted(t, true, ahead)
		defer fx.finish()
		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads}))

		added(fx, ahead)
		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads, Changes: changes}))
	})

	t.Run("a handler without reads notes nothing", func(t *testing.T) {
		fx, _ := noted(t, false, ahead)
		defer fx.finish()
		fx.syncHandler.refusals.reads = nil
		update := headUpdate(t, fx, true)
		added(fx, ahead)
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		req, err := fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)

		update = headUpdate(t, fx, false)
		fx.tree.EXPECT().HasChanges(rawCh.Id).Return(true)
		fx.syncStatus.EXPECT().HeadsApply(peerId, objectId, theirHeads, false)
		req, err = fx.syncHandler.HandleHeadUpdate(peerCtx, fx.syncStatus, update)
		require.NoError(t, err)
		assert.Nil(t, req)

		require.NoError(t, fx.syncHandler.HandleResponse(ctx, peerId, objectId, &response.Response{Heads: theirHeads}))
	})
}

type syncHandlerFixture struct {
	ctrl        *gomock.Controller
	tree        *testSyncTreeMock
	client      *mock_synctree.MockSyncClient
	syncStatus  *mock_syncstatus.MockStatusUpdater
	syncHandler *syncHandler
}

type testSyncTreeMock struct {
	*mock_synctree.MockSyncTree
}

func newTestSyncTreeMock(obj *mock_synctree.MockSyncTree) *testSyncTreeMock {
	return &testSyncTreeMock{obj}
}

func (t *testSyncTreeMock) Lock() {
}

func (t *testSyncTreeMock) Unlock() {
}

func newSyncHandlerFixture(t *testing.T) *syncHandlerFixture {
	ctrl := gomock.NewController(t)
	tree := newTestSyncTreeMock(mock_synctree.NewMockSyncTree(ctrl))
	client := mock_synctree.NewMockSyncClient(ctrl)
	syncStatus := mock_syncstatus.NewMockStatusUpdater(ctrl)
	syncHandler := &syncHandler{
		tree:       tree,
		syncClient: client,
		spaceId:    "spaceId",
	}
	return &syncHandlerFixture{
		ctrl:        ctrl,
		tree:        tree,
		client:      client,
		syncStatus:  syncStatus,
		syncHandler: syncHandler,
	}
}

func (fx *syncHandlerFixture) finish() {
	fx.ctrl.Finish()
}
