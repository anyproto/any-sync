package settings

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/accountservice/mock_accountservice"
	"github.com/anyproto/any-sync/commonspace/deletionmanager/mock_deletionmanager"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage/mock_headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/statestorage"
	"github.com/anyproto/any-sync/commonspace/headsync/statestorage/mock_statestorage"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/mock_list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/updatelistener"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/treemanager/mock_treemanager"
	"github.com/anyproto/any-sync/commonspace/settings/settingsstate"
	"github.com/anyproto/any-sync/commonspace/settings/settingsstate/mock_settingsstate"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/syncstatus"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/util/crypto"
)

type testSyncTreeMock struct {
	*mock_synctree.MockSyncTree
	m sync.Mutex
}

func newTestObjMock(mockTree *mock_synctree.MockSyncTree) *testSyncTreeMock {
	return &testSyncTreeMock{
		MockSyncTree: mockTree,
	}
}

func (t *testSyncTreeMock) Lock() {
	t.m.Lock()
}

func (t *testSyncTreeMock) Unlock() {
	t.m.Unlock()
}

type settingsFixture struct {
	spaceId         string
	docId           string
	doc             *settingsObject
	ctrl            *gomock.Controller
	treeManager     *mock_treemanager.MockTreeManager
	spaceStorage    *mock_spacestorage.MockSpaceStorage
	stateBuilder    *mock_settingsstate.MockStateBuilder
	deletionManager *mock_deletionmanager.MockDeletionManager
	changeFactory   *mock_settingsstate.MockChangeFactory
	syncTree        *mock_synctree.MockSyncTree
	historyTree     *mock_objecttree.MockObjectTree
	account         *mock_accountservice.MockService
	stateStorage    *mock_statestorage.MockStateStorage
	headStorage     *mock_headstorage.MockHeadStorage
	aclList         *mock_list.MockAclList
}

var ctx = context.Background()

func newSettingsFixture(t *testing.T) *settingsFixture {
	spaceId := "spaceId"
	objectId := "objectId"

	ctrl := gomock.NewController(t)
	acc := mock_accountservice.NewMockService(ctrl)
	treeManager := mock_treemanager.NewMockTreeManager(ctrl)
	st := mock_spacestorage.NewMockSpaceStorage(ctrl)
	delManager := mock_deletionmanager.NewMockDeletionManager(ctrl)
	stateBuilder := mock_settingsstate.NewMockStateBuilder(ctrl)
	changeFactory := mock_settingsstate.NewMockChangeFactory(ctrl)
	syncTree := mock_synctree.NewMockSyncTree(ctrl)
	historyTree := mock_objecttree.NewMockObjectTree(ctrl)
	stateStorage := mock_statestorage.NewMockStateStorage(ctrl)
	headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
	aclList := mock_list.NewMockAclList(ctrl)

	buildFunc := BuildTreeFunc(func(ctx context.Context, id string, listener updatelistener.UpdateListener) (synctree.SyncTree, error) {
		require.Equal(t, objectId, id)
		return newTestObjMock(syncTree), nil
	})
	buildHistoryTree = func(objTree objecttree.ObjectTree) (objecttree.ReadableObjectTree, error) {
		return historyTree, nil
	}

	deps := Deps{
		BuildFunc:     buildFunc,
		Account:       acc,
		TreeManager:   treeManager,
		Store:         st,
		DelManager:    delManager,
		changeFactory: changeFactory,
		builder:       stateBuilder,
	}
	doc := NewSettingsObject(deps, spaceId).(*settingsObject)
	return &settingsFixture{
		spaceId:         spaceId,
		docId:           objectId,
		doc:             doc,
		ctrl:            ctrl,
		treeManager:     treeManager,
		spaceStorage:    st,
		stateBuilder:    stateBuilder,
		changeFactory:   changeFactory,
		deletionManager: delManager,
		syncTree:        syncTree,
		account:         acc,
		historyTree:     historyTree,
		stateStorage:    stateStorage,
		headStorage:     headStorage,
		aclList:         aclList,
	}
}

