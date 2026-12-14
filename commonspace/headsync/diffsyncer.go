package headsync

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/kvinterfaces"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/credentialprovider"
	"github.com/anyproto/any-sync/commonspace/deletionstate"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/anyproto/any-sync/commonspace/object/treemanager"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/util/slice"
)

type DiffSyncer interface {
	Sync(ctx context.Context) error
	Init()
	Run()
	Close()
}

const logPeriodSecs = 200

func newDiffSyncer(hs *headSync) DiffSyncer {
	return &diffSyncer{
		diffManager:        hs.diffManager,
		spaceId:            hs.spaceId,
		storage:            hs.storage,
		peerManager:        hs.peerManager,
		clientFactory:      spacesyncproto.ClientFactoryFunc(spacesyncproto.NewDRPCSpaceSyncClient),
		credentialProvider: hs.credentialProvider,
		keyValue:           hs.keyValue,
		log:                newSyncLogger(hs.log, logPeriodSecs),
		deletionState:      hs.deletionState,
		syncAcl:            hs.syncAcl,
		treeSyncer:         hs.treeSyncer,
		pushGate:           hs.pushGate,
	}
}

type diffSyncer struct {
	spaceId            string
	diffManager        *DiffManager
	peerManager        peermanager.PeerManager
	headUpdater        *headUpdater
	treeManager        treemanager.TreeManager
	treeSyncer         treesyncer.TreeSyncer
	storage            spacestorage.SpaceStorage
	clientFactory      spacesyncproto.ClientFactory
	log                syncLogger
	ctx                context.Context
	cancel             context.CancelFunc
	deletionState      deletionstate.ObjectDeletionState
	credentialProvider credentialprovider.CredentialProvider
	keyValue           kvinterfaces.KeyValueService
	syncAcl            syncacl.SyncAcl
	// pushGate is nil where every peer takes every write
	pushGate syncdeps.PushGate
}

func (d *diffSyncer) Init() {
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.headUpdater = newHeadUpdater(d.updateHeads)
	// Subscribe here rather than in Run: app.Start finishes every component's
	// Init before the first Run, so registration cannot race a component that
	// already Run and dispatches through UpdateEntry (deletionmanager starts
	// its delete loop that way). Updates arriving before Run are buffered.
	d.storage.HeadStorage().AddObserver(d)
}

// Run starts the headUpdater goroutine, draining whatever Init buffered. The
// goroutine must not start in Init: if another component fails to Run, the
// space app never reaches headSync.Close, and it would leak together with
// everything it references (see diffSyncer fields).
func (d *diffSyncer) Run() {
	d.headUpdater.Run()
}

func (d *diffSyncer) OnUpdate(headsUpdate headstorage.HeadsEntry) {
	err := d.headUpdater.Add(headsUpdate)
	if err != nil {
		d.log.Warn("failed to add heads update", zap.Error(err))
	}
}

func (d *diffSyncer) updateHeads(update headstorage.HeadsEntry) {
	d.diffManager.UpdateHeads(update)
}

func (d *diffSyncer) Sync(ctx context.Context) error {
	// TODO: split diffsyncer into components
	st := time.Now()
	// diffing with responsible peers according to configuration
	peers, err := d.peerManager.GetResponsiblePeers(ctx)
	if err != nil {
		return err
	}
	var peerIds = make([]string, 0, len(peers))
	for _, p := range peers {
		peerIds = append(peerIds, p.Id())
	}
	d.log.DebugCtx(ctx, "start diffsync", zap.Strings("peerIds", peerIds))
	for _, p := range peers {
		if err = d.syncWithPeer(peer.CtxWithPeerAddr(ctx, p.Id()), p); err != nil {
			// suppress benign transient failures: a closed/idle connection
			// (normalized to transport.ErrConnClosed, which unwraps to
			// net.ErrClosed) or a sync deadline
			if !errors.Is(err, net.ErrClosed) && !errors.Is(err, context.DeadlineExceeded) {
				d.log.ErrorCtx(ctx, "can't sync with peer", zap.String("peer", p.Id()), zap.Error(err))
			}
		}
	}
	d.log.DebugCtx(ctx, "diff done", zap.String("spaceId", d.spaceId), zap.Duration("dur", time.Since(st)))
	d.peerManager.KeepAlive(ctx)
	return nil
}

