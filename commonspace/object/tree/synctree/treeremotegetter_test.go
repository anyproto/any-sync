package synctree

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/peermanager/mock_peermanager"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peer/mock_peer"
)

type treeRemoteGetterFixture struct {
	ctrl *gomock.Controller

	treeGetter     treeRemoteGetter
	syncClientMock *mock_synctree.MockSyncClient
	peerGetterMock *mock_peermanager.MockPeerManager
}

func newTreeRemoteGetterFixture(t *testing.T) *treeRemoteGetterFixture {
	ctrl := gomock.NewController(t)
	syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
	peerGetterMock := mock_peermanager.NewMockPeerManager(ctrl)
	treeGetter := treeRemoteGetter{
		deps: BuildDeps{
			SyncClient: syncClientMock,
			PeerGetter: peerGetterMock,
		},
		treeId: "treeId",
	}
	return &treeRemoteGetterFixture{
		ctrl:           ctrl,
		treeGetter:     treeGetter,
		syncClientMock: syncClientMock,
		peerGetterMock: peerGetterMock,
	}
}

func (fx *treeRemoteGetterFixture) stop() {
	fx.ctrl.Finish()
}

func setCollector(t *testing.T, coll *fullResponseCollector) {
	prev := createCollector
	createCollector = func(deps BuildDeps) *fullResponseCollector {
		return coll
	}
	t.Cleanup(func() { createCollector = prev })
}

func TestTreeRemoteGetter(t *testing.T) {
	ctx := context.Background()
	peerId := "peerId"
	treeRequest := &objectmessages.Request{}

	t.Run("responsible peers", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		mockPeer := mock_peer.NewMockPeer(fx.ctrl)
		coll := newFullResponseCollector(BuildDeps{})
		setCollector(t, coll)
		tCtx := peer.CtxWithPeerId(ctx, "*")
		mockPeer.EXPECT().Id().AnyTimes().Return(peerId)
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return([]peer.Peer{mockPeer}, nil)
		fx.syncClientMock.EXPECT().CreateNewTreeRequest("peerId", "treeId").Return(treeRequest)
		fx.syncClientMock.EXPECT().SendTreeRequest(gomock.Any(), treeRequest, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ syncdeps.Request, collector syncdeps.ResponseCollector) error {
				require.Same(t, coll, collector)
				return nil
			})
		retColl, final, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.NoError(t, err)
		require.False(t, final)
		require.Same(t, coll, retColl)
	})

	t.Run("request fails", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		mockPeer := mock_peer.NewMockPeer(fx.ctrl)
		coll := newFullResponseCollector(BuildDeps{})
		setCollector(t, coll)
		tCtx := peer.CtxWithPeerId(ctx, "*")
		mockPeer.EXPECT().Id().AnyTimes().Return(peerId)
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return([]peer.Peer{mockPeer}, nil)
		fx.syncClientMock.EXPECT().CreateNewTreeRequest("peerId", "treeId").Return(treeRequest)
		fx.syncClientMock.EXPECT().SendTreeRequest(gomock.Any(), treeRequest, gomock.Any()).Return(fmt.Errorf("error"))
		_, final, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.Error(t, err)
		require.False(t, final)
	})

	t.Run("no responsible peers", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		tCtx := peer.CtxWithPeerId(ctx, "*")
		fx.peerGetterMock.EXPECT().GetResponsiblePeers(tCtx).Return(nil, nil)
		_, final, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.ErrorIs(t, err, ErrNoResponsiblePeers)
		require.False(t, final)
	})

	t.Run("probe deps send a probe request instead of a full one", func(t *testing.T) {
		fx := newTreeRemoteGetterFixture(t)
		defer fx.stop()
		fx.treeGetter.deps.Probe = true
		coll := newFullResponseCollector(BuildDeps{})
		setCollector(t, coll)
		tCtx := peer.CtxWithPeerId(ctx, peerId)
		fx.syncClientMock.EXPECT().SendTreeRequest(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, rq any, _ any) error {
				req, ok := rq.(*objectmessages.Request)
				require.True(t, ok)
				protoMsg, err := req.Proto()
				require.NoError(t, err)
				treeMsg := &treechangeproto.TreeSyncMessage{}
				require.NoError(t, treeMsg.UnmarshalVT(protoMsg.(*spacesyncproto.ObjectSyncMessage).Payload))
				fullReq := treeMsg.GetContent().GetFullSyncRequest()
				require.NotNil(t, fullReq)
				require.True(t, fullReq.Probe)
				return nil
			})
		retColl, _, err := fx.treeGetter.treeRequestLoop(tCtx)
		require.NoError(t, err)
		require.Same(t, coll, retColl)
	})
}
