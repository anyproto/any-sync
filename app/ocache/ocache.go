package ocache

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/app/logger"
)

var (
	ErrClosed    = errors.New("object cache closed")
	ErrExists    = errors.New("object exists")
	ErrNotExists = errors.New("object not exists")
	ErrNilValue  = errors.New("nil value")
)

// ErrLoadPanic is what every waiter on a load receives when the loadFunc
// panicked instead of returning; the panic itself propagates to the loading
// caller, or is logged for a cache-owned load.
var ErrLoadPanic = errors.New("loadFunc panicked")

// isNilObject reports whether value is nil or a typed-nil pointer wrapped in
// the interface — calling methods on either panics in the close paths.
func isNilObject(value Object) bool {
	if value == nil {
		return true
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	}
	return false
}

var (
	defaultTTL = time.Minute
	defaultGC  = 20 * time.Second
	// bounds Close against entries the gc is already closing
	closeTimeout = 10 * time.Second
)

var log = logger.NewNamed("ocache")

type LoadFunc func(ctx context.Context, id string) (value Object, err error)

type Option func(*oCache)

var WithLogger = func(l *zap.SugaredLogger) Option {
	return func(cache *oCache) {
		cache.log = l
	}
}

var WithTTL = func(ttl time.Duration) Option {
	return func(cache *oCache) {
		cache.ttl = ttl
	}
}

var WithGCPeriod = func(gcPeriod time.Duration) Option {
	return func(cache *oCache) {
		cache.gc = gcPeriod
	}
}

// WithCloseTimeout bounds Close's waits on in-flight loads and on entries
// another closer holds (default 10s). The value.Close calls themselves take
// no ctx and are not bounded. Non-positive values are ignored.
var WithCloseTimeout = func(d time.Duration) Option {
	return func(cache *oCache) {
		if d > 0 {
			cache.closeTimeout = d
		}
	}
}

// WithCacheOwnedLoad runs each load on its own goroutine under the cache's
// context instead of the first caller's: no value of a caller's context
// reaches the loadFunc, and a caller that leaves ends the load only when no
// other Get waits for it. An exclusive section and Close cancel a load too.
// A Get that joined a load a leaving caller or a section cancelled loads
// again when that load fails, for as long as its context lives; after Close
// it gets ErrClosed. A Get whose context has ended starts no load. Pick
// does not keep a load alive. A leaving caller takes the cache lock to
// cancel its load: a DoLockedIfNotExists action must not wait for a
// loadFunc. A panic of the loadFunc is logged and its waiters get
// ErrLoadPanic.
func WithCacheOwnedLoad() Option {
	return func(cache *oCache) {
		cache.ownedLoad = true
	}
}

func New(loadFunc LoadFunc, opts ...Option) OCache {
	c := &oCache{
		data:     make(map[string]*entry),
		loadFunc: loadFunc,
		timeNow:  time.Now,
		ttl:      defaultTTL,
		gc:       defaultGC,
		closeCh:  make(chan struct{}),
		log:      log.Sugar(),

		closeTimeout: closeTimeout,
	}
	c.ctx, c.ctxCancel = context.WithCancel(context.Background())
	for _, o := range opts {
		if o != nil {
			o(c)
		}
	}
	if c.ttl != 0 && c.gc != 0 {
		go c.ticker()
	}
	return c
}

type Object interface {
	Close() (err error)
	TryClose(objectTTL time.Duration) (res bool, err error)
}

