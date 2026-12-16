package syncacl

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/acl/list/mock_list"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl/mock_syncacl"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl/response"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps/mock_syncdeps"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
)

var ctx = context.Background()

func TestSyncAcl_SyncFull(t *testing.T) {
	prevBackoff := fullSyncBackoff
	fullSyncBackoff = time.Millisecond
	t.Cleanup(func() { fullSyncBackoff = prevBackoff })

	newAcl := func(t *testing.T) (*gomock.Controller, *syncAcl, *mock_list.MockAclList, *mock_syncacl.MockSyncClient, *mock_syncdeps.MockRequestSender) {
		t.Helper()
		ctrl := gomock.NewController(t)
		aclList := mock_list.NewMockAclList(ctrl)
		aclList.EXPECT().Lock().AnyTimes()
		aclList.EXPECT().Unlock().AnyTimes()
		syncClient := mock_syncacl.NewMockSyncClient(ctrl)
		reqSender := mock_syncdeps.NewMockRequestSender(ctrl)
		s := &syncAcl{
			AclList:    aclList,
			syncClient: syncClient,
			reqSender:  reqSender,
		}
		s.ObjectSyncHandler = newSyncAclHandler("spaceId", aclList, syncClient)
		return ctrl, s, aclList, syncClient, reqSender
	}

	t.Run("applies returned ACL records synchronously", func(t *testing.T) {
		ctrl, s, aclList, syncClient, reqSender := newAcl(t)
		defer ctrl.Finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		records := []*consensusproto.RawRecordWithId{{Id: "rec2"}}
		syncClient.EXPECT().CreateFullSyncRequest(p.Id(), s).Return(req)
		aclList.EXPECT().AddRawRecords(records).Return(nil)
		reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).DoAndReturn(
			func(reqCtx context.Context, _ syncdeps.Request, collector syncdeps.ResponseCollector) error {
				gotPeer, err := peer.CtxPeerId(reqCtx)
				require.NoError(t, err)
				assert.Equal(t, p.Id(), gotPeer)
				return collector.CollectResponse(reqCtx, p.Id(), "aclId", &response.Response{
					ObjectId: "aclId",
					Records:  records,
				})
			})
		require.NoError(t, s.SyncFull(ctx, p))
	})

	t.Run("retries on busy peer errors and returns error on exhaustion", func(t *testing.T) {
		ctrl, s, _, syncClient, reqSender := newAcl(t)
		defer ctrl.Finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		gomock.InOrder(
			syncClient.EXPECT().CreateFullSyncRequest(p.Id(), s).Return(req),
			reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(spacesyncproto.ErrDuplicateRequest),
			syncClient.EXPECT().CreateFullSyncRequest(p.Id(), s).Return(req),
			reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(spacesyncproto.ErrTooManyRequestsFromPeer),
			syncClient.EXPECT().CreateFullSyncRequest(p.Id(), s).Return(req),
			reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(nil),
		)
		require.NoError(t, s.SyncFull(ctx, p))

		for range fullSyncRetries + 1 {
			syncClient.EXPECT().CreateFullSyncRequest(p.Id(), s).Return(req)
			reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(spacesyncproto.ErrTooManyRequestsFromPeer)
		}
		require.ErrorIs(t, s.SyncFull(ctx, p), spacesyncproto.ErrTooManyRequestsFromPeer)
	})

	t.Run("cancels during backoff and does not retry non-busy errors", func(t *testing.T) {
		ctrl, s, _, syncClient, reqSender := newAcl(t)
		defer ctrl.Finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}

		syncClient.EXPECT().CreateFullSyncRequest(p.Id(), s).Return(req)
		reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(net.ErrClosed)
		require.ErrorIs(t, s.SyncFull(ctx, p), net.ErrClosed)

		oldBackoff := fullSyncBackoff
		fullSyncBackoff = time.Second
		defer func() { fullSyncBackoff = oldBackoff }()
		cancelCtx, cancel := context.WithCancel(ctx)
		syncClient.EXPECT().CreateFullSyncRequest(p.Id(), s).Return(req)
		reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).DoAndReturn(
			func(context.Context, syncdeps.Request, syncdeps.ResponseCollector) error {
				go func() {
					time.Sleep(10 * time.Millisecond)
					cancel()
				}()
				return spacesyncproto.ErrDuplicateRequest
			})
		require.ErrorIs(t, s.SyncFull(cancelCtx, p), context.Canceled)
	})

	t.Run("returns closed error when closed or nil AclList and falls back to QueueRequest", func(t *testing.T) {
		require.ErrorIs(t, (&syncAcl{}).SyncFull(ctx, rpctest.MockPeer{}), ErrSyncAclClosed)

		ctrl, s, _, _, _ := newAcl(t)
		defer ctrl.Finish()
		s.isClosed = true
		require.ErrorIs(t, s.SyncFull(ctx, rpctest.MockPeer{}), ErrSyncAclClosed)

		ctrl2, s2, _, syncClient2, _ := newAcl(t)
		defer ctrl2.Finish()
		s2.reqSender = nil
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		syncClient2.EXPECT().CreateFullSyncRequest(p.Id(), s2).Return(req)
		syncClient2.EXPECT().QueueRequest(gomock.Any(), req).Return(nil)
		require.NoError(t, s2.SyncFull(ctx, p))
	})
}
