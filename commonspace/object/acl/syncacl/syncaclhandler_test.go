package syncacl

import (
	"google.golang.org/protobuf/proto"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/listtest"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/mock_list"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl/mock_syncacl"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl/response"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/syncstatus/mock_syncstatus"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
)

type testQueueUpdater struct {
}

func (t testQueueUpdater) UpdateQueueSize(size uint64, msgType int, add bool) {
}

func TestSyncAclHandler_HandleHeadUpdate(t *testing.T) {
	ctx = peer.CtxWithPeerId(ctx, "peerId")
	t.Run("handle head update, can't add records, request returned", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.stop()
		chWithId := &consensusproto.RawRecordWithId{}
		headUpdate := &consensusproto.LogHeadUpdate{
			Head:    "h1",
			Records: []*consensusproto.RawRecordWithId{chWithId},
		}
		logMessage := consensusproto.WrapHeadUpdate(headUpdate, chWithId)
		marshaled, err := logMessage.MarshalVT()
		require.NoError(t, err)
		objectHeadUpdate := &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		retReq := &objectmessages.Request{
			Bytes: []byte("bytes"),
		}
		fx.statusUpdater.EXPECT().HeadsReceive("peerId", "objectId", []string{"h1"})
		fx.aclMock.EXPECT().AddRawRecords([]*consensusproto.RawRecordWithId{chWithId}).Return(list.ErrIncorrectRecordSequence)
		fx.syncClientMock.EXPECT().CreateFullSyncRequest("peerId", fx.aclMock).Return(retReq)
		req, err := fx.syncHandler.HandleHeadUpdate(ctx, fx.statusUpdater, objectHeadUpdate)
		require.NoError(t, err)
		require.Equal(t, retReq, req)
	})
	t.Run("handle head update, records added, no request returned", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.stop()
		chWithId := &consensusproto.RawRecordWithId{}
		headUpdate := &consensusproto.LogHeadUpdate{
			Head:    "h1",
			Records: []*consensusproto.RawRecordWithId{chWithId},
		}
		logMessage := consensusproto.WrapHeadUpdate(headUpdate, chWithId)
		marshaled, err := logMessage.MarshalVT()
		require.NoError(t, err)
		objectHeadUpdate := &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		fx.statusUpdater.EXPECT().HeadsReceive("peerId", "objectId", []string{"h1"})
		fx.aclMock.EXPECT().AddRawRecords([]*consensusproto.RawRecordWithId{chWithId}).Return(nil)
		req, err := fx.syncHandler.HandleHeadUpdate(ctx, fx.statusUpdater, objectHeadUpdate)
		require.NoError(t, err)
		require.Nil(t, req)
	})
	t.Run("handle head update, no records, request returned", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.stop()
		chWithId := &consensusproto.RawRecordWithId{}
		headUpdate := &consensusproto.LogHeadUpdate{
			Head: "h1",
		}
		logMessage := consensusproto.WrapHeadUpdate(headUpdate, chWithId)
		marshaled, err := logMessage.MarshalVT()
		require.NoError(t, err)
		objectHeadUpdate := &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		retReq := &objectmessages.Request{
			Bytes: []byte("bytes"),
		}
		fx.statusUpdater.EXPECT().HeadsReceive("peerId", "objectId", []string{"h1"})
		fx.aclMock.EXPECT().HasHead("h1").Return(false)
		fx.syncClientMock.EXPECT().CreateFullSyncRequest("peerId", fx.aclMock).Return(retReq)
		req, err := fx.syncHandler.HandleHeadUpdate(ctx, fx.statusUpdater, objectHeadUpdate)
		require.NoError(t, err)
		require.Equal(t, retReq, req)
	})
	t.Run("handle head update, no records, same heads", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.stop()
		chWithId := &consensusproto.RawRecordWithId{}
		headUpdate := &consensusproto.LogHeadUpdate{
			Head: "h1",
		}
		logMessage := consensusproto.WrapHeadUpdate(headUpdate, chWithId)
		marshaled, err := logMessage.MarshalVT()
		require.NoError(t, err)
		objectHeadUpdate := &objectmessages.HeadUpdate{
			Bytes: marshaled,
			Meta: objectmessages.ObjectMeta{
				PeerId:   "peerId",
				ObjectId: "objectId",
				SpaceId:  "spaceId",
			},
		}
		fx.statusUpdater.EXPECT().HeadsReceive("peerId", "objectId", []string{"h1"})
		fx.aclMock.EXPECT().HasHead("h1").Return(true)
		req, err := fx.syncHandler.HandleHeadUpdate(ctx, fx.statusUpdater, objectHeadUpdate)
		require.NoError(t, err)
		require.Nil(t, req)
	})
}

