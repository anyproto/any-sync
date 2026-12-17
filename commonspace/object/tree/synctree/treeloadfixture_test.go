package synctree

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus/mock_syncstatus"
	"github.com/anyproto/any-sync/net/peer"
)

const (
	loadSpaceId = "spaceId"
	// three changes of this size never share a response batch
	loadChangeSize = batchSize/2 + 1
	loadChanges    = 3
)

var errStreamDropped = errors.New("stream dropped")

// loadStorage is a space storage with the tree part only, over a real store.
type loadStorage struct {
	spacestorage.SpaceStorage
	store       anystore.DB
	headStorage headstorage.HeadStorage
	addSeq      atomic.Uint64
}

func newLoadStorage(t *testing.T) *loadStorage {
	ctx := context.Background()
	store, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "store.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	headStorage, err := headstorage.New(ctx, store)
	require.NoError(t, err)
	// a space storage has the collection of changes from its creation
	_, err = store.Collection(ctx, objecttree.CollName)
	require.NoError(t, err)
	return &loadStorage{store: store, headStorage: headStorage}
}

func (s *loadStorage) HeadStorage() headstorage.HeadStorage {
	return s.headStorage
}

func (s *loadStorage) withSeq(st objecttree.Storage, err error) (objecttree.Storage, error) {
	if err != nil {
		return nil, err
	}
	st.(interface{ SetAddSeq(seq *atomic.Uint64) }).SetAddSeq(&s.addSeq)
	return st, nil
}

func (s *loadStorage) TreeStorage(ctx context.Context, id string) (objecttree.Storage, error) {
	return s.withSeq(objecttree.NewStorage(ctx, id, s.headStorage, s.store))
}

func (s *loadStorage) CreateTreeStorage(ctx context.Context, payload treestorage.TreeStorageCreatePayload) (objecttree.Storage, error) {
	return s.withSeq(objecttree.CreateStorage(ctx, payload.RootRawChange, s.headStorage, s.store))
}

func (s *loadStorage) CreateStorageWithDeferredCreation(ctx context.Context, payload treestorage.TreeStorageCreatePayload) (objecttree.Storage, error) {
	return s.withSeq(objecttree.CreateStorageWithDeferredCreation(ctx, payload.RootRawChange, s.headStorage, s.store))
}

// putTree stores the tree with the first count changes and returns it.
func (s *loadStorage) putTree(t *testing.T, fx *loadFixture, count int) objecttree.ObjectTree {
	ctx := context.Background()
	st, err := s.CreateTreeStorage(ctx, treestorage.TreeStorageCreatePayload{RootRawChange: fx.root})
	require.NoError(t, err)
	tree, err := objecttree.BuildObjectTree(st, fx.acl)
	require.NoError(t, err)
	if count == 0 {
		return tree
	}
	tree.Lock()
	defer tree.Unlock()
	_, err = tree.AddRawChanges(ctx, objecttree.RawChangesPayload{
		NewHeads:   []string{fx.changes[count-1].Id},
		RawChanges: fx.changes[:count],
	})
	require.NoError(t, err)
	return tree
}

func (s *loadStorage) markDeleted(t *testing.T, treeId string) {
	s.mark(t, treeId, headstorage.DeletedStatusQueued)
}

func (s *loadStorage) mark(t *testing.T, treeId string, status headstorage.DeletedStatus) {
	require.NoError(t, s.headStorage.UpdateEntry(context.Background(), headstorage.HeadsUpdate{
		Id:            treeId,
		DeletedStatus: &status,
	}))
}

// loadStorageCalls runs onTreeStorage before each lookup of a tree, with the number of the
// lookup from 1; an error it returns is the result of the lookup.
type loadStorageCalls struct {
	*loadStorage
	calls         int
	onTreeStorage func(call int) error
}

func (s *loadStorageCalls) TreeStorage(ctx context.Context, id string) (objecttree.Storage, error) {
	s.calls++
	if err := s.onTreeStorage(s.calls); err != nil {
		return nil, err
	}
	return s.loadStorage.TreeStorage(ctx, id)
}