type OCache interface {
	// DoLockedIfNotExists does an action if the object with id is not in cache
	// under a global lock, this will prevent a race which otherwise occurs
	// when object is created in parallel with action
	DoLockedIfNotExists(id string, action func() error) error
	// Get gets an object from cache or creates a new one via 'loadFunc';
	// it also refreshes the object's GC deadline.
	// When 'loadFunc' returns a non-nil error, an object will not be stored to cache.
	// A load that completed by the time ctx is done still returns its value.
	// Returns ErrClosed on a closed cache, including for waiters whose load
	// lands after Close.
	Get(ctx context.Context, id string) (value Object, err error)
	// Pick returns value if it's present in cache (will not call loadFunc,
	// does not refresh the GC deadline) — but it waits out an in-flight load
	// for the id, bounded by ctx. Returns ErrClosed on a closed cache.
	Pick(ctx context.Context, id string) (value Object, err error)
	// Add adds new object to cache
	// Returns error when the value is nil, the object exists or the cache is closed
	Add(id string, value Object) (err error)
	// Remove closes and removes object
	Remove(ctx context.Context, id string) (ok bool, err error)
	// RemoveSame closes and removes the object only if the value currently
	// stored under id is exactly the given one (pointer identity). It lets a
	// caller evict a specific instance it owns without racing a newer value
	// that has replaced it under the same id. A value that is not comparable
	// has no identity and is never matched (store such values behind a
	// pointer). Returns ok=true only when this call performed the removal.
	RemoveSame(ctx context.Context, id string, value Object) (ok bool, err error)
	// TryRemove tries to close and to remove the object. ok reports whether
	// this call removed it; (false, nil) means the object declined to close,
	// is still loading, or another closer owns it. A non-nil err can
	// accompany ok=true when the value closed with an error.
	TryRemove(id string) (ok bool, err error)
	// ForEach iterates over all loaded objects, breaks when callback returns false
	ForEach(f func(v Object) (isContinue bool))
	// GC frees not used and expired objects
	// Will automatically called every 'gcPeriod'
	GC()
	// Len returns current cache size
	Len() int
	// Close closes all objects and the cache. The pass is bounded by a close
	// timeout; an entry held past it by an in-flight load or a busy closer is
	// not waited for — its value is closed by that path's own closed-cache
	// branch when it completes.
	Close() (err error)
}

type oCache struct {
	mu       sync.Mutex
	data     map[string]*entry
	loadFunc LoadFunc
	timeNow  func() time.Time
	ttl      time.Duration
	gc       time.Duration
	closed   bool
	closeCh  chan struct{}
	log      *zap.SugaredLogger
	metrics  *metrics

	closeTimeout time.Duration

	// ctx ends at Close. Cache-owned loads and exclusive sections run
	// under it.
	ctx       context.Context
	ctxCancel context.CancelFunc
	ownedLoad bool
}

// maxLoadRetries bounds Get's re-attempts after an aborted load that ran
// under a caller's context (see the retry in Get). The bound only matters
// under a storm of loads that keep getting killed mid-flight.
const maxLoadRetries = 3

func (c *oCache) Get(ctx context.Context, id string) (value Object, err error) {
	var (
		counted bool
		retries int
	)
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, ErrClosed
		}
		e, ok := c.data[id]
		load := false
		var loadCtx context.Context
		if !ok {
			owner := ctx
			if c.ownedLoad {
				// a caller that has left starts no load
				if err := ctx.Err(); err != nil {
					c.mu.Unlock()
					return nil, err
				}
				owner = c.ctx
			}
			e, loadCtx = newLoadingEntry(id, owner)
			load = true
			c.data[id] = e
		}
		joined := c.ownedLoad && e.getState() == entryStateLoading
		if joined {
			e.waiters++
		}
		e.lastUsage = time.Now()
		c.mu.Unlock()
		if load && c.ownedLoad {
			go c.loadOwned(loadCtx, id, e)
		}
		reload, err := e.waitClose(ctx, id)
		if err != nil || reload {
			if joined {
				c.leaveLoad(e)
			}
			if err != nil {
				return nil, err
			}
			continue
		}
		if !counted {
			c.metricsGet(!load)
			counted = true
		}
		if load && !c.ownedLoad {
			c.load(loadCtx, id, e)
			value, err = e.value, e.loadErr
		} else {
			value, err = e.waitLoad(ctx, id)
		}
		if joined {
			c.leaveLoad(e)
		}
		// A load killed from outside (the caller it ran under left, the
		// last waiter of a cache-owned load left, an exclusive section,
		// Close) fails with an error that says nothing about the waiters
		// still alive: they load again. loadAborted tells a killed load
		// from a loadFunc that failed on its own (an internal dial timeout
		// with the load's ctx still alive), which is a verdict and is never
		// retried. The ctx.Err() check scopes the retry to live callers and
		// proves waitLoad returned via the load channel, which makes the
		// loadAborted read safe. A cache-owned load is retried for as long
		// as the caller's ctx lives.
		if err != nil && ctx.Err() == nil && e.loadAborted && (c.ownedLoad || retries < maxLoadRetries) {
			retries++
			continue
		}
		return value, err
	}
}

func (c *oCache) Pick(ctx context.Context, id string) (value Object, err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	val, ok := c.data[id]
	if !ok || val.isClosing() {
		c.mu.Unlock()
		return nil, ErrNotExists
	}
	c.mu.Unlock()
	c.metricsGet(true)
	return val.waitLoad(ctx, id)
}

// PeekState is Peek's verdict about an id.
type PeekState int

const (
	// PeekMiss: no entry for id (or the cache is closed)
	PeekMiss PeekState = iota
	// PeekBusy: an entry exists but is still loading, is being closed or is
	// held by an exclusive section; a Get would wait for it
	PeekBusy
	// PeekHit: a loaded value, returned
	PeekHit
)

