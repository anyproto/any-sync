// Package authclient keeps the sync receipt of the local account: it fetches the receipt
// from the coordinator, renews it, keeps it on the device and presents it to the nodes.
//
//go:generate mockgen -destination mock_authclient/mock_authclient.go github.com/anyproto/any-sync/auth/authclient Client
package authclient

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cheggaaa/mb/v3"
	"go.uber.org/zap"
	"storj.io/drpc/drpcerr"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
)

const (
	// CName is the name of the client in the app.
	CName = "common.auth.client"
	// CNameStore is the name the client looks its Store up by.
	CNameStore = "common.auth.client.store"
)

var log = logger.NewNamed(CName)

var errOtherAccount = errors.New("sync receipt is issued to another account")

// Saved is what a Store keeps.
type Saved struct {
	// Receipt is the raw receipt as the coordinator returned it. The client goes on
	// presenting these bytes: a Store does not change them.
	Receipt []byte
	// Enforced is the last word of the coordinator on whether the nodes deny writes without a grant.
	Enforced bool
}

// Store keeps the receipt state of an account on the device: with the data of the account,
// never synced, gone when the account is removed. Without one the client starts every run
// knowing nothing. The client loads in its Run, so the store is ready by then, and saves
// on its one worker: both calls are quick and end when ctx does.
type Store interface {
	app.Component
	// LoadReceipt returns what is saved for the account in the network, a zero Saved if nothing is.
	LoadReceipt(ctx context.Context, networkId, account string) (saved Saved, err error)
	// SaveReceipt replaces what is saved in one step.
	SaveReceipt(ctx context.Context, networkId, account string, saved Saved) (err error)
}

// State is what the client knows about the receipt of the account.
type State struct {
	// Receipt is the raw receipt the client presents to the nodes, nil when it has none.
	// It is not to be changed.
	Receipt []byte
	// ValidUntil is the end of the receipt, in unix seconds of the coordinator's clock.
	ValidUntil uint64
	// Enforced tells whether the nodes deny writes without a grant, as the coordinator last
	// said. It is false until the coordinator or the Store says otherwise.
	Enforced bool
	// Fetched tells whether the coordinator has answered since the start.
	Fetched bool
}

// Client keeps the sync receipt of the local account and tells whether its writes are worth
// sending to the nodes. A peer of the network configuration needs no receipt and an
// account without a network has no coordinator to ask: there the client does nothing and
// allows everything.
type Client interface {
	// CanWrite reports whether a write with the permission to the space is worth sending
	// to the nodes; an empty space id is a write that belongs to no space. It is false
	// only on a conclusive no: the nodes deny writes without a grant and no grant of the
	// receipt could cover this one, or a node has refused such a write and still does.
	// The refusal of one node counts for the network: the write is worth sending to none
	// of its nodes. Reads and exchanges between devices never depend on it.
	CanWrite(perm authproto.Permission, spaceId string) bool
	// Refused reports whether the coordinator enforces grants and the current receipt
	// could not cover this write: a receipt that runs is judged now, one that has ended
	// at its last second. A nil receipt covers nothing. The end of a receipt alone never
	// makes a refusal, nor does a node's denial: where CanWrite is false and Refused is
	// too, the write is not worth sending and the account is not to be locked. The answer
	// is for this permission in this space: one for an empty space id is not one for the
	// account. Callers subscribe with Observe before they first ask, and ask again for
	// each permission and space at every callback, also when State repeats. It is the
	// last word of the coordinator, which the Store keeps between runs: a saved receipt
	// that can't be read is no refusal. After a start the saved receipt is judged by the
	// clock of the device until the coordinator answers: a clock far off can misjudge a
	// grant that ends inside its receipt.
	Refused(perm authproto.Permission, spaceId string) bool
	// State returns what the client knows now.
	State() State
	// Refresh fetches a receipt now, whatever the schedule says. The app calls it when
	// the network is back: the client does not watch connections.
	Refresh()
	// ExpectGrants fetches now and goes on asking until the receipt gives a right it did
	// not give before, for 15 minutes at most. It is for the time after a purchase: grants reach the
	// coordinator with a delay. The client does not learn of a purchase on its own: what
	// tells the app of one, on this device or another, calls ExpectGrants or Refresh on
	// every running device of the account. The wait ends with the run: an app that
	// restarts during it calls ExpectGrants again.
	ExpectGrants()
	// WriteDenied tells the client that the node peer refused a write: by an error that
	// auth.IsGrantDenied knows or by a notice on the sync stream. The client asks the
	// node, which also presents the receipt again, and CanWrite turns false if it confirms.
	WriteDenied(peerId string, perm authproto.Permission, spaceId string)
	// Observe calls fn after every change of what State, CanWrite and Refused return,
	// the end of a grant included, until cancel is called. fn runs on the worker of the
	// client and must not block. A call on its way when cancel is called may come after
	// cancel has returned.
	Observe(fn func(State)) (cancel func())
	peer.HeaderProvider
	app.ComponentRunnable
}

