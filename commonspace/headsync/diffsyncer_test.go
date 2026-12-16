package headsync

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app/ldiff"
	"github.com/anyproto/any-sync/commonspace/deletionstate/mock_deletionstate"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/statestorage"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/mock_list"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer/mock_treesyncer"
	"github.com/anyproto/any-sync/commonspace/settings"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps/mock_syncdeps"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
)

type pushSpaceRequestMatcher struct {
	spaceId     string
	aclRootId   string
	settingsId  string
	credential  []byte
	spaceHeader *spacesyncproto.RawSpaceHeaderWithId
}

func newPushSpaceRequestMatcher(
	spaceId string,
	aclRootId string,
	settingsId string,
	credential []byte,
	spaceHeader *spacesyncproto.RawSpaceHeaderWithId) *pushSpaceRequestMatcher {
	return &pushSpaceRequestMatcher{
		spaceId:     spaceId,
		aclRootId:   aclRootId,
		settingsId:  settingsId,
		credential:  credential,
		spaceHeader: spaceHeader,
	}
}

func (p pushSpaceRequestMatcher) Matches(x interface{}) bool {
	res, ok := x.(*spacesyncproto.SpacePushRequest)
	if !ok {
		return false
	}

	return res.Payload.AclPayloadId == p.aclRootId && bytes.Equal(res.Payload.SpaceHeader.RawHeader, p.spaceHeader.RawHeader) && res.Payload.SpaceSettingsPayloadId == p.settingsId && bytes.Equal(p.credential, res.Credential)
}

func (p pushSpaceRequestMatcher) String() string {
	return ""
}

func (fx *headSyncFixture) initDiffSyncer(t *testing.T) {
	fx.init(t)
	fx.diffSyncer = newDiffSyncer(fx.headSync).(*diffSyncer)
	fx.diffSyncer.clientFactory = spacesyncproto.ClientFactoryFunc(func(cc drpc.Conn) spacesyncproto.DRPCSpaceSyncClient {
		return fx.clientMock
	})
	fx.diffSyncer.Init()
	fx.diffSyncer.Run()
}

