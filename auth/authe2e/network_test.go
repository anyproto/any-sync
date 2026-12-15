// Package authe2e tests hosted sync grants end to end: a coordinator, sync and file nodes
// and a client run as apps in one process and talk over real transports on localhost.
package authe2e

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authclient"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/endtoendtest/testpeer/testproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc"
	rpcserver "github.com/anyproto/any-sync/net/rpc/server"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/quic"
	"github.com/anyproto/any-sync/net/transport/yamux"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/any-sync/util/crypto"
)

var ctx = context.Background()

const (
	testSpace  = "space1"
	otherSpace = "space2"
	// waitFor bounds every wait on the network
	waitFor = 30 * time.Second
	tick    = 10 * time.Millisecond
	// getSyncReceiptRPC is the dRPC name of GetSyncReceipt
	getSyncReceiptRPC = "/coordinator.Coordinator/GetSyncReceipt"
)

const (
	syncWrite = authproto.Permission_SyncWrite
	fileWrite = authproto.Permission_FileWrite
)

// nodeTypes are the peers of a test network, one per type.
var nodeTypes = []nodeconf.NodeType{
	nodeconf.NodeTypeTree,
	nodeconf.NodeTypeFile,
	nodeconf.NodeTypeFileV2,
	nodeconf.NodeTypeConsensus,
	nodeconf.NodeTypeCoordinator,
}

// testNet is a network on localhost: its key, one peer per node type and the addresses of
// the servers started so far. Clients dial over the transport of scheme.
type testNet struct {
	t      *testing.T
	key    crypto.PrivKey
	peers  map[nodeconf.NodeType]*accountdata.AccountKeys
	addrs  map[string]string
	id     string
	scheme string
}

func newTestNet(t *testing.T, scheme string) *testNet {
	key, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	tn := &testNet{
		t:      t,
		key:    key,
		peers:  map[nodeconf.NodeType]*accountdata.AccountKeys{},
		addrs:  map[string]string{},
		id:     key.GetPublic().Network(),
		scheme: scheme,
	}
	for _, nodeType := range nodeTypes {
		tn.peers[nodeType] = newAccount(t)
	}
	// the account of the coordinator is the network key: clients check it on every call
	coordinator := tn.peers[nodeconf.NodeTypeCoordinator]
	tn.peers[nodeconf.NodeTypeCoordinator] = accountdata.New(coordinator.PeerKey, key)
	return tn
}

// conf returns the configuration of the network with the addresses of the servers started so far.
func (tn *testNet) conf() nodeconf.Configuration {
	conf := nodeconf.Configuration{Id: "conf1", NetworkId: tn.id, Epoch: 1, CreationTime: time.Now()}
	for _, nodeType := range nodeTypes {
		node := nodeconf.Node{PeerId: tn.peers[nodeType].PeerId, Types: []nodeconf.NodeType{nodeType}}
		if addr, ok := tn.addrs[node.PeerId]; ok {
			node.Addresses = []string{addr}
		}
		conf.Nodes = append(conf.Nodes, node)
	}
	return conf
}

// startNode starts the node of the type: the auth service and a write path behind it.
func (tn *testNet) startNode(nodeType nodeconf.NodeType, enforced bool) *server {
	return tn.startNodeAt(nodeType, enforced, nil)
}

// startNodeAt starts the node on the listen addresses by scheme; nil takes new ports.
func (tn *testNet) startNodeAt(nodeType nodeconf.NodeType, enforced bool, listen map[string]string) *server {
	conf := &config{nodeConf: tn.conf(), auth: auth.Config{Enforced: enforced}}
	return tn.startServer(tn.peers[nodeType], listen, conf, auth.New(), &writeService{})
}

// startP2PPeer starts a device that is no peer of the network configuration, with the
// write path of a node in observe mode.
func (tn *testNet) startP2PPeer() *server {
	return tn.startServer(newAccount(tn.t), nil, &config{nodeConf: tn.conf()}, auth.New(), &writeService{})
}

