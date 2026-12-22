// Package ocache2 provides a concurrent closable cache built on per-key FIFO ticket locks.
//
// Keys K must be reflexive (k == k for every key; floating-point NaN keys are invalid).
// Returned values are not pinned (no cache leases): Exclusive sections, RemoveSame,
// TryRemove, idle GC, or Close may close a value while another goroutine still holds a
// reference to it. Forced disposal invokes only io.Closer (Close() error); a value's
// Close or TryClose method must not wait on its own key.
// Loaders and section callbacks that return a non-nil error retain ownership of any
// value returned alongside that error; the cache neither publishes nor closes it.
// Recursion detection (ErrReentrant) covers direct recursion on a held key that forwards
// the callback's context.Context (including nested Section calls derived from that
// context). Fresh Get loads run under the cache's root context and do not inherit the
// caller's recursion tag; cross-key loader cycles are not detected and are forbidden.
package ocache2

import (
	"context"
	"errors"
	"reflect"
	"runtime/debug"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/app/logger"
)

var defaultLog = logger.NewNamed("ocache2")

var (
	// ErrClosed reports an operation against a closed cache.
	ErrClosed = errors.New("cache closed")
	// ErrMissing reports an absent value on Pick, TryRemove, or a nil-loader Get.
	ErrMissing = errors.New("value absent")
	// ErrBusy reports contention on a non-waiting section.
	ErrBusy = errors.New("key busy")
	// ErrNilValue reports a nil or typed-nil value returned without an error.
	ErrNilValue = errors.New("nil cache value")
	// ErrLoadPanic reports a panic or abnormal goroutine exit in a loader.
	ErrLoadPanic = errors.New("load panicked")
	// ErrCallbackPanic reports a panic in a value's Close or TryClose method.
	ErrCallbackPanic = errors.New("cache callback panicked")
	// ErrReentrant reports a recursive wait on a key held via the supplied context.
	ErrReentrant = errors.New("recursive key acquisition")
	// ErrIncomplete reports that a Close call's wait ended before background drain finished.
	ErrIncomplete = errors.New("cache shutdown incomplete")

	errNilSectionFn = errors.New("nil section callback requires Exclusive mode")
	errUnknownMode  = errors.New("unknown section mode")
)

const (
	metricNone uint8 = iota
	metricHit
	metricMiss
)

// State describes the instantaneous visibility of a key returned by Peek.
type State uint8

const (
	// Miss indicates an instant snapshot with no available entry and no active key holder.
	Miss State = iota
	// Loading indicates an instant snapshot where a joinable ordinary load owns the key.
	Loading
	// Hit indicates an instant snapshot with an available entry.
	Hit
	// Closed indicates the cache is sealed.
	Closed
	// Held indicates an instant snapshot where a section, eviction, removal, or revoked load owns the key.
	Held
)

// Mode selects the acquisition policy for Cache.Section.
type Mode uint8

const (
	// TryIfIdle returns an available value, fails with ErrBusy on contention, or runs immediately.
	TryIfIdle Mode = iota
	// IfIdle waits without cancelling an ordinary load, returns an available value, or runs.
	IfIdle
	// IfAbsent revokes an ordinary load, returns an available value, or runs.
	IfAbsent
	// Exclusive revokes an ordinary load, takes and closes any available value, then runs.
	Exclusive
)

// Options configures idle eviction, shutdown concurrency, logging, and metrics for a Cache.
// Idle GC starts only when both TTL and GCPeriod are positive; Options.TTL is passed
// unchanged to TryCloser.TryClose. CloseWorkers bounds initial concurrent closes during
// Close (values <= 0 default to 128), growing by one worker every 50ms while queued closes
// stall. Logger logs loader panics with a stack trace at Error, and open-cache background
// GC and revoked-load close failures at Warn; a nil Logger defaults to
// logger.NewNamed("ocache2").Logger.
type Options struct {
	Metrics      *PrometheusCollectors
	Logger       *zap.Logger
	TTL          time.Duration
	GCPeriod     time.Duration
	CloseWorkers int
}

type entry[V any] struct {
	used  time.Time
	value V
}

type flight[V any] struct {
	err     error
	cancel  context.CancelFunc
	result  *entry[V]
	waiters int
}

