package headsync

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/kvinterfaces"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/credentialprovider"
	"github.com/anyproto/any-sync/commonspace/deletionstate"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/treemanager"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/commonspace/settings"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net/peer"
)

type DiffSyncer interface {
	// Sync runs a round with every responsible peer now
	Sync(ctx context.Context) error
	// SyncPeriodic runs the round of the periodic loop: it leaves the walk of the diff
	// out for a peer that is known to have nothing this side lacks
	SyncPeriodic(ctx context.Context) error
	Init()
	Run()
	Close()
}

const (
	logPeriodSecs              = 200
	defaultInlineSyncTimeout   = 20 * time.Second
	defaultFallbackInitialWait = 50 * time.Millisecond
	defaultFallbackRetryDelay  = 500 * time.Millisecond
	fallbackRequeueCount       = 2
)

type fallbackKey struct {
	peerId   string
	objectId string
}

type fallbackRun struct {
	queueFn   func(context.Context) error
	onAttempt func()
	objectId  string
	delay     time.Duration
}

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
		settings:           hs.settings,
		treeSyncer:         hs.treeSyncer,
		pushGate:           hs.pushGate,
		reads:              hs.reads,
	}
}

type diffSyncer struct {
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
	settings           settings.Settings
	// pushGate is nil where every peer takes every write
	pushGate syncdeps.PushGate
	// reads is nil where no round is left out
	reads               *peerReads
	inFlightFallbacks   map[fallbackKey]bool
	spaceId             string
	inlineSyncTimeout   time.Duration
	fallbackInitialWait time.Duration
	fallbackRetryDelay  time.Duration
	// rounds counts the rounds that have started
	rounds         atomic.Uint64
	fallbackWg     sync.WaitGroup
	fallbackMu     sync.Mutex
	fallbackClosed bool
}

func (d *diffSyncer) Init() {
	d.fallbackMu.Lock()
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.fallbackClosed = false
	d.fallbackMu.Unlock()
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
	return d.sync(ctx, false)
}

func (d *diffSyncer) SyncPeriodic(ctx context.Context) error {
	return d.sync(ctx, true)
}