// startCoordinator starts the coordinator of the network with the service.
func (tn *testNet) startCoordinator(coord *coordinatorService) *server {
	coord.networkKey = tn.key
	return tn.startServer(tn.peers[nodeconf.NodeTypeCoordinator], nil, &config{nodeConf: tn.conf()}, coord)
}

// startServer starts the peer, listening on localhost over both transports: on the
// addresses of listen by scheme, or on new ports when it is nil.
func (tn *testNet) startServer(keys *accountdata.AccountKeys, listen map[string]string, conf *config, components ...app.Component) *server {
	if listen == nil {
		listen = map[string]string{transport.Yamux: "127.0.0.1:0", transport.Quic: "127.0.0.1:0"}
	}
	s := &server{keys: keys, conns: newConnCounter()}
	a, y, q := newApp(conf, s.keys, s.conns)
	for _, comp := range components {
		a.Register(comp)
	}
	require.NoError(tn.t, a.Start(ctx))
	s.app = a
	tn.t.Cleanup(func() { s.stop(tn.t) })

	lis, err := net.Listen("tcp", listen[transport.Yamux])
	require.NoError(tn.t, err)
	y.AddListener(lis)
	// quic-go releases the UDP port of a closed listener after its draining period
	var quicAddr string
	require.Eventually(tn.t, func() bool {
		addrs, err := q.ListenAddrs(ctx, listen[transport.Quic])
		if err != nil {
			return false
		}
		quicAddr = addrs[0].String()
		return true
	}, waitFor, tick, "the UDP port is free")
	s.listen = map[string]string{transport.Yamux: lis.Addr().String(), transport.Quic: quicAddr}
	tn.addrs[s.keys.PeerId] = s.addr(tn.scheme)
	s.pool = a.MustComponent(pool.CName).(pool.Pool)
	s.auth, _ = a.Component(auth.CName).(auth.AuthService)
	return s
}

// startClient starts the app of the account as an application composes it, with the
// receipt client and the store, if any.
func (tn *testNet) startClient(keys *accountdata.AccountKeys, store authclient.Store) *client {
	c := &client{keys: keys, conns: newConnCounter(), auth: authclient.New()}
	c.auth.Observe(func(authclient.State) { c.notes.Add(1) })
	a, _, _ := newApp(&config{nodeConf: tn.conf()}, keys, c.conns)
	a.Register(coordinatorclient.New())
	if store != nil {
		a.Register(store)
	}
	a.Register(c.auth)
	tn.runClient(c, a)
	return c
}

// startBareClient starts the app of the account without the receipt client: the
// connections to the network peers present the headers of hp.
func (tn *testNet) startBareClient(keys *accountdata.AccountKeys, hp peer.HeaderProvider) *client {
	c := &client{keys: keys, conns: newConnCounter()}
	a, _, _ := newApp(&config{nodeConf: tn.conf()}, keys, c.conns)
	tn.runClient(c, a)
	a.MustComponent(secureservice.CName).(secureservice.SecureService).SetHeaderProvider(hp)
	return c
}

func (tn *testNet) runClient(c *client, a *app.App) {
	require.NoError(tn.t, a.Start(ctx))
	c.app = a
	c.pool = a.MustComponent(pool.CName).(pool.Pool)
	tn.t.Cleanup(func() { c.stop(tn.t) })
}

// server is a node or the coordinator.
type server struct {
	app  *app.App
	keys *accountdata.AccountKeys
	pool pool.Pool
	// auth is nil on the coordinator
	auth  auth.AuthService
	conns *connCounter
	// listen holds the addresses the server listens on, by scheme
	listen map[string]string
}

func (s *server) stop(t *testing.T) {
	require.NoError(t, s.app.Close(ctx))
}

// addr returns the address the server listens on over the transport of the scheme.
func (s *server) addr(scheme string) string {
	return scheme + "://" + s.listen[scheme]
}

// peerOf returns the connection of the client as the server sees it, nil if there is none.
func (s *server) peerOf(c *client) peer.Peer {
	p, err := s.pool.Pick(ctx, c.keys.PeerId)
	if err != nil {
		return nil
	}
	return p
}

