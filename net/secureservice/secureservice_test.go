package secureservice

import (
	"context"
	"crypto/tls"
	"errors"
	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/secureservice/handshake"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/testutil/testnodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

var ctx = context.Background()

func TestHandshake(t *testing.T) {
	nc := testnodeconf.GenNodeConfig(2)
	fxS := newFixture(t, nc, nc.GetAccountService(0), 0, nil)
	defer fxS.Finish(t)
	sc, cc := net.Pipe()
	defer sc.Close()
	defer cc.Close()

	type acceptRes struct {
		ctx  context.Context
		conn net.Conn
		err  error
	}
	resCh := make(chan acceptRes)
	go func() {
		var ar acceptRes
		ar.ctx, ar.conn, ar.err = fxS.SecureInbound(ctx, sc)
		resCh <- ar
	}()

	fxC := newFixture(t, nc, nc.GetAccountService(1), 0, nil)
	defer fxC.Finish(t)

	cctx, cconn, err := fxC.SecureOutbound(ctx, cc, "node1.example.org")
	require.NoError(t, err)
	ctxPeerId, err := peer.CtxPeerId(cctx)
	require.NoError(t, err)
	assert.Equal(t, nc.GetAccountService(0).Account().PeerId, ctxPeerId)
	res := <-resCh
	require.NoError(t, res.err)
	peerId, err := peer.CtxPeerId(res.ctx)
	require.NoError(t, err)
	accId, err := peer.CtxIdentity(res.ctx)
	require.NoError(t, err)
	marshalledId, _ := nc.GetAccountService(1).Account().SignKey.GetPublic().Marshall()
	assert.Equal(t, nc.GetAccountService(1).Account().PeerId, peerId)
	assert.Equal(t, marshalledId, accId)
	assertConnRoundTrip(t, cconn, res.conn)
}

func TestHandshakeIncompatibleVersion(t *testing.T) {
	nc := testnodeconf.GenNodeConfig(2)
	fxS := newFixture(t, nc, nc.GetAccountService(0), 1, []uint32{0, 1})
	defer fxS.Finish(t)
	sc, cc := net.Pipe()

	type acceptRes struct {
		ctx  context.Context
		conn net.Conn
		err  error
	}
	resCh := make(chan acceptRes)
	go func() {
		var ar acceptRes
		ar.ctx, ar.conn, ar.err = fxS.SecureInbound(ctx, sc)
		resCh <- ar
	}()
	fxC := newFixture(t, nc, nc.GetAccountService(1), 2, []uint32{2, 3})
	defer fxC.Finish(t)
	_, _, err := fxC.SecureOutbound(ctx, cc, "")
	require.Equal(t, handshake.ErrIncompatibleVersion, err)
	res := <-resCh
	require.Equal(t, handshake.ErrIncompatibleVersion, res.err)
}

// A peer of the previous release announces 13 and accepts 12, 13 and 14. It keeps connecting to a peer
// with the defaults of this release, whichever side dials.
func TestHandshakeWithPreviousVersion(t *testing.T) {
	const prevVersion = uint32(13)
	prevCompatible := []uint32{12, 13, 14}
	require.Equal(t, []uint32{ProtoVersion - 1, ProtoVersion, ProtoVersion + 1}, defaultCompatibleVersions)
	require.Contains(t, prevCompatible, ProtoVersion)

	for name, prevDials := range map[string]bool{"previous dials": true, "previous accepts": false} {
		t.Run(name, func(t *testing.T) {
			nc := testnodeconf.GenNodeConfig(2)
			prev := newFixture(t, nc, nc.GetAccountService(0), prevVersion, prevCompatible)
			defer prev.Finish(t)
			cur := newFixture(t, nc, nc.GetAccountService(1), 0, nil)
			defer cur.Finish(t)
			require.Equal(t, ProtoVersion, cur.protoVersion)

			dialer, acceptor := cur, prev
			if prevDials {
				dialer, acceptor = prev, cur
			}
			sc, cc := net.Pipe()
			type acceptRes struct {
				ctx context.Context
				err error
			}
			resCh := make(chan acceptRes)
			go func() {
				var ar acceptRes
				ar.ctx, _, ar.err = acceptor.SecureInbound(ctx, sc)
				resCh <- ar
			}()
			dialCtx, _, err := dialer.SecureOutbound(ctx, cc, "")
			require.NoError(t, err)
			res := <-resCh
			require.NoError(t, res.err)

			// each side learns the version the other one announced
			seenByDialer, err := peer.CtxProtoVersion(dialCtx)
			require.NoError(t, err)
			require.Equal(t, acceptor.protoVersion, seenByDialer)
			seenByAcceptor, err := peer.CtxProtoVersion(res.ctx)
			require.NoError(t, err)
			require.Equal(t, dialer.protoVersion, seenByAcceptor)
		})
	}
}

// A daemon can start before the configuration that lists it is published. The peers that
// know it as a node get in once it has applied that configuration, without a restart.
func TestHandshakeInbound_ListedAfterStart(t *testing.T) {
	nc := testnodeconf.GenNodeConfig(3)
	// the network has a node before the daemon joins, and never lists the stranger
	daemonAndNode := nc.GetNodeConf().Nodes[:2]
	nodeOnly := daemonAndNode[1:]
	source := confSource{confs: make(chan nodeconf.Configuration)}
	conf := nodeconf.New()
	daemon := New()
	a := new(app.App)
	a.Register(nc.GetAccountService(0)).
		Register(daemonConf{nodeconf.Configuration{Id: "unlisted", Nodes: nodeOnly}}).
		Register(source).
		Register(confStore{}).
		Register(conf).
		Register(daemon)
	require.NoError(t, a.Start(ctx))
	defer func() { require.NoError(t, a.Close(ctx)) }()
	applied := make(chan string, 1)
	conf.ObserveChanges(func(_, cur nodeconf.NodeConf) { applied <- cur.Id() })
	// observers run in the order they were added: when publish returns, the daemon's own has run
	publish := func(c nodeconf.Configuration) {
		timeout := time.After(10 * time.Second)
		select {
		case source.confs <- c:
		case <-timeout:
			require.FailNow(t, "the daemon does not ask for a configuration")
		}
		select {
		case id := <-applied:
			require.Equal(t, c.Id, id)
		case <-timeout:
			require.FailNow(t, "the daemon does not apply the configuration")
		}
	}

	// has the configuration that lists the daemon
	node := newFixture(t, nc, nc.GetAccountService(1), 0, nil)
	defer node.Finish(t)
	// does not know the daemon as a node, so it sends no identity
	stranger := newFixtureParams(t, fixtureParams{conf: nc, acc: nc.GetAccountService(2)})
	defer stranger.Finish(t)
	nodeIdentity, err := nc.GetAccountService(1).Account().SignKey.GetPublic().Marshall()
	require.NoError(t, err)

	// dial returns the identity of the dialer that the daemon has got
	dial := func(dialer *fixture) (identity []byte, err error) {
		sc, cc := net.Pipe()
		defer sc.Close()
		defer cc.Close()
		type acceptRes struct {
			ctx context.Context
			err error
		}
		resCh := make(chan acceptRes, 1)
		go func() {
			var ar acceptRes
			ar.ctx, _, ar.err = daemon.SecureInbound(ctx, sc)
			resCh <- ar
		}()
		_, _, err = dialer.SecureOutbound(ctx, cc, "")
		res := <-resCh
		assert.Equal(t, err, res.err, "both sides must end with the same result")
		if err != nil {
			return nil, err
		}
		return peer.CtxIdentity(res.ctx)
	}
	requireVerifies := func(t *testing.T) {
		identity, err := dial(node)
		require.NoError(t, err)
		assert.Equal(t, nodeIdentity, identity)
		_, err = dial(stranger)
		require.Equal(t, handshake.ErrSkipVerifyNotAllowed, err)
	}

	_, err = dial(node)
	require.Equal(t, handshake.ErrSkipVerifyNotAllowed, err)
	identity, err := dial(stranger)
	require.NoError(t, err)
	assert.Empty(t, identity)

	publish(nodeconf.Configuration{Id: "listed", Nodes: daemonAndNode})
	requireVerifies(t)

	// peers with an older configuration still dial a removed node as a node
	publish(nodeconf.Configuration{Id: "removed", Nodes: nodeOnly})
	requireVerifies(t)
}

// The nodeconf of a parent app runs already when a child app starts, so the configuration
// can change after Init has looked at it and before its observer is there.
func TestInit_ListedBeforeObserving(t *testing.T) {
	nc := testnodeconf.GenNodeConfig(1)
	conf := mock_nodeconf.NewMockService(gomock.NewController(t))
	var types []nodeconf.NodeType
	conf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	conf.EXPECT().NodeTypes(nc.GetAccountService(0).Account().PeerId).DoAndReturn(func(string) []nodeconf.NodeType {
		return types
	}).AnyTimes()
	conf.EXPECT().ObserveChanges(gomock.Any()).Do(func(nodeconf.ChangeObserver) {
		types = []nodeconf.NodeType{nodeconf.NodeTypeTree}
	})
	a := new(app.App)
	a.Register(nc.GetAccountService(0)).Register(conf)
	s := New().(*secureService)
	require.NoError(t, s.Init(a))
	assert.True(t, s.verifyInbound.Load())
}

// daemonConf is a config file with the network configuration that a daemon starts with.
type daemonConf struct {
	nodeConf nodeconf.Configuration
}

func (daemonConf) Init(*app.App) error                   { return nil }
func (daemonConf) Name() string                          { return "config" }
func (c daemonConf) GetNodeConf() nodeconf.Configuration { return c.nodeConf }
func (daemonConf) GetNodeConfUpdateInterval() int        { return 1 }

// confSource hands out the configurations that a test publishes.
type confSource struct {
	confs chan nodeconf.Configuration
}

func (s confSource) Init(*app.App) error { return nil }
func (s confSource) Name() string        { return nodeconf.CNameSource }
func (s confSource) GetLast(ctx context.Context, _ string) (c nodeconf.Configuration, err error) {
	select {
	case c = <-s.confs:
		return c, nil
	case <-ctx.Done():
		return c, ctx.Err()
	}
}
func (s confSource) IsNetworkNeedsUpdate(context.Context) (bool, error) { return false, nil }

type confStore struct{}

func (confStore) Init(*app.App) error { return nil }
func (confStore) Name() string        { return nodeconf.CNameStore }
func (confStore) GetLast(context.Context, string) (c nodeconf.Configuration, err error) {
	return c, nodeconf.ErrConfigurationNotFound
}
func (confStore) SaveLast(context.Context, nodeconf.Configuration) error { return nil }

func TestOutboundServerName(t *testing.T) {
	nc := testnodeconf.GenNodeConfig(1)
	for _, tc := range []struct {
		name       string
		conf       app.Component
		serverName string
		wantTCP    string
		wantQUIC   string
	}{
		{name: "default: tcp only", conf: nc, serverName: "node1.example.org", wantTCP: "node1.example.org", wantQUIC: ""},
		{name: "enableQuicSni", conf: &secureConf{Config: nc, secure: Config{EnableQuicSNI: true}}, serverName: "node1.example.org", wantTCP: "node1.example.org", wantQUIC: "node1.example.org"},
		{name: "ip address never sent", conf: &secureConf{Config: nc, secure: Config{EnableQuicSNI: true}}, serverName: "127.0.0.1", wantTCP: "", wantQUIC: ""},
		{name: "disableSni overrides enableQuicSni", conf: &secureConf{Config: nc, secure: Config{DisableSNI: true, EnableQuicSNI: true}}, serverName: "node1.example.org", wantTCP: "", wantQUIC: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t, tc.conf, nc.GetAccountService(0), 1, []uint32{1})
			defer fx.Finish(t)

			t.Run("SecureOutbound", func(t *testing.T) {
				assert.Equal(t, tc.wantTCP, sentServerName(t, func(conn net.Conn) {
					_, _, _ = fx.SecureOutbound(ctx, conn, tc.serverName)
				}))
			})
			t.Run("TlsConfig", func(t *testing.T) {
				conf, _, err := fx.TlsConfig(tc.serverName)
				require.NoError(t, err)
				assert.Equal(t, tc.wantQUIC, sentServerName(t, func(conn net.Conn) {
					_ = tls.Client(conn, conf).HandshakeContext(ctx)
				}))
			})
		})
	}
}