func (fx *settingsFixture) expectAclNoRestriction() {
	aclState := &list.AclState{} // empty state, CurrentOptions() returns nil
	fx.syncTree.EXPECT().AclList().Return(fx.aclList)
	fx.aclList.EXPECT().RLock()
	fx.aclList.EXPECT().AclState().Return(aclState).AnyTimes()
	fx.aclList.EXPECT().RUnlock()
}

func (fx *settingsFixture) init(t *testing.T) {
	fx.spaceStorage.EXPECT().StateStorage().AnyTimes().Return(fx.stateStorage)
	fx.stateStorage.EXPECT().GetState(gomock.Any()).Return(statestorage.State{
		SettingsId: fx.docId,
	}, nil)
	fx.spaceStorage.EXPECT().HeadStorage().AnyTimes().Return(fx.headStorage)
	fx.syncTree.EXPECT().SetDeferredUpdater(true)
	fx.stateBuilder.EXPECT().Build(fx.historyTree, nil).Return(&settingsstate.State{}, nil)
	fx.doc.state = &settingsstate.State{}

	err := fx.doc.Init(context.Background())
	require.NoError(t, err)
}

func (fx *settingsFixture) stop(t *testing.T) {
	fx.syncTree.EXPECT().Close().Return(nil)

	err := fx.doc.Close()
	require.NoError(t, err)
	fx.ctrl.Finish()
}

func TestSettingsObject_Init(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)

	fx.init(t)
}

func TestSettingsObject_DeleteObject_NoSnapshot(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)
	fx.init(t)
	delId := "delId"
	DoSnapshot = func(len int) bool {
		return false
	}
	fx.syncTree.EXPECT().Id().Return("syncId")
	fx.syncTree.EXPECT().Len().Return(10)
	fx.headStorage.EXPECT().GetEntry(gomock.Any(), gomock.Any()).Return(headstorage.HeadsEntry{
		IsDerived: false,
	}, nil)
	fx.headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), delId).Return(nil, nil)
	fx.expectAclNoRestriction()
	res := []byte("settingsData")
	fx.doc.state = &settingsstate.State{LastIteratedId: "someId"}
	fx.changeFactory.EXPECT().CreateObjectDeleteChange([]string{delId}, fx.doc.state, false).Return(res, nil)

	accountData, err := accountdata.NewRandom()
	require.NoError(t, err)
	fx.account.EXPECT().Account().Return(accountData)
	fx.syncTree.EXPECT().AddContent(gomock.Any(), objecttree.SignableChangeContent{
		Data:              res,
		Key:               accountData.SignKey,
		IsSnapshot:        false,
		ShouldBeEncrypted: false,
	}).Return(objecttree.AddResult{}, nil)

	fx.stateBuilder.EXPECT().Build(fx.doc, fx.doc.state).Return(fx.doc.state, nil)
	fx.deletionManager.EXPECT().UpdateState(gomock.Any(), fx.doc.state).Return(nil)
	err = fx.doc.DeleteObject(ctx, delId)
	require.NoError(t, err)
}