// loadHeadCalls runs onGetEntry before each read of a head entry by the loader, with the
// number of the read from 1; an error it returns is the result of the read.
type loadHeadCalls struct {
	*loadStorage
	calls      int
	onGetEntry func(call int) error
}

func (s *loadHeadCalls) HeadStorage() headstorage.HeadStorage {
	return loadHeads{HeadStorage: s.loadStorage.headStorage, storage: s}
}

type loadHeads struct {
	headstorage.HeadStorage
	storage *loadHeadCalls
}

func (h loadHeads) GetEntry(ctx context.Context, id string) (headstorage.HeadsEntry, error) {
	h.storage.calls++
	if err := h.storage.onGetEntry(h.storage.calls); err != nil {
		return headstorage.HeadsEntry{}, err
	}
	return h.HeadStorage.GetEntry(ctx, id)
}

type loadPeer struct {
	peer.Peer
	id string
}

func (p loadPeer) Id() string {
	return p.id
}

type loadPeerGetter struct {
	peerIds []string
}

func (g loadPeerGetter) GetResponsiblePeers(ctx context.Context) (peers []peer.Peer, err error) {
	for _, id := range g.peerIds {
		peers = append(peers, loadPeer{id: id})
	}
	return
}

// loadAnswer is what a peer does with a tree request.
type loadAnswer func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error

type loadAsked struct {
	peerId string
	// heads are nil in a request for a tree this side does not have
	heads        []string
	snapshotPath []string
	probe        bool
}

// loadSyncClient answers tree requests with the answers of the peers.
type loadSyncClient struct {
	RequestFactory
	answers    map[string]loadAnswer
	asked      []loadAsked
	broadcasts int
}

func (c *loadSyncClient) Broadcast(ctx context.Context, headUpdate *objectmessages.HeadUpdate) error {
	c.broadcasts++
	return nil
}

func (c *loadSyncClient) QueueRequest(ctx context.Context, req syncdeps.Request) error {
	return nil
}

func (c *loadSyncClient) SendTreeRequest(ctx context.Context, rq syncdeps.Request, collector syncdeps.ResponseCollector) error {
	req := rq.(*objectmessages.Request)
	inner := req.Inner.(*InnerRequest)
	asked := loadAsked{peerId: req.PeerId(), probe: inner.probe}
	if inner.root != nil {
		asked.heads = inner.heads
		asked.snapshotPath = inner.snapshotPath
	}
	c.asked = append(c.asked, asked)
	return c.answers[req.PeerId()](ctx, req, collector)
}

func (c *loadSyncClient) askedPeers() (peerIds []string) {
	for _, asked := range c.asked {
		peerIds = append(peerIds, asked.peerId)
	}
	return
}

// loadGate refuses the pushes to some peers.
type loadGate struct {
	syncdeps.PushGate
	refused []string
	asked   []string
}

func (g *loadGate) AllowPush(peerId, spaceId string) bool {
	g.asked = append(g.asked, peerId)
	return spaceId != loadSpaceId || !slices.Contains(g.refused, peerId)
}

type noQueueSize struct{}

func (noQueueSize) UpdateQueueSize(size uint64, msgType int, add bool) {}

// loadFixture has a tree of signed changes, a storage that lacks it and peers that answer.
type loadFixture struct {
	t       *testing.T
	acl     list.AclList
	keys    *accountdata.AccountKeys
	root    *treechangeproto.RawTreeChangeWithId
	changes []*treechangeproto.RawTreeChangeWithId
	treeId  string
	storage *loadStorage
	client  *loadSyncClient
	getter  treeRemoteGetter
	added   byte
	// nextSize, when set, is the size of the data of the next change made
	nextSize int
}