type keyTicket[V any] = ticket[flight[V], entry[V]]

type loadJob[K comparable, A any, V any] struct {
	workCtx context.Context
	ticket  *keyTicket[V]
	flight  *flight[V]
	key     K
	input   A
}

type loadOutcome[V any] struct {
	err       error
	val       V
	stack     []byte
	ctxLive   bool
	completed bool
	panicked  bool
}

type waitFlightReq[K comparable, V any] struct {
	callerDone <-chan struct{}
	ticket     *keyTicket[V]
	flight     *flight[V]
	key        K
	metricKind uint8
}

type reentrantKey struct{}

type reentrantTag struct {
	prev *reentrantTag
	stop chan struct{}
	done chan struct{}
}

// Cache is a concurrent closable cache built on per-key FIFO ticket locks.
// Construct instances with New; a zero-value Cache behaves as already closed.
type Cache[K comparable, A any, V any] struct {
	root         context.Context
	closeErr     error
	metrics      PrometheusCollectors
	log          *zap.Logger
	ready        map[K]*entry[V]
	locks        keyLocks[K, flight[V], entry[V]]
	load         func(context.Context, K, A) (V, error)
	cancel       context.CancelFunc
	stop         chan struct{}
	drained      chan struct{}
	closeErrors  []error
	ttl          time.Duration
	gcPeriod     time.Duration
	closeWorkers int
	work         sync.WaitGroup
	mu           sync.Mutex
	hasMetrics   bool
	hasTicker    bool
	vIsIface     bool
}

// Get returns or loads a value and refreshes its idle deadline. For a shared
// flight, input is taken from the first caller that starts the load and must be
// immutable and remain valid until the loader returns. A cache hit or a settled
// absence on a nil-loader cache ignores an already-cancelled ctx; waiting or
// starting a load refuses a cancelled ctx.
func (c *Cache[K, A, V]) Get(ctx context.Context, key K, input A) (V, error) {
	var zero V
	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return zero, ErrClosed
	}
	if e := c.ready[key]; e != nil {
		e.used = time.Now()
		v := e.value
		c.mu.Unlock()
		c.countHit()
		return v, nil
	}
	c.mu.Unlock()
	return c.getSlow(normalizeCtx(ctx), key, input)
}

// Peek inspects a key without loading or waiting and returns an instant
// snapshot of its State. When touch is true, a hit refreshes the entry's idle
// deadline.
func (c *Cache[K, A, V]) Peek(key K, touch bool) (V, State) {
	var zero V
	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return zero, Closed
	}
	if e := c.ready[key]; e != nil {
		if touch {
			e.used = time.Now()
		}
		v := e.value
		c.mu.Unlock()
		return v, Hit
	}
	if head := c.locks.front(key); head != nil {
		st := Held
		if head.shared != nil {
			st = Loading
		}
		c.mu.Unlock()
		return zero, st
	}
	c.mu.Unlock()
	return zero, Miss
}

// Pick returns an available value or waits for an in-flight ordinary load on
// key without starting or sustaining a load. If key is absent or held by a
// section, eviction, removal, or revoked load, Pick returns ErrMissing without
// waiting; if the waited load finishes without leaving an available value, Pick
// also returns ErrMissing without waiting on any queued section.
func (c *Cache[K, A, V]) Pick(ctx context.Context, key K) (val V, err error) {
	ctx = normalizeCtx(ctx)
	var (
		callerDone <-chan struct{}
		tag        *reentrantTag
		waitCh     chan struct{}
		slowInit   bool
	)
	for {
		c.mu.Lock()
		if c.ready == nil {
			c.mu.Unlock()
			return val, ErrClosed
		}
		if e := c.ready[key]; e != nil {
			v := e.value
			c.mu.Unlock()
			c.countHit()
			return v, nil
		}
		head := c.locks.front(key)
		if head == nil || head.shared == nil {
			c.mu.Unlock()
			return val, ErrMissing
		}
		if !slowInit {
			slowInit = true
			c.mu.Unlock()
			callerDone = ctx.Done()
			tag = reentrantTagFrom(ctx)
			continue
		}
		if c.isReentrant(tag, head.done) {
			c.mu.Unlock()
			return val, ErrReentrant
		}
		if isCanceled(callerDone) {
			c.mu.Unlock()
			return val, ctx.Err()
		}
		waitCh = head.done
		c.mu.Unlock()
		break
	}

	select {
	case <-waitCh:
	case <-callerDone:
	case <-c.stop:
	}

	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return val, ErrClosed
	}
	if e := c.ready[key]; e != nil {
		v := e.value
		c.mu.Unlock()
		c.countHit()
		return v, nil
	}
	waitDone := isCanceled(waitCh)
	c.mu.Unlock()

	if waitDone {
		return val, ErrMissing
	}
	return val, ctx.Err()
}