func TestSettingsObject_DeleteObject_WithSnapshot(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)
	fx.init(t)
	delId := "delId"
	DoSnapshot = func(len int) bool {
		return true
	}
	fx.syncTree.EXPECT().Id().Return("syncId")
	fx.syncTree.EXPECT().Len().Return(10)
	fx.headStorage.EXPECT().GetEntry(gomock.Any(), gomock.Any()).Return(headstorage.HeadsEntry{
		IsDerived: false,
	}, nil)
	fx.headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), delId).Return(nil, nil)
	fx.expectAclNoRestriction()
	res := []byte("settingsData")
	fx.doc.state = &settingsstate.State{LastIteratedId: "someId"}
	fx.changeFactory.EXPECT().CreateObjectDeleteChange([]string{delId}, fx.doc.state, true).Return(res, nil)

	accountData, err := accountdata.NewRandom()
	require.NoError(t, err)
	fx.account.EXPECT().Account().Return(accountData)
	fx.syncTree.EXPECT().AddContent(gomock.Any(), objecttree.SignableChangeContent{
		Data:              res,
		Key:               accountData.SignKey,
		IsSnapshot:        true,
		ShouldBeEncrypted: false,
	}).Return(objecttree.AddResult{}, nil)

	fx.stateBuilder.EXPECT().Build(fx.doc, fx.doc.state).Return(fx.doc.state, nil)
	fx.deletionManager.EXPECT().UpdateState(gomock.Any(), fx.doc.state).Return(nil)
	err = fx.doc.DeleteObject(ctx, delId)
	require.NoError(t, err)
}

func TestSettingsObject_DeleteDerivedObject(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)
	fx.init(t)
	delId := "delId"
	DoSnapshot = func(len int) bool {
		return false
	}
	fx.syncTree.EXPECT().Id().Return("syncId")
	fx.headStorage.EXPECT().GetEntry(gomock.Any(), gomock.Any()).Return(headstorage.HeadsEntry{
		IsDerived: true,
	}, nil)
	fx.doc.state = &settingsstate.State{LastIteratedId: "someId"}
	err := fx.doc.DeleteObject(ctx, delId)
	require.Equal(t, ErrCantDeleteDerivedObject, err)
}

func TestSettingsObject_Rebuild(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)

	fx.init(t)
	time.Sleep(100 * time.Millisecond)

	newSt := &settingsstate.State{}
	fx.doc.state = &settingsstate.State{}
	fx.stateBuilder.EXPECT().Build(fx.doc, nil).Return(newSt, nil)
	fx.deletionManager.EXPECT().UpdateState(gomock.Any(), newSt).Return(nil)

	fx.doc.Rebuild(fx.doc)
}

func TestSettingsObject_Update(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)

	fx.init(t)
	time.Sleep(100 * time.Millisecond)

	fx.doc.state = &settingsstate.State{}
	fx.stateBuilder.EXPECT().Build(fx.doc, fx.doc.state).Return(fx.doc.state, nil)
	fx.deletionManager.EXPECT().UpdateState(gomock.Any(), fx.doc.state).Return(nil)

	fx.doc.Update(fx.doc)
}

func makeRootChangeBytes(t *testing.T, identity crypto.PubKey) []byte {
	t.Helper()
	identityProto, err := identity.Marshall()
	require.NoError(t, err)
	rootChange := &treechangeproto.RootChange{
		Identity: identityProto,
	}
	payload, err := rootChange.MarshalVT()
	require.NoError(t, err)
	rawChange := &treechangeproto.RawTreeChange{
		Payload: payload,
	}
	rawBytes, err := rawChange.MarshalVT()
	require.NoError(t, err)
	return rawBytes
}

