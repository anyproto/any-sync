package synctree

import (
	"context"
	"errors"
	"io"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/commonspace/internal/gateorder"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/net/peer"
)

var (
	ErrNoResponsiblePeers = errors.New("no responsible peers")

	errDeletedWhileStored = errors.New("tree is deleted and a part of it is stored")
	// errNotStored is what storedTree is told to return for a tree that is not stored
	errNotStored = errors.New("tree is not stored")
)

type treeGetter interface {
	getTree(ctx context.Context) (treeStorage objecttree.Storage, peerId string, err error)
}

type treeRemoteGetter struct {
	deps   BuildDeps
	treeId string
}

var createCollector = newFullResponseCollector

func (t treeRemoteGetter) getPeers(ctx context.Context) (peerIds []string, err error) {
	peerId, err := peer.CtxPeerId(ctx)
	if err != nil {
		return nil, err
	}
	if peerId != peer.CtxResponsiblePeers {
		peerIds = []string{peerId}
		return
	}

	log.InfoCtx(ctx, "use responsible peers")
	respPeers, err := t.deps.PeerGetter.GetResponsiblePeers(ctx)
	if err != nil {
		return
	}
	if len(respPeers) == 0 {
		err = ErrNoResponsiblePeers
		return
	}
	for _, p := range respPeers {
		peerIds = append(peerIds, p.Id())
	}
	return
}

func peerIdOf(peerId string) string {
	return peerId
}

func (t treeRemoteGetter) newRequest(peerId string, tree objecttree.ObjectTree) (*objectmessages.Request, error) {
	switch {
	case tree != nil:
		tree.Lock()
		defer tree.Unlock()
		return t.deps.SyncClient.CreateFullSyncRequest(peerId, tree)
	case t.deps.Probe:
		return NewProbeRequest(peerId, t.deps.SpaceId, t.treeId), nil
	default:
		return t.deps.SyncClient.CreateNewTreeRequest(peerId, t.treeId), nil
	}
}

// treeRequest asks one peer: for the tree, or for what the collector lacks of it.
func (t treeRemoteGetter) treeRequest(ctx context.Context, peerId string, collector *fullResponseCollector) error {
	req, err := t.newRequest(peerId, collector.objectTree)
	if err != nil {
		return err
	}
	if err = t.deps.SyncClient.SendTreeRequest(ctx, req, collector); err != nil {
		collector.resetHeld()
		return err
	}
	return collector.finish(peerId, t.treeId)
}

// treeRequestLoop asks the candidates in turn until one gives the tree. When a candidate
// gives a part of it, the others are asked for the rest until one gives it, and the part
// is a success if none has it and the tree was not deleted meanwhile. A request lasts as
// long as the caller waits and the connection of the peer lives. A final error is not a
// peer's lack of the tree: the caller is done, or the validator refused the tree.
func (t treeRemoteGetter) treeRequestLoop(ctx context.Context) (collector *fullResponseCollector, final bool, err error) {
	peerIds, err := t.getPeers(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, true, ctxErr
		}
		return nil, false, err
	}
	// when no candidate has the tree the error is the one of the first candidate in the
	// order the app gave, whatever order they are asked in
	var (
		firstPeerId = peerIds[0]
		firstErr    error
	)
	if len(peerIds) > 1 {
		peerIds = gateorder.AllowedFirst(t.deps.PushGate, t.deps.SpaceId, peerIds, peerIdOf)
	}
	collector = createCollector(t.deps)
	for _, peerId := range peerIds {
		gave := collector.gave
		err = t.treeRequest(ctx, peerId, collector)
		// the peer gave the tree or the rest of it; one asked for the rest that ends its
		// stream with nothing new is behind or at the same heads: another may have more
		if err == nil && collector.gave > gave {
			return collector, false, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return collector, true, ctxErr
		}
		if collector.validateErr != nil {
			return collector, !collector.storedMeanwhile(), collector.validateErr
		}
		log.DebugCtx(ctx, "peer did not give the tree", zap.String("treeId", t.treeId), zap.String("peerId", peerId), zap.Error(err))
		if firstErr == nil && peerId == firstPeerId {
			firstErr = err
		}
	}
	if collector.objectTree == nil {
		// a candidate that ends its stream with no error and no response gave nothing
		if firstErr == nil {
			firstErr = io.EOF
		}
		return collector, false, firstErr
	}
	if err = checkTreeDeleted(ctx, t.treeId, t.deps.SpaceStorage); err != nil {
		return collector, true, deletedMeanwhile(ctx, err)
	}
	return collector, false, nil
}