func (d *diffSyncer) Close() {
	d.cancel()
	d.headUpdater.Close()
}

func (d *diffSyncer) syncWithPeer(ctx context.Context, p peer.Peer) (err error) {
	if !d.treeSyncer.ShouldSync(p.Id()) {
		return
	}
	ctx = logger.CtxWithFields(ctx, zap.String("peerId", p.Id()))
	conn, err := p.AcquireDrpcConn(ctx)
	if err != nil {
		return
	}
	defer p.ReleaseDrpcConn(ctx, conn)

	cl := d.clientFactory.Client(conn)
	rdiff := NewRemoteDiff(d.spaceId, cl)
	newIds, changedIds, removedIds, err := d.diffManager.TryDiff(ctx, rdiff)
	if err != nil {
		return d.onDiffError(ctx, p, cl, err)
	}
	return d.applyDiff(ctx, p, newIds, changedIds, removedIds)
}

// applyDiff syncs the divergent ids resolved by a successful TryDiff round with
// the peer: it routes the acl/storage roots to their dedicated syncers and hands
// the remaining tree ids to treeSyncer.
func (d *diffSyncer) applyDiff(ctx context.Context, p peer.Peer, newIds, changedIds, removedIds []string) (err error) {
	syncAclId := d.syncAcl.Id()
	storageId := d.keyValue.DefaultStore().Id()
	totalLen := len(newIds) + len(changedIds) + len(removedIds)
	var (
		isStorage = false
		isAcl     = false
	)
	// treeSyncer should not get acl id, that's why we filter existing ids
	onlyTrees := func(ids []string) []string {
		return slice.DiscardFromSlice(ids, func(s string) bool {
			if s == storageId {
				isStorage = true
				return true
			}
			if s == syncAclId {
				isAcl = true
				return true
			}
			return false
		})
	}
	// not syncing ids which were removed through settings document
	missingIds := d.deletionState.Filter(newIds)
	localIds := onlyTrees(d.deletionState.Filter(removedIds))
	differIds := onlyTrees(d.deletionState.Filter(changedIds))
	// if we removed acl head from the list
	if isAcl {
		if syncErr := d.syncAcl.SyncWithPeer(ctx, p); syncErr != nil {
			log.Warn("failed to send acl sync message to peer", zap.String("aclId", syncAclId))
		}
	}
	if isStorage {
		if err = d.keyValue.SyncWithPeer(p); err != nil {
			log.Warn("failed to send storage sync message to peer", zap.String("storageId", storageId))
		}
	}

	if gated, ok := d.treeSyncer.(treesyncer.GatedSyncer); ok && !d.pushAllowed(p.Id()) {
		// the peer would refuse what only this side has: the tree syncer keeps it apart
		err = gated.SyncGated(ctx, p, treesyncer.GatedRound{Existing: differIds, Missing: missingIds, Withheld: localIds})
	} else {
		err = d.treeSyncer.SyncAll(ctx, p, append(localIds, differIds...), missingIds)
	}
	if err != nil {
		return err
	}
	d.log.logSyncDone(p.Id(), len(newIds), len(changedIds), len(removedIds), totalLen-len(localIds)-len(differIds)-len(missingIds))
	return
}

// pushAllowed reports whether the peer would take a write of this side to the space.
func (d *diffSyncer) pushAllowed(peerId string) bool {
	return d.pushGate == nil || d.pushGate.AllowPush(peerId, d.spaceId)
}

