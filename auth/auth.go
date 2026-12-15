//go:generate mockgen -destination mock_auth/mock_auth.go github.com/anyproto/any-sync/auth AuthService
package auth

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/metric"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/limiter/limiterproto"
	"github.com/anyproto/any-sync/net/rpc/server"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/anyproto/any-sync/util/periodicsync"
)

// CName is the name of the node service in the app.
const CName = "common.auth"

var log = logger.NewNamed(CName)

const (
	defaultMaxReceiptPeriod = 24 * time.Hour
	// clockLeeway is how far the clock of a receipt's issuer may run ahead of this node
	clockLeeway = 5 * time.Minute
	// sweepPeriod is how often expired accounts leave the cache and the CheckAuth budgets start over
	sweepPeriod = time.Minute
	// checkAuthBudget is how many CheckAuth calls an account has per sweepPeriod
	checkAuthBudget = 60
	// maxAccounts bounds the cache. Past it a receipt still counts on its own connection.
	maxAccounts = 1 << 20
	// maxBudgets bounds the accounts that call CheckAuth within one sweepPeriod. Past it
	// an account that has not called yet is refused until the budgets start over.
	maxBudgets = 1 << 16
	// budgetsKeep is the size up to which the budget map is reused
	budgetsKeep = 1 << 10
)

// Action is a write that needs a grant.
type Action struct {
	// SpaceId is the space written to; empty for a write that belongs to no space.
	SpaceId string
	// Op names the operation in metrics.
	Op   string
	Perm authproto.Permission
}

// State is the verdict of a node on an action of the account behind a connection.
type State struct {
	// ValidUntil is the end of the latest grant that covers the action, 0 if none does.
	ValidUntil uint64
	// Status is that of the receipts the account has presented, on this connection or
	// another: a valid receipt may cover no grant for the action.
	Status authproto.TokenStatus
	// Enforced tells whether the node denies the write when Allowed is false.
	Enforced bool
	// Allowed tells whether a grant or an exemption covers the action, whatever Enforced is.
	Allowed bool
}

// Config configures the receipt checks of a node.
type Config struct {
	// MaxReceiptPeriod is the longest signed lifetime of a receipt the node accepts, 24h by
	// default. The leeway for the issuer's clock comes on top, at both ends. A node does
	// not start with one shorter than a second.
	MaxReceiptPeriod time.Duration `yaml:"maxReceiptPeriod"`
	// Enforced makes the node deny writes without a grant. While false it only counts them.
	Enforced bool `yaml:"enforced"`
}

type configGetter interface {
	GetAuth() Config
}

// AuthService decides whether the peer behind a request holds a grant for a write.
// It reads the account and the receipt from the request context and asks nobody.
type AuthService interface {
	// IsAllow reports whether the write may go on. Without a grant it counts the write
	// and, unless enforcement is on, still allows it. The grants of a receipt count for
	// every connection of its account from the first IsAllow or Inspect on the
	// connection that carries it: a connection that only reads brings none.
	IsAllow(ctx context.Context, action Action) bool
	// Inspect returns the verdict on the action without counting it.
	Inspect(ctx context.Context, action Action) State
	app.ComponentRunnable
}

// New creates the service. Register it after nodeconf, metric and the dRPC server and
// before the transports: it registers its metrics and mounts Auth.CheckAuth in Init,
// when the app has them, and loads the past configurations in Run. It takes its Config
// from a config component with GetAuth() Config; without one nothing is enforced.
// The service refuses nothing by itself. A node asks it from the syncdeps.WriteGate of
// its root app, from the PublishGate of pubsub and from its file handlers.
func New() AuthService {
	return &authService{
		accounts:    map[accountKey]*accountGrants{},
		budgets:     map[accountKey]int{},
		now:         time.Now,
		maxAccounts: maxAccounts,
		maxBudgets:  maxBudgets,
	}
}

// accountKey is the raw Ed25519 public key of an account: one key for every encoding of it.
type accountKey [ed25519.PublicKeySize]byte