// presented returns the receipt the client has presented last on its connection, nil if none.
func (s *server) presented(c *client) []byte {
	p := s.peerOf(c)
	if p == nil {
		return nil
	}
	raw, _ := peer.CtxHeader(p.Context(), auth.HeaderSyncReceipt)
	return raw
}

// verdict returns what the node makes of a write of the client on its connection.
func (s *server) verdict(t *testing.T, c *client, perm authproto.Permission, spaceId string) auth.State {
	var p peer.Peer
	// a node serves a connection before its pool has it
	require.Eventually(t, func() bool {
		p = s.peerOf(c)
		return p != nil
	}, waitFor, tick, "the client has no connection with the node")
	return s.auth.Inspect(p.Context(), auth.Action{SpaceId: spaceId, Perm: perm})
}

// client is the app of an account.
type client struct {
	app  *app.App
	keys *accountdata.AccountKeys
	pool pool.Pool
	// auth is nil on a client without the receipt client
	auth  authclient.Client
	conns *connCounter
	// notes counts the calls of the Observe callback
	notes atomic.Int64
}

func (c *client) stop(t *testing.T) {
	require.NoError(t, c.app.Close(ctx))
}

// awaitFetched waits for the first answer of the coordinator.
func (c *client) awaitFetched(t *testing.T) {
	require.Eventually(t, func() bool { return c.auth.State().Fetched }, waitFor, tick, "the coordinator has not answered the client")
}

// write sends the stand-in of a write to the node and returns what the node answers.
func (c *client) write(node *server, perm authproto.Permission, spaceId string) error {
	wctx, cancel := context.WithTimeout(ctx, waitFor)
	defer cancel()
	p, err := c.pool.Get(wctx, node.keys.PeerId)
	if err != nil {
		return err
	}
	return p.DoDrpc(wctx, func(conn drpc.Conn) error {
		_, err := testproto.NewDRPCTestClient(conn).Unary(wctx, &testproto.StreamMessage{ReqData: spaceId, N: int64(perm)})
		return err
	})
}

// openStream opens a long-lived stream of writes to the node on a sub conn of its own,
// as a sync stream is. The test closes it.
func (c *client) openStream(t *testing.T, node *server) *writeStream {
	p, err := c.pool.Get(ctx, node.keys.PeerId)
	require.NoError(t, err)
	sctx, cancel := context.WithCancel(ctx)
	conn, err := p.AcquireDrpcConn(sctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		p.ReleaseDrpcConn(sctx, conn)
	})
	stream, err := testproto.NewDRPCTestClient(conn).BiDirectionalStream(sctx)
	require.NoError(t, err)
	return &writeStream{stream: stream}
}

// knowPeer gives the client the address of a peer outside the network configuration.
func (c *client) knowPeer(s *server, scheme string) {
	c.app.MustComponent(peerservice.CName).(peerservice.PeerService).SetPeerAddrs(s.keys.PeerId, []string{s.addr(scheme)})
}

// coordinatorClient returns the coordinator client of the app.
func (c *client) coordinatorClient() coordinatorclient.CoordinatorClient {
	return c.app.MustComponent(coordinatorclient.CName).(coordinatorclient.CoordinatorClient)
}

// writeStream is a stream of writes to a node.
type writeStream struct {
	stream testproto.DRPCTest_BiDirectionalStreamClient
}

// write sends a write and returns whether the node has taken it.
func (s *writeStream) write(perm authproto.Permission, spaceId string) (taken bool, err error) {
	if err = s.stream.Send(&testproto.StreamMessage{ReqData: spaceId, N: int64(perm)}); err != nil {
		return false, err
	}
	resp, err := s.stream.Recv()
	if err != nil {
		return false, err
	}
	return resp.Repeat == 1, nil
}

// coordinatorKind is how a coordinator knows GetSyncReceipt.
type coordinatorKind int

const (
	// coordinatorCurrent signs receipts.
	coordinatorCurrent coordinatorKind = iota
	// coordinatorUnimplemented has the method in its service and answers it as unimplemented.
	coordinatorUnimplemented
	// coordinatorLegacy is built before the method: its dRPC mux does not know it.
	coordinatorLegacy
)

