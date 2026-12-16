package commonspace

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/config"
	"github.com/anyproto/any-sync/commonspace/credentialprovider"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/treemanager"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/anyproto/any-sync/commonspace/spacepayloads"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/sync/synctest"
	"github.com/anyproto/any-sync/commonspace/syncstatus"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/anyproto/any-sync/nodeconf/testconf"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/anyproto/any-sync/util/syncqueues"
)

func mockDeps() Deps {
	return Deps{
		TreeSyncer:     mockTreeSyncer{},
		SyncStatus:     syncstatus.NewNoOpSyncStatus(),
		recordVerifier: recordverifier.NewValidateFull(),
	}
}

func createTree(t *testing.T, ctx context.Context, spc Space, acc *accountdata.AccountKeys) string {
	bytes := make([]byte, 32)
	rand.Read(bytes)
	doc, err := spc.TreeBuilder().CreateTree(ctx, objecttree.ObjectTreeCreatePayload{
		PrivKey:     acc.SignKey,
		ChangeType:  "some",
		SpaceId:     spc.Id(),
		IsEncrypted: false,
		Seed:        bytes,
		Timestamp:   time.Now().Unix(),
	})
	require.NoError(t, err)
	tr, err := spc.TreeBuilder().PutTree(ctx, doc, nil)
	require.NoError(t, err)
	tr.Close()
	return tr.Id()
}

type storeSetter interface {
	SetStore(id string, store anystore.DB)
}

func TestSpaceDeleteIdsMarkDeleted(t *testing.T) {
	fx := newFixture(t)
	acc := fx.account.Account()
	rk := crypto.NewAES()
	privKey, _, _ := crypto.GenerateRandomEd25519KeyPair()
	ctx := context.Background()
	totalObjs := 100

	// creating space
	sp, err := fx.spaceService.CreateSpace(ctx, spacepayloads.SpaceCreatePayload{
		SigningKey:     acc.SignKey,
		SpaceType:      "type",
		ReadKey:        rk,
		MetadataKey:    privKey,
		ReplicationKey: 10,
		MasterKey:      acc.PeerKey,
	})
	require.NoError(t, err)
	require.NotNil(t, sp)

	// initializing space
	spc, err := fx.spaceService.NewSpace(ctx, sp, mockDeps())
	require.NoError(t, err)
	require.NotNil(t, spc)
	// adding space to tree manager
	fx.treeManager.space = spc
	err = spc.Init(ctx)
	require.NoError(t, err)
	close(fx.treeManager.waitLoad)

	anyStore := spc.Storage().AnyStore()
	newStore := objecttree.CopyStore(ctx, t, anyStore.(objecttree.TestStore), "store")

	var ids []string
	for i := 0; i < totalObjs; i++ {
		id := createTree(t, ctx, spc, acc)
		ids = append(ids, id)
	}
	// deleting trees, this will prepare the document to have all the deletion changes
	for _, id := range ids {
		err = spc.DeleteTree(ctx, id)
		require.NoError(t, err)
	}
	settingsId := spc.Storage().StateStorage().SettingsId()
	settingsStorage, err := spc.Storage().TreeStorage(ctx, settingsId)
	require.NoError(t, err)
	var allChanges []objecttree.StorageChange
	err = settingsStorage.GetAfterOrder(ctx, "", func(ctx context.Context, change objecttree.StorageChange) (shouldContinue bool, err error) {
		rawCh := make([]byte, len(change.RawChange))
		copy(rawCh, change.RawChange)
		change.RawChange = rawCh
		allChanges = append(allChanges, change)
		return true, nil
	})
	require.NoError(t, err)
	heads, err := settingsStorage.Heads(ctx)
	require.NoError(t, err)
	commonSnapshot, err := settingsStorage.CommonSnapshot(ctx)
	require.NoError(t, err)
	newStorage, err := spacestorage.New(ctx, spc.Id(), newStore)
	require.NoError(t, err)
	newSettingsStorage, err := newStorage.TreeStorage(ctx, settingsId)
	require.NoError(t, err)
	err = newSettingsStorage.AddAllNoError(ctx, allChanges, heads, commonSnapshot)
	require.NoError(t, err)
	err = spc.Close()
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	storeSetter := fx.storageProvider.(storeSetter)
	storeSetter.SetStore(sp, newStore)
	spc, err = fx.spaceService.NewSpace(ctx, sp, mockDeps())
	require.NoError(t, err)
	require.NotNil(t, spc)
	waitTest := make(chan struct{})
	fx.treeManager.wait = true
	fx.treeManager.space = spc
	fx.treeManager.condFunc = func() {
		if len(fx.treeManager.markedIds) == len(ids) {
			close(waitTest)
		}
	}
	fx.treeManager.waitLoad = make(chan struct{})
	fx.treeManager.deletedIds = nil
	fx.treeManager.markedIds = nil
	err = spc.Init(ctx)
	require.NoError(t, err)
	close(fx.treeManager.waitLoad)

	<-waitTest
	require.Equal(t, len(ids), len(fx.treeManager.markedIds))
	require.Zero(t, len(fx.treeManager.deletedIds))
}