func TestDiffSyncer(t *testing.T) {
	ctx := context.Background()

	t.Run("diff syncer sync", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return([]peer.Peer{mPeer}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock))).
			Return([]string{"new"}, []string{"changed"}, nil, nil)
		fx.deletionStateMock.EXPECT().Filter([]string{"new"}).Return([]string{"new"}).Times(1)
		fx.deletionStateMock.EXPECT().Filter([]string{"changed"}).Return([]string{"changed"}).Times(1)
		fx.deletionStateMock.EXPECT().Filter(nil).Return(nil).Times(1)
		fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"changed"}, []string{"new"}).Return(nil)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("diff syncer sync, acl changed", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return([]peer.Peer{mPeer}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
			Return([]string{"new"}, []string{"changed", "aclId"}, nil, nil)
		fx.deletionStateMock.EXPECT().Filter([]string{"new"}).Return([]string{"new"}).Times(1)
		fx.deletionStateMock.EXPECT().Filter([]string{"changed", "aclId"}).Return([]string{"changed", "aclId"}).Times(1)
		fx.deletionStateMock.EXPECT().Filter(nil).Return(nil).Times(1)
		fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"changed"}, []string{"new"}).Return(nil)
		fx.aclMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).Return(nil)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("diff syncer sync, store changed", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return([]peer.Peer{mPeer}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
			Return([]string{"new"}, []string{"changed"}, nil, nil)
		fx.deletionStateMock.EXPECT().Filter([]string{"new"}).Return([]string{"new"}).Times(1)
		fx.deletionStateMock.EXPECT().Filter([]string{"changed"}).Return([]string{"changed", "store"}).Times(1)
		fx.deletionStateMock.EXPECT().Filter(nil).Return(nil).Times(1)
		fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"changed"}, []string{"new"}).Return(nil)
		fx.kvMock.EXPECT().SyncWithPeer(mPeer).Return(nil)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("settings changed syncs before deletion filter and stays in SyncAll existing", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{mPeer}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
			Return(nil, []string{"settingsId"}, []string{"del1", "del2", "keep"}, nil)
		gomock.InOrder(
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).Return(nil),
			fx.deletionStateMock.EXPECT().Filter(nil).Return(nil),
			fx.deletionStateMock.EXPECT().Filter([]string{"del1", "del2", "keep"}).Return([]string{"keep"}),
			fx.deletionStateMock.EXPECT().Filter([]string{"settingsId"}).Return([]string{"settingsId"}),
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"keep", "settingsId"}, nil).Return(nil),
		)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("root-only settings in newIds syncs directly and stays in SyncAll missing", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{mPeer}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
			Return([]string{"settingsId", "newTree"}, nil, nil, nil)
		gomock.InOrder(
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).Return(nil),
			fx.deletionStateMock.EXPECT().Filter([]string{"settingsId", "newTree"}).Return([]string{"settingsId", "newTree"}),
			fx.deletionStateMock.EXPECT().Filter(nil).Return(nil),
			fx.deletionStateMock.EXPECT().Filter(nil).Return(nil),
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, nil, []string{"settingsId", "newTree"}).Return(nil),
		)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("settings only local syncs on writable peer and stays in SyncAll existing", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{mPeer}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
			Return(nil, nil, []string{"settingsId", "localTree"}, nil)
		gomock.InOrder(
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).Return(nil),
			fx.deletionStateMock.EXPECT().Filter(nil).Return(nil),
			fx.deletionStateMock.EXPECT().Filter([]string{"settingsId", "localTree"}).Return([]string{"settingsId", "localTree"}),
			fx.deletionStateMock.EXPECT().Filter(nil).Return(nil),
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"settingsId", "localTree"}, nil).Return(nil),
		)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("settings sync failure logs and continues to storage and treeSyncer", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{mPeer}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
			Return([]string{"newTree"}, []string{"settingsId", "store"}, []string{"localTree"}, nil)
		fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).Return(context.DeadlineExceeded)
		fx.deletionStateMock.EXPECT().Filter(gomock.Any()).AnyTimes().DoAndReturn(func(ids []string) []string { return ids })
		fx.kvMock.EXPECT().SyncWithPeer(mPeer).Return(nil)
		fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"localTree", "settingsId"}, []string{"newTree"}).Return(nil)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("acl syncs before settings, uses FullSyncer, and schedules off-path delayed fallback on error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := newHeadSyncFixture(t)
			fx.initDiffSyncer(t)
			defer fx.stop()
			mPeer := rpctest.MockPeer{}
			remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)
			var (
				order        []string
				aclErr       error
				cancelOnFull bool
			)
			round2Ctx, cancelRound2 := context.WithCancel(ctx)
			defer cancelRound2()
			fullAcl := &fullSyncAcl{
				SyncAcl: fx.aclMock,
				syncFull: func(syncCtx context.Context, _ peer.Peer) error {
					order = append(order, "aclFull")
					if cancelOnFull {
						cancelRound2()
						return syncCtx.Err()
					}
					return aclErr
				},
			}
			fx.diffSyncer.syncAcl = fullAcl
			fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true).Times(3)
			fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
			fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{mPeer}, nil).Times(3)
			fx.diffMock.EXPECT().Hash().Return("aabbcc").Times(3)
			fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil).Times(3)
			fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any()).Times(3)

			// round 1: SyncFull succeeds -> no async fallback
			fx.diffMock.EXPECT().
				DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
				Return(nil, []string{"aclId", "settingsId"}, []string{"del1"}, nil)
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).DoAndReturn(func(context.Context, peer.Peer) error {
				order = append(order, "settings")
				return nil
			})
			fx.deletionStateMock.EXPECT().Filter(nil).Return(nil)
			fx.deletionStateMock.EXPECT().Filter([]string{"del1"}).Return(nil)
			fx.deletionStateMock.EXPECT().Filter([]string{"aclId", "settingsId"}).Return([]string{"aclId", "settingsId"})
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"settingsId"}, nil).Return(nil)
			require.NoError(t, fx.diffSyncer.Sync(ctx))
			assert.Equal(t, []string{"aclFull", "settings"}, order)

			// round 2: SyncFull fails with cancelled ctx -> off-path fallback queues with live ctx
			// immediately and re-queues twice (500ms, 1s), while round continues
			order = nil
			cancelOnFull = true
			var aclFallbackCalls atomic.Int32
			fx.diffMock.EXPECT().
				DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
				Return([]string{"newTree"}, []string{"aclId", "settingsId"}, nil, nil)
			fx.aclMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).Times(fallbackRequeueCount + 1).DoAndReturn(func(reqCtx context.Context, _ peer.Peer) error {
				assert.NoError(t, reqCtx.Err())
				aclFallbackCalls.Add(1)
				return nil
			})
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).DoAndReturn(func(context.Context, peer.Peer) error {
				order = append(order, "settings")
				return fmt.Errorf("%w: %w", objecttree.ErrHasInvalidChanges, list.ErrNoSuchRecord)
			})
			fx.deletionStateMock.EXPECT().Filter(gomock.Any()).AnyTimes().DoAndReturn(func(ids []string) []string { return ids })
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"settingsId"}, []string{"newTree"}).Return(nil)
			require.NoError(t, fx.diffSyncer.Sync(round2Ctx))
			assert.Equal(t, []string{"aclFull", "settings"}, order)

			synctest.Wait()
			assert.Equal(t, int32(1), aclFallbackCalls.Load())
			time.Sleep(defaultFallbackRetryDelay)
			synctest.Wait()
			assert.Equal(t, int32(2), aclFallbackCalls.Load())
			time.Sleep(2 * defaultFallbackRetryDelay)
			synctest.Wait()
			assert.Equal(t, int32(3), aclFallbackCalls.Load())

			// round 3: SyncFull returns ErrSyncAclClosed -> skips async fallback
			order = nil
			cancelOnFull = false
			aclErr = syncacl.ErrSyncAclClosed
			fx.diffMock.EXPECT().
				DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
				Return(nil, []string{"aclId", "settingsId"}, nil, nil)
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).DoAndReturn(func(context.Context, peer.Peer) error {
				order = append(order, "settings")
				return nil
			})
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"settingsId"}, nil).Return(nil)
			require.NoError(t, fx.diffSyncer.Sync(ctx))
			synctest.Wait()
			assert.Equal(t, []string{"aclFull", "settings"}, order)
		})
	})

	t.Run("caps shared inline ACL and settings context and preserves outer budget for TreeSyncer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := newHeadSyncFixture(t)
			fx.initDiffSyncer(t)
			defer fx.stop()
			mPeer := rpctest.MockPeer{}
			remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)

			roundCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()

			var aclDeadline, settingsDeadline time.Time
			fx.diffSyncer.syncAcl = &fullSyncAcl{
				SyncAcl: fx.aclMock,
				syncFull: func(inlineCtx context.Context, _ peer.Peer) error {
					var ok bool
					aclDeadline, ok = inlineCtx.Deadline()
					require.True(t, ok)
					// burn the capped inline budget (1s = remaining/2)
					<-inlineCtx.Done()
					return inlineCtx.Err()
				},
			}
			fx.diffSyncer.settings = &fullSyncSettings{
				Settings: fx.settingsMock,
				syncFull: func(inlineCtx context.Context, _ peer.Peer) error {
					var ok bool
					settingsDeadline, ok = inlineCtx.Deadline()
					require.True(t, ok)
					// already expired from the shared inline budget
					return inlineCtx.Err()
				},
			}

			fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
			fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
			fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{mPeer}, nil)
			fx.diffMock.EXPECT().Hash().Return("aabbcc")
			fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
			fx.diffMock.EXPECT().
				DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
				Return([]string{"liveTree"}, []string{"aclId", "settingsId"}, nil, nil)
			fx.deletionStateMock.EXPECT().Filter(gomock.Any()).AnyTimes().DoAndReturn(func(ids []string) []string { return ids })
			var aclQueued, settingsQueued atomic.Int32
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"settingsId"}, []string{"liveTree"}).DoAndReturn(
				func(treeCtx context.Context, _ peer.Peer, _, _ []string) error {
					// outer roundCtx must still be live with ~1s remaining,
					// and Attempt 0 of both fallbacks already claimed queue slots ahead of TreeSyncer
					require.NoError(t, treeCtx.Err())
					assert.Equal(t, int32(1), aclQueued.Load())
					assert.Equal(t, int32(1), settingsQueued.Load())
					return nil
				},
			)
			fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

			fx.aclMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).AnyTimes().DoAndReturn(func(qCtx context.Context, _ peer.Peer) error {
				assert.NoError(t, qCtx.Err())
				aclQueued.Add(1)
				return nil
			})
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).AnyTimes().DoAndReturn(func(qCtx context.Context, _ peer.Peer) error {
				assert.NoError(t, qCtx.Err())
				settingsQueued.Add(1)
				return nil
			})

			start := time.Now()
			require.NoError(t, fx.diffSyncer.Sync(roundCtx))
			assert.Equal(t, time.Second, time.Since(start))
			assert.Equal(t, aclDeadline, settingsDeadline)
			require.NoError(t, roundCtx.Err())

			synctest.Wait()
			assert.Equal(t, int32(1), aclQueued.Load())
			assert.Equal(t, int32(1), settingsQueued.Load())

			// Close cancels pending fallback timers immediately without advancing clock
			closeStart := time.Now()
			fx.diffSyncer.Close()
			assert.Zero(t, time.Since(closeStart))
		})
	})

	t.Run("bounded Attempt-0 wait unblocks caller if SyncWithPeer blocks on contended lock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := newHeadSyncFixture(t)
			fx.initDiffSyncer(t)
			defer fx.stop()
			mPeer := rpctest.MockPeer{}
			remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)

			unlockLock := make(chan struct{})
			var unlockOnce sync.Once
			defer unlockOnce.Do(func() { close(unlockLock) })

			fx.diffSyncer.settings = &fullSyncSettings{
				Settings: fx.settingsMock,
				syncFull: func(context.Context, peer.Peer) error { return context.DeadlineExceeded },
			}
			fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
			fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
			fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{mPeer}, nil)
			fx.diffMock.EXPECT().Hash().Return("aabbcc")
			fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).Return(nil, []string{"settingsId"}, nil, nil)
			fx.deletionStateMock.EXPECT().Filter(gomock.Any()).AnyTimes().DoAndReturn(func(ids []string) []string { return ids })
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"settingsId"}, nil).Return(nil)
			fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

			var completed atomic.Int32
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).AnyTimes().DoAndReturn(func(qCtx context.Context, _ peer.Peer) error {
				select {
				case <-unlockLock:
				case <-qCtx.Done():
					return qCtx.Err()
				}
				completed.Add(1)
				return nil
			})

			start := time.Now()
			require.NoError(t, fx.diffSyncer.Sync(ctx))
			// caller waited at most defaultFallbackInitialWait (50ms), not indefinitely
			assert.Equal(t, defaultFallbackInitialWait, time.Since(start))
			assert.Zero(t, completed.Load())

			// once lock releases, background goroutine finishes Attempt 0
			unlockOnce.Do(func() { close(unlockLock) })
			synctest.Wait()
			assert.Equal(t, int32(1), completed.Load())
		})
	})

	t.Run("settings fallback classification and coalescing rerun", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := newHeadSyncFixture(t)
			fx.initDiffSyncer(t)
			defer fx.stop()
			mPeer := rpctest.MockPeer{}
			remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)

			var syncErr error
			fx.diffSyncer.settings = &fullSyncSettings{
				Settings: fx.settingsMock,
				syncFull: func(context.Context, peer.Peer) error { return syncErr },
			}
			fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
			fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).AnyTimes().Return(true)
			fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).AnyTimes().Return([]peer.Peer{mPeer}, nil)
			fx.diffMock.EXPECT().Hash().AnyTimes().Return("aabbcc")
			fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).AnyTimes().Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
			fx.deletionStateMock.EXPECT().Filter(gomock.Any()).AnyTimes().DoAndReturn(func(ids []string) []string { return ids })
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"settingsId"}, nil).AnyTimes().Return(nil)
			fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any()).AnyTimes()

			// invalid-change and closed/deleted errors must NOT schedule async fallback
			for _, err := range []error{
				objecttree.ErrHasInvalidChanges,
				list.ErrInsufficientPermissions,
				list.ErrNoReadKey,
				objecttree.ErrIncorrectCid,
				objecttree.ErrIncorrectSignature,
				objecttree.ErrEmptyChange,
				synctree.ErrSyncTreeClosed,
				synctree.ErrSyncTreeDeleted,
			} {
				syncErr = err
				fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).Return(nil, []string{"settingsId"}, nil, nil)
				require.NoError(t, fx.diffSyncer.Sync(ctx))
			}
			synctest.Wait()

			// retryable errors (DeadlineExceeded and ErrNoSuchRecord) coalesce into one goroutine and rerun once
			var fallbackCalls atomic.Int32
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), mPeer).Times(2 * (fallbackRequeueCount + 1)).DoAndReturn(
				func(qCtx context.Context, _ peer.Peer) error {
					assert.NoError(t, qCtx.Err())
					fallbackCalls.Add(1)
					return nil
				},
			)

			syncErr = context.DeadlineExceeded
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).Return(nil, []string{"settingsId"}, nil, nil)
			require.NoError(t, fx.diffSyncer.Sync(ctx))
			synctest.Wait()
			assert.Equal(t, int32(1), fallbackCalls.Load())

			// second failure while first retry cycle is in flight marks key for rerun without spawning a second goroutine
			syncErr = fmt.Errorf("%w: %w", objecttree.ErrHasInvalidChanges, list.ErrNoSuchRecord)
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).Return(nil, []string{"settingsId"}, nil, nil)
			require.NoError(t, fx.diffSyncer.Sync(ctx))
			synctest.Wait()
			assert.Equal(t, int32(1), fallbackCalls.Load())

			// advance through both cycles (3 + 3 calls)
			time.Sleep(defaultFallbackRetryDelay)
			synctest.Wait()
			assert.Equal(t, int32(2), fallbackCalls.Load())
			time.Sleep(2 * defaultFallbackRetryDelay)
			synctest.Wait()
			// attempt 2 of cycle 1 finishes, immediately triggers attempt 0 of cycle 2
			assert.Equal(t, int32(4), fallbackCalls.Load())
			time.Sleep(defaultFallbackRetryDelay)
			synctest.Wait()
			assert.Equal(t, int32(5), fallbackCalls.Load())
			time.Sleep(2 * defaultFallbackRetryDelay)
			synctest.Wait()
			assert.Equal(t, int32(6), fallbackCalls.Load())
		})
	})

	t.Run("diff syncer sync conf error", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		ctx := context.Background()
		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return(nil, fmt.Errorf("some error"))

		require.Error(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("deletion state remove objects", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		deletedId := "id"
		fx.diffMock.EXPECT().RemoveId(deletedId).Return(nil)
		fx.diffMock.EXPECT().Hash().AnyTimes().Return("hash")
		fx.stateStorage.EXPECT().SetHash(gomock.Any(), "hash").Return(nil)

		upd := headstorage.DeletedStatusDeleted
		fx.diffSyncer.updateHeads(headstorage.HeadsEntry{
			Id:            "id",
			DeletedStatus: upd,
		})
	})

	t.Run("deletion state update objects", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		updatedId := "id"
		fx.deletionStateMock.EXPECT().Exists(updatedId).Return(false)

		hasher := ldiff.NewHasher()
		hash := hasher.HashId("head")
		ldiff.ReleaseHasher(hasher)
		fx.diffMock.EXPECT().Set(ldiff.Element{
			Id:   updatedId,
			Head: hash,
		})

		fx.diffMock.EXPECT().Hash().Return("hash")
		fx.stateStorage.EXPECT().SetHash(gomock.Any(), "hash").Return(nil)
		fx.diffSyncer.updateHeads(headstorage.HeadsEntry{
			Id:    "id",
			Heads: []string{"head"},
		})
	})

	t.Run("diff syncer sync space missing", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		aclStorageMock := mock_list.NewMockStorage(fx.ctrl)
		settingsStorage := mock_objecttree.NewMockStorage(fx.ctrl)
		settingsId := "settingsId"
		aclRootId := "aclRootId"
		spaceHeader := &spacesyncproto.RawSpaceHeaderWithId{
			RawHeader: []byte{1},
		}
		credential := []byte("credential")
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)

		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return([]peer.Peer{rpctest.MockPeer{}}, nil)
		// After the push registers the space, onDiffError runs the diff once more
		// in the same flow. Here the peer has not yet committed the space, so the
		// second TryDiff also returns ErrSpaceMissing and we fall back to the
		// periodic round (no second push, no tree sync).
		fx.diffMock.EXPECT().Hash().Return("aabbcc").Times(2)
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil).Times(2)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
			Return(nil, nil, nil, spacesyncproto.ErrSpaceMissing).
			Times(2)

		fx.storageMock.EXPECT().AclStorage().Return(aclStorageMock, nil)
		fx.stateStorage.EXPECT().GetState(gomock.Any()).Return(statestorage.State{
			SettingsId:  settingsId,
			SpaceHeader: []byte{1},
		}, nil)
		fx.storageMock.EXPECT().TreeStorage(gomock.Any(), settingsId).Return(settingsStorage, nil)

		settingsStorage.EXPECT().Root(gomock.Any()).Return(objecttree.StorageChange{RawChange: nil, Id: settingsId}, nil)
		aclStorageMock.EXPECT().
			Root(gomock.Any()).
			Return(list.StorageRecord{
				Id: aclRootId,
			}, nil)
		fx.credentialProviderMock.EXPECT().
			GetCredential(gomock.Any(), spaceHeader).
			Return(credential, nil)
		fx.clientMock.EXPECT().
			SpacePush(gomock.Any(), newPushSpaceRequestMatcher(fx.spaceState.SpaceId, aclRootId, settingsId, credential, spaceHeader)).
			Return(nil, nil)
		fx.peerManagerMock.EXPECT().SendMessage(gomock.Any(), "peerId", gomock.Any()).Return(nil)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("diff syncer sync space missing then pushes trees in same flow", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		aclStorageMock := mock_list.NewMockStorage(fx.ctrl)
		settingsStorage := mock_objecttree.NewMockStorage(fx.ctrl)
		settingsId := "settingsId"
		aclRootId := "aclRootId"
		spaceHeader := &spacesyncproto.RawSpaceHeaderWithId{
			RawHeader: []byte{1},
		}
		credential := []byte("credential")
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)

		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return([]peer.Peer{mPeer}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc").Times(2)
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil).Times(2)
		// First diff: space missing -> triggers push. Second diff (after push, same
		// flow): the peer now holds the (still empty) space, so the owner's tree
		// surfaces as a REMOVED id (owner has it, peer lacks it -> ldiff
		// removedIds), which applyDiff routes into the `existing` list that
		// treeSyncer pushes. It is uploaded immediately instead of waiting for the
		// next periodic head-sync round.
		gomock.InOrder(
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).Return(nil, nil, nil, spacesyncproto.ErrSpaceMissing),
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).Return(nil, nil, []string{"tree1"}, nil),
		)
		fx.storageMock.EXPECT().AclStorage().Return(aclStorageMock, nil)
		fx.stateStorage.EXPECT().GetState(gomock.Any()).Return(statestorage.State{
			SettingsId:  settingsId,
			SpaceHeader: []byte{1},
		}, nil)
		fx.storageMock.EXPECT().TreeStorage(gomock.Any(), settingsId).Return(settingsStorage, nil)
		settingsStorage.EXPECT().Root(gomock.Any()).Return(objecttree.StorageChange{RawChange: nil, Id: settingsId}, nil)
		aclStorageMock.EXPECT().
			Root(gomock.Any()).
			Return(list.StorageRecord{
				Id: aclRootId,
			}, nil)
		fx.credentialProviderMock.EXPECT().
			GetCredential(gomock.Any(), spaceHeader).
			Return(credential, nil)
		fx.clientMock.EXPECT().
			SpacePush(gomock.Any(), newPushSpaceRequestMatcher(fx.spaceState.SpaceId, aclRootId, settingsId, credential, spaceHeader)).
			Return(nil, nil)
		fx.peerManagerMock.EXPECT().SendMessage(gomock.Any(), "peerId", gomock.Any()).Return(nil)
		// follow-up diff result is applied: the tree id arrives as a removed id and
		// is handed to treeSyncer as an `existing` id (the bucket treeSyncer pushes),
		// with no `missing` ids.
		fx.deletionStateMock.EXPECT().Filter([]string{"tree1"}).Return([]string{"tree1"}).Times(1)
		fx.deletionStateMock.EXPECT().Filter(nil).Return(nil).Times(2)
		fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), mPeer, []string{"tree1"}, gomock.Len(0)).Return(nil)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("diff syncer sync space missing then follow-up diff errors", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		aclStorageMock := mock_list.NewMockStorage(fx.ctrl)
		settingsStorage := mock_objecttree.NewMockStorage(fx.ctrl)
		settingsId := "settingsId"
		aclRootId := "aclRootId"
		spaceHeader := &spacesyncproto.RawSpaceHeaderWithId{
			RawHeader: []byte{1},
		}
		credential := []byte("credential")
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)

		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return([]peer.Peer{rpctest.MockPeer{}}, nil)
		fx.diffMock.EXPECT().Hash().Return("aabbcc").Times(2)
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil).Times(2)
		// First diff: space missing -> push. Second diff (after push) fails with a
		// transient error that is NOT ErrSpaceMissing: we must not push again and
		// must not sync trees; the round falls back to the periodic loop and Sync
		// still returns nil (per-peer errors are not fatal).
		gomock.InOrder(
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).Return(nil, nil, nil, spacesyncproto.ErrSpaceMissing),
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).Return(nil, nil, nil, context.Canceled),
		)
		fx.storageMock.EXPECT().AclStorage().Return(aclStorageMock, nil)
		fx.stateStorage.EXPECT().GetState(gomock.Any()).Return(statestorage.State{
			SettingsId:  settingsId,
			SpaceHeader: []byte{1},
		}, nil)
		fx.storageMock.EXPECT().TreeStorage(gomock.Any(), settingsId).Return(settingsStorage, nil)
		settingsStorage.EXPECT().Root(gomock.Any()).Return(objecttree.StorageChange{RawChange: nil, Id: settingsId}, nil)
		aclStorageMock.EXPECT().
			Root(gomock.Any()).
			Return(list.StorageRecord{
				Id: aclRootId,
			}, nil)
		fx.credentialProviderMock.EXPECT().
			GetCredential(gomock.Any(), spaceHeader).
			Return(credential, nil)
		// exactly one push; SyncAll must NOT be called (no EXPECT for it).
		fx.clientMock.EXPECT().
			SpacePush(gomock.Any(), newPushSpaceRequestMatcher(fx.spaceState.SpaceId, aclRootId, settingsId, credential, spaceHeader)).
			Return(nil, nil).
			Times(1)
		fx.peerManagerMock.EXPECT().SendMessage(gomock.Any(), "peerId", gomock.Any()).Return(nil)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("diff syncer sync unexpected", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		remDiff := NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock)
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return([]peer.Peer{rpctest.MockPeer{}}, nil)

		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(remDiff)).
			Return(nil, nil, nil, spacesyncproto.ErrUnexpected)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("diff syncer sync space is deleted error", func(t *testing.T) {
		fx := newHeadSyncFixture(t)
		fx.initDiffSyncer(t)
		defer fx.stop()
		mPeer := rpctest.MockPeer{}
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.peerManagerMock.EXPECT().
			GetResponsiblePeers(gomock.Any()).
			Return([]peer.Peer{mPeer}, nil)
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(nil, spacesyncproto.ErrSpaceIsDeleted)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})
}

