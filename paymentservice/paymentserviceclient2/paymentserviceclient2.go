//go:generate mockgen -destination=mock/mock_paymentserviceclient2.go -package=mock_paymentserviceclient2 github.com/anyproto/any-sync/paymentservice/paymentserviceclient2 AnyPpClientServiceV2
package paymentserviceclient2

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
	"github.com/anyproto/any-sync/nodeconf"
	"go.uber.org/zap"
	"storj.io/drpc"
	"storj.io/drpc/drpcerr"

	pp "github.com/anyproto/any-sync/paymentservice/paymentserviceproto"
)

const CName = "any-pp.drpcclient2"

// unsupportedFor is how long a payment node without WatchStatus is skipped
const unsupportedFor = 5 * time.Minute

// watchPeerTTL is the peer TTL while a status stream is open on it. A stream stays
// silent until something changes (minutes), and the pool closes an acquired conn idle
// for longer than the peer TTL (1 min by default), so the TTL goes up for as long as a
// stream is open, like the coordinator and consensus streams do, and back to the
// peer's own TTL with the last one.
const watchPeerTTL = time.Hour

var log = logger.NewNamed(CName)

// ErrStatusWatchUnsupported: from WatchStatus, no payment node left to try has
// WatchStatus; from Recv, the stream's node does not have it. The next opens skip that
// node for a while.
var ErrStatusWatchUnsupported = errors.New("payment node does not support WatchStatus")

// StatusStream is an open WatchStatus stream on one payment node.
type StatusStream interface {
	// Recv returns io.EOF once the node ended the stream (its lifetime, or shutdown);
	// a client still waiting opens a new one.
	Recv() (*pp.MembershipV2_WatchStatusEvent, error)
	PeerId() string
	// Close ends the stream and releases its connection exactly once; safe from any goroutine
	// and after an error.
	Close() error
}

type AnyPpClientServiceV2 interface {
	GetProducts(ctx context.Context, in *pp.MembershipV2_GetProductsRequest) (out *pp.MembershipV2_GetProductsResponse, err error)

	GetStatus(ctx context.Context, in *pp.MembershipV2_GetStatusRequest) (out *pp.MembershipV2_GetStatusResponse, err error)

	WebAuth(ctx context.Context, in *pp.MembershipV2_WebAuthRequest) (out *pp.MembershipV2_WebAuthResponse, err error)

	AnyNameIsValid(ctx context.Context, in *pp.MembershipV2_AnyNameIsValidRequest) (out *pp.MembershipV2_AnyNameIsValidResponse, err error)

	AnyNameAllocate(ctx context.Context, in *pp.MembershipV2_AnyNameAllocateRequest) (out *pp.MembershipV2_AnyNameAllocateResponse, err error)

	StoreCartGet(ctx context.Context, in *pp.MembershipV2_StoreCartGetRequest) (out *pp.MembershipV2_StoreCartGetResponse, err error)
	StoreCartUpdate(ctx context.Context, in *pp.MembershipV2_StoreCartUpdateRequest) (out *pp.MembershipV2_StoreCartUpdateResponse, err error)

	SubscribeToUpdates(ctx context.Context, in *pp.MembershipV2_SubscribeToUpdatesRequest) (out *pp.MembershipV2_SubscribeToUpdatesResponse, err error)

	// WatchStatus opens the status stream of the account on one payment node.
	WatchStatus(ctx context.Context) (StatusStream, error)

	app.Component
}

type service struct {
	pool     pool.Pool
	nodeconf nodeconf.Service

	mu sync.Mutex
	// unsupported: peer id -> when it answered that it has no WatchStatus
	unsupported map[string]time.Time
	// watching: peer -> its open status streams (watchPeerTTL). Keyed by the
	// peer, not its id: the TTL is the peer's, and a redial makes a new one.
	watching map[peer.Peer]int
}

func (s *service) Init(a *app.App) (err error) {
	s.pool = a.MustComponent(pool.CName).(pool.Pool)
	s.nodeconf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	return nil
}

func (s *service) Name() (name string) {
	return CName
}

func New() AnyPpClientServiceV2 {
	return new(service)
}