// Peeker is the non-blocking read the cache returned by New offers on top of
// OCache; kept off that interface so other implementations stay valid.
type Peeker interface {
	// Peek returns the value for id only if it is loaded and not being
	// closed, without loading, waiting or allocating: the hot path for
	// callers that handle a miss themselves. With touch a hit refreshes the
	// GC deadline like Get. The state tells a miss from an entry that is
	// loading or closing (a caller that must not act on a false miss waits
	// for the latter, see WaitClosing). Peek counts no metrics: the caller,
	// which decides whether the result is used, accounts for it.
	Peek(id string, touch bool) (value Object, state PeekState)
	// WaitClosing blocks while the entry for id is being closed, bounded by
	// ctx, and returns at once when there is no such entry or it is not
	// closing. It is the wait a caller needs before it can add a replacement
	// for a value whose removal is still running.
	WaitClosing(ctx context.Context, id string) error
}

func (c *oCache) Peek(id string, touch bool) (value Object, state PeekState) {
	c.mu.Lock()
	e, exists := c.data[id]
	if c.closed || !exists {
		c.mu.Unlock()
		return nil, PeekMiss
	}
	if e.isClosing() {
		c.mu.Unlock()
		return nil, PeekBusy
	}
	select {
	case <-e.load:
	default:
		// still loading
		c.mu.Unlock()
		return nil, PeekBusy
	}
	// value and loadErr are written before load closes; a failed load's
	// entry is deleted under c.mu or held by a section, so a non-nil loadErr
	// here means the entry is on its way out
	if e.loadErr != nil || e.value == nil {
		c.mu.Unlock()
		return nil, PeekBusy
	}
	if touch {
		e.lastUsage = time.Now()
	}
	value = e.value
	c.mu.Unlock()
	return value, PeekHit
}

func (c *oCache) WaitClosing(ctx context.Context, id string) error {
	c.mu.Lock()
	e, ok := c.data[id]
	c.mu.Unlock()
	if !ok {
		return nil
	}
	_, err := e.waitClose(ctx, id)
	return err
}

// loadOwned runs a cache-owned load on its own goroutine. A panic of the
// loadFunc has no caller to reach: it is logged, and load has already
// failed the entry with ErrLoadPanic.
func (c *oCache) loadOwned(ctx context.Context, id string, e *entry) {
	defer func() {
		if r := recover(); r != nil {
			c.log.With("object_id", id).Errorf("load panicked: %v\n%s", r, debug.Stack())
		}
	}()
	c.load(ctx, id, e)
}

// leaveLoad takes one waiter off a cache-owned load and cancels a load in
// flight that nobody waits for.
func (c *oCache) leaveLoad(e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.waiters--
	if e.waiters == 0 && e.getState() == entryStateLoading {
		e.cancelLoad()
	}
}

// ctx is the cancellable load context Get created together with the entry.
func (c *oCache) load(ctx context.Context, id string, e *entry) {
	defer func() {
		// a panicking loadFunc arrives here with no result recorded; mark the
		// entry failed and drop it before releasing waiters, or the id wedges
		// forever with Get/Pick returning (nil, nil). The panic propagates to
		// the loading caller, or to loadOwned.
		if e.value == nil && e.loadErr == nil {
			c.mu.Lock()
			e.loadErr = ErrLoadPanic
			delete(c.data, id)
			c.mu.Unlock()
			e.cancelLoad() // release the load ctx the normal exits cancel
		}
		close(e.load)
	}()
	value, err := c.loadFunc(ctx, id)
	// Read before cancelLoad(): a done ctx here means the load was killed
	// from outside rather than the loadFunc failing on its own — recorded
	// so Get's waiters can retry.
	aborted := ctx.Err() != nil
	e.cancelLoad()

	c.mu.Lock()
	if isNilObject(value) && err == nil {
		err = fmt.Errorf("loaded %w, id: %s", ErrNilValue, id)
	}
	if err != nil {
		e.loadErr = err
		e.loadAborted = aborted
		if e.preempted {
			// the section that cancelled this load takes the entry
			e.setHeld()
		} else {
			delete(c.data, id)
		}
		c.mu.Unlock()
		return
	}
	e.preempted = false
	if c.closed {
		// Close has already run (and possibly given up waiting on this load):
		// republishing the value into a closed cache would leak it, since no
		// path closes entries after Close. Close it here instead; waiters get
		// ErrClosed. The deferred close(e.load) fires after value.Close(), so
		// anyone woken by it observes the value already closed.
		e.loadErr = ErrClosed
		delete(c.data, id)
		c.mu.Unlock()
		if cErr := value.Close(); cErr != nil {
			c.log.With("object_id", id).Warnf("load after close: value close error: %v", cErr)
		}
		return
	}
	e.value = value
	e.setActive(false)
	c.mu.Unlock()
}