func TestSyncAclHandler_HandleStreamRequest(t *testing.T) {
	t.Run("handle full sync request, no head exists, return request", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.stop()
		chWithId := &consensusproto.RawRecordWithId{}
		fullRequest := &consensusproto.LogFullSyncRequest{
			Head:    "h1",
			Records: []*consensusproto.RawRecordWithId{chWithId},
		}
		logMessage := consensusproto.WrapFullRequest(fullRequest, chWithId)
		marshaled, err := logMessage.MarshalVT()
		require.NoError(t, err)
		returnReq := &objectmessages.Request{Bytes: []byte("bytes")}
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		fx.aclMock.EXPECT().HasHead("h1").Return(false)
		fx.syncClientMock.EXPECT().CreateFullSyncRequest("peerId", fx.aclMock).DoAndReturn(func(string, list.AclList) *objectmessages.Request {
			if fx.aclMock.TryLock() {
				fx.aclMock.Unlock()
				assert.Fail(t, "the counter-request is built without the acl lock")
			}
			return returnReq
		})
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testQueueUpdater{}, func(resp proto.Message) error {
			return nil
		})
		require.Equal(t, ErrUnknownHead, err)
		require.Equal(t, returnReq, req)
	})
	t.Run("handle full sync request, head exists, return response", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.stop()
		chWithId := &consensusproto.RawRecordWithId{}
		fullRequest := &consensusproto.LogFullSyncRequest{
			Head:    "h1",
			Records: []*consensusproto.RawRecordWithId{chWithId},
		}
		logMessage := consensusproto.WrapFullRequest(fullRequest, chWithId)
		marshaled, err := logMessage.MarshalVT()
		require.NoError(t, err)
		returnResp := &response.Response{Head: "h2"}
		request := objectmessages.NewByteRequest("peerId", "spaceId", "objectId", marshaled)
		fx.aclMock.EXPECT().HasHead("h1").Return(true)
		fx.syncClientMock.EXPECT().CreateFullSyncResponse(fx.aclMock, "h1").Return(returnResp, nil)
		sendCalled := false
		req, err := fx.syncHandler.HandleStreamRequest(ctx, request, testQueueUpdater{}, func(resp proto.Message) error {
			require.NotNil(t, resp)
			sendCalled = true
			return nil
		})
		require.NoError(t, err)
		require.Nil(t, req)
		require.True(t, sendCalled)
	})
}

func TestSyncAclHandler_HandleResponse(t *testing.T) {
	t.Run("handle response, no changes, return nil", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.stop()
		resp := &response.Response{}
		err := fx.syncHandler.HandleResponse(ctx, "peerId", "objectId", resp)
		require.NoError(t, err)
	})
	t.Run("handle response, changes, add records", func(t *testing.T) {
		fx := newSyncHandlerFixture(t)
		defer fx.stop()
		chWithId := &consensusproto.RawRecordWithId{}
		resp := &response.Response{
			Records: []*consensusproto.RawRecordWithId{chWithId},
		}
		fx.aclMock.EXPECT().AddRawRecords([]*consensusproto.RawRecordWithId{chWithId}).Return(nil)
		err := fx.syncHandler.HandleResponse(ctx, "peerId", "objectId", resp)
		require.NoError(t, err)
	})
}

type testAclMock struct {
	*mock_list.MockAclList
	m sync.RWMutex
}

func newTestAclMock(mockAcl *mock_list.MockAclList) *testAclMock {
	return &testAclMock{
		MockAclList: mockAcl,
	}
}

func (t *testAclMock) Lock() {
	t.m.Lock()
}

func (t *testAclMock) RLock() {
	t.m.RLock()
}

func (t *testAclMock) Unlock() {
	t.m.Unlock()
}

func (t *testAclMock) RUnlock() {
	t.m.RUnlock()
}

func (t *testAclMock) TryLock() bool {
	return t.m.TryLock()
}

func (t *testAclMock) TryRLock() bool {
	return t.m.TryRLock()
}

type syncHandlerFixture struct {
	ctrl           *gomock.Controller
	syncClientMock *mock_syncacl.MockSyncClient
	statusUpdater  *mock_syncstatus.MockStatusUpdater
	aclMock        *testAclMock

	syncHandler *syncAclHandler
}

func newSyncHandlerFixture(t *testing.T) *syncHandlerFixture {
	ctrl := gomock.NewController(t)
	aclMock := newTestAclMock(mock_list.NewMockAclList(ctrl))
	syncClientMock := mock_syncacl.NewMockSyncClient(ctrl)
	statusUpdater := mock_syncstatus.NewMockStatusUpdater(ctrl)

	syncHandler := &syncAclHandler{
		aclList:    aclMock,
		syncClient: syncClientMock,
		spaceId:    "spaceId",
	}
	return &syncHandlerFixture{
		ctrl:           ctrl,
		syncClientMock: syncClientMock,
		aclMock:        aclMock,
		statusUpdater:  statusUpdater,
		syncHandler:    syncHandler,
	}
}

func (fx *syncHandlerFixture) stop() {
	fx.ctrl.Finish()
}

// A counter-request reads the head of the list, so it must not run next to
// AddRawRecords, which appends to it.
func TestSyncAclHandler_CounterRequestDuringAddRawRecords(t *testing.T) {
	const (
		requests = 200
		records  = 50
	)
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	aclList, err := list.NewInMemoryDerivedAcl("spaceId", keys)
	require.NoError(t, err)
	handler := newSyncAclHandler("spaceId", aclList, NewSyncClient("spaceId", nil))

	marshaled, err := consensusproto.WrapFullRequest(&consensusproto.LogFullSyncRequest{Head: "unknown"}, aclList.Root()).MarshalVT()
	require.NoError(t, err)

	var wg sync.WaitGroup
	defer wg.Wait()
	started := make(chan struct{})
	wg.Go(func() {
		for i := range records {
			if i == 1 {
				close(started)
			}
			aclList.Lock()
			invite, err := aclList.RecordBuilder().BuildInvite()
			if assert.NoError(t, err) {
				err = aclList.AddRawRecords([]*consensusproto.RawRecordWithId{listtest.WrapAclRecord(invite.InviteRec)})
				assert.NoError(t, err)
			}
			aclList.Unlock()
		}
	})
	<-started
	for range requests {
		request := objectmessages.NewByteRequest("peerId", "spaceId", aclList.Id(), marshaled)
		req, err := handler.HandleStreamRequest(ctx, request, testQueueUpdater{}, func(proto.Message) error { return nil })
		require.ErrorIs(t, err, ErrUnknownHead)
		require.NotNil(t, req)
	}
}