func TestSpaceDeleteIds(t *testing.T) {
	fx := newFixture(t)
	acc := fx.account.Account()
	rk := crypto.NewAES()
	privKey, _, _ := crypto.GenerateRandomEd25519KeyPair()
	ctx := context.Background()
	totalObjs := 100

	// creating space
	sp, err := fx.spaceService.CreateSpace(ctx, spacepayloads.SpaceCreatePayload{
		SigningKey:     acc.SignKey,
		SpaceType:      "type",
		ReadKey:        rk,
		MetadataKey:    privKey,
		ReplicationKey: 10,
		MasterKey:      acc.PeerKey,
	})
	require.NoError(t, err)
	require.NotNil(t, sp)

	// initializing space
	spc, err := fx.spaceService.NewSpace(ctx, sp, mockDeps())
	require.NoError(t, err)
	require.NotNil(t, spc)
	// adding space to tree manager
	fx.treeManager.space = spc
	err = spc.Init(ctx)
	require.NoError(t, err)
	close(fx.treeManager.waitLoad)

	var ids []string
	for i := 0; i < totalObjs; i++ {
		id := createTree(t, ctx, spc, acc)
		ids = append(ids, id)
	}
	// copying storage, so we will have the same contents, except for empty trees
	anyStore := spc.Storage().AnyStore()
	newStore := objecttree.CopyStore(ctx, t, anyStore.(objecttree.TestStore), "store")
	// deleting trees, this will prepare the document to have all the deletion changes
	for _, id := range ids {
		err = spc.DeleteTree(ctx, id)
		require.NoError(t, err)
	}
	settingsId := spc.Storage().StateStorage().SettingsId()
	settingsStorage, err := spc.Storage().TreeStorage(ctx, settingsId)
	require.NoError(t, err)
	var allChanges []objecttree.StorageChange
	err = settingsStorage.GetAfterOrder(ctx, "", func(ctx context.Context, change objecttree.StorageChange) (shouldContinue bool, err error) {
		rawCh := make([]byte, len(change.RawChange))
		copy(rawCh, change.RawChange)
		change.RawChange = rawCh
		allChanges = append(allChanges, change)
		return true, nil
	})
	require.NoError(t, err)
	heads, err := settingsStorage.Heads(ctx)
	require.NoError(t, err)
	commonSnapshot, err := settingsStorage.CommonSnapshot(ctx)
	require.NoError(t, err)
	newStorage, err := spacestorage.New(ctx, spc.Id(), newStore)
	require.NoError(t, err)
	newSettingsStorage, err := newStorage.TreeStorage(ctx, settingsId)
	require.NoError(t, err)
	err = newSettingsStorage.AddAllNoError(ctx, allChanges, heads, commonSnapshot)
	require.NoError(t, err)
	err = spc.Close()
	require.NoError(t, err)

	for _, id := range ids {
		_, _ = fx.treeManager.cache.Remove(ctx, id)
	}

	storeSetter := fx.storageProvider.(storeSetter)
	storeSetter.SetStore(sp, newStore)
	spc, err = fx.spaceService.NewSpace(ctx, sp, mockDeps())
	require.NoError(t, err)
	require.NotNil(t, spc)
	waitTest := make(chan struct{})
	fx.treeManager.wait = true
	fx.treeManager.space = spc
	fx.treeManager.waitLoad = make(chan struct{})
	fx.treeManager.deletedIds = nil
	fx.treeManager.markedIds = nil
	fx.treeManager.condFunc = func() {
		if len(fx.treeManager.deletedIds) == len(ids) {
			close(waitTest)
		}
	}
	err = spc.Init(ctx)
	require.NoError(t, err)
	close(fx.treeManager.waitLoad)
	// waiting until everything is deleted
	<-waitTest
	require.Equal(t, len(ids), len(fx.treeManager.deletedIds))
}