type fullSyncAcl struct {
	syncacl.SyncAcl
	syncFull func(ctx context.Context, p peer.Peer) error
}

func (f *fullSyncAcl) SyncFull(ctx context.Context, p peer.Peer) error {
	return f.syncFull(ctx, p)
}

type fullSyncSettings struct {
	settings.Settings
	syncFull func(ctx context.Context, p peer.Peer) error
}

func (f *fullSyncSettings) SyncFull(ctx context.Context, p peer.Peer) error {
	return f.syncFull(ctx, p)
}

// gatedTreeSyncer is a tree syncer with the extension for gated rounds.
type gatedTreeSyncer struct {
	*mock_treesyncer.MockTreeSyncer
	// err is what SyncGated returns
	err error
	// onGated is called in SyncGated
	onGated func(round treesyncer.GatedRound)
	// numbers are those of the rounds, in the order of their calls
	numbers []uint64
	// gatedAt is when SyncGated was called last
	gatedAt time.Time
	rounds  []treesyncer.GatedRound
	// unchanged counts the rounds that have not compared the objects
	unchanged int
	mu        sync.Mutex
}

func (s *gatedTreeSyncer) SyncGated(_ context.Context, _ peer.Peer, round treesyncer.GatedRound) error {
	s.mu.Lock()
	// the numbers are kept apart: the tests compare what the rounds have found
	s.numbers = append(s.numbers, round.Number)
	round.Number = 0
	s.rounds = append(s.rounds, round)
	s.gatedAt = time.Now()
	s.mu.Unlock()
	if s.onGated != nil {
		s.onGated(round)
	}
	return s.err
}