// accountKeyOf reads the key of an account from its marshalled public key.
func accountKeyOf(identity []byte) (key accountKey, ok bool) {
	// the canonical encoding is the data field alone: tag, length, 32 bytes
	if len(identity) == len(key)+2 && identity[0] == 0x12 && identity[1] == byte(len(key)) {
		copy(key[:], identity[2:])
		return key, true
	}
	pub, err := crypto.UnmarshalEd25519PublicKeyProto(identity)
	if err != nil {
		return key, false
	}
	raw, err := pub.Raw()
	if err != nil || len(raw) != len(key) {
		return key, false
	}
	copy(key[:], raw)
	return key, true
}

// accountGrants is what the valid receipts of an account add up to.
type accountGrants struct {
	grants grantSet
	// receiptUntil is the latest end of a receipt of the account
	receiptUntil uint64
}

// receipt is a verified receipt in the form the checks need.
type receipt struct {
	grants grantSet
	// account is the account the receipt is issued to
	account    accountKey
	issuedAt   uint64
	validUntil uint64
	// merged tells that the grants are in the cache of the account
	merged atomic.Bool
}

// status returns what the receipt is to the account at now: TokenValid when it counts.
func (rc *receipt) status(account accountKey, now uint64) authproto.TokenStatus {
	switch {
	case rc == nil || rc.account != account || rc.issuedAt > now+uint64(clockLeeway/time.Second):
		return authproto.TokenStatus_TokenInvalid
	case rc.validUntil <= now:
		return authproto.TokenStatus_TokenExpired
	}
	return authproto.TokenStatus_TokenValid
}

type authService struct {
	nodeConf   nodeconf.Service
	history    nodeconf.HistoryStore
	networkKey crypto.PubKey
	metrics    *metrics
	sweeper    periodicsync.PeriodicSync
	now        func() time.Time
	// verifyHeader is verify, bound once so a check passes it on without allocating
	verifyHeader func(raw []byte) any
	accounts     map[accountKey]*accountGrants
	budgets      map[accountKey]int
	networkId    string
	exempt       exemptPeers
	maxPeriod    uint64
	maxAccounts  int
	maxBudgets   int
	mu           sync.RWMutex
	budgetMu     sync.Mutex
	enforced     bool
}

func (s *authService) Name() string {
	return CName
}

func (s *authService) Init(a *app.App) (err error) {
	s.nodeConf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	s.history, _ = a.Component(nodeconf.CNameStore).(nodeconf.HistoryStore)
	s.verifyHeader = s.verify

	var conf Config
	if cg, ok := a.Component("config").(configGetter); ok {
		conf = cg.GetAuth()
	}
	switch {
	case conf.MaxReceiptPeriod == 0:
		conf.MaxReceiptPeriod = defaultMaxReceiptPeriod
	case conf.MaxReceiptPeriod < time.Second:
		// a number without a unit is nanoseconds: no receipt would be short enough
		return fmt.Errorf("auth: maxReceiptPeriod %v is shorter than a second", conf.MaxReceiptPeriod)
	}
	s.maxPeriod = uint64(conf.MaxReceiptPeriod / time.Second)
	s.enforced = conf.Enforced

	// the checks work from here on: a request may come before Run
	s.networkId = s.nodeConf.Configuration().NetworkId
	// without a network id no receipt verifies. That is a configuration to start with
	// only while nothing is denied.
	if s.networkId != "" || s.enforced {
		if s.networkKey, err = crypto.DecodeNetworkId(s.networkId); err != nil {
			return err
		}
	}
	s.exempt.nodeConf = s.nodeConf
	s.nodeConf.ObserveChanges(s.exempt.update)
	s.exempt.refresh()

	if m, ok := a.Component(metric.CName).(metric.Metric); ok && m.Registry() != nil {
		if s.metrics, err = newMetrics(m.Registry(), s.accountCount); err != nil {
			return err
		}
	}
	s.sweeper = periodicsync.NewPeriodicSyncDuration(sweepPeriod, 0, s.sweep, log)
	if srv, ok := a.Component(server.CName).(server.DRPCServer); ok {
		return authproto.DRPCRegisterAuth(srv, rpcHandler{s: s})
	}
	return nil
}

func (s *authService) Run(ctx context.Context) (err error) {
	if s.history != nil {
		s.exempt.loadHistory(ctx, s.history)
	}
	log.Info("auth service started", zap.Bool("enforced", s.enforced), zap.Uint64("maxReceiptPeriodSec", s.maxPeriod))
	s.sweeper.Run()
	return nil
}

func (s *authService) Close(ctx context.Context) (err error) {
	if s.sweeper != nil {
		s.sweeper.Close()
	}
	return nil
}