func (c *oCache) Remove(ctx context.Context, id string) (ok bool, err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		err = ErrClosed
		return
	}
	e, ok := c.data[id]
	if !ok {
		c.mu.Unlock()
		return false, ErrNotExists
	}
	c.mu.Unlock()
	return c.removeCtx(ctx, e)
}

// closeAndDelete finalizes a closing entry under c.mu. The deferred unlock
// keeps c.mu released even if setClosed panics, and deleting first means a
// panicking setClosed cannot leave a closed-state entry in the map for Get
// to reload against forever.
func (c *oCache) closeAndDelete(e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.data, e.id)
	e.setClosed()
}

// removeCtx waits out an in-flight load and any other closer (both bounded by
// ctx), then closes and deletes the entry if this call acquired the closing
// transition. An entry an exclusive section holds is waited out like any
// other closer, whatever error the load it preempted left.
func (c *oCache) removeCtx(ctx context.Context, e *entry) (ok bool, err error) {
	// A held entry goes on: setClosing waits for its section under ctx.
	if _, err = e.waitLoad(ctx, e.id); err != nil && !e.isHeld() {
		return false, err
	}
	_, curState, err := e.setClosing(ctx, true)
	if err != nil {
		return false, err
	}
	if curState == entryStateClosing {
		ok = true
		err = e.value.Close()
		c.closeAndDelete(e)
	}
	return
}

func (c *oCache) RemoveSame(ctx context.Context, id string, value Object) (ok bool, err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, ErrClosed
	}
	e, exists := c.data[id]
	// e.value is written only under c.mu (in Add/load), so reading it here is
	// race-free. A nil value never matches: a mid-load entry's value is still
	// nil, and matching it would wait the load out and close whatever object
	// it publishes. remove() acts on this exact entry: it deletes/closes it only
	// if this call is the one that transitions it to closing. If e was already
	// replaced under the same id it is in a closed state and remove() is a
	// no-op, so a stale caller can never close the newer value that took the id.
	same := exists && value != nil && sameObject(e.value, value)
	c.mu.Unlock()
	if !same {
		return false, ErrNotExists
	}
	return c.removeCtx(ctx, e)
}

// sameObject reports whether stored is the very instance given. Pointer
// implementations (the usual kind) compare by identity. A value that is not
// comparable has no identity to check and must not panic the comparison: it
// never matches, so nothing is removed by mistake (a caller that needs
// instance-safe removal of such values stores them behind a pointer). Checked
// on the values, not the types: a struct with an interface field is
// comparable as a type and still panics when that field holds a slice.
func sameObject(stored, given Object) bool {
	if stored == nil || given == nil {
		// a still-loading entry has no value yet; nothing matches it
		return false
	}
	sv, gv := reflect.ValueOf(stored), reflect.ValueOf(given)
	if sv.Type() != gv.Type() || !sv.Comparable() || !gv.Comparable() {
		return false
	}
	return stored == given
}

func (c *oCache) TryRemove(id string) (ok bool, err error) {
	c.mu.Lock()

	if c.closed {
		c.mu.Unlock()
		return false, ErrClosed
	}

	e, contains := c.data[id]
	if !contains {
		c.mu.Unlock()
		return false, ErrNotExists
	}

	c.mu.Unlock()

	ok, err = c.tryCloseEntry(e)
	if err != nil {
		c.log.With("object_id", e.id).Warnf("try remove err: %v", err)
	}
	return ok, err
}