func (s *gatedTreeSyncer) SyncUnchanged(_ context.Context, _ peer.Peer, round uint64) error {
	s.mu.Lock()
	s.numbers = append(s.numbers, round)
	s.mu.Unlock()
	s.unchanged++
	return nil
}

func TestDiffSyncer_PushGate(t *testing.T) {
	ctx := context.Background()
	const peerId = "peerId"

	// gated returns a fixture whose app has a push gate, the gate, and the tree syncer
	// with the extension that the diff syncer has when extended is set
	gated := func(t *testing.T, extended bool) (*headSyncFixture, *mock_syncdeps.MockPushGate, *gatedTreeSyncer) {
		fx := newHeadSyncFixture(t)
		gate := mock_syncdeps.NewMockPushGate(fx.ctrl)
		gate.EXPECT().Name().AnyTimes().Return(syncdeps.CNamePushGate)
		fx.app.Register(gate)
		fx.initDiffSyncer(t)
		syncer := &gatedTreeSyncer{MockTreeSyncer: fx.treeSyncerMock}
		if extended {
			fx.diffSyncer.treeSyncer = syncer
		}
		fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
		fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).Return(true)
		fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{rpctest.MockPeer{}}, nil)
		fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any())
		fx.diffMock.EXPECT().Hash().Return("aabbcc")
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
		return fx, gate, syncer
	}
	// differs makes the peer have the new ids, differ in the changed ones and lack the removed ones
	differs := func(fx *headSyncFixture, newIds, changedIds, removedIds []string) {
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock))).
			Return(newIds, changedIds, removedIds, nil)
		fx.deletionStateMock.EXPECT().Filter(gomock.Any()).AnyTimes().DoAndReturn(func(ids []string) []string { return ids })
	}
	// lacksSpace makes the peer answer that it has no such space
	lacksSpace := func(fx *headSyncFixture) {
		fx.diffMock.EXPECT().
			DiffBelowRoot(gomock.Any(), gomock.Eq(NewRemoteDiff(fx.spaceState.SpaceId, fx.clientMock))).
			Return(nil, nil, nil, spacesyncproto.ErrSpaceMissing)
	}

	t.Run("everything is offered to a peer that takes writes", func(t *testing.T) {
		fx, gate, syncer := gated(t, true)
		defer fx.stop()
		differs(fx, []string{"new"}, []string{"changed"}, []string{"removed"})
		gate.EXPECT().AllowPush(peerId, fx.spaceState.SpaceId).Return(true)
		fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), rpctest.MockPeer{}, []string{"removed", "changed"}, []string{"new"}).Return(nil)

		require.NoError(t, fx.diffSyncer.Sync(ctx))
		assert.Empty(t, syncer.rounds)
	})

	t.Run("what only this side has is kept apart for a peer that would refuse it", func(t *testing.T) {
		fx, gate, syncer := gated(t, true)
		defer fx.stop()
		differs(fx, []string{"new"}, []string{"changed", "aclId"}, []string{"removed", "store"})
		gate.EXPECT().AllowPush(peerId, fx.spaceState.SpaceId).Return(false)
		// the acl and the key-value store go their own way, as in every round
		fx.aclMock.EXPECT().SyncWithPeer(gomock.Any(), rpctest.MockPeer{}).Return(nil)
		fx.kvMock.EXPECT().SyncWithPeer(rpctest.MockPeer{}).Return(nil)

		require.NoError(t, fx.diffSyncer.Sync(ctx))
		assert.Equal(t, []treesyncer.GatedRound{{Existing: []string{"changed"}, Missing: []string{"new"}, Withheld: []string{"removed"}, OtherUnread: true}}, syncer.rounds)
		// a round has its number with or without the reads of the space
		require.Nil(t, fx.diffSyncer.reads)
		assert.Equal(t, []uint64{1}, syncer.numbers)
	})

	t.Run("a tree syncer without the extension gets everything", func(t *testing.T) {
		fx, gate, _ := gated(t, false)
		defer fx.stop()
		differs(fx, []string{"new"}, []string{"changed"}, []string{"removed"})
		gate.EXPECT().AllowPush(peerId, fx.spaceState.SpaceId).Return(false)
		// what only this side has stays among the existing: it is not in sync with the peer
		fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), rpctest.MockPeer{}, []string{"removed", "changed"}, []string{"new"}).Return(nil)

		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("a space is not pushed to a peer that would refuse it", func(t *testing.T) {
		fx, gate, _ := gated(t, false)
		defer fx.stop()
		lacksSpace(fx)
		gate.EXPECT().AllowPush(peerId, fx.spaceState.SpaceId).Return(false)

		// neither a credential nor a push is asked for: the mocks expect none
		require.NoError(t, fx.diffSyncer.Sync(ctx))
	})

	t.Run("the gate is told of a push the peer has refused", func(t *testing.T) {
		fx, gate, _ := gated(t, false)
		defer fx.stop()
		lacksSpace(fx)
		gate.EXPECT().AllowPush(peerId, fx.spaceState.SpaceId).Return(true)
		aclStorageMock := mock_list.NewMockStorage(fx.ctrl)
		settingsStorage := mock_objecttree.NewMockStorage(fx.ctrl)
		fx.storageMock.EXPECT().AclStorage().Return(aclStorageMock, nil)
		aclStorageMock.EXPECT().Root(gomock.Any()).Return(list.StorageRecord{Id: "aclRootId"}, nil)
		fx.stateStorage.EXPECT().GetState(gomock.Any()).Return(statestorage.State{SettingsId: "settingsId", SpaceHeader: []byte{1}}, nil)
		fx.storageMock.EXPECT().TreeStorage(gomock.Any(), "settingsId").Return(settingsStorage, nil)
		settingsStorage.EXPECT().Root(gomock.Any()).Return(objecttree.StorageChange{Id: "settingsId"}, nil)
		fx.credentialProviderMock.EXPECT().GetCredential(gomock.Any(), gomock.Any()).Return([]byte("credential"), nil)
		refusal := fmt.Errorf("refused")
		fx.clientMock.EXPECT().SpacePush(gomock.Any(), gomock.Any()).Return(nil, refusal)
		var told error
		gate.EXPECT().PushFailed(peerId, fx.spaceState.SpaceId, gomock.Any()).Do(func(_, _ string, err error) { told = err })

		require.NoError(t, fx.diffSyncer.Sync(ctx))
		assert.ErrorIs(t, told, refusal)
	})
}

