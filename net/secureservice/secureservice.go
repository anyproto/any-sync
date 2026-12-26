package secureservice

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/crypto"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"go.uber.org/zap"

	commonaccount "github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/secureservice/handshake"
	"github.com/anyproto/any-sync/nodeconf"
)

const CName = "common.net.secure"

var log = logger.NewNamed(CName)

var (
	// ProtoVersion 0 - first any-sync version with raw tcp connections
	// ProtoVersion 1 - version with yamux over tcp and quic
	// ProtoVersion 2 - acl compatible version
	// ProtoVersion 3 - acl with breaking changes / multiplayer
	// ProtoVersion 4 - new sync compatible version
	// ProtoVersion 5 - sync with no entry space
	// ProtoVersion 6 - sync with key value messages
	// ProtoVersion 7 - sync with new invites
	// ProtoVersion 8 - acl: transfer ownership feature, space header V1
	// ProtoVersion 9 - nested derived objects, delete restrictions (bridge release v0.11.Y)
	// ProtoVersion 10 - reserved (not used, version alignment gap)
	// ProtoVersion 11 - reserved (not used, version alignment gap)
	// ProtoVersion 12 aligns with v0.12.X
	// ProtoVersion 13 - files v2 (v2 filenodes, chash routing, space header fileprotoVersion), space exchange v2 (token-based LAN discovery), aligns with v0.13.X
	// ProtoVersion 14 - child spaces (space header parentSpaceId, acl account removal without a read key change), aligns with v0.14.X
	ProtoVersion = uint32(14)
)

var (
	// v0.14.X: accept self ±1 (V-1, V, V+1).
	defaultCompatibleVersions = []uint32{13, 14, 15}
)

func New() SecureService {
	return &secureService{}
}

type SecureService interface {
	SecureOutbound(ctx context.Context, conn net.Conn, serverName string) (cctx context.Context, rwc net.Conn, err error)
	HandshakeOutbound(ctx context.Context, conn io.ReadWriteCloser, peerId string) (cctx context.Context, err error)
	SecureInbound(ctx context.Context, conn net.Conn) (cctx context.Context, rwc net.Conn, err error)
	HandshakeInbound(ctx context.Context, conn io.ReadWriteCloser, remotePeerId string) (cctx context.Context, err error)
	TlsConfig(serverName string) (*tls.Config, <-chan crypto.PubKey, error)
	// SetHeaderProvider sets the source of the proto-handshake headers that connections
	// to the peers of the network configuration send, the ones already open included.
	// A connection to any other peer has no provider. One that is open when its peer
	// leaves the configuration keeps asking: the provider decides by the peer id it gets.
	// A provider that replaces another goes on from its generations.
	SetHeaderProvider(hp peer.HeaderProvider)
	app.Component
}

type secureService struct {
	p2pTr              *libp2ptls.Transport
	p2pIdn             *libp2ptls.Identity
	account            *accountdata.AccountKeys
	key                crypto.PrivKey
	nodeconf           nodeconf.Service
	headerProvider     atomic.Pointer[peer.HeaderProvider]
	protoVersion       uint32
	compatibleVersions []uint32
	disableSNI         bool
	enableQuicSNI      bool

	noVerifyChecker  handshake.CredentialChecker
	peerSignVerifier handshake.CredentialChecker
	// verifyInbound tells that whoever connects must prove its identity
	verifyInbound atomic.Bool
}