// New creates the client. It is registered after the account service, nodeconf, the pool,
// the coordinator client and the secure service, which takes it as its header provider,
// and uses the Store registered under CNameStore, if there is one. A secure service has
// one client for its life. The peers of the pool are peer.HeaderSender: of a peer that
// is none the client takes every answer as one to the current receipt.
func New() Client {
	return &client{
		now:       wallNow,
		jitter:    randomUpTo,
		wake:      mb.New[struct{}](1),
		observers: map[uint64]func(State){},
	}
}

// receiptSource is the part of the coordinator client the receipt comes from.
type receiptSource interface {
	GetSyncReceipt(ctx context.Context) (resp *coordinatorproto.GetSyncReceiptResponse, err error)
}

// headerSetter is the part of the secure service that takes the receipt for the handshakes.
type headerSetter interface {
	SetHeaderProvider(hp peer.HeaderProvider)
}

var (
	_ receiptSource = coordinatorclient.CoordinatorClient(nil)
	_ headerSetter  = secureservice.SecureService(nil)
)

// snapshot is what the callers read. It never changes after it is published.
type snapshot struct {
	receipt *receipt
	// headers is the set presented to the nodes, nil without a receipt
	headers map[string][]byte
	// denied holds the writes a node has refused in answer to CheckAuth, by the peer that did
	denied   map[write]string
	gen      uint64
	enforced bool
	fetched  bool
	// unread tells that the Store holds a receipt the client could not read: what the
	// coordinator last gave is not known until it answers
	unread bool
}

func (s *snapshot) state() (st State) {
	if s == nil {
		return st
	}
	st.Enforced, st.Fetched = s.enforced, s.fetched
	if s.receipt != nil {
		st.Receipt, st.ValidUntil = s.receipt.raw, s.receipt.validUntil
	}
	return st
}

// plan is what the worker does next. Callers change it under the lock of the client.
type plan struct {
	// fetchAt is when the next fetch is due
	fetchAt time.Time
	// attemptAt is when the last fetch started
	attemptAt time.Time
	// checkAt is when the next round with the nodes is due, zero when none is
	checkAt time.Time
	// expectSince is when the wait for other rights began, zero when there is none
	expectSince time.Time
	// expectRights is the rights the receipt gave when the wait began and still gives
	expectRights map[string]struct{}
	// lostSince is when the last wait for a right an answer has dropped began: the
	// receipt held still gave that right
	lostSince time.Time
	// lost is the rights waited for, none when the wait is over
	lost map[string]struct{}
	// endAt is when the next grant, or the receipt, ends; zero when none does
	endAt time.Time
	// saveAt is when a save that failed is tried again, zero when the state is saved
	saveAt time.Time
	// horizon is the end the client has planned to: that of the last new receipt when it
	// came, by the coordinator's clock
	horizon uint64
	// pushes holds the connected node peers that have not got the receipt yet
	pushes map[string]struct{}
	// suspects is the refusals nodes have signalled and CheckAuth has not confirmed yet
	suspects map[write]suspect
	// verifiedAt is when a node last confirmed a refusal
	verifiedAt map[write]time.Time
	fails      int
	force      bool
	// slides tells that a receipt signed later ends later, as far as the client has seen;
	// it is taken so until two receipts show an end that stays
	slides bool
	// signalled tells that a refusal was signalled after the last round with the nodes began
	signalled bool
}

