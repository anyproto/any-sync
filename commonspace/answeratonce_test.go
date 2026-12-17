package commonspace

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net/peer"
)

// answerWait is how long a peer may take to answer in these tests. An answer at once takes
// milliseconds; a request that waits for a load ends only with this deadline.
const answerWait = 5 * time.Second

// answerPeers are two devices of one space, each the only responsible peer of the other.
type answerPeers struct {
	t        *testing.T
	fixtures []*spaceFixture
	spaces   []*space
}

func newAnswerPeers(t *testing.T) *answerPeers {
	mp := newQuietMultiPeerFixture(t, 2)
	t.Cleanup(mp.Close)
	ap := &answerPeers{t: t, fixtures: mp.peerFixtures}
	for _, fx := range mp.peerFixtures {
		sp, err := fx.app.MustComponent(RpcName).(*RpcServer).GetSpace(context.Background(), fx.process.spaceId)
		require.NoError(t, err)
		ap.spaces = append(ap.spaces, sp.(*space))
	}
	return ap
}

// newTree returns the payload of a tree that no peer stores.
func (ap *answerPeers) newTree() treestorage.TreeStorageCreatePayload {
	payload, err := ap.fixtures[0].treeManager.createPayload(context.Background(), ap.spaces[0])
	require.NoError(ap.t, err)
	return payload
}

func (ap *answerPeers) peerId(i int) string {
	return ap.fixtures[i].account.Account().PeerId
}

// holdLoads makes every load of the peer stop before it builds the tree, until the
// returned func is called or the test ends.
func (ap *answerPeers) holdLoads(i int) (release func()) {
	tm := ap.fixtures[i].treeManager
	tm.mx.Lock()
	tm.wait = true
	tm.loadStarted = make(chan struct{}, 1)
	waitLoad := tm.waitLoad
	tm.mx.Unlock()
	release = sync.OnceFunc(func() { close(waitLoad) })
	ap.t.Cleanup(release)
	return release
}

// holdSpace makes the app of the peer hold every lookup of a tree, as an app that still
// loads the space does, until the returned func is called or the test ends. held is told
// when a lookup is held.
func (ap *answerPeers) holdSpace(i int) (held chan struct{}, release func()) {
	tm := ap.fixtures[i].treeManager
	tm.mx.Lock()
	spaceLoad, held := make(chan struct{}), make(chan struct{}, 1)
	tm.spaceLoad, tm.spaceLoadHeld = spaceLoad, held
	tm.mx.Unlock()
	release = sync.OnceFunc(func() { close(spaceLoad) })
	ap.t.Cleanup(release)
	return held, release
}

// loadResult is how a load ended: with err, and ctxErr is the error its ctx had then.
type loadResult struct {
	err    error
	ctxErr error
}

// load starts the load of the tree on the peer, as an app that asks the responsible peers
// does, and returns where its result goes.
func (ap *answerPeers) load(i int, treeId string) (done chan loadResult) {
	ctx, cancel := context.WithTimeout(peer.CtxWithPeerId(context.Background(), peer.CtxResponsiblePeers), answerWait)
	ap.t.Cleanup(cancel)
	done = make(chan loadResult, 1)
	go func() {
		_, err := ap.fixtures[i].treeManager.GetTree(ctx, ap.spaces[i].Id(), treeId)
		done <- loadResult{err: err, ctxErr: ctx.Err()}
	}()
	return done
}

// loadHeld starts a load of the tree on the peer that ends only when it is let go: it has
// no deadline, and its ctx ends with the test.
func (ap *answerPeers) loadHeld(i int, treeId string) (done chan loadResult) {
	ctx, cancel := context.WithCancel(peer.CtxWithPeerId(context.Background(), peer.CtxResponsiblePeers))
	ap.t.Cleanup(cancel)
	done = make(chan loadResult, 1)
	go func() {
		_, err := ap.fixtures[i].treeManager.GetTree(ctx, ap.spaces[i].Id(), treeId)
		done <- loadResult{err: err, ctxErr: ctx.Err()}
	}()
	return done
}

// wait returns the result of the load, or fails the test when the load does not end.
func (ap *answerPeers) wait(done chan loadResult) loadResult {
	select {
	case res := <-done:
		return res
	case <-time.After(2 * answerWait):
		require.Fail(ap.t, "the load did not end")
		return loadResult{}
	}
}

// requireAnswered waits for the load and requires that it ended with the answer of a peer
// that lacks the tree, not with its own deadline.
func (ap *answerPeers) requireAnswered(done chan loadResult) {
	res := ap.wait(done)
	require.NoError(ap.t, res.ctxErr, "the load ended with its deadline: the peer did not answer")
	require.ErrorIs(ap.t, res.err, treechangeproto.ErrGetTree)
}