func TestSettingsObject_DeleteObject_Restricted_AuthorCanDelete(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)
	fx.init(t)

	delId := "delId"
	DoSnapshot = func(len int) bool {
		return false
	}

	// Use AclTestExecutor to get a real ACL state with restricted delete
	aclSetup := newValidatorTestSetup(t, true)
	aclState := aclSetup.acl.AclState()
	// Use writer "b"'s keys as the current account
	writerKeys := aclSetup.executor.ActualAccounts()["b"].Keys

	fx.syncTree.EXPECT().Id().Return("syncId")
	fx.syncTree.EXPECT().Len().Return(10)
	// GetEntry is called twice: once in DeleteObject, once in objectAuthor
	fx.headStorage.EXPECT().GetEntry(gomock.Any(), delId).Return(headstorage.HeadsEntry{
		Id:        delId,
		IsDerived: false,
	}, nil).Times(2)
	fx.headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), delId).Return(nil, nil)

	// ACL restriction check: writer "b" does not have admin perms
	fx.syncTree.EXPECT().AclList().Return(fx.aclList)
	fx.aclList.EXPECT().RLock()
	fx.aclList.EXPECT().AclState().Return(aclState).AnyTimes()
	fx.aclList.EXPECT().RUnlock()
	fx.account.EXPECT().Account().Return(writerKeys)

	// Author check: objectAuthor resolves to writer "b" (the current user is the author)
	mockTreeStorage := mock_objecttree.NewMockStorage(fx.ctrl)
	fx.spaceStorage.EXPECT().TreeStorage(gomock.Any(), delId).Return(mockTreeStorage, nil)
	mockTreeStorage.EXPECT().Root(gomock.Any()).Return(objecttree.StorageChange{
		RawChange: makeRootChangeBytes(t, writerKeys.SignKey.GetPublic()),
		Id:        "rootId",
	}, nil)
	fx.account.EXPECT().Account().Return(writerKeys)

	// Proceed to create the change
	res := []byte("settingsData")
	fx.doc.state = &settingsstate.State{LastIteratedId: "someId"}
	fx.changeFactory.EXPECT().CreateObjectDeleteChange([]string{delId}, fx.doc.state, false).Return(res, nil)
	fx.account.EXPECT().Account().Return(writerKeys)
	fx.syncTree.EXPECT().AddContent(gomock.Any(), objecttree.SignableChangeContent{
		Data:              res,
		Key:               writerKeys.SignKey,
		IsSnapshot:        false,
		ShouldBeEncrypted: false,
	}).Return(objecttree.AddResult{}, nil)
	fx.stateBuilder.EXPECT().Build(fx.doc, fx.doc.state).Return(fx.doc.state, nil)
	fx.deletionManager.EXPECT().UpdateState(gomock.Any(), fx.doc.state).Return(nil)

	err := fx.doc.DeleteObject(ctx, delId)
	require.NoError(t, err)
}

func TestSettingsObject_DeleteObject_Restricted_AdminCanDelete(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)
	fx.init(t)

	delId := "delId"
	DoSnapshot = func(len int) bool {
		return false
	}

	// Build a DeleteRestricted ACL where "c" is admin (CanManageAccounts() == true).
	aclSetup := newValidatorTestSetup(t, true)
	aclState := aclSetup.acl.AclState()
	adminKeys := aclSetup.executor.ActualAccounts()["c"].Keys

	fx.syncTree.EXPECT().Id().Return("syncId")
	fx.syncTree.EXPECT().Len().Return(10)
	// Single GetEntry call: the author-check branch is skipped for admins.
	fx.headStorage.EXPECT().GetEntry(gomock.Any(), delId).Return(headstorage.HeadsEntry{
		Id:        delId,
		IsDerived: false,
	}, nil)
	fx.headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), delId).Return(nil, nil)

	// ACL permission check: admin "c" has CanManageAccounts() == true,
	// so needsAuthorCheck stays false and objectAuthor is never consulted.
	fx.syncTree.EXPECT().AclList().Return(fx.aclList)
	fx.aclList.EXPECT().RLock()
	fx.aclList.EXPECT().AclState().Return(aclState).AnyTimes()
	fx.aclList.EXPECT().RUnlock()
	fx.account.EXPECT().Account().Return(adminKeys)

	// Proceed straight to creating the change — no TreeStorage / Root lookup.
	res := []byte("settingsData")
	fx.doc.state = &settingsstate.State{LastIteratedId: "someId"}
	fx.changeFactory.EXPECT().CreateObjectDeleteChange([]string{delId}, fx.doc.state, false).Return(res, nil)
	fx.account.EXPECT().Account().Return(adminKeys)
	fx.syncTree.EXPECT().AddContent(gomock.Any(), objecttree.SignableChangeContent{
		Data:              res,
		Key:               adminKeys.SignKey,
		IsSnapshot:        false,
		ShouldBeEncrypted: false,
	}).Return(objecttree.AddResult{}, nil)
	fx.stateBuilder.EXPECT().Build(fx.doc, fx.doc.state).Return(fx.doc.state, nil)
	fx.deletionManager.EXPECT().UpdateState(gomock.Any(), fx.doc.state).Return(nil)

	err := fx.doc.DeleteObject(ctx, delId)
	require.NoError(t, err)
}