// deletedMeanwhile returns the error of a load that stored the tree and finds it deleted
// at its last check, which gave checkErr. A caller that waits to delete the tree takes
// ErrTreeStorageAlreadyDeleted for nothing stored, so the error is another one: the tree
// stays queued and what is stored is deleted with it at the next round of deletions.
func deletedMeanwhile(ctx context.Context, checkErr error) error {
	// a read the caller interrupts fails with an error of the storage
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(checkErr, spacestorage.ErrTreeStorageAlreadyDeleted) {
		return errDeletedWhileStored
	}
	return checkErr
}

func (t treeRemoteGetter) getTree(ctx context.Context) (treeStorage objecttree.Storage, peerId string, err error) {
	treeStorage, err = t.deps.SpaceStorage.TreeStorage(ctx, t.treeId)
	if err == nil || !errors.Is(err, treestorage.ErrUnknownTreeId) {
		return
	}
	if err = t.checkNotDeleted(ctx); err != nil {
		return nil, "", err
	}
	// a load with no peer in its context asks nobody: it is not marked, the storage was just
	// read, and the tree is unknown
	if _, err = peer.CtxPeerId(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", ctxErr
		}
		return nil, "", treestorage.ErrUnknownTreeId
	}
	// a peer asked here may ask this side for the same tree: its request must not wait
	// for this load. The mark starts before the peers are looked for, which may wait,
	// and ends before the tree is built.
	defer t.deps.RemoteLoads.Begin(t.treeId)()
	// a request that found the tree stored and not marked waits for this load: another
	// writer stored the tree after the lookup above and before the mark. The request
	// reads the storage before the mark, so this lookup, after the mark, finds that tree
	// and the load asks nobody.
	// Deletion is read again with it: a deletion that ended since the check above left
	// nothing stored, and peers are not asked for a deleted tree.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, "", ctxErr
	}
	treeStorage, peerId, err = t.storedTree(ctx, errNotStored)
	if !errors.Is(err, errNotStored) {
		return
	}

	collector, final, err := t.treeRequestLoop(ctx)
	if err == nil {
		return collector.objectTree.Storage(), collector.holder(), nil
	}
	if final {
		return nil, "", err
	}
	return t.storedTree(ctx, err)
}

// checkNotDeleted is the check of deletion after the first lookup found no tree. A tree
// that is deleted may be stored by now, as a child of a deleted tree is stored and marked
// in one write: ErrTreeStorageAlreadyDeleted is returned only when the storage confirms
// that nothing is stored.
func (t treeRemoteGetter) checkNotDeleted(ctx context.Context) error {
	deletedErr := checkTreeDeleted(ctx, t.treeId, t.deps.SpaceStorage)
	if deletedErr == nil {
		return nil
	}
	// a read the caller interrupts fails with an error of the storage
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if !errors.Is(deletedErr, spacestorage.ErrTreeStorageAlreadyDeleted) {
		return deletedErr
	}
	_, err := t.deps.SpaceStorage.TreeStorage(ctx, t.treeId)
	switch {
	case err == nil:
		return deletedMeanwhile(ctx, deletedErr)
	case ctx.Err() != nil:
		return ctx.Err()
	case !errors.Is(err, treestorage.ErrUnknownTreeId):
		return err
	default:
		return deletedErr
	}
}

// storedTree returns the tree that another writer stored during the load. There is no
// peer to return with it: it comes from this side. When the storage has no such tree the
// error is loadErr.
func (t treeRemoteGetter) storedTree(ctx context.Context, loadErr error) (treeStorage objecttree.Storage, peerId string, err error) {
	deletedErr := checkTreeDeleted(ctx, t.treeId, t.deps.SpaceStorage)
	treeStorage, err = t.deps.SpaceStorage.TreeStorage(ctx, t.treeId)
	switch {
	case err == nil && deletedErr == nil:
		// the tree may be stored after the check above and deleted with that same write,
		// as a child of a deleted tree is
		if deletedErr = checkTreeDeleted(ctx, t.treeId, t.deps.SpaceStorage); deletedErr != nil {
			return nil, "", deletedMeanwhile(ctx, deletedErr)
		}
		return treeStorage, "", nil
	case ctx.Err() != nil:
		return nil, "", ctx.Err()
	case err == nil:
		return nil, "", deletedMeanwhile(ctx, deletedErr)
	case !errors.Is(err, treestorage.ErrUnknownTreeId):
		return nil, "", err
	// only a lookup that finds no tree lets the error of a deleted tree through: it
	// tells a deleter that nothing is stored
	case deletedErr != nil:
		return nil, "", deletedErr
	default:
		return nil, "", loadErr
	}
}