// Snapshot copies all currently available entries into a fresh map.
func (c *Cache[K, A, V]) Snapshot() map[K]V {
	c.mu.Lock()
	out := make(map[K]V, len(c.ready))
	for k, e := range c.ready {
		out[k] = e.value
	}
	c.mu.Unlock()
	return out
}

// Len returns the number of currently available entries.
func (c *Cache[K, A, V]) Len() int {
	c.mu.Lock()
	n := len(c.ready)
	c.mu.Unlock()
	return n
}

func (c *Cache[K, A, V]) getSlow(ctx context.Context, key K, input A) (val V, err error) {
	callerDone := ctx.Done()
	tag := reentrantTagFrom(ctx)
	counted := false

	for {
		c.mu.Lock()
		if c.ready == nil {
			c.mu.Unlock()
			return val, ErrClosed
		}
		if e := c.ready[key]; e != nil {
			e.used = time.Now()
			v := e.value
			c.mu.Unlock()
			if !counted {
				c.countHit()
			}
			return v, nil
		}
		head := c.locks.front(key)
		if head == nil && c.load == nil {
			c.mu.Unlock()
			if !counted {
				c.countMiss()
			}
			return val, ErrMissing
		}
		if head != nil && c.isReentrant(tag, head.done) {
			c.mu.Unlock()
			return val, ErrReentrant
		}
		if isCanceled(callerDone) {
			c.mu.Unlock()
			return val, ctx.Err()
		}

		var (
			t  *keyTicket[V]
			f  *flight[V]
			mk uint8
		)
		if head == nil {
			workCtx, workCancel := context.WithCancel(c.root)
			f = &flight[V]{cancel: workCancel, waiters: 1}
			t = c.locks.share(key, f)
			c.work.Add(1)
			c.mu.Unlock()

			workCtx = c.withReentrantTicket(workCtx, t.done)
			go c.runLoad(loadJob[K, A, V]{
				workCtx: workCtx,
				ticket:  t,
				flight:  f,
				key:     key,
				input:   input,
			})
			if !counted {
				counted = true
				mk = metricMiss
			}
		} else if head.shared != nil {
			f = head.shared
			f.waiters++
			t = head
			c.mu.Unlock()
			if !counted {
				counted = true
				mk = metricHit
			}
		} else {
			waitCh := head.done
			c.mu.Unlock()
			select {
			case <-waitCh:
			case <-callerDone:
			case <-c.stop:
			}
			continue
		}

		res, done, wErr := c.waitFlight(ctx, waitFlightReq[K, V]{
			callerDone: callerDone,
			ticket:     t,
			flight:     f,
			key:        key,
			metricKind: mk,
		})
		if done {
			return res, wErr
		}
	}
}

func (c *Cache[K, A, V]) waitFlight(ctx context.Context, req waitFlightReq[K, V]) (val V, done bool, err error) {
	settled := false
	defer func() {
		if !settled {
			c.abandonWaiter(req.ticket, req.flight)
		}
	}()

	switch req.metricKind {
	case metricHit:
		c.countHit()
	case metricMiss:
		c.countMiss()
	}

	select {
	case <-req.ticket.done:
	case <-req.callerDone:
	case <-c.stop:
	}

	c.mu.Lock()
	settled = true
	req.flight.waiters--
	var (
		revokeCancel   context.CancelFunc
		callerCanceled bool
	)
	if req.flight.waiters == 0 && req.ticket.shared != nil {
		req.ticket.shared = nil
		revokeCancel = req.flight.cancel
	}
	switch {
	case isCanceled(req.callerDone):
		callerCanceled = true
		done = true
	case c.ready == nil:
		err = ErrClosed
		done = true
	case req.flight.err != nil:
		err = req.flight.err
		done = true
	case req.flight.result != nil && c.ready[req.key] == req.flight.result:
		req.flight.result.used = time.Now()
		val = req.flight.result.value
		done = true
	}
	c.mu.Unlock()
	if revokeCancel != nil {
		revokeCancel()
	}
	if callerCanceled {
		return val, true, ctx.Err()
	}
	return val, done, err
}