func (s *service) doClient(ctx context.Context, fn func(cl pp.DRPCAnyPaymentProcessingV2Client) error) error {
	if len(s.nodeconf.PaymentProcessingNodePeers()) == 0 {
		log.Error("no payment processing peers configured")
		return errors.New("no paymentProcessingNode peers configured. Node config ID: " + s.nodeconf.Id())
	}

	// it will try to connect to the Payment Node
	// please use "paymentProcessingNode" type of node in the config (in the network.nodes array)
	peer, err := s.pool.GetOneOf(ctx, s.nodeconf.PaymentProcessingNodePeers())
	if err != nil {
		log.Error("failed to get a paymentnode peer. maybe you're on a custom network", zap.Error(err))
		return err
	}

	log.Debug("trying to connect to paymentProcessingNode peer: ", zap.Any("peer", peer))

	dc, err := peer.AcquireDrpcConn(ctx)
	if err != nil {
		log.Error("failed to acquire a DRPC connection to paymentnode", zap.Error(err))
		return err
	}
	defer peer.ReleaseDrpcConn(ctx, dc)

	return fn(pp.NewDRPCAnyPaymentProcessingV2Client(dc))
}

func (s *service) GetProducts(ctx context.Context, in *pp.MembershipV2_GetProductsRequest) (out *pp.MembershipV2_GetProductsResponse, err error) {
	err = s.doClient(ctx, func(cl pp.DRPCAnyPaymentProcessingV2Client) error {
		if out, err = cl.GetProducts(ctx, in); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) GetStatus(ctx context.Context, in *pp.MembershipV2_GetStatusRequest) (out *pp.MembershipV2_GetStatusResponse, err error) {
	err = s.doClient(ctx, func(cl pp.DRPCAnyPaymentProcessingV2Client) error {
		if out, err = cl.GetStatus(ctx, in); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) WebAuth(ctx context.Context, in *pp.MembershipV2_WebAuthRequest) (out *pp.MembershipV2_WebAuthResponse, err error) {
	err = s.doClient(ctx, func(cl pp.DRPCAnyPaymentProcessingV2Client) error {
		if out, err = cl.WebAuth(ctx, in); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) AnyNameIsValid(ctx context.Context, in *pp.MembershipV2_AnyNameIsValidRequest) (out *pp.MembershipV2_AnyNameIsValidResponse, err error) {
	err = s.doClient(ctx, func(cl pp.DRPCAnyPaymentProcessingV2Client) error {
		if out, err = cl.AnyNameIsValid(ctx, in); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) AnyNameAllocate(ctx context.Context, in *pp.MembershipV2_AnyNameAllocateRequest) (out *pp.MembershipV2_AnyNameAllocateResponse, err error) {
	err = s.doClient(ctx, func(cl pp.DRPCAnyPaymentProcessingV2Client) error {
		if out, err = cl.AnyNameAllocate(ctx, in); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) StoreCartGet(ctx context.Context, in *pp.MembershipV2_StoreCartGetRequest) (out *pp.MembershipV2_StoreCartGetResponse, err error) {
	err = s.doClient(ctx, func(cl pp.DRPCAnyPaymentProcessingV2Client) error {
		if out, err = cl.StoreCartGet(ctx, in); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) StoreCartUpdate(ctx context.Context, in *pp.MembershipV2_StoreCartUpdateRequest) (out *pp.MembershipV2_StoreCartUpdateResponse, err error) {
	err = s.doClient(ctx, func(cl pp.DRPCAnyPaymentProcessingV2Client) error {
		if out, err = cl.StoreCartUpdate(ctx, in); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) SubscribeToUpdates(ctx context.Context, in *pp.MembershipV2_SubscribeToUpdatesRequest) (out *pp.MembershipV2_SubscribeToUpdatesResponse, err error) {
	err = s.doClient(ctx, func(cl pp.DRPCAnyPaymentProcessingV2Client) error {
		if out, err = cl.SubscribeToUpdates(ctx, in); err != nil {
			return rpcerr.Unwrap(err)
		}
		return nil
	})
	return
}

func (s *service) WatchStatus(ctx context.Context) (StatusStream, error) {
	candidates := s.watchCandidates()
	if len(candidates) == 0 {
		return nil, ErrStatusWatchUnsupported
	}
	p, err := s.pool.GetOneOf(ctx, candidates)
	if err != nil {
		return nil, err
	}
	// before the conn is acquired, so that no GC pass sees it idle under the default TTL
	s.watchStarted(p)
	dc, err := p.AcquireDrpcConn(ctx)
	if err != nil {
		s.watchEnded(p)
		return nil, err
	}
	rs, err := pp.NewDRPCAnyPaymentProcessingV2Client(dc).WatchStatus(ctx, &pp.MembershipV2_WatchStatusRequest{})
	if err != nil {
		p.ReleaseDrpcConn(ctx, dc)
		s.watchEnded(p)
		return nil, s.watchErr(p.Id(), err)
	}
	return &statusStream{s: s, peer: p, dc: dc, rs: rs}, nil
}

// watchStarted raises the peer TTL with its first open stream
func (s *service) watchStarted(p peer.Peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watching == nil {
		s.watching = map[peer.Peer]int{}
	}
	s.watching[p]++
	if s.watching[p] == 1 {
		p.SetTTL(max(watchPeerTTL, ownTTL(p)))
	}
}

// watchEnded puts the peer's own TTL back with its last open stream
func (s *service) watchEnded(p peer.Peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watching[p]--
	if s.watching[p] <= 0 {
		delete(s.watching, p)
		p.SetTTL(ownTTL(p))
	}
}

// ownTTL is the TTL the transport set for the peer, 0 for the pool default
func ownTTL(p peer.Peer) time.Duration {
	if ctx := p.Context(); ctx != nil {
		return peer.CtxTTL(ctx)
	}
	return 0
}

// watchCandidates are the payment nodes not known to lack WatchStatus
func (s *service) watchCandidates() []string {
	peers := s.nodeconf.PaymentProcessingNodePeers()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	return slices.DeleteFunc(slices.Clone(peers), func(id string) bool {
		at, ok := s.unsupported[id]
		if ok && now.Sub(at) >= unsupportedFor {
			delete(s.unsupported, id)
			return false
		}
		return ok
	})
}

// watchErr marks a peer without the call and unwraps the rest. A plain io.EOF (the
// node's end) passes as is; a lost conn stays transport.ErrConnClosed.
func (s *service) watchErr(peerId string, err error) error {
	if !isUnknownRPC(err) {
		return rpcerr.Unwrap(err)
	}
	log.Info("payment node has no WatchStatus", zap.String("peerId", peerId))
	s.mu.Lock()
	if s.unsupported == nil {
		s.unsupported = map[string]time.Time{}
	}
	s.unsupported[peerId] = time.Now()
	s.mu.Unlock()
	return ErrStatusWatchUnsupported
}

// isUnknownRPC reports whether the remote does not have the call. A server built with
// the call and no handler answers with the code; one built without it answers with a
// protocol error that carries none.
func isUnknownRPC(err error) bool {
	return err != nil && (drpcerr.Code(err) == drpcerr.Unimplemented || strings.Contains(err.Error(), "unknown rpc"))
}

type statusStream struct {
	s         *service
	peer      peer.Peer
	dc        drpc.Conn
	rs        pp.DRPCAnyPaymentProcessingV2_WatchStatusClient
	closeOnce sync.Once
	closeErr  error
}

func (st *statusStream) Recv() (*pp.MembershipV2_WatchStatusEvent, error) {
	ev, err := st.rs.Recv()
	if err != nil {
		// an old node answers "unknown rpc" here, not on the call; io.EOF is the node's end
		return nil, st.s.watchErr(st.peer.Id(), err)
	}
	return ev, nil
}

func (st *statusStream) PeerId() string {
	return st.peer.Id()
}

func (st *statusStream) Close() error {
	st.closeOnce.Do(func() {
		st.closeErr = st.rs.Close()
		st.peer.ReleaseDrpcConn(context.Background(), st.dc)
		st.s.watchEnded(st.peer)
	})
	return st.closeErr
}