func TestSettingsObject_DeleteObject_Restricted_NonAuthorCannotDelete(t *testing.T) {
	fx := newSettingsFixture(t)
	defer fx.stop(t)
	fx.init(t)

	delId := "delId"
	DoSnapshot = func(len int) bool {
		return false
	}

	// Use AclTestExecutor to get a real ACL state with restricted delete
	aclSetup := newValidatorTestSetup(t, true)
	aclState := aclSetup.acl.AclState()
	// Use writer "b"'s keys as the current account
	writerKeys := aclSetup.executor.ActualAccounts()["b"].Keys
	// Object was authored by owner "a"
	ownerKeys := aclSetup.executor.ActualAccounts()["a"].Keys

	fx.syncTree.EXPECT().Id().Return("syncId")
	// GetEntry is called twice: once in DeleteObject, once in objectAuthor
	fx.headStorage.EXPECT().GetEntry(gomock.Any(), delId).Return(headstorage.HeadsEntry{
		Id:        delId,
		IsDerived: false,
	}, nil).Times(2)
	fx.headStorage.EXPECT().GetEntriesByParentId(gomock.Any(), delId).Return(nil, nil)

	// ACL restriction check
	fx.syncTree.EXPECT().AclList().Return(fx.aclList)
	fx.aclList.EXPECT().RLock()
	fx.aclList.EXPECT().AclState().Return(aclState).AnyTimes()
	fx.aclList.EXPECT().RUnlock()
	fx.account.EXPECT().Account().Return(writerKeys)

	// Author check: object authored by owner "a", current user is writer "b" → mismatch
	mockTreeStorage := mock_objecttree.NewMockStorage(fx.ctrl)
	fx.spaceStorage.EXPECT().TreeStorage(gomock.Any(), delId).Return(mockTreeStorage, nil)
	mockTreeStorage.EXPECT().Root(gomock.Any()).Return(objecttree.StorageChange{
		RawChange: makeRootChangeBytes(t, ownerKeys.SignKey.GetPublic()),
		Id:        "rootId",
	}, nil)
	fx.account.EXPECT().Account().Return(writerKeys)

	fx.doc.state = &settingsstate.State{LastIteratedId: "someId"}
	err := fx.doc.DeleteObject(ctx, delId)
	require.ErrorIs(t, err, list.ErrInsufficientPermissions)
}

type fullSyncTree struct {
	synctree.SyncTree
	syncFull func(ctx context.Context, p peer.Peer) error
}

func (f *fullSyncTree) SyncFull(ctx context.Context, p peer.Peer) error {
	return f.syncFull(ctx, p)
}

type stubSettingsObject struct {
	SettingsObject
	syncWithPeer func(ctx context.Context, p peer.Peer) error
}

func (s *stubSettingsObject) SyncWithPeer(ctx context.Context, p peer.Peer) error {
	return s.syncWithPeer(ctx, p)
}

type failOnceAddAllStorage struct {
	objecttree.Storage
	failNext atomic.Bool
}

func (s *failOnceAddAllStorage) AddAll(ctx context.Context, changes []objecttree.StorageChange, heads []string, commonSnapshot string) error {
	if s.failNext.CompareAndSwap(true, false) {
		return context.DeadlineExceeded
	}
	return s.Storage.AddAll(ctx, changes, heads, commonSnapshot)
}