func (d *diffSyncer) onDiffError(ctx context.Context, p peer.Peer, cl spacesyncproto.DRPCSpaceSyncClient, err error) error {
	if err != spacesyncproto.ErrSpaceMissing {
		return err
	}
	if !d.pushAllowed(p.Id()) {
		// the peer would refuse the space
		return nil
	}
	// in case space is missing on peer, we should send push request
	if err = d.sendPushSpaceRequest(ctx, p.Id(), cl); err != nil {
		return err
	}
	// SpacePush only registers the space on the peer (header + acl root + settings
	// root) — it does NOT transfer object trees. Without an immediate follow-up the
	// trees would be uploaded only on the next periodic head-sync round (a full
	// SyncPeriod later), leaving a window in which the peer has the space but none
	// of its trees, so a freshly-joined client requesting them gets "tree not
	// found" until then. Now that the peer holds the space, run one more diff in
	// the same flow so treeSyncer uploads the trees immediately.
	//
	// Guard against a tight loop: if the peer has not yet committed the space (a
	// rare race), TryDiff returns ErrSpaceMissing again — we then fall back to the
	// periodic round rather than pushing again (note we call applyDiff directly,
	// not onDiffError, so a repeated ErrSpaceMissing cannot recurse).
	newIds, changedIds, removedIds, err := d.diffManager.TryDiff(ctx, NewRemoteDiff(d.spaceId, cl))
	if err != nil {
		// A repeated ErrSpaceMissing means the peer has not committed the space
		// yet (the rare race noted above): silently fall back to the periodic
		// round. Any other error is a genuine follow-up failure — surface it the
		// same way the first-round path does (Sync logs per-peer errors) instead
		// of swallowing it.
		if err != spacesyncproto.ErrSpaceMissing {
			d.log.WarnCtx(ctx, "follow-up diff after space push failed", zap.Error(err))
		}
		return nil
	}
	return d.applyDiff(ctx, p, newIds, changedIds, removedIds)
}

func (d *diffSyncer) sendPushSpaceRequest(ctx context.Context, peerId string, cl spacesyncproto.DRPCSpaceSyncClient) (err error) {
	aclStorage, err := d.storage.AclStorage()
	if err != nil {
		return
	}

	root, err := aclStorage.Root(ctx)
	if err != nil {
		return
	}

	state, err := d.storage.StateStorage().GetState(ctx)
	if err != nil {
		return
	}

	settingsStorage, err := d.storage.TreeStorage(ctx, state.SettingsId)
	if err != nil {
		return
	}
	spaceSettingsRoot, err := settingsStorage.Root(ctx)
	if err != nil {
		return
	}

	raw := &spacesyncproto.RawSpaceHeaderWithId{RawHeader: state.SpaceHeader, Id: state.SpaceId}
	cred, err := d.credentialProvider.GetCredential(ctx, raw)
	if err != nil {
		return
	}
	spacePayload := &spacesyncproto.SpacePayload{
		SpaceHeader:            raw,
		AclPayload:             root.RawRecord,
		AclPayloadId:           root.Id,
		SpaceSettingsPayload:   spaceSettingsRoot.RawChange,
		SpaceSettingsPayloadId: spaceSettingsRoot.Id,
	}
	_, err = cl.SpacePush(ctx, &spacesyncproto.SpacePushRequest{
		Payload:    spacePayload,
		Credential: cred,
	})
	if err != nil {
		d.log.WarnCtx(ctx, "space push failed", zap.Error(err))
		if d.pushGate != nil {
			d.pushGate.PushFailed(peerId, d.spaceId, err)
		}
		return
	}
	d.log.InfoCtx(ctx, "space push completed successfully")
	if e := d.subscribe(ctx, peerId); e != nil {
		d.log.WarnCtx(ctx, "error subscribing for space", zap.Error(e))
	}
	return
}

func (d *diffSyncer) subscribe(ctx context.Context, peerId string) (err error) {
	var msg = &spacesyncproto.SpaceSubscription{
		SpaceIds: []string{d.spaceId},
		Action:   spacesyncproto.SpaceSubscriptionAction_Subscribe,
	}
	payload, err := msg.MarshalVT()
	if err != nil {
		return
	}
	return d.peerManager.SendMessage(ctx, peerId, &spacesyncproto.ObjectSyncMessage{
		Payload: payload,
	})
}