func (d *diffSyncer) sync(ctx context.Context, periodic bool) error {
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
		if err = d.syncWithPeer(peer.CtxWithPeerAddr(ctx, p.Id()), p, periodic); err != nil {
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
	d.fallbackMu.Lock()
	d.fallbackClosed = true
	cancel := d.cancel
	d.fallbackMu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.fallbackWg.Wait()
	if d.headUpdater != nil {
		_ = d.headUpdater.Close()
	}
}

func (d *diffSyncer) syncWithPeer(ctx context.Context, p peer.Peer, periodic bool) (err error) {
	if !d.treeSyncer.ShouldSync(p.Id()) {
		return
	}
	ctx = logger.CtxWithFields(ctx, zap.String("peerId", p.Id()))
	conn, err := p.AcquireDrpcConn(ctx)
	if err != nil {
		return
	}
	defer p.ReleaseDrpcConn(ctx, conn)

	round := d.newRound(p, d.clientFactory.Client(conn))
	if d.reads != nil && !round.refuses {
		d.reads.forget(p.Id(), round.number)
	}
	opts := walkOpts{heads: round.tracked}
	if round.tracked && periodic {
		opts.skip = func(remoteHash []byte) bool {
			return d.reads.skip(p.Id(), round.number, totalHashes{local: round.localHash, remote: remoteHash}, round.startedAt)
		}
	}
	ids, err := d.diffManager.tryDiff(ctx, NewRemoteDiff(d.spaceId, round.client), opts)
	if err != nil {
		return d.onDiffError(ctx, round, err)
	}
	if ids.skipped {
		return round.gated.SyncUnchanged(ctx, p, round.number)
	}
	return d.applyDiff(ctx, round, ids)
}

// newRound starts a round with the peer.
func (d *diffSyncer) newRound(p peer.Peer, client spacesyncproto.DRPCSpaceSyncClient) (round peerRound) {
	round = peerRound{peer: p, client: client, startedAt: time.Now(), refuses: !d.pushAllowed(p.Id())}
	if round.refuses {
		round.gated, _ = d.treeSyncer.(treesyncer.GatedSyncer)
		round.tracked = round.gated != nil && d.reads != nil
	}
	round.number = d.rounds.Add(1)
	if round.tracked {
		// a change on this side after this point brings the next comparison forward
		round.localHash = d.diffManager.diff.Hash()
	}
	return round
}

// applyDiff syncs the divergent ids a walk has found with the peer: it routes the
// acl, settings and storage roots to their dedicated syncers and hands tree ids to
// treeSyncer. Settings is stripped in gated rounds (where OtherUnread tracks it) and
// kept in non-gated SyncAll lists.
func (d *diffSyncer) applyDiff(ctx context.Context, round peerRound, ids diffIds) (err error) {
	p, newIds, changedIds, removedIds := round.peer, ids.newIds, ids.changedIds, ids.removedIds
	syncAclId := d.syncAcl.Id()
	storageId := d.keyValue.DefaultStore().Id()
	settingsId := d.storage.StateStorage().SettingsId()
	totalLen := len(newIds) + len(changedIds) + len(removedIds)

	var remoteHeads map[string]string
	if round.tracked {
		// before the lists are filtered in place
		remoteHeads = ids.headsOfChanged()
	}
	// sync ACL before settings so settings validation sees any new ACL records,
	// sharing one capped child context so slow exchanges do not consume the round budget
	isAcl := slices.Contains(newIds, syncAclId) || slices.Contains(changedIds, syncAclId) || slices.Contains(removedIds, syncAclId)
	hasSettings := slices.Contains(newIds, settingsId) || slices.Contains(changedIds, settingsId) || slices.Contains(removedIds, settingsId)
	var settingsTracked, settingsFailed bool
	if isAcl || hasSettings {
		inlineCtx, cancelInline := d.inlineSyncContext(ctx)
		if isAcl {
			d.syncAclWithPeer(ctx, inlineCtx, p, syncAclId)
		}
		if hasSettings {
			settingsTracked, settingsFailed = d.syncSettings(ctx, inlineCtx, round, ids)
		}
		cancelInline()
	}

	var (
		isStorage     = false
		reservedCount = 0
	)
	onlyTrees := func(list []string) []string {
		return slices.DeleteFunc(list, func(s string) bool {
			switch s {
			case storageId:
				isStorage = true
				reservedCount++
				return true
			case syncAclId:
				reservedCount++
				return true
			case settingsId:
				if round.gated != nil {
					reservedCount++
					return true
				}
				return false
			default:
				return false
			}
		})
	}
	// not syncing ids which were removed through settings document
	filteredNew := d.deletionState.Filter(newIds)
	localIds := onlyTrees(d.deletionState.Filter(removedIds))
	// the peer has no key-value store: nothing of it to read
	storageOnlyLocal := isStorage
	missingIds := onlyTrees(filteredNew)
	differIds := onlyTrees(d.deletionState.Filter(changedIds))
	syncStorage := isStorage
	settingsUnread := settingsFailed
	gated := treesyncer.GatedRound{Existing: differIds, Missing: missingIds, Withheld: localIds}
	if round.tracked {
		var trackedStorage, trackedSettings string
		if isStorage && !storageOnlyLocal {
			trackedStorage = storageId
		}
		if settingsTracked {
			trackedSettings = settingsId
		}
		unread := d.reads.unread(p.Id(), round.number, headsOf(remoteHeads, differIds, trackedStorage, trackedSettings))
		_, syncStorage = unread[storageId]
		_, unreadSettings := unread[settingsId]
		settingsUnread = settingsFailed || unreadSettings
		// the objects that differ with nothing of the peer to read are withheld ones
		gated.Existing = nil
		for _, id := range differIds {
			if _, ok := unread[id]; ok {
				gated.Existing = append(gated.Existing, id)
			} else {
				gated.Withheld = append(gated.Withheld, id)
			}
		}
	}
	gated.OtherUnread = isAcl || syncStorage || settingsUnread
	gated.Number = round.number
	if syncStorage {
		if err = d.keyValue.SyncWithPeer(p); err != nil {
			log.Warn("failed to send storage sync message to peer", zap.String("storageId", storageId))
		}
	}

	if round.gated != nil {
		// the peer would refuse what only this side has: the tree syncer keeps it apart
		err = round.gated.SyncGated(ctx, p, gated)
	} else {
		err = d.treeSyncer.SyncAll(ctx, p, append(localIds, differIds...), missingIds)
	}
	if round.tracked {
		// complete: the handoff has left nothing to read but what the round has asked for
		d.reads.compared(p.Id(), comparison{
			at:       round.startedAt,
			hashes:   totalHashes{local: round.localHash, remote: ids.remoteHash},
			round:    round.number,
			complete: err == nil && !isAcl && !settingsFailed && len(missingIds) == 0,
		})
	}
	if err != nil {
		return err
	}
	d.log.logSyncDone(p.Id(), len(newIds), len(changedIds), len(removedIds), totalLen-reservedCount-len(localIds)-len(differIds)-len(missingIds))
	return
}

// inlineSyncContext caps the shared inline ACL and settings exchange at
// min(inlineSyncTimeout, remaining/2) so TreeSyncer and later peers retain budget.
func (d *diffSyncer) inlineSyncContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() != nil {
		return ctx, func() {}
	}
	timeout := d.inlineSyncTimeout
	if timeout <= 0 {
		timeout = defaultInlineSyncTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ctx, func() {}
		}
		timeout = min(timeout, remaining/2)
	}
	return context.WithTimeout(ctx, timeout)
}