type manualSyncConfig struct {
	mockConfig
}

func (m *manualSyncConfig) GetSpace() config.Config {
	cfg := m.mockConfig.GetSpace()
	cfg.SyncPeriod = 3600
	return cfg
}

type recordedSyncRound struct {
	existing []string
	missing  []string
}

func newRecordingTreeSyncer(spaceId string, disabled bool) *recordingTreeSyncer {
	r := &recordingTreeSyncer{
		spaceId:   spaceId,
		allowSync: make(chan struct{}),
		closed:    make(chan struct{}),
	}
	r.disabled.Store(disabled)
	return r
}

type recordingTreeSyncer struct {
	treeManager treemanager.TreeManager
	allowSync   chan struct{}
	closed      chan struct{}
	spaceId     string
	rounds      []recordedSyncRound
	mu          sync.Mutex
	closeOnce   sync.Once
	disabled    atomic.Bool
}

func (t *recordingTreeSyncer) Init(a *app.App) error {
	t.treeManager = a.MustComponent(treemanager.CName).(treemanager.TreeManager)
	return nil
}

func (t *recordingTreeSyncer) Name() string              { return treesyncer.CName }
func (t *recordingTreeSyncer) Run(context.Context) error { return nil }
func (t *recordingTreeSyncer) Close(context.Context) error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}
func (t *recordingTreeSyncer) StartSync() {}
func (t *recordingTreeSyncer) StopSync()  {}
func (t *recordingTreeSyncer) ShouldSync(string) bool {
	if t.disabled.Load() {
		return false
	}
	select {
	case <-t.allowSync:
		return true
	case <-t.closed:
		return false
	}
}
func (t *recordingTreeSyncer) recorded() []recordedSyncRound {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.rounds)
}

func (t *recordingTreeSyncer) SyncAll(ctx context.Context, p peer.Peer, existing, missing []string) error {
	t.mu.Lock()
	t.rounds = append(t.rounds, recordedSyncRound{
		existing: slices.Clone(existing),
		missing:  slices.Clone(missing),
	})
	t.mu.Unlock()

	peerCtx := peer.CtxWithPeerId(ctx, p.Id())
	for _, id := range existing {
		tr, err := t.treeManager.GetTree(peerCtx, t.spaceId, id)
		if err != nil {
			continue
		}
		if st, ok := tr.(synctree.SyncTree); ok {
			_ = st.SyncWithPeer(peerCtx, p)
		}
	}
	for _, id := range missing {
		tr, err := t.treeManager.GetTree(peerCtx, t.spaceId, id)
		if err != nil {
			continue
		}
		tr.Lock()
		emptyDerived := objecttree.IsEmptyDerivedTree(tr)
		tr.Unlock()
		if emptyDerived {
			if st, ok := tr.(synctree.SyncTree); ok {
				_ = st.SyncWithPeer(peerCtx, p)
			}
		}
	}
	return nil
}

type latencyCase struct {
	totalTrees        int
	preDelete         int
	advanceAclOffline bool
}