func newLoadFixture(t *testing.T, peerIds ...string) *loadFixture {
	// other tests of the package leave their own producer and collector behind
	prevProducer, prevCollector, prevGetter := createResponseProducer, createCollector, newTreeGetter
	createResponseProducer, createCollector = response.NewResponseProducer, newFullResponseCollector
	newTreeGetter = func(deps BuildDeps, treeId string) treeGetter {
		return treeRemoteGetter{deps: deps, treeId: treeId}
	}
	t.Cleanup(func() {
		createResponseProducer, createCollector, newTreeGetter = prevProducer, prevCollector, prevGetter
	})
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	acl, err := list.NewInMemoryDerivedAcl(loadSpaceId, keys)
	require.NoError(t, err)
	root, err := objecttree.CreateObjectTreeRoot(objecttree.ObjectTreeCreatePayload{
		PrivKey:    keys.SignKey,
		ChangeType: "type",
		SpaceId:    loadSpaceId,
		Seed:       []byte("seed"),
		Timestamp:  1,
	}, acl)
	require.NoError(t, err)
	fx := &loadFixture{
		t:       t,
		acl:     acl,
		keys:    keys,
		root:    root,
		treeId:  root.Id,
		storage: newLoadStorage(t),
		client: &loadSyncClient{
			RequestFactory: NewRequestFactory(loadSpaceId),
			answers:        map[string]loadAnswer{},
		},
	}
	fx.makeChanges(-1)
	fx.getter = treeRemoteGetter{
		deps: BuildDeps{
			SpaceId:      loadSpaceId,
			SyncClient:   fx.client,
			AclList:      acl,
			SpaceStorage: fx.storage,
			PeerGetter:   loadPeerGetter{peerIds: peerIds},
		},
		treeId: root.Id,
	}
	return fx
}

// asChildOfDeleted makes the tree of the fixture a child of a tree queued for deletion: a
// storage that takes it marks it queued too.
func (fx *loadFixture) asChildOfDeleted() {
	const parentId = "parent"
	root, err := objecttree.DeriveObjectTreeRoot(objecttree.ObjectTreeDerivePayload{
		ChangeType: "type",
		SpaceId:    loadSpaceId,
		ParentId:   parentId,
	}, fx.acl)
	require.NoError(fx.t, err)
	fx.root, fx.treeId, fx.getter.treeId = root, root.Id, root.Id
	fx.makeChanges(-1)
	fx.storage.markDeleted(fx.t, parentId)
}

// deletedStatus returns the deletion status the storage has of the tree.
func (fx *loadFixture) deletedStatus() headstorage.DeletedStatus {
	entry, err := fx.storage.headStorage.GetEntry(context.Background(), fx.treeId)
	require.NoError(fx.t, err)
	return entry.DeletedStatus
}

// makeChanges gives the tree a new chain of changes; the one at the snapshot index, if any,
// is a snapshot.
func (fx *loadFixture) makeChanges(snapshot int) {
	source := newLoadStorage(fx.t).putTree(fx.t, fx, 0)
	fx.changes = nil
	for i := range loadChanges {
		fx.changes = append(fx.changes, fx.addChange(source, i == snapshot))
	}
}

// addChange adds a change of this side to the tree of a peer and returns it.
func (fx *loadFixture) addChange(tree objecttree.ObjectTree, isSnapshot bool) *treechangeproto.RawTreeChangeWithId {
	tree.Lock()
	defer tree.Unlock()
	// the same data on the same heads would be the same change
	fx.added++
	size := loadChangeSize
	if fx.nextSize != 0 {
		size, fx.nextSize = fx.nextSize, 0
	}
	data := make([]byte, size)
	data[0] = fx.added
	res, err := tree.AddContent(context.Background(), objecttree.SignableChangeContent{
		Data:       data,
		Key:        fx.keys.SignKey,
		IsSnapshot: isSnapshot,
		DataType:   "type",
	})
	require.NoError(fx.t, err)
	require.Len(fx.t, res.Added, 1)
	return res.RawChanges()[0]
}

// largeFirstChange gives the tree a chain whose first change fills a response batch: a
// peer sends the root alone in its first response.
func (fx *loadFixture) largeFirstChange() {
	fx.nextSize = batchSize
	fx.makeChanges(-1)
}

// asDerived makes the tree of the fixture a derived one; it has no changes.
func (fx *loadFixture) asDerived() {
	root, err := objecttree.DeriveObjectTreeRoot(objecttree.ObjectTreeDerivePayload{
		ChangeType: "type",
		SpaceId:    loadSpaceId,
	}, fx.acl)
	require.NoError(fx.t, err)
	fx.root, fx.treeId, fx.getter.treeId = root, root.Id, root.Id
	fx.changes = nil
}