// readOnlyFixture is a head sync fixture of a space whose peer refuses the writes of
// this account.
type readOnlyFixture struct {
	*headSyncFixture
	gate   *mock_syncdeps.MockPushGate
	syncer *gatedTreeSyncer
	reads  *peerReads
	// localHash is the hash of this side
	localHash string
}

const readOnlyPeriod = time.Minute

// forgotten tells that nothing read from the peer is kept.
func (fx *readOnlyFixture) forgotten(peerId string) bool {
	fx.reads.mu.Lock()
	defer fx.reads.mu.Unlock()
	st, ok := fx.reads.peers[peerId]
	return !ok || len(st.read)+len(st.asked) == 0 && !st.complete && st.walkedAt.IsZero()
}

// newReadOnlyFixture returns a fixture with a push gate, the reads of the space and,
// when extended is set, a tree syncer with the extension for gated rounds.
func newReadOnlyFixture(t *testing.T, extended bool) *readOnlyFixture {
	fx := &readOnlyFixture{headSyncFixture: newHeadSyncFixture(t), localHash: "aabbcc"}
	fx.gate = mock_syncdeps.NewMockPushGate(fx.ctrl)
	fx.gate.EXPECT().Name().AnyTimes().Return(syncdeps.CNamePushGate)
	fx.reads = &peerReads{peers: make(map[string]*peerRead), period: readOnlyPeriod}
	fx.app.Register(fx.gate).Register(fx.reads)
	fx.initDiffSyncer(t)
	fx.syncer = &gatedTreeSyncer{MockTreeSyncer: fx.treeSyncerMock}
	if extended {
		fx.diffSyncer.treeSyncer = fx.syncer
	}
	fx.aclMock.EXPECT().Id().AnyTimes().Return("aclId")
	fx.treeSyncerMock.EXPECT().ShouldSync(gomock.Any()).AnyTimes().Return(true)
	fx.peerManagerMock.EXPECT().KeepAlive(gomock.Any()).AnyTimes()
	fx.diffMock.EXPECT().Hash().AnyTimes().DoAndReturn(func() string { return fx.localHash })
	fx.deletionStateMock.EXPECT().Filter(gomock.Any()).AnyTimes().DoAndReturn(func(ids []string) []string { return ids })
	return fx
}

// round makes the next round go to the peer p, whose total hash is remoteHash, and the
// gate answer allow.
func (fx *readOnlyFixture) round(p peer.Peer, remoteHash []byte, allow bool) {
	fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{p}, nil)
	fx.gate.EXPECT().AllowPush(p.Id(), fx.spaceState.SpaceId).Return(allow)
	fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{
		DiffType: spacesyncproto.DiffType_V3,
		Results:  []*spacesyncproto.HeadSyncResult{{Hash: remoteHash}},
	}, nil)
}

// walk makes the diff be walked once, with a cloned copy of res so in-place filtering
// cannot mutate caller slices reused across rounds.
func (fx *readOnlyFixture) walk(res ldiff.Differing) {
	cloned := ldiff.Differing{
		NewIds:      slices.Clone(res.NewIds),
		ChangedIds:  slices.Clone(res.ChangedIds),
		RemovedIds:  slices.Clone(res.RemovedIds),
		RemoteHeads: slices.Clone(res.RemoteHeads),
	}
	fx.diffMock.EXPECT().DiffBelowRootWithHeads(gomock.Any(), gomock.Any()).Return(cloned, nil)
}

// later makes the last walk with the peer d older.
func (fx *readOnlyFixture) later(peerId string, d time.Duration) {
	st := fx.reads.peers[peerId]
	st.walkedAt = st.walkedAt.Add(-d)
}