func (c *Cache[K, A, V]) abandonWaiter(t *keyTicket[V], f *flight[V]) {
	var revokeCancel context.CancelFunc
	c.mu.Lock()
	f.waiters--
	if f.waiters == 0 && t.shared != nil {
		t.shared = nil
		revokeCancel = f.cancel
	}
	c.mu.Unlock()
	if revokeCancel != nil {
		revokeCancel()
	}
}

func (c *Cache[K, A, V]) runLoad(job loadJob[K, A, V]) {
	var out loadOutcome[V]
	defer func() {
		if r := recover(); r != nil {
			out.panicked = true
			out.err = newPanicError(ErrLoadPanic, r)
			out.stack = debug.Stack()
		} else if !out.completed {
			out.stack = debug.Stack()
		}
		c.finishLoad(job, out)
	}()

	out.val, out.err = c.load(job.workCtx, job.key, job.input)
	out.ctxLive = job.workCtx.Err() == nil
	out.completed = true
}

func (c *Cache[K, A, V]) finishLoad(job loadJob[K, A, V], out loadOutcome[V]) {
	var (
		verdictErr error
		hasResult  bool
	)
	switch {
	case out.panicked:
		verdictErr = out.err
	case !out.completed:
		verdictErr = ErrLoadPanic
	case out.err != nil:
		if out.ctxLive {
			verdictErr = out.err
		}
	default:
		if err := validateLoaded(out.val); err != nil {
			verdictErr = err
		} else {
			hasResult = true
		}
	}

	cancelWork := job.flight.cancel
	c.mu.Lock()
	stillJoinable := job.ticket.shared != nil
	// Clear joinability under mu before cancelling workCtx so no caller can join a cancelled flight.
	job.ticket.shared = nil
	if !hasResult {
		job.flight.err = verdictErr
		c.locks.leave(job.key, job.ticket)
		c.work.Done()
		c.mu.Unlock()
		cancelWork()
		if len(out.stack) > 0 {
			c.logLoadPanic(job.key, verdictErr, out.stack)
		}
		return
	}
	if c.ready != nil && stillJoinable {
		ent := &entry[V]{used: time.Now(), value: out.val}
		c.ready[job.key] = ent
		job.flight.result = ent
		c.locks.leave(job.key, job.ticket)
		c.work.Done()
		c.mu.Unlock()
		cancelWork()
		return
	}
	// Late or sealed success: keep the head ticket while closing out.val outside mu,
	// then release the key before formatting or logging any close error.
	c.mu.Unlock()
	cancelWork()

	released := false
	defer func() {
		if !released {
			c.releaseTicketWithErr(job.key, job.ticket, newPanicError(ErrCallbackPanic, nil))
		}
	}()
	closeErr := closeValue(out.val)
	released = true
	if c.releaseTicketWithErr(job.key, job.ticket, closeErr) && closeErr != nil {
		c.warnClose("revoked load close error", job.key, closeErr)
	}
}

func (c *Cache[K, A, V]) releaseTicket(key K, t *keyTicket[V]) {
	c.mu.Lock()
	c.locks.leave(key, t)
	c.work.Done()
	c.mu.Unlock()
}

func (c *Cache[K, A, V]) releaseTicketWithErr(key K, t *keyTicket[V], closeErr error) (open bool) {
	c.mu.Lock()
	open = c.ready != nil
	if !open && closeErr != nil {
		c.closeErrors = append(c.closeErrors, &cleanupErr{err: closeErr})
	}
	c.locks.leave(key, t)
	c.work.Done()
	c.mu.Unlock()
	return open
}