// waitStarted waits until a load of the peer is held, see holdLoads.
func (ap *answerPeers) waitStarted(i int) {
	tm := ap.fixtures[i].treeManager
	tm.mx.Lock()
	started := tm.loadStarted
	tm.mx.Unlock()
	select {
	case <-started:
	case <-time.After(answerWait):
		require.Fail(ap.t, "the load did not start")
	}
}

type noCollector struct{}

func (noCollector) NewResponse() syncdeps.Response { return &response.Response{} }
func (noCollector) CollectResponse(context.Context, string, string, syncdeps.Response) error {
	return nil
}

// ask sends a request for the tree from one peer to the other and returns its error.
func (ap *answerPeers) ask(from, to int, treeId string) error {
	ctx, cancel := context.WithTimeout(context.Background(), answerWait)
	defer cancel()
	sp := ap.spaces[from]
	req := synctree.NewRequest(ap.peerId(to), sp.Id(), treeId, nil, nil, nil)
	return sp.syncService.SendRequest(ctx, req, noCollector{})
}

// Two devices load the same tree, which neither stores, and each asks the other. The
// request of each lands on the other's own load of that tree.
func TestAnswerAtOnce_SameTreeInFlight(t *testing.T) {
	ap := newAnswerPeers(t)
	treeId := ap.newTree().RootRawChange.Id
	releases := []func(){ap.holdLoads(0), ap.holdLoads(1)}

	var dones []chan loadResult
	for i := range ap.fixtures {
		dones = append(dones, ap.load(i, treeId))
	}
	// both loads are in the cache of their device before either asks
	for i := range ap.fixtures {
		ap.waitStarted(i)
	}
	for _, release := range releases {
		release()
	}
	for _, done := range dones {
		ap.requireAnswered(done)
	}
}

// Two devices hold a part of the same tree and the load of each still asks peers for the
// rest. Each asks the other: the request lands on a load that is stored and not done.
func TestAnswerAtOnce_PartStoredInFlight(t *testing.T) {
	ap := newAnswerPeers(t)
	payload := ap.newTree()
	treeId := payload.RootRawChange.Id
	var (
		dones []chan loadResult
		letGo []func()
	)
	for i, sp := range ap.spaces {
		_, err := sp.storage.CreateTreeStorage(context.Background(), payload)
		require.NoError(t, err)
		// the load is held where it would ask for the rest, and marked as the loader marks it
		release := ap.holdLoads(i)
		end := sp.state.RemoteLoads.Begin(treeId)
		t.Cleanup(end)
		dones = append(dones, ap.loadHeld(i, treeId))
		ap.waitStarted(i)
		letGo = append(letGo, func() {
			end()
			release()
		})
	}
	for from := range ap.spaces {
		err := ap.ask(from, 1-from, treeId)
		require.ErrorIs(t, err, treechangeproto.ErrGetTree)
	}
	// both were answered while both loads were still held: no answer came from a load
	// that ended
	for i, done := range dones {
		select {
		case res := <-done:
			require.Failf(t, "the held load ended before it was let go", "peer %d: %v", i, res.err)
		default:
		}
	}
	for i, done := range dones {
		letGo[i]()
		res := ap.wait(done)
		require.NoError(t, res.err)
	}
}

// A device loads a tree from a device whose app still loads the space and holds every
// lookup of a tree until then. The asked device does not store the tree.
func TestAnswerAtOnce_SpaceLoads(t *testing.T) {
	ap := newAnswerPeers(t)
	treeId := ap.newTree().RootRawChange.Id
	ap.holdSpace(1)

	ap.requireAnswered(ap.load(0, treeId))
}

// The loader of a space tells the space which tree it asks peers for: the mark a request
// of a peer is answered by is the one of the real load, from the first peer asked to the
// end of the asking.
func TestAnswerAtOnce_LoadIsMarked(t *testing.T) {
	ap := newAnswerPeers(t)
	payload := ap.newTree()
	treeId := payload.RootRawChange.Id
	// the asked peer stores the tree and its app holds the lookup: the load of the
	// other stays where it asks
	_, err := ap.spaces[1].storage.CreateTreeStorage(context.Background(), payload)
	require.NoError(t, err)
	held, release := ap.holdSpace(1)

	loads := ap.spaces[0].state.RemoteLoads
	require.False(t, loads.Has(treeId))
	done := ap.load(0, treeId)
	// the request is at the peer: the mark seen now is the one of the asking, not the
	// one of the look for peers before it
	select {
	case <-held:
	case <-time.After(answerWait):
		require.Fail(t, "the request did not reach the peer")
	}
	require.True(t, loads.Has(treeId), "the load of the tree is not marked while it asks the peer")

	release()
	res := ap.wait(done)
	require.NoError(t, res.err)
	require.False(t, loads.Has(treeId))
}