func TestDiffSyncer_ReadOnly(t *testing.T) {
	ctx := context.Background()
	const peerId = "peerId"
	var (
		hashA, hashB = []byte{0xa}, []byte{0xb}
		// the peer lacks "local"
		onlyLocal = ldiff.Differing{RemovedIds: []string{"local"}}
		withheld  = treesyncer.GatedRound{Withheld: []string{"local"}}
		// the heads of the peer, and what they are in the diff
		heads = []string{"h1", "h2"}
		head  = headsHash(heads)
	)

	t.Run("with nothing to read the next rounds leave the walk out, and the tree syncer is told", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, []treesyncer.GatedRound{withheld}, fx.syncer.rounds)
		require.Zero(t, fx.syncer.unchanged)
		// the round counts from its start
		walkedAt := fx.reads.peers[peerId].walkedAt
		require.WithinDuration(t, time.Now(), walkedAt, time.Minute)
		require.True(t, walkedAt.Before(fx.syncer.gatedAt))

		// the diff mock expects no walk
		for range 2 {
			fx.round(p, hashA, false)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		assert.Len(t, fx.syncer.rounds, 1)
		assert.Equal(t, 2, fx.syncer.unchanged)
	})

	t.Run("an object that differs is asked for until it is read, then withheld", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		differs := ldiff.Differing{ChangedIds: []string{"a", "b"}, RemoteHeads: []string{head, head}, RemovedIds: []string{"local"}}
		asked := treesyncer.GatedRound{Existing: []string{"a", "b"}, Withheld: []string{"local"}}
		for range 2 {
			fx.round(p, hashA, false)
			fx.walk(differs)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		require.Equal(t, []treesyncer.GatedRound{asked, asked}, fx.syncer.rounds)

		// a request for a has brought nothing
		fx.reads.ReadDone(peerId, "a", fx.reads.ReadStarted(peerId, "a"))
		fx.round(p, hashA, false)
		fx.walk(differs)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, treesyncer.GatedRound{Existing: []string{"b"}, Withheld: []string{"local", "a"}}, fx.syncer.rounds[2])

		// the peer has told its heads of b, and this side has them
		fx.reads.PeerHeads(peerId, "b", heads)
		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Len(t, fx.syncer.rounds, 3)
		require.Equal(t, 1, fx.syncer.unchanged)

		// a round that is asked for walks: nothing is left to ask the peer for
		fx.round(p, hashA, false)
		fx.walk(differs)
		require.NoError(t, fx.diffSyncer.Sync(ctx))
		assert.Equal(t, treesyncer.GatedRound{Withheld: []string{"local", "a", "b"}}, fx.syncer.rounds[3])
	})

	t.Run("an object the peer has at other heads is asked for again", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.reads.PeerHeads(peerId, "a", heads)
		fx.round(p, hashA, false)
		fx.walk(ldiff.Differing{ChangedIds: []string{"a"}, RemoteHeads: []string{head}})
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, []treesyncer.GatedRound{{Withheld: []string{"a"}}}, fx.syncer.rounds)

		fx.round(p, hashB, false)
		fx.walk(ldiff.Differing{ChangedIds: []string{"a"}, RemoteHeads: []string{headsHash([]string{"h3"})}})
		require.NoError(t, fx.diffSyncer.Sync(ctx))
		assert.Equal(t, treesyncer.GatedRound{Existing: []string{"a"}}, fx.syncer.rounds[1])
	})

	t.Run("every round walks while this side lacks an object", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		for _, missing := range [][]string{{"a", "b"}, {"b"}, nil} {
			fx.round(p, hashA, false)
			fx.walk(ldiff.Differing{NewIds: missing})
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		assert.Equal(t, []treesyncer.GatedRound{{Missing: []string{"a", "b"}}, {Missing: []string{"b"}}, {}}, fx.syncer.rounds)

		// nothing is left to read: the diff mock expects no walk
		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Len(t, fx.syncer.rounds, 3)
		assert.Equal(t, 1, fx.syncer.unchanged)
	})

	t.Run("an object that is deleted on this side is not waited for", func(t *testing.T) {
		fx := newReadOnlyFixture(t, false)
		defer fx.stop()
		fx.deletionStateMock = mock_deletionstate.NewMockObjectDeletionState(fx.ctrl)
		fx.deletionStateMock.EXPECT().Filter(gomock.Any()).AnyTimes().DoAndReturn(func(ids []string) []string {
			return slices.DeleteFunc(ids, func(id string) bool { return id == "deleted" })
		})
		fx.diffSyncer.deletionState = fx.deletionStateMock
		fx.diffSyncer.treeSyncer = fx.syncer
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(ldiff.Differing{NewIds: []string{"deleted"}})
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, []treesyncer.GatedRound{{Missing: []string{}}}, fx.syncer.rounds)

		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Equal(t, 1, fx.syncer.unchanged)
	})

	t.Run("every round walks while the acl differs", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		for range 2 {
			fx.round(p, hashA, false)
			fx.walk(ldiff.Differing{ChangedIds: []string{"aclId"}, RemoteHeads: []string{head}})
			fx.aclMock.EXPECT().SyncWithPeer(gomock.Any(), p).Return(nil)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		assert.Equal(t, []treesyncer.GatedRound{{OtherUnread: true}, {OtherUnread: true}}, fx.syncer.rounds)
		assert.Zero(t, fx.syncer.unchanged)
	})

	t.Run("a round the tree syncer has failed is done again", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.syncer.err = fmt.Errorf("tree syncer failed")
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))

		fx.syncer.err = nil
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Len(t, fx.syncer.rounds, 2)

		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Equal(t, 1, fx.syncer.unchanged)
	})

	t.Run("a walk that fails is tried again in the next round", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.diffMock.EXPECT().DiffBelowRootWithHeads(gomock.Any(), gomock.Any()).Return(ldiff.Differing{}, fmt.Errorf("walk failed"))
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Empty(t, fx.syncer.rounds)

		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Len(t, fx.syncer.rounds, 1)
	})

	t.Run("the key-value store is asked for until it is read", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		differs := ldiff.Differing{ChangedIds: []string{"store"}, RemoteHeads: []string{"kv1"}}
		for range 2 {
			fx.round(p, hashA, false)
			fx.walk(differs)
			fx.kvMock.EXPECT().SyncWithPeer(p).Return(nil)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}

		fx.reads.ReadDone(peerId, "store", fx.reads.ReadStarted(peerId, "store"))
		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, 1, fx.syncer.unchanged)

		// read at the head of the peer: a walk asks for it no more, until the head changes
		fx.round(p, hashA, false)
		fx.walk(differs)
		require.NoError(t, fx.diffSyncer.Sync(ctx))
		fx.round(p, hashB, false)
		fx.walk(ldiff.Differing{ChangedIds: []string{"store"}, RemoteHeads: []string{"kv2"}})
		fx.kvMock.EXPECT().SyncWithPeer(p).Return(nil)
		require.NoError(t, fx.diffSyncer.Sync(ctx))
		// the tree syncer is told of the store only while it is not read
		unread := treesyncer.GatedRound{OtherUnread: true}
		assert.Equal(t, []treesyncer.GatedRound{unread, unread, {}, unread}, fx.syncer.rounds)
	})

	t.Run("a key-value store that only this side has is not asked for", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		// the key-value mock expects no sync
		fx.round(p, hashA, false)
		fx.walk(ldiff.Differing{RemovedIds: []string{"store", "local"}})
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, []treesyncer.GatedRound{withheld}, fx.syncer.rounds)

		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Equal(t, 1, fx.syncer.unchanged)
	})

	t.Run("settings that only this side has is not asked for", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(ldiff.Differing{RemovedIds: []string{"settingsId", "local"}})
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, []treesyncer.GatedRound{withheld}, fx.syncer.rounds)

		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Equal(t, 1, fx.syncer.unchanged)
	})

	t.Run("settings that differs is synced once per remote head", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		differs := ldiff.Differing{ChangedIds: []string{"settingsId"}, RemoteHeads: []string{head}}

		fx.round(p, hashA, false)
		fx.walk(differs)
		fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), p).DoAndReturn(func(context.Context, peer.Peer) error {
			assert.Equal(t, head, fx.reads.ReadStarted(peerId, "settingsId"))
			fx.reads.PeerHeads(peerId, "settingsId", heads)
			return nil
		})
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, []treesyncer.GatedRound{{}}, fx.syncer.rounds)

		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Equal(t, 1, fx.syncer.unchanged)

		// forced walk at the same remote head does not re-sync settings
		fx.round(p, hashA, false)
		fx.walk(differs)
		require.NoError(t, fx.diffSyncer.Sync(ctx))

		// a new remote settings head triggers a sync again
		heads2 := []string{"h3"}
		head2 := headsHash(heads2)
		fx.round(p, hashB, false)
		fx.walk(ldiff.Differing{ChangedIds: []string{"settingsId"}, RemoteHeads: []string{head2}})
		fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), p).DoAndReturn(func(context.Context, peer.Peer) error {
			assert.Equal(t, head2, fx.reads.ReadStarted(peerId, "settingsId"))
			fx.reads.PeerHeads(peerId, "settingsId", heads2)
			return nil
		})
		require.NoError(t, fx.diffSyncer.Sync(ctx))
		assert.Equal(t, []treesyncer.GatedRound{{}, {}, {}}, fx.syncer.rounds)
	})

	t.Run("missing settings on a refusing peer uses SyncFull with fallback, calls SyncGated on failure, and retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := newReadOnlyFixture(t, true)
			defer fx.stop()
			p := rpctest.MockPeer{}

			var syncFullErr error
			fx.diffSyncer.settings = &fullSyncSettings{
				Settings: fx.settingsMock,
				syncFull: func(_ context.Context, gotPeer peer.Peer) error {
					assert.Equal(t, p, gotPeer)
					return syncFullErr
				},
			}

			// failure schedules async fallback, still calls SyncGated with OtherUnread: true, and does not skip the next round
			var fallbackQueued atomic.Int32
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), p).AnyTimes().DoAndReturn(func(qCtx context.Context, _ peer.Peer) error {
				assert.NoError(t, qCtx.Err())
				fallbackQueued.Add(1)
				return nil
			})
			syncFullErr = fmt.Errorf("transient error")
			fx.round(p, hashA, false)
			fx.walk(ldiff.Differing{NewIds: []string{"settingsId"}})
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
			assert.Equal(t, int32(1), fallbackQueued.Load())
			require.Equal(t, []treesyncer.GatedRound{{Missing: []string{}, OtherUnread: true}}, fx.syncer.rounds)

			// missing settings has no remote head in the diff, so the round keeps OtherUnread true
			// until the next walk confirms settings is no longer missing
			syncFullErr = nil
			fx.round(p, hashA, false)
			fx.walk(ldiff.Differing{NewIds: []string{"settingsId"}})
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
			require.Equal(t, []treesyncer.GatedRound{
				{Missing: []string{}, OtherUnread: true},
				{Missing: []string{}, OtherUnread: true},
			}, fx.syncer.rounds)

			fx.round(p, hashA, false)
			fx.walk(ldiff.Differing{})
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
			require.Equal(t, []treesyncer.GatedRound{
				{Missing: []string{}, OtherUnread: true},
				{Missing: []string{}, OtherUnread: true},
				{},
			}, fx.syncer.rounds)

			fx.round(p, hashA, false)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
			assert.Equal(t, 1, fx.syncer.unchanged)
		})
	})

	t.Run("changed settings with unconfirmed or failed SyncFull schedules fallback, stays OtherUnread, and does not skip", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := newReadOnlyFixture(t, true)
			defer fx.stop()
			p := rpctest.MockPeer{}
			differs := ldiff.Differing{ChangedIds: []string{"settingsId"}, RemoteHeads: []string{head}}

			var syncFullFn func(context.Context, peer.Peer) error
			fx.diffSyncer.settings = &fullSyncSettings{
				Settings: fx.settingsMock,
				syncFull: func(syncCtx context.Context, gotPeer peer.Peer) error {
					return syncFullFn(syncCtx, gotPeer)
				},
			}

			// SyncFull returns nil without confirming the diff's remote head (e.g. partial batch)
			fx.round(p, hashA, false)
			fx.walk(differs)
			syncFullFn = func(_ context.Context, gotPeer peer.Peer) error {
				assert.Equal(t, p, gotPeer)
				fx.reads.PeerHeads(peerId, "settingsId", []string{"h_partial"})
				return nil
			}
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
			require.Equal(t, []treesyncer.GatedRound{{OtherUnread: true}}, fx.syncer.rounds)

			// SyncFull error schedules async fallback, and even if a concurrent HeadUpdate noted the head
			// it still keeps OtherUnread true and does not mark the round complete, so the next round walks instead of skipping
			var fallbackQueued atomic.Int32
			fx.settingsMock.EXPECT().SyncWithPeer(gomock.Any(), p).AnyTimes().DoAndReturn(func(qCtx context.Context, _ peer.Peer) error {
				assert.NoError(t, qCtx.Err())
				fallbackQueued.Add(1)
				return nil
			})
			fx.round(p, hashA, false)
			fx.walk(differs)
			syncFullFn = func(_ context.Context, gotPeer peer.Peer) error {
				assert.Equal(t, p, gotPeer)
				fx.reads.PeerHeads(peerId, "settingsId", heads)
				return context.DeadlineExceeded
			}
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
			assert.Equal(t, int32(1), fallbackQueued.Load())
			assert.Equal(t, []treesyncer.GatedRound{{OtherUnread: true}, {OtherUnread: true}}, fx.syncer.rounds)
			assert.Zero(t, fx.syncer.unchanged)

			// next round still walks (previous round was incomplete); head is already read so it completes cleanly without calling SyncFull
			syncFullFn = func(context.Context, peer.Peer) error {
				require.FailNow(t, "unexpected SyncFull when remote head was already read")
				return nil
			}
			fx.round(p, hashA, false)
			fx.walk(differs)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
			assert.Equal(t, []treesyncer.GatedRound{{OtherUnread: true}, {OtherUnread: true}, {}}, fx.syncer.rounds)
			assert.Zero(t, fx.syncer.unchanged)

			// subsequent round with unchanged hashes now skips
			fx.round(p, hashA, false)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
			assert.Equal(t, 1, fx.syncer.unchanged)
		})
	})

	t.Run("refusing peer without reads syncs changed settings via SyncFull, skips only-local, and skips fallback on invalid changes", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		fx.diffSyncer.reads = nil
		p := rpctest.MockPeer{}

		var (
			syncFullCalls int
			syncFullErr   error
		)
		fx.diffSyncer.settings = &fullSyncSettings{
			Settings: fx.settingsMock,
			syncFull: func(_ context.Context, gotPeer peer.Peer) error {
				assert.Equal(t, p, gotPeer)
				syncFullCalls++
				return syncFullErr
			},
		}

		fx.round(p, hashA, false)
		fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Any()).Return(nil, []string{"settingsId", "changed"}, nil, nil)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Equal(t, 1, syncFullCalls)

		fx.round(p, hashA, false)
		fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Any()).Return(nil, nil, []string{"settingsId", "local"}, nil)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Equal(t, 1, syncFullCalls)

		// ErrHasInvalidChanges must not call fx.settingsMock.SyncWithPeer fallback
		syncFullErr = objecttree.ErrHasInvalidChanges
		fx.round(p, hashA, false)
		fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Any()).Return(nil, []string{"settingsId"}, nil, nil)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Equal(t, 2, syncFullCalls)

		assert.Equal(t, []treesyncer.GatedRound{
			{Existing: []string{"changed"}},
			{Withheld: []string{"local"}},
			{Existing: []string{}, OtherUnread: true},
		}, fx.syncer.rounds)
	})

	t.Run("a new hash of the peer is walked at once, and the next round with it is not", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))

		fx.round(p, hashB, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Len(t, fx.syncer.rounds, 2)
		require.Zero(t, fx.syncer.unchanged)

		fx.round(p, hashB, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Len(t, fx.syncer.rounds, 2)
		assert.Equal(t, 1, fx.syncer.unchanged)
		// a round has its number whether it compares or not
		require.Len(t, fx.syncer.numbers, 3)
		assert.IsIncreasing(t, fx.syncer.numbers)
		assert.NotZero(t, fx.syncer.numbers[0])
		// and the round that skips is the last one for what is read from the peer
		assert.Equal(t, fx.syncer.numbers[2], fx.reads.peers[peerId].round)
	})

	t.Run("a new hash of this side is walked a period after the last walk", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))

		fx.localHash = "ddeeff"
		fx.later(peerId, readOnlyPeriod-time.Second)
		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Len(t, fx.syncer.rounds, 1)

		fx.later(peerId, time.Second)
		fx.round(p, hashA, false)
		fx.walk(ldiff.Differing{RemovedIds: []string{"local", "other"}})
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Equal(t, treesyncer.GatedRound{Withheld: []string{"local", "other"}}, fx.syncer.rounds[1])
	})

	t.Run("the same hashes are walked again once in a while", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))

		fx.later(peerId, sameHashWalkEvery-time.Second)
		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Len(t, fx.syncer.rounds, 1)

		fx.later(peerId, time.Second)
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Len(t, fx.syncer.rounds, 2)
	})

	t.Run("a round that is asked for walks, and the periodic rounds count from it", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		fx.later(peerId, readOnlyPeriod)

		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.Sync(ctx))
		require.Len(t, fx.syncer.rounds, 2)

		fx.localHash = "ddeeff"
		fx.later(peerId, readOnlyPeriod-time.Second)
		fx.round(p, hashA, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Len(t, fx.syncer.rounds, 2)
		assert.Equal(t, 1, fx.syncer.unchanged)
	})

	t.Run("of two rounds at once with a peer the one that has started last counts", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		headX, headY := headsHash([]string{"hx"}), headsHash([]string{"hy"})
		var (
			walking, walked = make(chan struct{}), make(chan struct{})
			handed, taken   = make(chan struct{}), make(chan struct{})
		)
		fx.round(p, hashA, false)
		fx.round(p, hashB, false)
		gomock.InOrder(
			// the periodic round walks before the peer has changed y, and ends its walk last
			fx.diffMock.EXPECT().DiffBelowRootWithHeads(gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, ldiff.Remote) (ldiff.Differing, error) {
					close(walking)
					<-walked
					return ldiff.Differing{ChangedIds: []string{"x"}, RemoteHeads: []string{headX}}, nil
				}),
			fx.diffMock.EXPECT().DiffBelowRootWithHeads(gomock.Any(), gomock.Any()).Return(
				ldiff.Differing{ChangedIds: []string{"x", "y"}, RemoteHeads: []string{headX, headY}}, nil),
		)
		fx.syncer.onGated = func(round treesyncer.GatedRound) {
			if slices.Contains(round.Existing, "y") {
				close(handed)
				<-taken
			}
		}
		// reached fails the test when a round does not get as far as ch
		reached := func(ch <-chan struct{}) {
			select {
			case <-ch:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "a round has stopped")
			}
		}
		run := func(round func(context.Context) error) <-chan struct{} {
			done := make(chan struct{})
			go func() {
				defer close(done)
				assert.NoError(t, round(ctx))
			}()
			return done
		}
		periodic := run(fx.diffSyncer.SyncPeriodic)
		reached(walking)
		asked := run(fx.diffSyncer.Sync)
		reached(handed)
		close(walked)
		reached(periodic)
		close(taken)
		reached(asked)
		fx.syncer.onGated = nil
		require.Len(t, fx.syncer.numbers, 2)
		assert.Greater(t, fx.syncer.numbers[0], fx.syncer.numbers[1], "the round that has started last tells first here, with the higher number")

		// x is read, and the request for y has failed: the next round walks
		fx.reads.ReadDone(peerId, "x", fx.reads.ReadStarted(peerId, "x"))
		fx.round(p, hashB, false)
		fx.walk(ldiff.Differing{ChangedIds: []string{"x", "y"}, RemoteHeads: []string{headX, headY}})
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Zero(t, fx.syncer.unchanged)
		assert.Equal(t, treesyncer.GatedRound{Existing: []string{"y"}, Withheld: []string{"x"}}, fx.syncer.rounds[2])
	})

	t.Run("a peer that takes writes again gets everything in every round, and is walked from the start when it refuses again", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))

		for range 2 {
			fx.round(p, hashA, true)
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Any()).Return(nil, nil, []string{"local"}, nil)
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), p, []string{"local"}, nil).Return(nil)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		require.True(t, fx.forgotten(peerId))

		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Len(t, fx.syncer.rounds, 2)
		assert.Zero(t, fx.syncer.unchanged)
	})

	t.Run("what was read from a peer is forgotten when it takes writes again, whatever its round comes to", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		fx.round(p, hashA, false)
		fx.walk(onlyLocal)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		require.Contains(t, fx.reads.peers, peerId)

		fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{p}, nil)
		fx.gate.EXPECT().AllowPush(peerId, fx.spaceState.SpaceId).Return(true)
		fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("failed"))
		_ = fx.diffSyncer.SyncPeriodic(ctx)
		assert.True(t, fx.forgotten(peerId))
	})

	t.Run("a peer in sync is compared in every round", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		// the hash of this side
		same := []byte{0xaa, 0xbb, 0xcc}
		for range 2 {
			fx.round(p, same, false)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		require.Equal(t, []treesyncer.GatedRound{{}, {}}, fx.syncer.rounds)
		require.Zero(t, fx.syncer.unchanged)

		// a change on this side: the peer has nothing new, so no walk before a period has passed
		fx.localHash = "ddeeff"
		fx.round(p, same, false)
		require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		assert.Len(t, fx.syncer.rounds, 2)
		assert.Equal(t, 1, fx.syncer.unchanged)
	})

	t.Run("a peer that tells no hash is walked in every round", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		p := rpctest.MockPeer{}
		for range 2 {
			fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{p}, nil)
			fx.gate.EXPECT().AllowPush(peerId, fx.spaceState.SpaceId).Return(false)
			fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).Return(&spacesyncproto.HeadSyncResponse{DiffType: spacesyncproto.DiffType_V3}, nil)
			fx.walk(onlyLocal)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		assert.Len(t, fx.syncer.rounds, 2)
	})

	t.Run("a tree syncer without the extension gets everything in every round", func(t *testing.T) {
		fx := newReadOnlyFixture(t, false)
		defer fx.stop()
		p := rpctest.MockPeer{}
		for range 3 {
			fx.round(p, hashA, false)
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Any()).Return(nil, []string{"changed"}, []string{"local"}, nil)
			fx.treeSyncerMock.EXPECT().SyncAll(gomock.Any(), p, []string{"local", "changed"}, nil).Return(nil)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		assert.True(t, fx.forgotten(peerId))
	})

	t.Run("a space without reads keeps what only this side has apart in every round", func(t *testing.T) {
		fx := newReadOnlyFixture(t, true)
		defer fx.stop()
		fx.diffSyncer.reads = nil
		p := rpctest.MockPeer{}
		for range 2 {
			fx.round(p, hashA, false)
			fx.diffMock.EXPECT().DiffBelowRoot(gomock.Any(), gomock.Any()).Return(nil, []string{"changed"}, []string{"local"}, nil)
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		}
		round := treesyncer.GatedRound{Existing: []string{"changed"}, Withheld: []string{"local"}}
		assert.Equal(t, []treesyncer.GatedRound{round, round}, fx.syncer.rounds)
	})
}