// policy is what the coordinator answers an account. A receipt ends with its latest grant
// and after lifetime at latest, the way the coordinator caps receipts.
type policy struct {
	grants []*authproto.Grant
	// raw, when set, is answered as the receipt as it is
	raw []byte
	// lifetime is the longest signed lifetime of a receipt, an hour when zero
	lifetime   time.Duration
	retryAfter uint32
	enforced   bool
}

// issue signs the receipt of the policy for the account, as the coordinator does at now.
func (p policy) issue(networkKey crypto.PrivKey, account crypto.PubKey, now time.Time) (raw []byte, err error) {
	issuedAt := uint64(now.Unix())
	validUntil := uint64(now.Add(cmp.Or(p.lifetime, time.Hour)).Unix())
	grants := auth.MergeGrants(p.grants, issuedAt, validUntil)
	if len(grants) > 0 {
		validUntil = slices.MaxFunc(grants, func(a, b *authproto.Grant) int { return cmp.Compare(a.ValidUntil, b.ValidUntil) }).ValidUntil
	}
	return auth.IssueReceipt(networkKey, auth.ReceiptParams{Account: account, Grants: grants, IssuedAt: issuedAt, ValidUntil: validUntil})
}

// coordinatorService is the coordinator of a test network. GetSyncReceipt signs a receipt
// for the calling account with the network key, by the policy the test has set.
type coordinatorService struct {
	coordinatorproto.DRPCCoordinatorUnimplementedServer
	networkKey crypto.PrivKey
	common     policy
	// accounts holds the policies of single accounts, by account id
	accounts map[string]policy
	// calls counts the calls by account id
	calls map[string]int
	// hold, while set, keeps calls waiting until it is closed
	hold chan struct{}
	// headers holds the receipt header of every call, nil for a call without one
	headers [][]byte
	kind    coordinatorKind
	mu      sync.Mutex
}

func newCoordinator(kind coordinatorKind, common policy) *coordinatorService {
	return &coordinatorService{kind: kind, common: common, accounts: map[string]policy{}, calls: map[string]int{}}
}

func (c *coordinatorService) Name() string {
	return "test.coordinator"
}

func (c *coordinatorService) Init(a *app.App) error {
	srv := a.MustComponent(rpcserver.CName).(rpcserver.DRPCServer)
	if c.kind == coordinatorLegacy {
		return srv.Register(c, withoutMethod{Description: coordinatorproto.DRPCCoordinatorDescription{}, rpc: getSyncReceiptRPC})
	}
	return coordinatorproto.DRPCRegisterCoordinator(srv, c)
}

// set replaces the policy of the accounts without one of their own.
func (c *coordinatorService) set(p policy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.common = p
}

// setFor sets the policy of the account.
func (c *coordinatorService) setFor(account crypto.PubKey, p policy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accounts[account.Account()] = p
}

// holdCalls keeps the calls from now on waiting until release.
func (c *coordinatorService) holdCalls() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hold == nil {
		c.hold = make(chan struct{})
	}
}

// release lets the held calls go on.
func (c *coordinatorService) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hold != nil {
		close(c.hold)
		c.hold = nil
	}
}

// callsOf returns the number of GetSyncReceipt calls of the account so far.
func (c *coordinatorService) callsOf(account crypto.PubKey) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[account.Account()]
}

// receiptHeaders returns the receipt header of every call so far.
func (c *coordinatorService) receiptHeaders() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.headers)
}

func (c *coordinatorService) GetSyncReceipt(ctx context.Context, req *coordinatorproto.GetSyncReceiptRequest) (*coordinatorproto.GetSyncReceiptResponse, error) {
	if c.kind != coordinatorCurrent {
		return c.DRPCCoordinatorUnimplementedServer.GetSyncReceipt(ctx, req)
	}
	account, err := peer.CtxPubKey(ctx)
	if err != nil {
		return nil, coordinatorproto.ErrForbidden
	}
	header, _ := peer.CtxHeader(ctx, auth.HeaderSyncReceipt)
	c.mu.Lock()
	c.headers = append(c.headers, slices.Clone(header))
	c.calls[account.Account()]++
	p, ok := c.accounts[account.Account()]
	if !ok {
		p = c.common
	}
	hold := c.hold
	c.mu.Unlock()

	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	raw := p.raw
	if raw == nil {
		if raw, err = p.issue(c.networkKey, account, time.Now()); err != nil {
			return nil, err
		}
	}
	return &coordinatorproto.GetSyncReceiptResponse{Receipt: raw, Enforced: p.enforced, RetryAfter: p.retryAfter}, nil
}