func TestSpaceDeleteIdsWithLatency(t *testing.T) {
	runCase := func(t *testing.T, tc latencyCase) {
		ctx := context.Background()
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		masterKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		metaKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		createSpace, err := spacepayloads.StoragePayloadForSpaceCreate(spacepayloads.SpaceCreatePayload{
			SigningKey:     keys.SignKey,
			SpaceType:      "space",
			ReplicationKey: 10,
			MasterKey:      masterKey,
			ReadKey:        crypto.NewAES(),
			MetadataKey:    metaKey,
			Metadata:       []byte("account"),
		})
		require.NoError(t, err)
		spaceId := createSpace.SpaceHeaderWithId.Id

		executor := list.NewExternalKeysAclExecutor(spaceId, keys, []byte("account"), createSpace.AclWithId)
		for _, cmd := range []string{"0.init::0", "0.invite::invId", "1.join::invId", "0.approve::1,rw"} {
			require.NoError(t, executor.Execute(cmd), cmd)
		}
		allRecords, err := executor.ActualAccounts()["0"].Acl.RecordsAfter(ctx, "")
		require.NoError(t, err)
		keysA := executor.ActualAccounts()["0"].Keys
		keysB := executor.ActualAccounts()["1"].Keys

		// Build peerA's initial storage with ACL records.
		providerA := &spaceStorageProvider{rootPath: t.TempDir()}
		stA, err := providerA.CreateSpaceStorage(ctx, createSpace)
		require.NoError(t, err)
		var (
			stAOnce     sync.Once
			stACloseErr error
		)
		closeStA := func() {
			stAOnce.Do(func() {
				stACloseErr = stA.AnyStore().Close()
			})
		}
		t.Cleanup(closeStA)
		aclStA, err := stA.AclStorage()
		require.NoError(t, err)
		for i, rec := range allRecords {
			prevRec := ""
			if i > 0 {
				prevRec = allRecords[i-1].Id
			}
			err = aclStA.AddAll(ctx, []list.StorageRecord{
				{RawRecord: rec.Payload, Id: rec.Id, PrevId: prevRec, Order: i + 1, ChangeSize: len(rec.Payload)},
			})
			if errors.Is(err, anystore.ErrDocExists) {
				continue
			}
			require.NoError(t, err)
		}
		closeStA()
		require.NoError(t, stACloseErr)

		// Open peerA offline to create trees and snapshot peerB before peerA deletes the rest.
		offlineA := newFixture(t)
		var (
			spcOffline  Space
			closeOnce   sync.Once
			closeErr    error
			closeAppErr error
		)
		closeOffline := func() {
			closeOnce.Do(func() {
				if spcOffline != nil {
					closeErr = spcOffline.Close()
					_ = spcOffline.Storage().AnyStore().Close()
				}
				closeAppErr = offlineA.app.Close(ctx)
				offlineA.cancelFunc()
			})
		}
		t.Cleanup(closeOffline)

		offlineA.storageProvider = providerA
		offlineA.spaceService.(*spaceService).storageProvider = providerA
		offlineDeps := mockDeps()
		offlineDeps.AccountService = accounttest.NewWithAcc(keysA)
		spcOffline, err = offlineA.spaceService.NewSpace(ctx, spaceId, offlineDeps)
		require.NoError(t, err)
		offlineA.treeManager.space = spcOffline
		require.NoError(t, spcOffline.Init(ctx))
		close(offlineA.treeManager.waitLoad)

		allIds := make([]string, 0, tc.totalTrees)
		for range tc.totalTrees {
			allIds = append(allIds, createPopulatedTree(t, ctx, spcOffline, keysA))
		}
		for _, id := range allIds[:tc.preDelete] {
			require.NoError(t, spcOffline.DeleteTree(ctx, id))
		}
		liveIds := allIds[tc.preDelete:]
		require.Eventually(t, func() bool {
			return len(spcOffline.StoredIds()) == len(liveIds)
		}, 10*time.Second, 20*time.Millisecond)

		// Snapshot store for peerB while it holds all liveIds.
		storeB := objecttree.CopyStore(ctx, t, spcOffline.Storage().AnyStore().(objecttree.TestStore), "peerB")

		if tc.advanceAclOffline {
			require.NoError(t, executor.Execute("0.invite::invOffline"))
			aclRecords, err := executor.ActualAccounts()["0"].Acl.RecordsAfter(ctx, "")
			require.NoError(t, err)
			lastRec := aclRecords[len(aclRecords)-1]
			spcOffline.Acl().Lock()
			err = spcOffline.Acl().AddRawRecord(&consensusproto.RawRecordWithId{
				Id:      lastRec.Id,
				Payload: lastRec.Payload,
			})
			spcOffline.Acl().Unlock()
			require.NoError(t, err)
		}

		// While peerB is offline, peerA deletes all remaining trees.
		for _, id := range liveIds {
			require.NoError(t, spcOffline.DeleteTree(ctx, id))
		}
		require.Eventually(t, func() bool {
			return len(spcOffline.StoredIds()) == 0 && countDeletedTrees(ctx, spcOffline, liveIds) == len(liveIds)
		}, 15*time.Second, 20*time.Millisecond)

		settingsId := spcOffline.Storage().StateStorage().SettingsId()
		storeA := objecttree.CopyStore(ctx, t, spcOffline.Storage().AnyStore().(objecttree.TestStore), "peerA")
		closeOffline()
		require.NoError(t, closeErr)
		require.NoError(t, closeAppErr)

		// Bring both peers online with an 80 ms round-trip delay on peerA's stream responses.
		peerPool := synctest.NewPeerGlobalPool([]string{keysA.PeerId, keysB.PeerId})
		peerPool.MakePeers()

		netProviderA := &spaceStorageProvider{rootPath: t.TempDir()}
		netProviderA.SetStore(spaceId, storeA)
		rpcA := NewRpcServer()
		rpcA.streamDelay = 80 * time.Millisecond
		rpcA.newTreeSyncer = func(id string) treesyncer.TreeSyncer { return newRecordingTreeSyncer(id, true) }
		newLatencyPeerApp(t, latencyPeerOpts{
			spaceId:  spaceId,
			keys:     keysA,
			peerPool: peerPool,
			provider: netProviderA,
			rpc:      rpcA,
		})
		spcA, err := rpcA.GetSpace(ctx, spaceId)
		require.NoError(t, err)
		t.Cleanup(func() { _ = spcA.Close() })

		netProviderB := &spaceStorageProvider{rootPath: t.TempDir()}
		netProviderB.SetStore(spaceId, storeB)
		recSyncer := newRecordingTreeSyncer(spaceId, false)
		rpcB := NewRpcServer()
		rpcB.newTreeSyncer = func(string) treesyncer.TreeSyncer { return recSyncer }
		newLatencyPeerApp(t, latencyPeerOpts{
			spaceId:  spaceId,
			keys:     keysB,
			peerPool: peerPool,
			provider: netProviderB,
			rpc:      rpcB,
		})
		spcB, err := rpcB.GetSpace(ctx, spaceId)
		require.NoError(t, err)
		t.Cleanup(func() { _ = spcB.Close() })
		// LIFO cleanup closes recSyncer before spcB.Close() waits on headSync.Close().
		t.Cleanup(func() { _ = recSyncer.Close(context.Background()) })

		require.Len(t, spcB.StoredIds(), len(liveIds))

		// Release peerB's startup headsync round: settings must be queued ahead of TreeSyncer
		// so queue overflow from deleted trees cannot starve it.
		close(recSyncer.allowSync)

		require.Eventually(t, func() bool {
			return len(recSyncer.recorded()) >= 1
		}, 15*time.Second, 20*time.Millisecond)
		rounds := recSyncer.recorded()
		if tc.preDelete > 0 {
			assert.Contains(t, rounds[0].existing, settingsId)
		} else {
			assert.Contains(t, rounds[0].missing, settingsId)
		}

		if tc.advanceAclOffline {
			// When ACL and settings both advance offline, their async workers run concurrently;
			// once ACL catches up, a follow-up round retries settings if it raced ahead of ACL.
			spcA.Acl().RLock()
			wantAclHead := spcA.Acl().Head().Id
			spcA.Acl().RUnlock()
			require.Eventually(t, func() bool {
				spcB.Acl().RLock()
				got := spcB.Acl().Head().Id
				spcB.Acl().RUnlock()
				return got == wantAclHead
			}, 15*time.Second, 20*time.Millisecond)
			require.NoError(t, spcB.SyncHeads(ctx))
		}

		require.Eventually(t, func() bool {
			return len(spcB.StoredIds()) == 0 && countDeletedTrees(ctx, spcB, liveIds) == len(liveIds)
		}, 15*time.Second, 20*time.Millisecond)
	}

	t.Run("non-root settings with 250 deleted trees at 80ms RTT", func(t *testing.T) {
		runCase(t, latencyCase{totalTrees: 251, preDelete: 1})
	})

	t.Run("root-only settings with non-derived missing filter at 80ms RTT", func(t *testing.T) {
		runCase(t, latencyCase{totalTrees: 150, preDelete: 0})
	})

	t.Run("acl advance plus 150 deleted trees at 80ms RTT", func(t *testing.T) {
		runCase(t, latencyCase{totalTrees: 151, preDelete: 1, advanceAclOffline: true})
	})
}