func TestSecureOutboundClosesConnOnTLSFailure(t *testing.T) {
	nc := testnodeconf.GenNodeConfig(1)
	fx := newFixture(t, nc, nc.GetAccountService(0), 1, []uint32{1})
	defer fx.Finish(t)
	sc, cc := net.Pipe()
	defer sc.Close()
	// answer the ClientHello with plaintext HTTP, as a misbehaving proxy would
	go func() { _, _ = io.Copy(io.Discard, sc) }()
	go func() { _, _ = sc.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n")) }()

	conn := &closeRecordingConn{Conn: cc}
	_, _, err := fx.SecureOutbound(ctx, conn, "node1.example.org")
	require.Error(t, err)
	assert.True(t, conn.closed.Load(), "conn must be closed when the TLS handshake fails")
}

type closeRecordingConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeRecordingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// sentServerName returns the SNI of the ClientHello that dial writes, aborting
// the handshake as soon as the hello is read
func sentServerName(t *testing.T, dial func(conn net.Conn)) string {
	sc, cc := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dial(cc)
		_ = cc.Close()
	}()
	var (
		gotHello   bool
		serverName string
	)
	_ = tls.Server(sc, &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			gotHello, serverName = true, hello.ServerName
			return nil, errors.New("hello captured")
		},
	}).HandshakeContext(ctx)
	_ = sc.Close()
	<-done
	require.True(t, gotHello, "no ClientHello received")
	return serverName
}