// withoutMethod is a service description without one of its methods, as a server built
// before the method existed describes the service.
type withoutMethod struct {
	drpc.Description
	rpc string
}

func (d withoutMethod) NumMethods() int {
	return d.Description.NumMethods() - 1
}

func (d withoutMethod) Method(n int) (rpc string, enc drpc.Encoding, receiver drpc.Receiver, method any, ok bool) {
	for i := range d.Description.NumMethods() {
		if rpc, enc, receiver, method, ok = d.Description.Method(i); rpc == d.rpc {
			continue
		}
		if n == 0 {
			return rpc, enc, receiver, method, ok
		}
		n--
	}
	return "", nil, nil, nil, false
}

// writeService stands in for the write path of a node: a write goes through when the auth
// service allows it, and is answered with the registered denial otherwise.
type writeService struct {
	testproto.DRPCTestUnimplementedServer
	auth auth.AuthService
}

func (w *writeService) Name() string {
	return "test.writes"
}

func (w *writeService) Init(a *app.App) error {
	w.auth = a.MustComponent(auth.CName).(auth.AuthService)
	return testproto.DRPCRegisterTest(a.MustComponent(rpcserver.CName).(rpcserver.DRPCServer), w)
}

// Unary is a write with the permission N to the space ReqData.
func (w *writeService) Unary(ctx context.Context, msg *testproto.StreamMessage) (*testproto.StreamMessage, error) {
	if !w.isAllow(ctx, msg) {
		return nil, auth.ErrGrantRequired
	}
	return msg, nil
}

// BiDirectionalStream takes a write per message, as Unary does, and answers whether it has
// taken it: Repeat is 1 for a write taken, 0 for one refused. A refusal keeps the stream up.
func (w *writeService) BiDirectionalStream(stream testproto.DRPCTest_BiDirectionalStreamStream) error {
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		msg.Repeat = 0
		if w.isAllow(stream.Context(), msg) {
			msg.Repeat = 1
		}
		if err = stream.Send(msg); err != nil {
			return err
		}
	}
}

func (w *writeService) isAllow(ctx context.Context, msg *testproto.StreamMessage) bool {
	return w.auth.IsAllow(ctx, auth.Action{SpaceId: msg.ReqData, Op: "testWrite", Perm: authproto.Permission(msg.N)})
}

// memStore keeps receipts in memory, the way a Store keeps them on the device.
type memStore struct {
	saved map[string]authclient.Saved
	mu    sync.Mutex
}

func newMemStore() *memStore {
	return &memStore{saved: map[string]authclient.Saved{}}
}

func (s *memStore) Init(*app.App) error {
	return nil
}

func (s *memStore) Name() string {
	return authclient.CNameStore
}

func (s *memStore) LoadReceipt(_ context.Context, networkId, account string) (saved authclient.Saved, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved[networkId+"/"+account], nil
}

func (s *memStore) SaveReceipt(_ context.Context, networkId, account string, saved authclient.Saved) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved[networkId+"/"+account] = authclient.Saved{Receipt: slices.Clone(saved.Receipt), Enforced: saved.Enforced}
	return nil
}

// connCounter counts the connections an app has made or accepted, by remote peer.
type connCounter struct {
	connected map[string]int
	mu        sync.Mutex
}

func newConnCounter() *connCounter {
	return &connCounter{connected: map[string]int{}}
}