func TestSettingsObject_DeferredUpdaterRollbackInDeleteRestrictedSpace(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	setup := newValidatorTestSetup(t, true)
	ownerKeys := setup.executor.ActualAccounts()["a"].Keys
	writerKeys := setup.executor.ActualAccounts()["b"].Keys

	const deletedObjId = "obj1"
	objRootExists := true
	var authorLookups atomic.Int32
	getAuthor := func(id string) (crypto.PubKey, error) {
		authorLookups.Add(1)
		if id == deletedObjId && objRootExists {
			return writerKeys.SignKey.GetPublic(), nil
		}
		return nil, anystore.ErrDocNotFound
	}

	rootPayload := objecttree.ObjectTreeCreatePayload{
		PrivKey:       ownerKeys.SignKey,
		ChangeType:    "settings",
		SpaceId:       "spaceId",
		IsEncrypted:   false,
		Seed:          []byte("seed"),
		Timestamp:     1,
		ChangePayload: nil,
	}
	rootChange, err := objecttree.CreateObjectTreeRoot(rootPayload, setup.acl)
	require.NoError(t, err)

	openStorage := func(name string) objecttree.Storage {
		db, openErr := anystore.Open(ctx, filepath.Join(t.TempDir(), name), nil)
		require.NoError(t, openErr)
		t.Cleanup(func() { _ = db.Close() })
		hs, hsErr := headstorage.New(ctx, db)
		require.NoError(t, hsErr)
		st, stErr := objecttree.CreateStorage(ctx, rootChange, hs, db)
		require.NoError(t, stErr)
		st.(interface{ SetAddSeq(*atomic.Uint64) }).SetAddSeq(&atomic.Uint64{})
		return st
	}

	// Peer tree creates a valid plaintext delete change authored by writer "b".
	peerStorage := openStorage("peer.db")
	peerTree, err := objecttree.BuildObjectTree(peerStorage, setup.acl)
	require.NoError(t, err)
	peerTree.Lock()
	addRes, err := peerTree.AddContent(ctx, objecttree.SignableChangeContent{
		Data:              makeDeleteChangeData(t, deletedObjId),
		Key:               writerKeys.SignKey,
		ShouldBeEncrypted: false,
	})
	peerTree.Unlock()
	require.NoError(t, err)
	require.Len(t, addRes.Added, 1)
	changeId := addRes.Added[0].Id
	var rawChanges []*treechangeproto.RawTreeChangeWithId
	for _, ch := range addRes.Added {
		sc, rawErr := peerStorage.Get(ctx, ch.Id)
		require.NoError(t, rawErr)
		rawChanges = append(rawChanges, &treechangeproto.RawTreeChangeWithId{
			Id:        sc.Id,
			RawChange: sc.RawChange,
		})
	}
	payload := objecttree.RawChangesPayload{
		NewHeads:     addRes.Heads,
		RawChanges:   rawChanges,
		SnapshotPath: []string{rootChange.Id},
	}

	// Local settings tree wraps real storage with a one-shot AddAll deadline failure.
	baseStorage := openStorage("local.db")
	faultStorage := &failOnceAddAllStorage{Storage: baseStorage}
	builder := objecttree.BuildObjectTreeWithContentValidator(newSettingsContentValidator(getAuthor))

	stMock := mock_spacestorage.NewMockSpaceStorage(ctrl)
	stateStMock := mock_statestorage.NewMockStateStorage(ctrl)
	delMgrMock := mock_deletionmanager.NewMockDeletionManager(ctrl)
	syncClientMock := mock_synctree.NewMockSyncClient(ctrl)
	stMock.EXPECT().StateStorage().AnyTimes().Return(stateStMock)
	stateStMock.EXPECT().GetState(gomock.Any()).Return(statestorage.State{SettingsId: rootChange.Id}, nil)
	stMock.EXPECT().TreeStorage(gomock.Any(), rootChange.Id).Return(faultStorage, nil)
	syncClientMock.EXPECT().CreateHeadUpdate(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return(&objectmessages.HeadUpdate{}, nil)
	syncClientMock.EXPECT().Broadcast(gomock.Any(), gomock.Any()).AnyTimes().Return(nil)

	var delivered []string
	delMgrMock.EXPECT().UpdateState(gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
		func(_ context.Context, st *settingsstate.State) error {
			if _, ok := st.DeletedIds[deletedObjId]; ok {
				objRootExists = false
				delivered = append(delivered, deletedObjId)
			}
			return nil
		},
	)

	origBuildHistory := buildHistoryTree
	buildHistoryTree = func(objTree objecttree.ObjectTree) (objecttree.ReadableObjectTree, error) {
		return objTree, nil
	}
	t.Cleanup(func() { buildHistoryTree = origBuildHistory })

	doc := NewSettingsObject(Deps{
		BuildFunc: func(buildCtx context.Context, id string, listener updatelistener.UpdateListener) (synctree.SyncTree, error) {
			return synctree.BuildSyncTreeOrGetRemote(buildCtx, id, synctree.BuildDeps{
				SpaceId:         "spaceId",
				SyncClient:      syncClientMock,
				SyncStatus:      syncstatus.NewNoOpSyncStatus(),
				SpaceStorage:    stMock,
				AclList:         setup.acl,
				Listener:        listener,
				OnClose:         func(string) {},
				BuildObjectTree: builder,
			})
		},
		Store:      stMock,
		DelManager: delMgrMock,
	}, "spaceId").(*settingsObject)
	require.NoError(t, doc.Init(ctx))
	t.Cleanup(func() { _ = doc.Close() })
	initialLastId := doc.state.LastIteratedId

	// First attempt fails during storage.AddAll(ctx): validator checks getAuthor,
	// deferred updater must NOT run, and objecttree rolls back the failed attachment.
	faultStorage.failNext.Store(true)
	doc.SyncTree.Lock()
	_, err = doc.SyncTree.AddRawChangesFromPeer(ctx, "peerB", payload)
	doc.SyncTree.Unlock()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(1), authorLookups.Load())
	assert.True(t, objRootExists)
	assert.Empty(t, delivered)
	assert.Equal(t, initialLastId, doc.state.LastIteratedId)
	_, err = baseStorage.Get(ctx, changeId)
	require.ErrorIs(t, err, anystore.ErrDocNotFound)

	// Replay re-validates via getAuthor, persists the change in storage, and notifies deletionManager.
	doc.SyncTree.Lock()
	res, err := doc.SyncTree.AddRawChangesFromPeer(ctx, "peerB", payload)
	doc.SyncTree.Unlock()
	require.NoError(t, err)
	assert.Equal(t, objecttree.Append, res.Mode)
	assert.Equal(t, int32(2), authorLookups.Load())
	assert.False(t, objRootExists)
	assert.Equal(t, []string{deletedObjId}, delivered)
	assert.Contains(t, doc.state.DeletedIds, deletedObjId)
	storedChange, err := baseStorage.Get(ctx, changeId)
	require.NoError(t, err)
	assert.Equal(t, changeId, storedChange.Id)
}