func (c *Cache[K, A, V]) closeWithTicket(
	key K,
	t *keyTicket[V],
	v V,
	keepOnNil bool,
) (err error) {
	keep := false
	defer func() {
		if !keep {
			c.releaseTicketWithErr(key, t, err)
		}
	}()
	err = closeValue(v)
	if keepOnNil && err == nil {
		c.mu.Lock()
		t.claiming = nil
		c.mu.Unlock()
		keep = true
		return nil
	}
	return err
}

func (c *Cache[K, A, V]) warnClose(msg string, key K, err error) {
	if c.log == nil || c.log.Core() == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	c.log.Warn(msg, keyLogField(key), zap.Error(err))
}

func (c *Cache[K, A, V]) logLoadPanic(key K, err error, stack []byte) {
	if c.log == nil || c.log.Core() == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	c.log.Error("loader panicked", keyLogField(key), zap.Error(err), zap.ByteString("stack", stack))
}

func (c *Cache[K, A, V]) withReentrantTicket(ctx context.Context, done chan struct{}) context.Context {
	return context.WithValue(ctx, reentrantKey{}, &reentrantTag{
		prev: reentrantTagFrom(ctx),
		stop: c.stop,
		done: done,
	})
}

func (c *Cache[K, A, V]) isReentrant(tag *reentrantTag, done chan struct{}) bool {
	for ; tag != nil; tag = tag.prev {
		if tag.stop == c.stop && tag.done == done {
			return true
		}
	}
	return false
}

func (c *Cache[K, A, V]) countHit() {
	if c.hasMetrics && c.metrics.Hit != nil {
		c.metrics.Hit.Inc()
	}
}

func (c *Cache[K, A, V]) countMiss() {
	if c.hasMetrics && c.metrics.Miss != nil {
		c.metrics.Miss.Inc()
	}
}

func (c *Cache[K, A, V]) countGC(n int) {
	if !c.hasMetrics || c.metrics.GC == nil || n <= 0 {
		return
	}
	defer func() {
		_ = recover()
	}()
	c.metrics.GC.Add(float64(n))
}

// New constructs a Cache. A nil load function creates an insertion-only cache.
func New[K comparable, A any, V any](load func(context.Context, K, A) (V, error), opts Options) *Cache[K, A, V] {
	root, cancel := context.WithCancel(context.Background())
	closeWorkers := opts.CloseWorkers
	if closeWorkers <= 0 {
		closeWorkers = defaultCloseWorkers
	}
	log := opts.Logger
	if log == nil {
		log = defaultLog.Logger
	}
	c := &Cache[K, A, V]{
		root:         root,
		cancel:       cancel,
		log:          log,
		ready:        make(map[K]*entry[V]),
		locks:        make(keyLocks[K, flight[V], entry[V]]),
		load:         load,
		stop:         make(chan struct{}),
		drained:      make(chan struct{}),
		ttl:          opts.TTL,
		gcPeriod:     opts.GCPeriod,
		closeWorkers: closeWorkers,
		vIsIface:     isInterfaceType[V](),
	}
	if opts.Metrics != nil {
		c.metrics = *opts.Metrics
		c.hasMetrics = true
	}
	if c.ttl > 0 && c.gcPeriod > 0 {
		c.hasTicker = true
		c.work.Add(1)
		go c.runGC()
	}
	return c
}

func normalizeCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func isCanceled(done <-chan struct{}) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func reentrantTagFrom(ctx context.Context) *reentrantTag {
	tag, _ := ctx.Value(reentrantKey{}).(*reentrantTag)
	return tag
}

func keyLogField[K comparable](key K) zap.Field {
	if s, ok := any(key).(string); ok {
		return zap.String("key", s)
	}
	t := reflect.TypeOf(key)
	if t == nil {
		t = reflect.TypeFor[K]()
	}
	if t.Kind() == reflect.String {
		return zap.String("key", reflect.ValueOf(key).String())
	}
	return zap.String("key_type", t.String())
}

func joinErrors(errs ...error) error {
	var first error
	count := 0
	for _, err := range errs {
		if err != nil {
			if count == 0 {
				first = err
			}
			count++
		}
	}
	switch count {
	case 0:
		return nil
	case 1:
		return first
	default:
		return errors.Join(errs...)
	}
}
