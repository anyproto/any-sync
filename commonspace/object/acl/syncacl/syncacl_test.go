package syncacl

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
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

type syncAclFixture struct {
	ctrl       *gomock.Controller
	acl        *syncAcl
	aclList    *mock_list.MockAclList
	syncClient *mock_syncacl.MockSyncClient
	reqSender  *mock_syncdeps.MockRequestSender
}

func newAclFixture(t *testing.T) *syncAclFixture {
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
	return &syncAclFixture{
		ctrl:       ctrl,
		acl:        s,
		aclList:    aclList,
		syncClient: syncClient,
		reqSender:  reqSender,
	}
}

func (f *syncAclFixture) finish() {
	f.ctrl.Finish()
}

func TestSyncAcl_SyncFull(t *testing.T) {
	prevBackoff := fullSyncBackoff
	fullSyncBackoff = time.Millisecond
	t.Cleanup(func() { fullSyncBackoff = prevBackoff })

	t.Run("applies returned ACL records synchronously and treats local-ahead unknown head as nil", func(t *testing.T) {
		fx := newAclFixture(t)
		defer fx.finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		records := []*consensusproto.RawRecordWithId{{Id: "rec2"}}
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req)
		fx.aclList.EXPECT().AddRawRecords(records).Return(nil)
		fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).DoAndReturn(
			func(reqCtx context.Context, _ syncdeps.Request, collector syncdeps.ResponseCollector) error {
				gotPeer, err := peer.CtxPeerId(reqCtx)
				require.NoError(t, err)
				assert.Equal(t, p.Id(), gotPeer)
				return collector.CollectResponse(reqCtx, p.Id(), "aclId", &response.Response{
					ObjectId: "aclId",
					Records:  records,
				})
			})
		require.NoError(t, fx.acl.SyncFull(ctx, p))

		// unregistered wire "unknown head" when local ACL is ahead returns nil
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req)
		fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(errors.New("unknown head"))
		require.NoError(t, fx.acl.SyncFull(ctx, p))
	})

	t.Run("serializes concurrent calls and respects ctx cancellation while waiting", func(t *testing.T) {
		fx := newAclFixture(t)
		defer fx.finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		var (
			inFlight, maxInFlight, calls atomic.Int32
			releaseOnce                  sync.Once
		)
		started := make(chan struct{})
		release := make(chan struct{})
		defer releaseOnce.Do(func() { close(release) })

		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req).Times(2)
		fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Times(2).DoAndReturn(
			func(context.Context, syncdeps.Request, syncdeps.ResponseCollector) error {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				if calls.Add(1) == 1 {
					close(started)
					<-release
				}
				inFlight.Add(-1)
				return nil
			})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			assert.NoError(t, fx.acl.SyncFull(ctx, p))
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			require.Fail(t, "first SyncFull did not start")
		}

		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		cancelDone := make(chan error, 1)
		enteringCancel := make(chan struct{})
		go func() {
			close(enteringCancel)
			cancelDone <- fx.acl.SyncFull(cancelCtx, p)
		}()
		<-enteringCancel
		time.Sleep(10 * time.Millisecond)
		cancel()
		select {
		case err := <-cancelDone:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			require.Fail(t, "cancelled SyncFull did not return")
		}

		entering := make(chan struct{})
		go func() {
			defer wg.Done()
			close(entering)
			assert.NoError(t, fx.acl.SyncFull(ctx, p))
		}()
		<-entering
		time.Sleep(10 * time.Millisecond)
		assert.Equal(t, int32(1), calls.Load())
		releaseOnce.Do(func() { close(release) })
		wg.Wait()

		assert.Equal(t, int32(2), calls.Load())
		assert.Equal(t, int32(1), maxInFlight.Load())
	})

	t.Run("retries on busy peer errors and returns error on exhaustion", func(t *testing.T) {
		fx := newAclFixture(t)
		defer fx.finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}
		gomock.InOrder(
			fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req),
			fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(spacesyncproto.ErrDuplicateRequest),
			fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req),
			fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(spacesyncproto.ErrTooManyRequestsFromPeer),
			fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req),
			fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(nil),
		)
		require.NoError(t, fx.acl.SyncFull(ctx, p))

		for range fullSyncRetries + 1 {
			fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req)
			fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(spacesyncproto.ErrTooManyRequestsFromPeer)
		}
		require.ErrorIs(t, fx.acl.SyncFull(ctx, p), spacesyncproto.ErrTooManyRequestsFromPeer)
	})

	t.Run("cancels during backoff and does not retry non-busy errors", func(t *testing.T) {
		fx := newAclFixture(t)
		defer fx.finish()
		p := rpctest.MockPeer{}
		req := &objectmessages.Request{}

		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req)
		fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).Return(net.ErrClosed)
		require.ErrorIs(t, fx.acl.SyncFull(ctx, p), net.ErrClosed)

		oldBackoff := fullSyncBackoff
		fullSyncBackoff = time.Second
		defer func() { fullSyncBackoff = oldBackoff }()
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var cancelTimer *time.Timer
		defer func() {
			if cancelTimer != nil {
				cancelTimer.Stop()
			}
		}()
		fx.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx.acl).Return(req)
		fx.reqSender.EXPECT().SendRequest(gomock.Any(), req, gomock.Any()).DoAndReturn(
			func(context.Context, syncdeps.Request, syncdeps.ResponseCollector) error {
				cancelTimer = time.AfterFunc(10*time.Millisecond, cancel)
				return spacesyncproto.ErrDuplicateRequest
			})
		require.ErrorIs(t, fx.acl.SyncFull(cancelCtx, p), context.Canceled)
	})

	t.Run("returns closed error when uninitialized or closed and falls back to QueueRequest", func(t *testing.T) {
		p := rpctest.MockPeer{}
		require.ErrorIs(t, (&syncAcl{}).SyncFull(ctx, p), ErrSyncAclClosed)

		fx := newAclFixture(t)
		defer fx.finish()
		fx.acl.syncClient = nil
		require.ErrorIs(t, fx.acl.SyncFull(ctx, p), ErrSyncAclClosed)

		fx2 := newAclFixture(t)
		defer fx2.finish()
		fx2.acl.isClosed = true
		require.ErrorIs(t, fx2.acl.SyncFull(ctx, p), ErrSyncAclClosed)

		fx3 := newAclFixture(t)
		defer fx3.finish()
		fx3.acl.reqSender = nil
		req := &objectmessages.Request{}
		fx3.syncClient.EXPECT().CreateFullSyncRequest(p.Id(), fx3.acl).Return(req)
		fx3.syncClient.EXPECT().QueueRequest(gomock.Any(), req).Return(nil)
		require.NoError(t, fx3.acl.SyncFull(ctx, p))
	})
}