// suspect is a refusal a node has signalled.
type suspect struct {
	peerId   string
	attempts int
}

type client struct {
	source    receiptSource
	nodeConf  nodeconf.Service
	pool      pool.Pool
	store     Store
	headers   headerSetter
	account   *accountdata.AccountKeys
	now       func() time.Time
	jitter    func(d time.Duration) time.Duration
	wake      *mb.MB[struct{}]
	cancel    context.CancelFunc
	done      chan struct{}
	observers map[uint64]func(State)
	snap      atomic.Pointer[snapshot]
	plan      plan
	networkId string
	accountId string
	// wakeAt is the time the worker means to wake at, in unix nanoseconds; zero when it has
	// been woken or waits for a trigger only
	wakeAt       atomic.Int64
	lastObserver uint64
	// expectEarly tells that ExpectGrants was called before the saved state was loaded
	expectEarly bool
	mu          sync.Mutex
	disabled    bool
}

func (c *client) Name() string {
	return CName
}

func (c *client) Init(a *app.App) (err error) {
	c.source = a.MustComponent(coordinatorclient.CName).(receiptSource)
	c.nodeConf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	c.pool = a.MustComponent(pool.CName).(pool.Pool)
	c.account = a.MustComponent(accountservice.CName).(accountservice.Service).Account()
	c.store, _ = a.Component(CNameStore).(Store)
	c.networkId = c.nodeConf.Configuration().NetworkId
	c.accountId = c.account.SignKey.GetPublic().Account()
	// a peer of the network needs no receipt, an account without a network has no one to ask
	c.disabled = c.networkId == "" || len(c.nodeConf.CoordinatorPeers()) == 0 || len(c.nodeConf.NodeTypes(c.account.PeerId)) > 0
	if c.disabled {
		return nil
	}
	if c.headers, _ = a.Component(secureservice.CName).(headerSetter); c.headers != nil {
		c.headers.SetHeaderProvider(c)
	}
	return nil
}

func (c *client) Run(ctx context.Context) (err error) {
	if c.disabled {
		return nil
	}
	c.load(ctx)
	runCtx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.done = make(chan struct{})
	go c.loop(runCtx)
	return nil
}