type secureConf struct {
	*testnodeconf.Config
	secure Config
}

func (c *secureConf) GetSecureService() Config { return c.secure }

func newFixture(t *testing.T, conf app.Component, acc accountservice.Service, protoVersion uint32, cv []uint32) *fixture {
	return newFixtureParams(t, fixtureParams{
		conf:         conf,
		acc:          acc,
		nodeTypes:    []nodeconf.NodeType{nodeconf.NodeTypeTree},
		protoVersion: protoVersion,
		compatible:   cv,
	})
}

type fixtureParams struct {
	conf app.Component
	acc  accountservice.Service
	// nodeTypes is what the network configuration says of every peer
	nodeTypes    []nodeconf.NodeType
	compatible   []uint32
	protoVersion uint32
}

func newFixtureParams(t *testing.T, p fixtureParams) *fixture {
	conf, acc := p.conf, p.acc
	fx := &fixture{
		ctrl:          gomock.NewController(t),
		secureService: New().(*secureService),
		acc:           acc,
		a:             new(app.App),
	}
	fx.secureService.protoVersion = p.protoVersion
	fx.secureService.compatibleVersions = p.compatible
	fx.mockNodeConf = mock_nodeconf.NewMockService(fx.ctrl)
	fx.mockNodeConf.EXPECT().Init(gomock.Any())
	fx.mockNodeConf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	fx.mockNodeConf.EXPECT().Run(ctx)
	fx.mockNodeConf.EXPECT().Close(ctx)
	fx.mockNodeConf.EXPECT().NodeTypes(gomock.Any()).Return(p.nodeTypes).AnyTimes()
	fx.mockNodeConf.EXPECT().ObserveChanges(gomock.Any()).AnyTimes()
	fx.a.Register(fx.acc).Register(conf).Register(fx.mockNodeConf).Register(fx.secureService)
	require.NoError(t, fx.a.Start(ctx))
	return fx
}