func createPopulatedTree(t *testing.T, ctx context.Context, spc Space, acc *accountdata.AccountKeys) string {
	t.Helper()
	seed := make([]byte, 32)
	_, err := rand.Read(seed)
	require.NoError(t, err)
	doc, err := spc.TreeBuilder().CreateTree(ctx, objecttree.ObjectTreeCreatePayload{
		PrivKey:     acc.SignKey,
		ChangeType:  "some",
		SpaceId:     spc.Id(),
		IsEncrypted: false,
		Seed:        seed,
		Timestamp:   time.Now().Unix(),
	})
	require.NoError(t, err)
	tr, err := spc.TreeBuilder().PutTree(ctx, doc, nil)
	require.NoError(t, err)
	tr.Lock()
	_, err = tr.AddContent(ctx, objecttree.SignableChangeContent{
		Data:              []byte("payload"),
		Key:               acc.SignKey,
		ShouldBeEncrypted: false,
	})
	tr.Unlock()
	require.NoError(t, err)
	require.NoError(t, tr.Close())
	return tr.Id()
}

type latencyPeerOpts struct {
	keys     *accountdata.AccountKeys
	peerPool *synctest.PeerGlobalPool
	provider *spaceStorageProvider
	rpc      *RpcServer
	spaceId  string
}