// load takes the saved state as the one to start with and plans the first fetch for now.
func (c *client) load(ctx context.Context) {
	snap := &snapshot{}
	if c.store != nil {
		saved, err := c.store.LoadReceipt(ctx, c.networkId, c.accountId)
		if err != nil {
			log.Warn("can't load the saved sync receipt", zap.Error(err))
			saved = Saved{}
		}
		snap.enforced = saved.Enforced
		// the clock offset of a saved receipt is not known: it is judged by the local clock
		if snap.receipt, err = c.read(saved.Receipt, time.Time{}); err != nil {
			log.Warn("the saved sync receipt is not usable", zap.Error(err))
			snap.unread = true
		}
	}
	if snap.receipt != nil {
		snap.gen = 1
		snap.headers = map[string][]byte{auth.HeaderSyncReceipt: snap.receipt.raw}
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snap.Store(snap)
	c.plan = plan{
		fetchAt:    now,
		endAt:      snap.receipt.nextEnd(now),
		horizon:    snap.receipt.horizon(now),
		slides:     true,
		pushes:     map[string]struct{}{},
		suspects:   map[write]suspect{},
		verifiedAt: map[write]time.Time{},
	}
	if c.expectEarly {
		c.expectEarly = false
		c.plan.expectSince, c.plan.expectRights = now, snap.receipt.rights(now)
	}
}

func (c *client) Close(ctx context.Context) (err error) {
	if c.headers != nil {
		c.headers.SetHeaderProvider(nil)
	}
	if c.cancel == nil {
		return nil
	}
	c.cancel()
	_ = c.wake.Close()
	<-c.done
	return nil
}

func (c *client) CanWrite(perm authproto.Permission, spaceId string) bool {
	snap := c.snap.Load()
	if snap == nil {
		return true
	}
	w := write{spaceId: spaceId, perm: perm}
	if _, denied := snap.denied[w]; denied {
		return false
	}
	if !snap.enforced {
		return true
	}
	return snap.receipt != nil && snap.receipt.mayCover(w, c.now())
}

func (c *client) Refused(perm authproto.Permission, spaceId string) bool {
	snap := c.snap.Load()
	if snap == nil || !snap.enforced || snap.unread {
		return false
	}
	return snap.receipt == nil || !snap.receipt.couldCover(write{spaceId: spaceId, perm: perm}, c.now())
}

func (c *client) State() State {
	return c.snap.Load().state()
}

func (c *client) Refresh() {
	c.mu.Lock()
	c.plan.force = true
	c.mu.Unlock()
	c.signal()
}

func (c *client) ExpectGrants() {
	now := c.now()
	c.mu.Lock()
	// load stores the state under the lock
	snap := c.snap.Load()
	if snap == nil {
		// the wait begins when the saved state is loaded
		c.expectEarly = true
		c.mu.Unlock()
		return
	}
	c.plan.expectSince = now
	c.plan.expectRights = snap.receipt.rights(now)
	c.plan.force = true
	c.mu.Unlock()
	c.signal()
}

func (c *client) WriteDenied(peerId string, perm authproto.Permission, spaceId string) {
	if c.snap.Load() == nil || !c.presentsTo(peerId) {
		return
	}
	w := write{spaceId: spaceId, perm: perm}
	c.mu.Lock()
	denied := c.snap.Load().denied
	_, suspected := c.plan.suspects[w]
	// a refusal the node has confirmed is asked about again on its own schedule
	_, confirmed := denied[w]
	if suspected || confirmed || len(c.plan.suspects)+len(denied) >= maxRefusals {
		c.mu.Unlock()
		return
	}
	c.plan.suspects[w] = suspect{peerId: peerId}
	c.plan.checkAt = c.now()
	c.plan.signalled = true
	c.mu.Unlock()
	c.signal()
}

func (c *client) Observe(fn func(State)) (cancel func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastObserver++
	id := c.lastObserver
	c.observers[id] = fn
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.observers, id)
	}
}

// ProtoHeaders presents the receipt to the sync and file nodes of the network and to no
// other peer.
func (c *client) ProtoHeaders(peerId string) (headers map[string][]byte, gen uint64) {
	snap := c.snap.Load()
	if snap == nil {
		return nil, 0
	}
	// a device that slept wakes the worker late: a connection that sees it wakes it now
	if at := c.wakeAt.Load(); at != 0 && c.now().UnixNano() > at+int64(lateSlack) && c.wakeAt.CompareAndSwap(at, 0) {
		c.signal()
	}
	if snap.headers == nil || !c.presentsTo(peerId) {
		return nil, 0
	}
	return snap.headers, snap.gen
}

// presentsTo reports whether the peer is a sync or file node of the network.
func (c *client) presentsTo(peerId string) bool {
	return slices.ContainsFunc(c.nodeConf.NodeTypes(peerId), receiptNode)
}

// signal wakes the worker; a wake that is pending already covers this one.
func (c *client) signal() {
	_ = c.wake.TryAdd(struct{}{})
}

// notify tells the observers that the snapshot has changed.
func (c *client) notify() {
	c.mu.Lock()
	fns := slices.Collect(maps.Values(c.observers))
	c.mu.Unlock()
	st := c.State()
	for _, fn := range fns {
		fn(st)
	}
}

// loop is the one worker of the client: every fetch and every question to a node runs here.
func (c *client) loop(ctx context.Context) {
	defer close(c.done)
	// the first fetch may fail: the observers learn of the saved state now
	if st := c.State(); st.Receipt != nil || st.Enforced {
		c.notify()
	}
	for {
		next := c.step(ctx)
		if ctx.Err() != nil {
			return
		}
		waitCtx, cancel := ctx, context.CancelFunc(func() {})
		if next.IsZero() {
			c.wakeAt.Store(0)
		} else {
			c.wakeAt.Store(next.UnixNano())
			waitCtx, cancel = context.WithTimeout(ctx, max(next.Sub(c.now()), 0))
		}
		_, err := c.wake.WaitOne(waitCtx)
		cancel()
		if ctx.Err() != nil || errors.Is(err, mb.ErrClosed) {
			return
		}
	}
}