func (s *secureService) Init(a *app.App) (err error) {
	if s.protoVersion == 0 {
		s.protoVersion = ProtoVersion
	}
	if len(s.compatibleVersions) == 0 {
		s.compatibleVersions = defaultCompatibleVersions
	}
	account := a.MustComponent(commonaccount.CName).(commonaccount.Service)

	var conf Config
	if cg, ok := a.Component("config").(configGetter); ok {
		conf = cg.GetSecureService()
	}
	if len(conf.CompatibleVersions) > 0 {
		if !slices.Contains(conf.CompatibleVersions, s.protoVersion) {
			return fmt.Errorf("compatibleVersions %v from config must contain current ProtoVersion %d", conf.CompatibleVersions, s.protoVersion)
		}
		s.compatibleVersions = conf.CompatibleVersions
	}
	s.disableSNI = conf.DisableSNI
	s.enableQuicSNI = conf.EnableQuicSNI

	peerKey, err := account.Account().PeerKey.Raw()
	if err != nil {
		return
	}
	if s.key, err = crypto.UnmarshalEd25519PrivateKey(peerKey); err != nil {
		return
	}
	s.noVerifyChecker = newNoVerifyChecker(s.protoVersion, s.compatibleVersions, a.VersionName())
	s.peerSignVerifier = newPeerSignVerifier(s.protoVersion, s.compatibleVersions, a.VersionName(), account.Account())

	s.nodeconf = a.MustComponent(nodeconf.CName).(nodeconf.Service)

	peerId := account.Account().PeerId
	if conf.RequireClientAuth || len(s.nodeconf.NodeTypes(peerId)) > 0 {
		// require identity verification if we are node
		s.verifyInbound.Store(true)
	} else {
		// a node can start before the configuration that lists it is published. A later one
		// without it does not turn the verification off: the node is still running, and
		// peers with an older configuration dial it as a node.
		s.nodeconf.ObserveChanges(func(_, cur nodeconf.NodeConf) {
			if len(cur.NodeTypes(peerId)) > 0 {
				s.verifyInbound.Store(true)
			}
		})
		// the nodeconf of a parent app runs already: it can have changed before the observer was there
		if len(s.nodeconf.NodeTypes(peerId)) > 0 {
			s.verifyInbound.Store(true)
		}
	}

	if s.p2pTr, err = libp2ptls.New(libp2ptls.ID, s.key, nil); err != nil {
		return
	}
	if s.p2pIdn, err = libp2ptls.NewIdentity(s.key); err != nil {
		return
	}

	log.Info("secure service init", zap.String("peerId", peerId))
	return nil
}

func (s *secureService) Name() (name string) {
	return CName
}

func (s *secureService) SetHeaderProvider(hp peer.HeaderProvider) {
	if hp == nil {
		s.headerProvider.Store(nil)
		return
	}
	s.headerProvider.Store(&hp)
}

func (s *secureService) SecureInbound(ctx context.Context, conn net.Conn) (cctx context.Context, rwc net.Conn, err error) {
	sc, err := s.p2pTr.SecureInbound(ctx, conn, "")
	if err != nil {
		return nil, nil, handshake.HandshakeError{
			Err: err,
		}
	}
	if cctx, err = s.HandshakeInbound(ctx, sc, sc.RemotePeer().String()); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if rwc, err = s.wrapConn(cctx, conn, sc); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return cctx, rwc, nil
}

// HandshakeInbound runs the inbound handshake. A ctx carrying
// CtxAllowAccountCheck verifies the remote's signed identity even when the
// service default is not to (a client that accepts internet-reachable
// connections), so the resulting context always names a proven identity.
func (s *secureService) HandshakeInbound(ctx context.Context, conn io.ReadWriteCloser, peerId string) (cctx context.Context, err error) {
	checker := s.noVerifyChecker
	if s.verifyInbound.Load() || CtxIsAccountCheckAllowed(ctx) {
		checker = s.peerSignVerifier
	}
	res, err := handshake.IncomingHandshake(ctx, conn, peerId, checker)
	if err != nil {
		return nil, err
	}
	cctx = context.Background()
	cctx = peer.CtxWithPeerId(cctx, peerId)
	cctx = peer.CtxWithIdentity(cctx, res.Identity)
	cctx = peer.CtxWithClientVersion(cctx, res.ClientVersion)
	cctx = peer.CtxWithProtoVersion(cctx, res.ProtoVersion)
	return
}