func newLatencyPeerApp(t *testing.T, opts latencyPeerOpts) {
	t.Helper()
	a := &app.App{}
	a.Register(accounttest.NewWithAcc(opts.keys)).
		Register(syncqueues.New()).
		Register(&manualSyncConfig{}).
		Register(opts.peerPool).
		Register(rpctest.NewTestServer()).
		Register(synctest.NewPeerProvider(opts.keys.PeerId)).
		Register(pool.New()).
		Register(credentialprovider.NewNoOp()).
		Register(streampool.New()).
		Register(newStreamOpener(opts.spaceId)).
		Register(mockCoordinatorClient{}).
		Register(mockNodeClient{}).
		Register(&testconf.StubConf{}).
		Register(opts.provider).
		Register(&testPeerManagerProvider{}).
		Register(newMockTreeManager(opts.spaceId)).
		Register(New()).
		Register(opts.rpc)
	startCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, a.Start(startCtx))
	t.Cleanup(func() {
		_ = a.Close(context.Background())
	})
}

func countDeletedTrees(ctx context.Context, spc Space, ids []string) int {
	deleted := 0
	for _, id := range ids {
		entry, err := spc.Storage().HeadStorage().GetEntry(ctx, id)
		if err == nil && entry.DeletedStatus == headstorage.DeletedStatusDeleted {
			deleted++
		}
	}
	return deleted
}