func TestSettings_SyncFullAndSyncWithPeer(t *testing.T) {
	t.Run("SyncFull serializes concurrent calls, respects ctx cancellation, and SyncWithPeer queues without semaphore", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := newSettingsFixture(t)
			defer fx.stop(t)
			var (
				inFlight, maxInFlight, calls atomic.Int32
				wg                           sync.WaitGroup
				releaseOnce                  sync.Once
			)
			release := make(chan struct{})
			defer wg.Wait()
			defer releaseOnce.Do(func() { close(release) })

			p := rpctest.MockPeer{}
			fx.doc.SyncTree = &fullSyncTree{
				SyncTree: fx.syncTree,
				syncFull: func(reqCtx context.Context, gotPeer peer.Peer) error {
					assert.Equal(t, p, gotPeer)
					assert.NoError(t, reqCtx.Err())
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					if calls.Add(1) == 1 {
						<-release
					}
					inFlight.Add(-1)
					return nil
				},
			}
			svc := &settings{settingsObject: fx.doc}

			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.NoError(t, svc.SyncFull(ctx, p))
			}()
			synctest.Wait()
			require.Equal(t, int32(1), calls.Load())

			// async SyncWithPeer does not block on SyncFull's semaphore
			fx.syncTree.EXPECT().SyncWithPeer(ctx, p).Return(nil)
			require.NoError(t, svc.SyncWithPeer(ctx, p))

			// cancelled caller waiting on semaphore returns ctx.Err() without blocking
			cancelCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			cancelDone := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				cancelDone <- svc.SyncFull(cancelCtx, p)
			}()
			synctest.Wait()
			cancel()
			synctest.Wait()
			require.ErrorIs(t, <-cancelDone, context.Canceled)

			// second concurrent SyncFull waits until first releases
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.NoError(t, svc.SyncFull(ctx, p))
			}()
			synctest.Wait()
			assert.Equal(t, int32(1), calls.Load())
			releaseOnce.Do(func() { close(release) })
			wg.Wait()

			assert.Equal(t, int32(2), calls.Load())
			assert.Equal(t, int32(1), maxInFlight.Load())
		})
	})

	t.Run("SyncFull propagates error and releases semaphore", func(t *testing.T) {
		fx := newSettingsFixture(t)
		defer fx.stop(t)
		wantErr := errors.New("sync failed")
		var attempt atomic.Int32
		fx.doc.SyncTree = &fullSyncTree{
			SyncTree: fx.syncTree,
			syncFull: func(context.Context, peer.Peer) error {
				if attempt.Add(1) == 1 {
					return wantErr
				}
				return nil
			},
		}
		svc := &settings{settingsObject: fx.doc}
		p := rpctest.MockPeer{}
		require.ErrorIs(t, svc.SyncFull(ctx, p), wantErr)
		require.NoError(t, svc.SyncFull(ctx, p))
	})

	t.Run("returns closed error when uninitialized", func(t *testing.T) {
		p := rpctest.MockPeer{}
		require.ErrorIs(t, (&settingsObject{}).SyncWithPeer(ctx, p), synctree.ErrSyncTreeClosed)
		require.ErrorIs(t, (&settingsObject{}).SyncFull(ctx, p), synctree.ErrSyncTreeClosed)
		require.ErrorIs(t, (&settings{}).SyncWithPeer(ctx, p), synctree.ErrSyncTreeClosed)
		require.ErrorIs(t, (&settings{}).SyncFull(ctx, p), synctree.ErrSyncTreeClosed)
		require.ErrorIs(t, (&settings{settingsObject: &settingsObject{}}).SyncWithPeer(ctx, p), synctree.ErrSyncTreeClosed)
		require.ErrorIs(t, (&settings{settingsObject: &settingsObject{}}).SyncFull(ctx, p), synctree.ErrSyncTreeClosed)
	})

	t.Run("falls back to SyncWithPeer when FullSyncer is not implemented", func(t *testing.T) {
		fx := newSettingsFixture(t)
		defer fx.stop(t)
		fx.init(t)
		p := rpctest.MockPeer{}
		fx.syncTree.EXPECT().SyncWithPeer(ctx, p).Return(nil)
		svc := &settings{settingsObject: fx.doc}
		require.NoError(t, svc.SyncFull(ctx, p))

		called := false
		stubSvc := &settings{
			settingsObject: &stubSettingsObject{
				syncWithPeer: func(_ context.Context, gotPeer peer.Peer) error {
					called = true
					assert.Equal(t, p, gotPeer)
					return nil
				},
			},
		}
		require.NoError(t, stubSvc.SyncFull(ctx, p))
		assert.True(t, called)
	})
}