// syncAclWithPeer synchronizes the space ACL with p, using synchronous full sync when supported
// and scheduling off-path async re-queues if synchronous sync fails.
func (d *diffSyncer) syncAclWithPeer(roundCtx, inlineCtx context.Context, p peer.Peer, syncAclId string) {
	if full, ok := d.syncAcl.(synctree.FullSyncer); ok {
		syncErr := full.SyncFull(inlineCtx, p)
		if syncErr == nil {
			return
		}
		log.Warn("failed to sync acl synchronously with peer", zap.String("aclId", syncAclId), zap.Error(syncErr))
		if errors.Is(syncErr, syncacl.ErrSyncAclClosed) {
			return
		}
		d.scheduleFallback(roundCtx, p.Id(), syncAclId, func(qCtx context.Context) error {
			return d.syncAcl.SyncWithPeer(qCtx, p)
		})
		return
	}
	if syncErr := d.syncAcl.SyncWithPeer(inlineCtx, p); syncErr != nil {
		log.Warn("failed to send acl sync message to peer", zap.String("aclId", syncAclId), zap.Error(syncErr))
	}
}

// syncSettings syncs the space settings tree synchronously before deletionState filters
// the round's tree ids, so deletions learned in this round are not handed to treeSyncer.
func (d *diffSyncer) syncSettings(roundCtx, inlineCtx context.Context, round peerRound, ids diffIds) (needTrack, failed bool) {
	settingsId := d.storage.StateStorage().SettingsId()
	missing := slices.Contains(ids.newIds, settingsId)
	changedIdx := slices.Index(ids.changedIds, settingsId)
	changed := changedIdx >= 0
	onlyLocal := slices.Contains(ids.removedIds, settingsId)
	var remoteHead string
	if round.tracked && changed && changedIdx < len(ids.remoteHeads) {
		remoteHead = ids.remoteHeads[changedIdx]
	}
	needTrack = missing || changed
	var shouldSync bool
	switch {
	case !round.refuses:
		shouldSync = missing || changed || onlyLocal
	case missing:
		shouldSync = true
	case changed:
		shouldSync = !round.tracked || !d.reads.hasRead(round.peer.Id(), settingsId, remoteHead)
	}
	if !shouldSync {
		return needTrack, false
	}
	if round.tracked && changed && remoteHead != "" {
		d.reads.ask(round.peer.Id(), round.number, settingsId, remoteHead)
	}
	if full, ok := d.settings.(synctree.FullSyncer); ok {
		if err := full.SyncFull(inlineCtx, round.peer); err != nil {
			d.log.WarnCtx(inlineCtx, "failed to sync settings with peer", zap.Error(err))
			if !shouldSkipSettingsFallback(err) {
				p := round.peer
				d.scheduleFallback(roundCtx, p.Id(), settingsId, func(qCtx context.Context) error {
					return d.settings.SyncWithPeer(qCtx, p)
				})
			}
			return needTrack, true
		}
		return needTrack, false
	}
	if err := d.settings.SyncWithPeer(inlineCtx, round.peer); err != nil {
		d.log.WarnCtx(inlineCtx, "failed to sync settings with peer", zap.Error(err))
		return needTrack, true
	}
	return needTrack, false
}