func (s *authService) IsAllow(ctx context.Context, action Action) bool {
	st := s.evaluate(ctx, action, false)
	s.metrics.countChecked(ctx, action.Op, st)
	if st.Allowed {
		return true
	}
	s.metrics.countDenied(action.Op, st.Status, st.Enforced)
	return !st.Enforced
}

func (s *authService) Inspect(ctx context.Context, action Action) State {
	return s.evaluate(ctx, action, true)
}

// evaluate decides on the action. The exemption comes from the peer id the transport has
// authenticated and is checked before the account is read: a missing account never exempts.
// With refresh the receipt of the connection is taken into the cache even when the cache
// already allows the action, so a renewed receipt reaches the other connections of the account.
func (s *authService) evaluate(ctx context.Context, action Action, refresh bool) (st State) {
	st.Enforced = s.enforced
	if peerId, err := peer.CtxPeerId(ctx); err == nil && s.exempt.contains(peerId) {
		st.Status = authproto.TokenStatus_PeerExempt
		st.Allowed = true
		return st
	}
	account, ok := ctxAccount(ctx)
	if !ok {
		st.Status = authproto.TokenStatus_TokenMissing
		return st
	}
	now := uint64(s.now().Unix())

	grantUntil, receiptUntil := s.cached(account, action)
	rc, sent := s.receiptOf(ctx)
	if grantUntil > now && !refresh {
		// a renewed receipt that came with a handshake reaches the cache with the
		// first write of its connection, though the cache allows the write already
		if sent && rc != nil && !rc.merged.Load() && rc.status(account, now) == authproto.TokenStatus_TokenValid {
			s.remember(account, rc)
		}
		return State{ValidUntil: grantUntil, Status: authproto.TokenStatus_TokenValid, Enforced: st.Enforced, Allowed: true}
	}

	st.Status = authproto.TokenStatus_TokenMissing
	if sent {
		if st.Status = rc.status(account, now); st.Status == authproto.TokenStatus_TokenValid {
			st.Status = authproto.TokenStatus_TokenMissing
			s.remember(account, rc)
			grantUntil = max(grantUntil, rc.grants.end(action.Perm, action.SpaceId))
			receiptUntil = max(receiptUntil, rc.validUntil)
		}
	}
	switch {
	case grantUntil > now:
		st.Status = authproto.TokenStatus_TokenValid
		st.ValidUntil = grantUntil
		st.Allowed = true
	case st.Status == authproto.TokenStatus_TokenInvalid:
		// the receipt of this connection is bad and nothing else allows the action
	case receiptUntil > now:
		// a receipt of the account still runs, on this connection or on another one
		st.Status = authproto.TokenStatus_TokenValid
	case receiptUntil != 0 && st.Status == authproto.TokenStatus_TokenMissing:
		st.Status = authproto.TokenStatus_TokenExpired
	}
	return st
}

// cached returns what the cache holds for the account: the end of the grant that covers
// the action and the end of the latest receipt.
func (s *authService) cached(account accountKey, action Action) (grantUntil, receiptUntil uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if acc := s.accounts[account]; acc != nil {
		return acc.grants.end(action.Perm, action.SpaceId), acc.receiptUntil
	}
	return 0, 0
}

// receiptOf returns the receipt the connection behind ctx carries. sent tells whether it
// carries one; a nil receipt is one that failed the checks. The checks run once per set of
// headers, so a receipt costs one signature check however many requests ask.
func (s *authService) receiptOf(ctx context.Context) (rc *receipt, sent bool) {
	headers := peer.CtxPeerHeaders(ctx)
	if _, sent = headers.Get(HeaderSyncReceipt); !sent {
		return nil, false
	}
	rc, _ = headers.Memo(HeaderSyncReceipt, s.verifyHeader).(*receipt)
	return rc, true
}

// verify runs the checks that do not depend on the time of the request or on the connection:
// signature, version, network and the length of the signed lifetime.
func (s *authService) verify(raw []byte) any {
	rc, err := s.verifyReceipt(raw)
	s.metrics.countVerified(err)
	if err != nil {
		return (*receipt)(nil)
	}
	return rc
}