type fixture struct {
	*secureService
	a            *app.App
	acc          accountservice.Service
	ctrl         *gomock.Controller
	mockNodeConf *mock_nodeconf.MockService
}

func (fx *fixture) Finish(t *testing.T) {
	require.NoError(t, fx.a.Close(ctx))
}

type testHeaderProvider struct{}

func (testHeaderProvider) ProtoHeaders(string) (map[string][]byte, uint64) {
	return map[string][]byte{"header": []byte("value")}, 1
}

// Only a connection to a peer of the network configuration gets the header provider,
// and only the side that dials.
func TestHandshakeOutbound_HeaderProvider(t *testing.T) {
	handshakePair := func(t *testing.T, nodeTypes []nodeconf.NodeType, provider peer.HeaderProvider) (dialCtx, acceptCtx context.Context) {
		nc := testnodeconf.GenNodeConfig(2)
		acceptor := newFixtureParams(t, fixtureParams{conf: nc, acc: nc.GetAccountService(0), nodeTypes: nodeTypes})
		t.Cleanup(func() { acceptor.Finish(t) })
		dialer := newFixtureParams(t, fixtureParams{conf: nc, acc: nc.GetAccountService(1), nodeTypes: nodeTypes})
		t.Cleanup(func() { dialer.Finish(t) })
		acceptor.SetHeaderProvider(provider)
		dialer.SetHeaderProvider(provider)

		sc, cc := net.Pipe()
		type acceptRes struct {
			ctx context.Context
			err error
		}
		resCh := make(chan acceptRes)
		go func() {
			var ar acceptRes
			ar.ctx, _, ar.err = acceptor.SecureInbound(ctx, sc)
			resCh <- ar
		}()
		dialCtx, _, err := dialer.SecureOutbound(ctx, cc, "")
		require.NoError(t, err)
		res := <-resCh
		require.NoError(t, res.err)
		return dialCtx, res.ctx
	}
	networkPeer := []nodeconf.NodeType{nodeconf.NodeTypeTree}

	headersOf := func(ctx context.Context) (headers map[string][]byte, gen uint64) {
		hp := peer.CtxHeaderProvider(ctx)
		if hp == nil {
			return nil, 0
		}
		return hp.ProtoHeaders("peer")
	}
	expected, expectedGen := testHeaderProvider{}.ProtoHeaders("peer")

	t.Run("a peer of the network configuration", func(t *testing.T) {
		dialCtx, acceptCtx := handshakePair(t, networkPeer, testHeaderProvider{})
		headers, gen := headersOf(dialCtx)
		assert.Equal(t, expected, headers)
		assert.Equal(t, expectedGen, gen)
		assert.Nil(t, peer.CtxHeaderProvider(acceptCtx))
	})
	t.Run("any other peer", func(t *testing.T) {
		dialCtx, acceptCtx := handshakePair(t, nil, testHeaderProvider{})
		assert.Nil(t, peer.CtxHeaderProvider(dialCtx))
		assert.Nil(t, peer.CtxHeaderProvider(acceptCtx))
	})
	t.Run("no provider", func(t *testing.T) {
		dialCtx, _ := handshakePair(t, networkPeer, nil)
		headers, gen := headersOf(dialCtx)
		assert.Empty(t, headers)
		assert.Zero(t, gen)
	})
}