// scheduleFallback queues an async sync fallback off the caller's path on d.ctx
// and re-queues it after short delays so a responder still holding its request
// guard for the timed-out inline stream does not permanently drop the fallback.
// When roundCtx is still live, it waits briefly for Attempt 0 so the fallback
// claims a front slot in replaceableQueue ahead of TreeSyncer without blocking
// indefinitely on a contended tree or ACL lock.
func (d *diffSyncer) scheduleFallback(roundCtx context.Context, peerId, objectId string, queueFn func(context.Context) error) {
	key := fallbackKey{peerId: peerId, objectId: objectId}
	d.fallbackMu.Lock()
	if d.fallbackClosed || d.ctx == nil || d.ctx.Err() != nil {
		d.fallbackMu.Unlock()
		return
	}
	if d.inFlightFallbacks == nil {
		d.inFlightFallbacks = make(map[fallbackKey]bool)
	}
	if _, exists := d.inFlightFallbacks[key]; exists {
		d.inFlightFallbacks[key] = true
		d.fallbackMu.Unlock()
		return
	}
	d.inFlightFallbacks[key] = false
	ctx := d.ctx
	d.fallbackWg.Add(1)
	d.fallbackMu.Unlock()

	baseDelay := d.fallbackRetryDelay
	if baseDelay <= 0 {
		baseDelay = defaultFallbackRetryDelay
	}
	attempt0Done := make(chan struct{})
	var attempt0Once sync.Once
	signalAttempt0 := func() {
		attempt0Once.Do(func() { close(attempt0Done) })
	}
	go func() {
		defer d.fallbackWg.Done()
		defer signalAttempt0()
		for {
			d.runFallbackQueue(ctx, fallbackRun{
				queueFn:   queueFn,
				onAttempt: signalAttempt0,
				objectId:  objectId,
				delay:     baseDelay,
			})
			d.fallbackMu.Lock()
			if d.inFlightFallbacks[key] && !d.fallbackClosed && ctx.Err() == nil {
				d.inFlightFallbacks[key] = false
				d.fallbackMu.Unlock()
				continue
			}
			delete(d.inFlightFallbacks, key)
			d.fallbackMu.Unlock()
			return
		}
	}()

	if roundCtx.Err() != nil {
		return
	}
	waitDur := d.fallbackInitialWait
	if waitDur <= 0 {
		waitDur = defaultFallbackInitialWait
	}
	timer := time.NewTimer(waitDur)
	select {
	case <-attempt0Done:
		timer.Stop()
	case <-roundCtx.Done():
		timer.Stop()
	case <-ctx.Done():
		timer.Stop()
	case <-timer.C:
	}
}

func (d *diffSyncer) runFallbackQueue(ctx context.Context, run fallbackRun) {
	delay := run.delay
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return
		}
		err := run.queueFn(ctx)
		if attempt == 0 && run.onAttempt != nil {
			run.onAttempt()
		}
		if err != nil {
			if errors.Is(err, syncacl.ErrSyncAclClosed) ||
				errors.Is(err, synctree.ErrSyncTreeClosed) ||
				errors.Is(err, synctree.ErrSyncTreeDeleted) ||
				ctx.Err() != nil {
				return
			}
			d.log.Warn("failed to queue async sync fallback", zap.String("objectId", run.objectId), zap.Error(err))
		}
		if attempt >= fallbackRequeueCount {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
			delay *= 2
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// pushAllowed reports whether the peer would take a write of this side to the space.
func (d *diffSyncer) pushAllowed(peerId string) bool {
	return d.pushGate == nil || d.pushGate.AllowPush(peerId, d.spaceId)
}

func (d *diffSyncer) onDiffError(ctx context.Context, round peerRound, err error) error {
	if err != spacesyncproto.ErrSpaceMissing {
		return err
	}
	if round.refuses {
		// the peer would refuse the space
		return nil
	}
	// in case space is missing on peer, we should send push request
	if err = d.sendPushSpaceRequest(ctx, round.peer.Id(), round.client); err != nil {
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
	ids, err := d.diffManager.tryDiff(ctx, NewRemoteDiff(d.spaceId, round.client), walkOpts{})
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
	return d.applyDiff(ctx, round, ids)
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

// peerRound is a round of the diff with one peer.
type peerRound struct {
	startedAt time.Time
	peer      peer.Peer
	client    spacesyncproto.DRPCSpaceSyncClient
	// gated is the extension of the tree syncer, for a peer that refuses
	gated treesyncer.GatedSyncer
	// localHash is the hash of this side at the start of a tracked round
	localHash string
	// number is the number of a tracked round
	number uint64
	// refuses tells that the peer would refuse the writes of this account
	refuses bool
	// tracked tells that what is read from the peer is kept, so that a round with
	// nothing to read can be left out
	tracked bool
}

// headsOf returns the heads the peer has for the objects that head sync follows: the
// trees that differ and any extra internal objects (settings, key-value store).
func headsOf(remoteHeads map[string]string, differIds []string, extraIds ...string) map[string]string {
	heads := make(map[string]string, len(differIds)+len(extraIds))
	for _, id := range differIds {
		heads[id] = remoteHeads[id]
	}
	for _, id := range extraIds {
		if id != "" {
			heads[id] = remoteHeads[id]
		}
	}
	return heads
}

func shouldSkipSettingsFallback(err error) bool {
	if errors.Is(err, synctree.ErrSyncTreeClosed) || errors.Is(err, synctree.ErrSyncTreeDeleted) {
		return true
	}
	if errors.Is(err, list.ErrNoSuchRecord) {
		return false
	}
	return errors.Is(err, objecttree.ErrHasInvalidChanges) ||
		errors.Is(err, list.ErrInsufficientPermissions) ||
		errors.Is(err, list.ErrNoReadKey) ||
		errors.Is(err, objecttree.ErrIncorrectCid) ||
		errors.Is(err, objecttree.ErrIncorrectSignature) ||
		errors.Is(err, objecttree.ErrEmptyChange)
}