// SecureOutbound runs the libp2p TLS handshake by hand rather than through
// p2pTr, which has no way to set the SNI
func (s *secureService) SecureOutbound(ctx context.Context, conn net.Conn, serverName string) (cctx context.Context, rwc net.Conn, err error) {
	conf, keyCh := s.p2pIdn.ConfigForPeer("")
	conf.ServerName = s.sniServerName(serverName)
	sc := tls.Client(conn, conf)
	remotePeerId, err := tlsClientHandshake(ctx, sc, keyCh)
	if err != nil {
		// libp2p closed the conn when its TLS handshake failed, keep doing so
		_ = conn.Close()
		return nil, nil, handshake.HandshakeError{Err: err}
	}
	if cctx, err = s.HandshakeOutbound(ctx, sc, remotePeerId); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if rwc, err = s.wrapConn(cctx, conn, sc); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return cctx, rwc, nil
}

func (s *secureService) HandshakeOutbound(ctx context.Context, conn io.ReadWriteCloser, peerId string) (cctx context.Context, err error) {
	confTypes := s.nodeconf.NodeTypes(peerId)
	var checker handshake.CredentialChecker
	if CtxIsAccountCheckAllowed(ctx) || len(confTypes) > 0 {
		checker = s.peerSignVerifier
	} else {
		checker = s.noVerifyChecker
	}
	res, err := handshake.OutgoingHandshake(ctx, conn, peerId, checker)
	if err != nil {
		return nil, err
	}
	cctx = context.Background()
	cctx = peer.CtxWithPeerId(cctx, peerId)
	cctx = peer.CtxWithIdentity(cctx, res.Identity)
	cctx = peer.CtxWithClientVersion(cctx, res.ClientVersion)
	cctx = peer.CtxWithProtoVersion(cctx, res.ProtoVersion)
	// only the peers of the network configuration get headers: a p2p peer never sees them
	if len(confTypes) > 0 {
		cctx = peer.CtxWithHeaderProvider(cctx, currentHeaderProvider{s: s})
	}
	return cctx, nil
}

func (s *secureService) TlsConfig(serverName string) (*tls.Config, <-chan crypto.PubKey, error) {
	p2pIdn, err := libp2ptls.NewIdentity(s.key)
	if err != nil {
		return nil, nil, err
	}
	conf, keyCh := p2pIdn.ConfigForPeer("")
	conf.NextProtos = []string{"anysync"}
	if s.enableQuicSNI {
		conf.ServerName = s.sniServerName(serverName)
	}
	return conf, keyCh, nil
}

// sniServerName returns the name to send as SNI when dialing serverName.
// crypto/tls never puts an IP address into SNI, so IP-addressed dials send none.
func (s *secureService) sniServerName(serverName string) string {
	if s.disableSNI {
		return ""
	}
	return serverName
}

func (s *secureService) wrapConn(cctx context.Context, base, sc net.Conn) (net.Conn, error) {
	v, err := peer.CtxProtoVersion(cctx)
	if err != nil {
		return nil, err
	}
	if s.protoVersion >= 14 && v >= 14 {
		return &boundConn{Conn: sc, base: base}, nil
	}
	return base, nil
}

// tlsClientHandshake runs the TLS handshake and returns the peer id proven by the server certificate
func tlsClientHandshake(ctx context.Context, tlsConn *tls.Conn, keyCh <-chan crypto.PubKey) (string, error) {
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return "", err
	}
	var remotePubKey crypto.PubKey
	select {
	case remotePubKey = <-keyCh:
	default:
	}
	if remotePubKey == nil {
		return "", errors.New("libp2p tls handshake bug: no key")
	}
	remotePeerId, err := libp2ppeer.IDFromPublicKey(remotePubKey)
	if err != nil {
		return "", err
	}
	return remotePeerId.String(), nil
}

// currentHeaderProvider hands out the headers of the provider that is set when a
// connection asks, so a provider set after the dial still reaches the connection.
type currentHeaderProvider struct {
	s *secureService
}

func (p currentHeaderProvider) ProtoHeaders(peerId string) (headers map[string][]byte, gen uint64) {
	hp := p.s.headerProvider.Load()
	if hp == nil {
		return nil, 0
	}
	return (*hp).ProtoHeaders(peerId)
}

type boundConn struct {
	net.Conn
	base io.Closer
}

func (c *boundConn) Close() error {
	return c.base.Close()
}