func (c *connCounter) ObservePeerEvent(ev peerobserver.Event) {
	if ev.Kind != peerobserver.KindConnected {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connected[ev.PeerId]++
}

// count returns the number of connections with the peer so far.
func (c *connCounter) count(peerId string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected[peerId]
}

// fixedHeaders presents one receipt to the network peers, whatever it holds.
type fixedHeaders struct {
	receipt []byte
}

func (h fixedHeaders) ProtoHeaders(string) (headers map[string][]byte, gen uint64) {
	return map[string][]byte{auth.HeaderSyncReceipt: h.receipt}, 1
}

// config is the config component of every app of a test network.
type config struct {
	nodeConf nodeconf.Configuration
	auth     auth.Config
}

func (c *config) Init(*app.App) error {
	return nil
}

func (c *config) Name() string {
	return "config"
}

func (c *config) GetNodeConf() nodeconf.Configuration {
	return c.nodeConf
}

func (c *config) GetAuth() auth.Config {
	return c.auth
}

func (c *config) GetDrpc() rpc.Config {
	return rpc.Config{Stream: rpc.StreamConfig{MaxMsgSizeMb: 1}}
}

func (c *config) GetYamux() yamux.Config {
	return yamux.Config{WriteTimeoutSec: 10, DialTimeoutSec: 10}
}

func (c *config) GetQuic() quic.Config {
	return quic.Config{WriteTimeoutSec: 10, DialTimeoutSec: 10}
}

// confSource has no configuration newer than the one an app starts with.
type confSource struct{}

func (s *confSource) Init(*app.App) error {
	return nil
}

func (s *confSource) Name() string {
	return nodeconf.CNameSource
}

func (s *confSource) GetLast(context.Context, string) (conf nodeconf.Configuration, err error) {
	return conf, nodeconf.ErrConfigurationNotFound
}

// IsNetworkNeedsUpdate makes the source the protocol version checker of nodeconf.
func (s *confSource) IsNetworkNeedsUpdate(context.Context) (bool, error) {
	return false, nil
}

// confStore keeps no configuration.
type confStore struct{}

func (s *confStore) Init(*app.App) error {
	return nil
}

func (s *confStore) Name() string {
	return nodeconf.CNameStore
}

func (s *confStore) GetLast(context.Context, string) (conf nodeconf.Configuration, err error) {
	return conf, nodeconf.ErrConfigurationNotFound
}

func (s *confStore) SaveLast(context.Context, nodeconf.Configuration) error {
	return nil
}

// newApp registers what every app of a test network runs: the account, the network
// configuration, the secure service, the dRPC server, the pool and both transports.
func newApp(conf *config, keys *accountdata.AccountKeys, conns *connCounter) (a *app.App, y yamux.Yamux, q quic.Quic) {
	a, y, q = new(app.App), yamux.New(), quic.New()
	a.Register(conf).
		Register(accounttest.NewWithAcc(keys)).
		Register(&confSource{}).
		Register(&confStore{}).
		Register(nodeconf.New()).
		Register(secureservice.New()).
		Register(rpcserver.New()).
		Register(pool.New()).
		Register(peerservice.New()).
		Register(peerobserver.New(conns)).
		Register(y).
		Register(q)
	return a, y, q
}

// newAccount returns the keys of a new account on a new device.
func newAccount(t *testing.T) *accountdata.AccountKeys {
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	return keys
}

// forEachTransport runs the scenario on a network of its own over every transport, in parallel.
func forEachTransport(t *testing.T, scenario func(t *testing.T, tn *testNet)) {
	for _, scheme := range []string{transport.Yamux, transport.Quic} {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			scenario(t, newTestNet(t, scheme))
		})
	}
}

// allSpaces is a grant of the permissions in every space until the time.
func allSpaces(until time.Time, perms ...authproto.Permission) *authproto.Grant {
	return &authproto.Grant{Perms: perms, ValidUntil: uint64(until.Unix()), Scope: &authproto.Grant_AllSpaces{AllSpaces: true}}
}

// receiptEnd returns the end of a raw receipt.
func receiptEnd(t *testing.T, raw []byte) time.Time {
	payload, err := auth.ParseReceipt(raw)
	require.NoError(t, err)
	return time.Unix(int64(payload.ValidUntil), 0)
}