// A provider set after the dial reaches the connection, and one taken away stops.
func TestSetHeaderProvider_AfterDial(t *testing.T) {
	nc := testnodeconf.GenNodeConfig(2)
	acceptor := newFixture(t, nc, nc.GetAccountService(0), 0, nil)
	defer acceptor.Finish(t)
	dialer := newFixture(t, nc, nc.GetAccountService(1), 0, nil)
	defer dialer.Finish(t)

	sc, cc := net.Pipe()
	go func() { _, _, _ = acceptor.SecureInbound(ctx, sc) }()
	dialCtx, _, err := dialer.SecureOutbound(ctx, cc, "")
	require.NoError(t, err)
	hp := peer.CtxHeaderProvider(dialCtx)
	require.NotNil(t, hp)
	_, gen := hp.ProtoHeaders("peer")
	require.Zero(t, gen)

	dialer.SetHeaderProvider(testHeaderProvider{})
	headers, gen := hp.ProtoHeaders("peer")
	assert.Equal(t, uint64(1), gen)
	assert.Equal(t, map[string][]byte{"header": []byte("value")}, headers)

	dialer.SetHeaderProvider(nil)
	_, gen = hp.ProtoHeaders("peer")
	assert.Zero(t, gen)
}

func assertConnRoundTrip(t *testing.T, a, b net.Conn) {
	t.Helper()
	want := []byte("ping")
	errCh := make(chan error, 1)
	go func() {
		_, err := a.Write(want)
		errCh <- err
	}()
	got := make([]byte, len(want))
	_, err := io.ReadFull(b, got)
	require.NoError(t, err)
	require.NoError(t, <-errCh)
	assert.Equal(t, want, got)
}