// TestDiffSyncer_ReadOnly_Diffs runs the rounds of a peer that refuses against diffs of
// both sides, filled as head sync fills them.
func TestDiffSyncer_ReadOnly_Diffs(t *testing.T) {
	ctx := context.Background()
	const peerId = "peerId"
	fx := newReadOnlyFixture(t, true)
	defer fx.stop()
	fx.stateStorage.EXPECT().SetHash(gomock.Any(), gomock.Any()).AnyTimes().Return(nil)
	fx.deletionStateMock.EXPECT().Exists(gomock.Any()).AnyTimes().Return(false)
	side := func() *DiffManager {
		return NewDiffManager(ldiff.New(32, 256), fx.storageMock, fx.aclMock, fx.headSync.log, ctx, fx.deletionStateMock)
	}
	local, remote := side(), side()
	fx.diffSyncer.diffManager = local
	set := func(dm *DiffManager, id string, heads ...string) {
		dm.UpdateHeads(headstorage.HeadsEntry{Id: id, Heads: heads})
	}
	for i := range 500 {
		id := fmt.Sprintf("tree%d", i)
		set(local, id, "head")
		set(remote, id, "head")
	}
	// this side is ahead in one tree and has one the peer lacks
	set(local, "ahead", "mine1", "mine2")
	set(remote, "ahead", "theirs1", "theirs2")
	set(local, "local", "mine")

	// requests has the number of ranges of every request of a round
	var requests []int
	p := rpctest.MockPeer{}
	round := func(periodic bool) {
		requests = requests[:0]
		fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{p}, nil)
		fx.gate.EXPECT().AllowPush(peerId, fx.spaceState.SpaceId).Return(false)
		if periodic {
			require.NoError(t, fx.diffSyncer.SyncPeriodic(ctx))
		} else {
			require.NoError(t, fx.diffSyncer.Sync(ctx))
		}
	}
	fx.clientMock.EXPECT().HeadSync(gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
		func(ctx context.Context, req *spacesyncproto.HeadSyncRequest) (*spacesyncproto.HeadSyncResponse, error) {
			requests = append(requests, len(req.Ranges))
			return HandleRangeRequest(ctx, remote.diff, req)
		})
	// the check of the hashes is one request for one range
	onlyCheck := []int{1}

	round(true)
	require.Greater(t, len(requests), 1, "the first round walks")
	require.Equal(t, []treesyncer.GatedRound{{Existing: []string{"ahead"}, Withheld: []string{"local"}}}, fx.syncer.rounds)

	// the tree tells what the peer has answered: its heads, which this side has, in the
	// order of the peer's storage
	fx.reads.PeerHeads(peerId, "ahead", []string{"theirs2", "theirs1"})
	for range 3 {
		round(true)
		require.Equal(t, onlyCheck, requests)
	}
	require.Len(t, fx.syncer.rounds, 1)
	require.Equal(t, 3, fx.syncer.unchanged)

	// a round that is asked for walks, and finds nothing to ask the peer for
	round(false)
	require.Greater(t, len(requests), 1)
	require.Equal(t, treesyncer.GatedRound{Withheld: []string{"local", "ahead"}}, fx.syncer.rounds[1])

	// the peer gets a change of the tree and a new tree: the next round walks
	set(remote, "ahead", "theirs3")
	set(remote, "new", "theirs")
	round(true)
	require.Greater(t, len(requests), 1)
	require.Equal(t, treesyncer.GatedRound{Existing: []string{"ahead"}, Missing: []string{"new"}, Withheld: []string{"local"}}, fx.syncer.rounds[2])

	// the new tree is not here yet: the next round walks again
	fx.reads.ReadDone(peerId, "ahead", fx.reads.ReadStarted(peerId, "ahead"))
	round(true)
	require.Greater(t, len(requests), 1)
	require.Equal(t, treesyncer.GatedRound{Missing: []string{"new"}, Withheld: []string{"local", "ahead"}}, fx.syncer.rounds[3])

	// with the new tree read the rounds are checks again
	set(local, "new", "theirs")
	round(true)
	require.Greater(t, len(requests), 1)
	require.Equal(t, treesyncer.GatedRound{Withheld: []string{"local", "ahead"}}, fx.syncer.rounds[4])
	round(true)
	assert.Equal(t, onlyCheck, requests)
	assert.Len(t, fx.syncer.rounds, 5)
}