// step does what is due and returns the time the next thing is.
func (c *client) step(ctx context.Context) (next time.Time) {
	// a new receipt asks for a round with the nodes, and a round may ask for a fetch
	for range 2 {
		if c.fetchDue() {
			c.fetch(ctx)
		}
		if !c.checkDue() {
			break
		}
		c.checkNodes(ctx)
	}
	if c.endDue() {
		c.notify()
	}
	if c.saveDue() {
		c.save(ctx)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next = c.plan.fetchAt
	for _, at := range []time.Time{c.plan.checkAt, c.plan.endAt, c.plan.saveAt} {
		if !at.IsZero() && at.Before(next) {
			next = at
		}
	}
	if c.plan.force {
		next = c.now()
	}
	return next
}

// endDue reports whether a grant or the receipt has ended since the last look: CanWrite
// and Refused may answer differently with no new receipt. It plans the look at the next
// end.
func (c *client) endDue() bool {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	due := !c.plan.endAt.IsZero() && !c.plan.endAt.After(now)
	c.plan.endAt = c.snap.Load().receipt.nextEnd(now)
	return due
}

func (c *client) fetchDue() bool {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.plan.force && c.plan.fetchAt.After(now) {
		return false
	}
	c.plan.force = false
	c.plan.attemptAt = now
	return true
}

// fetch asks the coordinator for the receipt. A failure changes nothing but the time of
// the next attempt: what the client knew stays.
func (c *client) fetch(ctx context.Context) {
	fetchCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	resp, err := c.source.GetSyncReceipt(fetchCtx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	now := c.now()
	var rc *receipt
	switch {
	case err == nil:
		rc, err = c.read(resp.Receipt, now)
	case isUnknownRPC(err) && len(c.snap.Load().receipt.rights(now)) == 0:
		// a coordinator without the call serves a network without grants. With a
		// receipt that still gives a right it is one coordinator of several, behind
		// the others: the fetch has failed
		resp, err = &coordinatorproto.GetSyncReceiptResponse{}, nil
	}
	if err != nil {
		c.failed(now, err)
		return
	}
	if c.apply(now, rc, resp) {
		c.save(ctx)
		c.notify()
	}
}

// read takes the base fields of a receipt, once. It checks that the receipt is for this
// account in this network and that a handshake can carry it, nothing else: the nodes
// verify it. arrived is the local
// time a fresh receipt came, zero for a saved one.
func (c *client) read(raw []byte, arrived time.Time) (rc *receipt, err error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > auth.MaxReceiptSize {
		return nil, auth.ErrReceiptSize
	}
	payload, err := auth.ParseReceipt(raw)
	if err != nil {
		return nil, err
	}
	if payload.NetworkId != c.networkId {
		return nil, auth.ErrReceiptNetwork
	}
	account, err := crypto.UnmarshalEd25519PublicKeyProto(payload.AccountIdentity)
	if err != nil || !account.Equals(c.account.SignKey.GetPublic()) {
		return nil, errOtherAccount
	}
	rc = &receipt{raw: raw, grants: payload.Grants, issuedAt: payload.IssuedAt, validUntil: payload.ValidUntil}
	if !arrived.IsZero() {
		rc.offset, rc.measured = int64(payload.IssuedAt)-arrived.Unix(), true
	}
	return rc, nil
}

// apply takes the answer of the coordinator and plans the next fetch. It reports whether
// the snapshot has changed.
func (c *client) apply(now time.Time, rc *receipt, resp *coordinatorproto.GetSyncReceiptResponse) (changed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.snap.Load()
	// unsettled: the answer is not signed after the receipt held, so which of the two the
	// coordinator stands by is open until its caches have let go
	unsettled := rc.signedWith(prev.receipt)
	if rc.signedBefore(prev.receipt) {
		// the newer receipt stays: it may give what the older one does not yet
		rc, unsettled = prev.receipt.withClock(rc), true
	}
	next := &snapshot{receipt: rc, headers: prev.headers, denied: prev.denied, gen: prev.gen, enforced: resp.Enforced, fetched: true}
	replaced := !sameReceipt(prev.receipt, rc)
	switch {
	case !replaced:
		// the same receipt again keeps the clock of its first arrival, if it had one
		if rc != nil && prev.receipt.measured {
			next.receipt = prev.receipt
		}
	case rc == nil:
		next.headers = nil
	default:
		next.gen++
		next.headers = map[string][]byte{auth.HeaderSyncReceipt: rc.raw}
	}
	if replaced {
		next.denied = stillDenied(prev.denied, rc, now)
		c.planNodeRound(now, rc != nil)
		c.plan.endAt = rc.nextEnd(now)
		end := rc.horizon(now)
		switch {
		case rc == nil || prev.receipt == nil:
			c.plan.slides = true
		case rc.issuedAt > prev.receipt.issuedAt:
			// only a receipt signed later shows whether the end moves with the signing
			c.plan.slides = end > c.plan.horizon
		}
		c.plan.horizon = end
	}
	if !c.plan.expectSince.IsZero() {
		// a right that has ended during the wait is a new one when it comes back
		held := prev.receipt.rights(now)
		maps.DeleteFunc(c.plan.expectRights, func(right string, _ struct{}) bool {
			_, ok := held[right]
			return !ok
		})
	}
	c.plan.fails = 0
	c.noteLost(now, prev.receipt, next.receipt)
	delay := c.fetchDelay(now, next.receipt, resp.RetryAfter, replaced)
	if unsettled {
		delay = min(delay, cacheAge)
	}
	if pace, waits := c.lostPace(now); waits {
		delay = min(delay, pace)
	}
	c.plan.fetchAt = now.Add(delay)
	c.snap.Store(next)
	return next.receipt != prev.receipt || next.enforced != prev.enforced || next.fetched != prev.fetched ||
		next.unread != prev.unread || len(next.denied) != len(prev.denied)
}

// noteLost keeps the rights an answer has dropped though the receipt held gave them for
// longer than the clocks of the replicas differ: a replica that is behind signs what it
// knew, and the next answers are asked for at the pace of a purchase. A right an answer
// gives again is lost no more. Replicas that disagree for long drop a right with every
// answer: a wait begins lostPause after the last one began at the earliest. The lock is
// held.
func (c *client) noteLost(now time.Time, held, rc *receipt) {
	given := rc.rights(now)
	maps.DeleteFunc(c.plan.lost, func(right string, _ struct{}) bool {
		return gives(given, right)
	})
	var dropped bool
	for right := range held.rights(now.Add(staleWindow)) {
		if gives(given, right) {
			continue
		}
		if c.plan.lost == nil {
			c.plan.lost = map[string]struct{}{}
		}
		c.plan.lost[right] = struct{}{}
		dropped = true
	}
	if dropped && (c.plan.lostSince.IsZero() || now.Sub(c.plan.lostSince) >= lostPause) {
		c.plan.lostSince = now
	}
}

// lostPace returns the time to the next fetch while a dropped right may come back, and
// whether the wait goes on. The lock is held.
func (c *client) lostPace(now time.Time) (pace time.Duration, waits bool) {
	if len(c.plan.lost) == 0 {
		return 0, false
	}
	if pace, waits = expectAfter(now.Sub(c.plan.lostSince)); !waits {
		c.plan.lost = nil
	}
	return pace, waits
}

// fetchDelay returns the time to the next fetch after an answer; fresh tells that the
// answer is another receipt than the one held before it. The lock is held.
func (c *client) fetchDelay(now time.Time, rc *receipt, retrySeconds uint32, fresh bool) time.Duration {
	scheduled := c.scheduled(now, rc, retrySeconds, fresh)
	if !c.plan.expectSince.IsZero() {
		_, gained := firstMissing(rc.rights(now), c.plan.expectRights)
		if delay, more := expectAfter(now.Sub(c.plan.expectSince)); more && !gained {
			// a receipt that ends sooner is renewed in time
			return min(delay, scheduled)
		}
		c.plan.expectSince, c.plan.expectRights = time.Time{}, nil
	}
	return scheduled
}

// scheduled returns the time to the next fetch that the receipt asks for. The lock is held.
func (c *client) scheduled(now time.Time, rc *receipt, retrySeconds uint32, fresh bool) time.Duration {
	switch {
	case rc == nil:
		return retryAfter(retrySeconds)
	case len(rc.grants) == 0:
		return emptyAfter(retrySeconds, rc.remaining(now))
	}
	remaining := rc.until(rc.horizon(now), now)
	var delay time.Duration
	if fresh {
		delay = renewAfter(remaining, c.plan.slides)
	} else {
		delay = againAfter(remaining, rc.age(now), c.plan.slides, c.plan.horizon <= rc.clock(now))
	}
	if !c.plan.slides && remaining > 0 && delay >= remaining {
		// receipts that end together are not asked for together
		delay += c.jitter(spreadAfter(remaining, rc.remaining(now)))
	}
	return delay
}

// failed plans the next attempt after a fetch that gave nothing.
func (c *client) failed(now time.Time, err error) {
	c.mu.Lock()
	c.plan.fails++
	delay := backoff(c.plan.fails, c.jitter)
	if !c.plan.expectSince.IsZero() {
		// the wait for new grants keeps its pace
		if expect, more := expectAfter(now.Sub(c.plan.expectSince)); more {
			delay = min(delay, expect)
		} else {
			c.plan.expectSince, c.plan.expectRights = time.Time{}, nil
		}
	}
	if pace, waits := c.lostPace(now); waits {
		delay = min(delay, pace)
	}
	if end := c.snap.Load().receipt.nextEnd(now); end.After(now) {
		// what has failed with the rights held may answer without them
		delay = min(delay, end.Sub(now))
	}
	c.plan.fetchAt = now.Add(delay)
	fails := c.plan.fails
	c.mu.Unlock()
	log.Info("can't fetch the sync receipt", zap.Error(err), zap.Int("fails", fails), zap.Duration("retryIn", delay))
}

// save keeps the receipt and the enforcement state for the next run.
func (c *client) save(ctx context.Context) {
	if c.store == nil {
		return
	}
	st := c.State()
	err := c.store.SaveReceipt(ctx, c.networkId, c.accountId, Saved{Receipt: st.Receipt, Enforced: st.Enforced})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plan.saveAt = time.Time{}
	if err != nil {
		log.Warn("can't save the sync receipt", zap.Error(err))
		c.plan.saveAt = c.now().Add(saveRetry)
	}
}

// saveDue reports whether a save that failed is to be tried again.
func (c *client) saveDue() bool {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.plan.saveAt.IsZero() && !c.plan.saveAt.After(now)
}

// stillDenied returns the refusals that stand next to a new receipt: one of a write the
// receipt could cover is older than the receipt and says nothing, and so is every one
// when there is no receipt.
func stillDenied(denied map[write]string, rc *receipt, now time.Time) map[write]string {
	if rc == nil || len(denied) == 0 {
		return nil
	}
	denied = maps.Clone(denied)
	maps.DeleteFunc(denied, func(w write, _ string) bool { return rc.mayCover(w, now) })
	return denied
}

// firstMissing returns a key of set that is not in of.
func firstMissing(set, of map[string]struct{}) (key string, found bool) {
	for key = range set {
		if _, ok := of[key]; !ok {
			return key, true
		}
	}
	return "", false
}

// isUnknownRPC reports whether the remote does not have the call. A server built with
// the call and no handler answers with the code; one built without it answers with a
// protocol error that carries none.
func isUnknownRPC(err error) bool {
	return err != nil && (drpcerr.Code(err) == drpcerr.Unimplemented || strings.Contains(err.Error(), "unknown rpc"))
}

// wallNow returns the time without the reading of the monotonic clock. That clock stands
// still while a device sleeps, and the schedule must see the time slept.
func wallNow() time.Time {
	return time.Now().Round(0)
}