func (fx *loadFixture) responsibleCtx() context.Context {
	return peer.CtxWithPeerId(context.Background(), peer.CtxResponsiblePeers)
}

// build loads the tree as an app does. The status is told of each tree received from a
// peer: receives has the peers.
func (fx *loadFixture) build(ctx context.Context) (tree SyncTree, receives []string, err error) {
	status := mock_syncstatus.NewMockStatusUpdater(gomock.NewController(fx.t))
	var received [][]string
	status.EXPECT().ObjectReceive(gomock.Any(), fx.treeId, gomock.Any()).AnyTimes().Do(func(peerId, _ string, heads []string) {
		receives = append(receives, peerId)
		received = append(received, heads)
	})
	deps := fx.getter.deps
	deps.SyncStatus = status
	deps.BuildObjectTree = objecttree.BuildObjectTree
	tree, err = BuildSyncTreeOrGetRemote(ctx, fx.treeId, deps)
	for _, heads := range received {
		require.ElementsMatch(fx.t, tree.Heads(), heads)
	}
	return
}

// refuse gives the loader a gate that refuses the pushes to the peers.
func (fx *loadFixture) refuse(peerIds ...string) *loadGate {
	gate := &loadGate{refused: peerIds}
	fx.getter.deps.PushGate = gate
	return gate
}

func (fx *loadFixture) answer(peerId string, answer loadAnswer) {
	fx.client.answers[peerId] = answer
}

// headsOf returns the heads of the tree in st.
func (fx *loadFixture) headsOf(st objecttree.Storage) []string {
	heads, err := st.Heads(context.Background())
	require.NoError(fx.t, err)
	return heads
}

func (fx *loadFixture) head(count int) []string {
	return []string{fx.changes[count-1].Id}
}

// loadServe says how a peer that has the tree serves it.
type loadServe struct {
	// count is the number of changes the peer has
	count int
	// dropAfter breaks the stream after that many batches, 0 never
	dropAfter int
	// before runs before the peer answers
	before func()
	// change alters a batch before this side gets it
	change func(batch int, resp *response.Response)
}

// has makes the peer answer as a peer that has the tree does: through the stream handler
// of its own tree, batch by batch.
func (fx *loadFixture) has(peerId string, serve loadServe) {
	fx.serves(peerId, newLoadStorage(fx.t).putTree(fx.t, fx, serve.count), serve)
}

// serves makes the peer answer from the tree; the count of serve is not used.
func (fx *loadFixture) serves(peerId string, tree objecttree.ObjectTree, serve loadServe) {
	handler := &syncHandler{
		tree:       &syncTree{ObjectTree: tree},
		syncClient: fx.client,
		spaceId:    loadSpaceId,
	}
	fx.answer(peerId, func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
		if serve.before != nil {
			serve.before()
		}
		msg, err := req.Proto()
		require.NoError(fx.t, err)
		incoming := objectmessages.NewByteRequest("requester", loadSpaceId, req.ObjectId(), msg.(*spacesyncproto.ObjectSyncMessage).Payload)
		batches := 0
		_, err = handler.HandleStreamRequest(ctx, incoming, noQueueSize{}, func(msg proto.Message) error {
			if serve.dropAfter != 0 && batches == serve.dropAfter {
				return errStreamDropped
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			resp := collector.NewResponse().(*response.Response)
			if err := resp.SetProtoMessage(msg.(*spacesyncproto.ObjectSyncMessage)); err != nil {
				return err
			}
			if serve.change != nil {
				serve.change(batches, resp)
			}
			batches++
			return collector.CollectResponse(ctx, req.PeerId(), req.ObjectId(), resp)
		})
		if err != nil {
			return err
		}
		if batches == 0 {
			return io.EOF
		}
		return nil
	})
}

// lacks makes the peer refuse with err.
func (fx *loadFixture) lacks(peerId string, err error) {
	fx.answer(peerId, func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
		return err
	})
}

// silent makes the peer take the request and send nothing.
func (fx *loadFixture) silent(peerId string) {
	fx.answer(peerId, func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
		<-ctx.Done()
		return ctx.Err()
	})
}