// tryCloseEntry acquires the closing transition and asks the value whether it
// can close. Only prevState == entryStateActive means this call acquired the
// transition and may touch e.value; loading refuses it, closing/closed belong
// to another closer. A value that declined or errored is restored to active —
// abandoning an acquired transition would park the entry in closing behind a
// close channel nobody ever closes, wedging the id. A closed value is
// finalized even when TryClose also returned an error.
func (c *oCache) tryCloseEntry(e *entry) (closed bool, err error) {
	prevState, _, _ := e.setClosing(context.Background(), false)
	if prevState != entryStateActive {
		return false, nil
	}
	closed, err = e.value.TryClose(c.ttl)
	if !closed {
		restored := func() bool {
			// the restore happens under the same c.mu hold that reads
			// c.closed: Close's set-closed-and-snapshot section then runs
			// either before this check (the escalation below is taken) or
			// after the restore (the snapshot holds the entry and Close's
			// pass closes it) — never between, where the restored value
			// would leak
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.closed {
				return false
			}
			e.setActive(true)
			return true
		}()
		if restored {
			return false, err
		}
		// Close's pass may already have given up waiting on this entry:
		// restoring it to active would resurrect a live value into a closed
		// cache with no remaining closer. Escalate the decline instead — the
		// mirror of load's closed-cache branch. If Close is still parked on
		// e.close, setClosed wakes it into a safe refusal.
		err = errors.Join(err, e.value.Close())
		c.closeAndDelete(e)
		return true, err
	}
	c.closeAndDelete(e)
	return true, err
}

func (c *oCache) DoLockedIfNotExists(id string, action func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if _, ok := c.data[id]; ok {
		return ErrExists
	}
	return action()
}

func (c *oCache) Add(id string, value Object) (err error) {
	// a nil value would panic every close path; the GC one runs on the
	// unrecovered ticker goroutine and would take the process down
	if isNilObject(value) {
		return ErrNilValue
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if _, ok := c.data[id]; ok {
		return ErrExists
	}
	e := newEntry(id, value, entryStateActive)
	close(e.load)
	c.data[id] = e
	return
}

func (c *oCache) ForEach(f func(obj Object) (isContinue bool)) {
	var objects []Object
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	for _, v := range c.data {
		select {
		case <-v.load:
			if v.value != nil && !v.isClosing() {
				objects = append(objects, v.value)
			}
		default:
		}
	}
	c.mu.Unlock()
	for _, obj := range objects {
		if !f(obj) {
			return
		}
	}
}

func (c *oCache) ticker() {
	ticker := time.NewTicker(c.gc)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.GC()
		case <-c.closeCh:
			return
		}
	}
}

func (c *oCache) GC() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	deadline := c.timeNow().Add(-c.ttl)
	var toClose []*entry
	for _, e := range c.data {
		if e.isActive() && e.lastUsage.Before(deadline) {
			toClose = append(toClose, e)
		}
	}
	size := len(c.data)
	c.mu.Unlock()
	closedNum := 0
	for _, e := range toClose {
		closed, err := c.tryCloseEntry(e)
		if err != nil {
			c.log.With("object_id", e.id).Warnf("GC: object close error: %v", err)
		}
		if closed {
			closedNum++
		}
	}
	c.metricsClosed(closedNum, size)
}

func (c *oCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.data)
}

func (c *oCache) Close() (err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.closed = true
	close(c.closeCh)
	c.ctxCancel()
	var toClose []*entry
	for _, e := range c.data {
		e.cancelLoad()
		toClose = append(toClose, e)
	}
	c.mu.Unlock()
	// one deadline for the whole pass, spent only on entries another closer or
	// an unresponsive load holds: that closer can be a gc stuck in TryClose on
	// an unresponsive peer, and a loadFunc that ignores its cancelled ctx must
	// forfeit its entry rather than wedge Close — its value is closed by
	// c.load itself when it finally completes (the c.closed branch there).
	// Completed loads win over the spent deadline inside waitLoad, and
	// value.Close takes no ctx, so uncontended entries still close normally
	// once the deadline has passed. ErrClosed from waitLoad means c.load
	// already handled the entry, so it is not worth a warning.
	closingCtx, cancel := context.WithTimeout(context.Background(), c.closeTimeout)
	defer cancel()
	for _, e := range toClose {
		// ErrClosed means c.load already handled the entry, context.Canceled
		// is the loadErr of a load this Close killed itself, and ErrNotExists
		// is a loadFunc verdict (a load that found nothing left nothing to
		// close) — none are worth a warning
		if _, err := c.removeCtx(closingCtx, e); err != nil &&
			!errors.Is(err, ErrNotExists) && !errors.Is(err, ErrClosed) && !errors.Is(err, context.Canceled) {
			c.log.With("object_id", e.id).Warnf("cache close: object close error: %v", err)
		}
	}
	return nil
}

func (c *oCache) metricsGet(hit bool) {
	if c.metrics == nil {
		return
	}
	if hit {
		c.metrics.hit.Inc()
	} else {
		c.metrics.miss.Inc()
	}
}

func (c *oCache) metricsClosed(closedLen, size int) {
	c.log.Infof("GC: removed %d; cache size: %d", closedLen, size)
	if c.metrics == nil || closedLen == 0 {
		return
	}
	c.metrics.gc.Add(float64(closedLen))
}
