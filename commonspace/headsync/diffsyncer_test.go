package headsync

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app/ldiff"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/statestorage"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/mock_list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer/mock_treesyncer"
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
			Return([]string{"new"}, []string{"changed"}, nil, nil)
		fx.deletionStateMock.EXPECT().Filter([]string{"new"}).Return([]string{"new"}).Times(1)
		fx.deletionStateMock.EXPECT().Filter([]string{"changed"}).Return([]string{"changed", "aclId"}).Times(1)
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

// gatedTreeSyncer is a tree syncer with the extension for gated rounds.
type gatedTreeSyncer struct {
	*mock_treesyncer.MockTreeSyncer
	rounds []treesyncer.GatedRound
}

func (s *gatedTreeSyncer) SyncGated(_ context.Context, _ peer.Peer, round treesyncer.GatedRound) error {
	s.rounds = append(s.rounds, round)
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
		assert.Equal(t, []treesyncer.GatedRound{{Existing: []string{"changed"}, Missing: []string{"new"}, Withheld: []string{"removed"}}}, syncer.rounds)
	})

	t.Run("a tree syncer without the extension gets everything", func(t *testing.T) {
		fx, _, _ := gated(t, false)
		defer fx.stop()
		differs(fx, []string{"new"}, []string{"changed"}, []string{"removed"})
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