func (s *authService) verifyReceipt(raw []byte) (rc *receipt, err error) {
	if s.networkKey == nil {
		return nil, ErrReceiptNetwork
	}
	payload, err := verifyReceipt(s.networkKey, s.networkId, raw)
	if err != nil {
		return nil, err
	}
	if payload.ValidUntil <= payload.IssuedAt || payload.ValidUntil-payload.IssuedAt > s.maxPeriod+uint64(clockLeeway/time.Second) {
		return nil, ErrReceiptPeriod
	}
	account, ok := accountKeyOf(payload.AccountIdentity)
	if !ok {
		return nil, ErrReceiptMalformed
	}
	return &receipt{
		account:    account,
		grants:     newGrantSet(payload.Grants, payload.ValidUntil),
		issuedAt:   payload.IssuedAt,
		validUntil: payload.ValidUntil,
	}, nil
}

// remember merges a valid receipt into the grants of its account. Per permission and scope
// the latest end wins, so the order receipts come in does not matter and sending one again
// extends nothing. A receipt without grants has nothing to share with the other connections
// of the account and is not kept: the cache holds accounts with grants only.
func (s *authService) remember(account accountKey, rc *receipt) {
	if rc.grants.empty() {
		rc.merged.Store(true)
		return
	}
	s.mu.RLock()
	acc := s.accounts[account]
	known := acc != nil && acc.receiptUntil >= rc.validUntil && acc.grants.includes(&rc.grants)
	s.mu.RUnlock()
	if known {
		rc.merged.Store(true)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if acc = s.accounts[account]; acc == nil {
		if len(s.accounts) >= s.maxAccounts {
			return
		}
		acc = &accountGrants{}
		s.accounts[account] = acc
	}
	acc.grants.merge(&rc.grants)
	acc.receiptUntil = max(acc.receiptUntil, rc.validUntil)
	rc.merged.Store(true)
}

// sweep drops the accounts whose receipts have all ended, and of the others the spaces
// whose rights have, and starts the CheckAuth budgets over.
func (s *authService) sweep(context.Context) error {
	now := uint64(s.now().Unix())
	s.mu.Lock()
	maps.DeleteFunc(s.accounts, func(_ accountKey, acc *accountGrants) bool {
		acc.grants.prune(now)
		return acc.receiptUntil <= now
	})
	s.mu.Unlock()

	s.budgetMu.Lock()
	if len(s.budgets) > budgetsKeep {
		// a cleared map keeps the size of its peak
		s.budgets = map[accountKey]int{}
	} else {
		clear(s.budgets)
	}
	s.budgetMu.Unlock()
	return nil
}

func (s *authService) accountCount() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return float64(len(s.accounts))
}

// spendBudget takes one CheckAuth call from the budget of the caller and reports whether it had one.
// Exempt peers have no budget to spend. Callers without an account share one budget.
func (s *authService) spendBudget(ctx context.Context) bool {
	peerId, _ := peer.CtxPeerId(ctx)
	if s.exempt.contains(peerId) {
		return true
	}
	account, _ := ctxAccount(ctx)
	s.budgetMu.Lock()
	defer s.budgetMu.Unlock()
	spent, known := s.budgets[account]
	if spent >= checkAuthBudget || (!known && len(s.budgets) >= s.maxBudgets) {
		return false
	}
	s.budgets[account] = spent + 1
	return true
}

// ctxAccount returns the account the handshake of the connection behind ctx has proven.
func ctxAccount(ctx context.Context) (account accountKey, ok bool) {
	identity, err := peer.CtxIdentity(ctx)
	if err != nil || len(identity) == 0 {
		return account, false
	}
	return accountKeyOf(identity)
}

// rpcHandler serves Auth.CheckAuth.
type rpcHandler struct {
	s *authService
}

// CheckAuth returns the verdict of this node on a write the caller could make.
func (h rpcHandler) CheckAuth(ctx context.Context, req *authproto.CheckAuthRequest) (*authproto.CheckAuthResponse, error) {
	if !h.s.spendBudget(ctx) {
		return nil, limiterproto.ErrLimitExceeded
	}
	st := h.s.Inspect(ctx, Action{SpaceId: req.SpaceId, Perm: req.Perm})
	return &authproto.CheckAuthResponse{
		Enforced:   st.Enforced,
		Status:     st.Status,
		Allowed:    st.Allowed,
		ValidUntil: st.ValidUntil,
	}, nil
}
