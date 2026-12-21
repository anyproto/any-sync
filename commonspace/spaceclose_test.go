package commonspace

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/config"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/commonspace/peermanager/mock_peermanager"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	syncservice "github.com/anyproto/any-sync/commonspace/sync"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/any-sync/testutil/anymock"
	"github.com/anyproto/any-sync/util/syncqueues"
)

type closeTestConfig struct{ config.Config }

func (c closeTestConfig) Init(*app.App) error     { return nil }
func (c closeTestConfig) Name() string            { return "config" }
func (c closeTestConfig) GetSpace() config.Config { return c.Config }

type closeTestRequest struct{}

func (closeTestRequest) PeerId() string                { return "peerId" }
func (closeTestRequest) ObjectId() string              { return "objectId" }
func (closeTestRequest) Proto() (proto.Message, error) { return nil, nil }
func (closeTestRequest) MsgSize() uint64               { return 0 }

// closeTestHandler blocks every ApplyRequest until its ctx ends, then works
// one more second.
type closeTestHandler struct {
	inside  atomic.Int32
	entered chan context.Context
}

func (h *closeTestHandler) Init(*app.App) error { return nil }
func (h *closeTestHandler) Name() string        { return syncdeps.CName }
func (h *closeTestHandler) HandleHeadUpdate(ctx context.Context, m drpc.Message) (syncdeps.Request, error) {
	return nil, nil
}
func (h *closeTestHandler) HandleStreamRequest(ctx context.Context, rq syncdeps.Request, u syncdeps.QueueSizeUpdater, s func(proto.Message) error) (syncdeps.Request, error) {
	return nil, nil
}
func (h *closeTestHandler) ApplyRequest(ctx context.Context, rq syncdeps.Request, rs syncdeps.RequestSender) error {
	h.inside.Add(1)
	defer h.inside.Add(-1)
	h.entered <- ctx
	<-ctx.Done()
	time.Sleep(time.Second)
	return ctx.Err()
}
func (h *closeTestHandler) SendStreamRequest(ctx context.Context, rq syncdeps.Request, r func(drpc.Stream) error) error {
	return nil
}

// lateComponent stands for a component registered after the sync service:
// it records what it sees when the app closes it.
type lateComponent struct {
	h              *closeTestHandler
	callCtx        context.Context
	insideAtClose  int32
	cancelledFirst bool
}

func (p *lateComponent) Init(*app.App) error       { return nil }
func (p *lateComponent) Name() string              { return "test.latecomponent" }
func (p *lateComponent) Run(context.Context) error { return nil }
func (p *lateComponent) Close(context.Context) error {
	p.insideAtClose = p.h.inside.Load()
	p.cancelledFirst = p.callCtx != nil && p.callCtx.Err() != nil
	return nil
}

func newCloseTestSpace(t *testing.T, timeout time.Duration) (*space, *closeTestHandler, *lateComponent) {
	ctrl := gomock.NewController(t)
	nc := mock_nodeconf.NewMockService(ctrl)
	anymock.ExpectComp(nc.EXPECT(), nodeconf.CName)
	nc.EXPECT().Configuration().Return(nodeconf.Configuration{})
	pm := mock_peermanager.NewMockPeerManager(ctrl)
	anymock.ExpectComp(pm.EXPECT(), peermanager.CName)

	parent := &app.App{}
	parent.Register(&accounttest.AccountTestService{}).
		Register(closeTestConfig{config.Config{HandlersCloseTimeout: int(timeout / time.Second)}}).
		Register(nc).
		Register(syncqueues.New())
	require.NoError(t, parent.Start(context.Background()))
	synctest.Wait()
	h := &closeTestHandler{entered: make(chan context.Context, 1)}
	probe := &lateComponent{h: h}
	ss := syncservice.NewSyncService()
	state := &spacestate.SpaceState{SpaceId: "spaceId", SpaceIsClosed: &atomic.Bool{}, TreesUsed: &atomic.Int32{}}
	spaceApp := parent.ChildApp()
	// the order of the space service: handler, sync service, then the components that use it
	spaceApp.Register(pm).Register(state).Register(h).Register(ss).Register(probe)
	require.NoError(t, spaceApp.Start(context.Background()))
	sp := &space{state: state, app: spaceApp, syncService: ss}
	t.Cleanup(func() { _ = parent.Close(context.Background()) })
	return sp, h, probe
}

func TestSpace_CloseStopsHandlersBeforeComponents(t *testing.T) {
	t.Run("with a timeout the call has left before later components close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp, h, probe := newCloseTestSpace(t, 3*time.Second)
			require.NoError(t, sp.syncService.QueueRequest(context.Background(), closeTestRequest{}))
			probe.callCtx = <-h.entered
			require.NoError(t, sp.Close())
			assert.Zero(t, probe.insideAtClose, "a handler call is still running when a later component closes")
		})
	})
	t.Run("with no timeout the call is cancelled before later components close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp, h, probe := newCloseTestSpace(t, 0)
			require.NoError(t, sp.syncService.QueueRequest(context.Background(), closeTestRequest{}))
			probe.callCtx = <-h.entered
			require.NoError(t, sp.Close())
			assert.True(t, probe.cancelledFirst, "the call is not cancelled when a later component closes")
			synctest.Wait()
			time.Sleep(2 * time.Second)
		})
	})
}
