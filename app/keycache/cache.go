package keycache

import (
	"context"
	"errors"
	"runtime/debug"
	"sync"
	"time"

	"go.uber.org/zap"
)

const maxForeignArgRetries = 3

// Cache is a concurrency-safe, key-indexed resource cache with cache-owned loads,
// lease pinning, optional TTL eviction, and per-key exclusive sections.
type Cache[K comparable, V any, A any] struct {
	slots      map[K]*slot[K, V, A]
	loadFn     func(ctx context.Context, key K, arg A) (V, error)
	baseCtx    context.Context
	baseCancel context.CancelFunc
	stopCh     chan struct{}
	log        *zap.SugaredLogger
	observer   Observer
	now        func() time.Time
	ttl        time.Duration
	gcPeriod   time.Duration
	mu         sync.Mutex
	closed     bool
}

// Acquire returns a pinned Lease for key, loading it with the zero argument on miss.
func (c *Cache[K, V, A]) Acquire(ctx context.Context, key K) (*Lease[V], error) {
	var zero A
	return c.acquire(ctx, key, zero, false)
}

// AcquireWith returns a pinned Lease for key, passing arg when a load is started.
func (c *Cache[K, V, A]) AcquireWith(ctx context.Context, key K, arg A) (*Lease[V], error) {
	return c.acquire(ctx, key, arg, true)
}

// Get returns the cached value for key without pinning it, loading with the zero argument on miss.
func (c *Cache[K, V, A]) Get(ctx context.Context, key K) (V, error) {
	var zero A
	return c.get(ctx, key, zero, false)
}

// GetWith returns the cached value for key without pinning it, passing arg when a load is started.
func (c *Cache[K, V, A]) GetWith(ctx context.Context, key K, arg A) (V, error) {
	return c.get(ctx, key, arg, true)
}

// TryAcquire returns a pinned Lease immediately if key is active, without loading or blocking.
func (c *Cache[K, V, A]) TryAcquire(key K, touch bool) (*Lease[V], PeekState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, PeekMiss
	}
	s, ok := c.slots[key]
	if !ok {
		return nil, PeekMiss
	}
	if s.state != stateActive {
		return nil, PeekBusy
	}
	if touch {
		s.lastUsed = c.now()
	}
	s.pins++
	return &Lease[V]{slot: s, val: s.val}, PeekHit
}

// Peek returns the cached value immediately if key is active, without pinning, loading, or blocking.
func (c *Cache[K, V, A]) Peek(key K, touch bool) (val V, state PeekState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return val, PeekMiss
	}
	s, ok := c.slots[key]
	if !ok {
		return val, PeekMiss
	}
	if s.state != stateActive {
		return val, PeekBusy
	}
	if touch {
		s.lastUsed = c.now()
	}
	return s.val, PeekHit
}

// Pick returns a pinned Lease if key is active or finishes an in-flight load.
// It never starts a load, never refreshes the TTL, and does not keep an in-flight load alive.
func (c *Cache[K, V, A]) Pick(ctx context.Context, key K) (*Lease[V], error) {
	val, lease, err := c.pick(ctx, key, true)
	_ = val
	return lease, err
}

// PickUnpinned returns the value if key is active or finishes an in-flight load, without pinning it.
func (c *Cache[K, V, A]) PickUnpinned(ctx context.Context, key K) (V, error) {
	val, _, err := c.pick(ctx, key, false)
	return val, err
}

// PutIfAbsent inserts val directly under key if no slot currently exists for key.
func (c *Cache[K, V, A]) PutIfAbsent(key K, val V) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if _, exists := c.slots[key]; exists {
		return ErrExists
	}
	c.slots[key] = &slot[K, V, A]{
		cache:    c,
		key:      key,
		val:      val,
		lastUsed: c.now(),
		state:    stateActive,
	}
	return nil
}

// Evict removes and closes the value under key, waiting out in-flight loads,
// leases, closers, and sections bounded by ctx.
func (c *Cache[K, V, A]) Evict(ctx context.Context, key K) (bool, error) {
	return c.EvictIf(ctx, key, nil)
}

// EvictIf removes and closes the value under key when match is nil or returns true
// for the slot's value. When match is non-nil, only slots with a populated value
// (active, draining, or closing) are matched; loading and section-held slots return
// ErrNotExists. match runs without holding the cache mutex and may observe a
// concurrently closing value, so it should inspect only identity or concurrency-safe fields.
func (c *Cache[K, V, A]) EvictIf(ctx context.Context, key K, match func(V) bool) (bool, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, ErrClosed
	}
	s, ok := c.slots[key]
	if !ok {
		c.mu.Unlock()
		return false, ErrNotExists
	}
	if match != nil {
		if s.state == stateLoading || s.state == stateHeld {
			c.mu.Unlock()
			return false, ErrNotExists
		}
		val := s.val
		c.mu.Unlock()
		if !match(val) {
			return false, ErrNotExists
		}
		return c.evictSlot(ctx, s)
	}
	c.mu.Unlock()
	return c.evictSlot(ctx, s)
}

// TryEvict attempts a non-blocking eviction of key when it is active and unpinned.
// It calls TryClose if V implements TryCloser, otherwise Close.
func (c *Cache[K, V, A]) TryEvict(key K) (bool, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, ErrClosed
	}
	s, ok := c.slots[key]
	if !ok {
		c.mu.Unlock()
		return false, ErrNotExists
	}
	if s.state != stateActive || s.pins > 0 || s.preempters > 0 {
		c.mu.Unlock()
		return false, nil
	}
	s.state = stateTryingClose
	s.rotatePhase(true)
	val := s.val
	c.mu.Unlock()

	closed, err := c.finishTryClose(s, val, c.ttl)
	if err != nil {
		c.log.With("key", key).Warnf("try evict err: %v", err)
	}
	return closed, err
}

// WaitClosing blocks until an in-flight drain, close, or exclusive section on key
// completes, or ctx is done. It returns nil immediately when key is absent, active,
// or loading, even if ctx is already canceled or the cache is closed.
func (c *Cache[K, V, A]) WaitClosing(ctx context.Context, key K) error {
	c.mu.Lock()
	s, ok := c.slots[key]
	if !ok || s.state == stateActive || s.state == stateLoading {
		c.mu.Unlock()
		return nil
	}
	phaseDone := s.phaseDone
	c.mu.Unlock()
	if phaseDone == nil {
		return nil
	}
	select {
	case <-phaseDone:
		return nil
	default:
		select {
		case <-phaseDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ForEach invokes fn for a snapshot of active entries without holding the cache mutex.
// Iteration stops early if fn returns false.
func (c *Cache[K, V, A]) ForEach(fn func(key K, val V) bool) {
	if fn == nil {
		return
	}
	type item struct {
		key K
		val V
	}
	c.mu.Lock()
	if c.closed || len(c.slots) == 0 {
		c.mu.Unlock()
		return
	}
	items := make([]item, 0, len(c.slots))
	for k, s := range c.slots {
		if s.state == stateActive {
			items = append(items, item{key: k, val: s.val})
		}
	}
	c.mu.Unlock()
	for _, it := range items {
		if !fn(it.key, it.val) {
			return
		}
	}
}

// Len returns the number of entries currently tracked by the cache.
func (c *Cache[K, V, A]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.slots)
}

// EvictExpired runs one TTL eviction pass over active, unpinned entries whose
// last use is at least TTL ago, returning the number of closed entries.
// It is a no-op when TTL is zero.
func (c *Cache[K, V, A]) EvictExpired() int {
	if c.ttl <= 0 {
		return 0
	}
	return c.EvictIdle(c.ttl)
}

// EvictIdle runs one eviction pass over active, unpinned entries whose last use
// is at least maxIdle ago, returning the number of closed entries.
// A non-positive maxIdle targets all active, unpinned entries.
func (c *Cache[K, V, A]) EvictIdle(maxIdle time.Duration) int {
	if maxIdle < 0 {
		maxIdle = 0
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0
	}
	deadline := c.now().Add(-maxIdle)
	var candidates []*slot[K, V, A]
	for _, s := range c.slots {
		if s.state == stateActive && s.pins == 0 && s.preempters == 0 && (maxIdle == 0 || !s.lastUsed.After(deadline)) {
			candidates = append(candidates, s)
		}
	}
	c.mu.Unlock()

	evicted := 0
	for _, s := range candidates {
		c.mu.Lock()
		if c.closed || c.slots[s.key] != s || s.state != stateActive || s.pins > 0 || s.preempters > 0 || (maxIdle > 0 && s.lastUsed.After(c.now().Add(-maxIdle))) {
			c.mu.Unlock()
			continue
		}
		s.state = stateTryingClose
		s.rotatePhase(true)
		val := s.val
		c.mu.Unlock()

		closed, err := c.finishTryClose(s, val, maxIdle)
		if err != nil {
			c.log.With("key", s.key).Warnf("GC: close error: %v", err)
		}
		if closed {
			evicted++
		}
	}
	if c.observer != nil && evicted > 0 {
		c.observer.OnGC(evicted)
	}
	return evicted
}

// Close shuts down the cache, stops TTL eviction, cancels in-flight loads and
// section contexts, and closes cached values. Waits on busy entries, in-flight
// loads, active leases, and running sections are bounded by ctx; uncontested
// entries are always closed even after ctx expires.
func (c *Cache[K, V, A]) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.closed = true
	close(c.stopCh)
	c.baseCancel()

	owned := make([]*slot[K, V, A], 0, len(c.slots))
	busy := make([]*slot[K, V, A], 0)
	for k, s := range c.slots {
		switch s.state {
		case stateActive:
			if s.pins == 0 {
				s.state = stateClosing
				s.rotatePhase(true)
				owned = append(owned, s)
			} else {
				s.state = stateDraining
				s.drainDone = make(chan struct{})
				s.rotatePhase(true)
				busy = append(busy, s)
			}
		case stateHeld:
			if !s.heldTaken {
				delete(c.slots, k)
				s.rotatePhase(false)
			} else {
				busy = append(busy, s)
			}
		case stateLoading:
			if s.cancelLoad != nil {
				s.cancelLoad()
			}
			busy = append(busy, s)
		default:
			busy = append(busy, s)
		}
	}
	c.mu.Unlock()

	ownedIdx := 0
	busyIdx := 0
	defer func() {
		if ownedIdx >= len(owned) && busyIdx >= len(busy) {
			return
		}
		c.mu.Lock()
		for _, s := range owned[ownedIdx:] {
			c.finalizeClosedSlotLocked(s)
		}
		for _, s := range busy[busyIdx:] {
			if c.slots[s.key] == s && s.state == stateDraining {
				if s.pins == 0 {
					delete(c.slots, s.key)
					s.rotatePhase(false)
				} else {
					s.forfeited = true
				}
			}
		}
		c.mu.Unlock()
	}()

	for ownedIdx < len(owned) {
		s := owned[ownedIdx]
		ownedIdx++
		c.closeOwnedSlot(s)
	}
	for busyIdx < len(busy) {
		s := busy[busyIdx]
		busyIdx++
		c.closeBusySlot(ctx, s)
	}
	return nil
}

func (c *Cache[K, V, A]) acquire(ctx context.Context, key K, arg A, hasArg bool) (*Lease[V], error) {
	res, err := c.fetch(ctx, key, fetchReq[A]{arg: arg, hasArg: hasArg, pin: true})
	return res.lease, err
}

func (c *Cache[K, V, A]) get(ctx context.Context, key K, arg A, hasArg bool) (V, error) {
	res, err := c.fetch(ctx, key, fetchReq[A]{arg: arg, hasArg: hasArg})
	return res.val, err
}

func (c *Cache[K, V, A]) fetch(ctx context.Context, key K, req fetchReq[A]) (res fetchResult[V], err error) {
	var (
		counted        bool
		foreignRetries int
	)
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return res, ErrClosed
		}
		s, ok := c.slots[key]
		if ok {
			switch s.state {
			case stateActive:
				s.lastUsed = c.now()
				res.val = s.val
				if req.pin {
					s.pins++
					res.lease = &Lease[V]{slot: s, val: res.val}
				}
				c.mu.Unlock()
				if !counted {
					c.recordMetric(true)
				}
				return res, nil

			case stateLoading:
				s.loadWaiters++
				s.lastUsed = c.now()
				loadDone := s.loadDone
				c.mu.Unlock()
				if !counted {
					c.recordMetric(true)
					counted = true
				}
				waitRes, retry, waitErr := c.awaitLoad(ctx, loadWaitReq[K, V, A]{
					slot:           s,
					loadDone:       loadDone,
					foreignRetries: foreignRetries,
					hasArg:         req.hasArg,
					pin:            req.pin,
				})
				if retry {
					if waitRes.foreignRetry {
						foreignRetries++
					}
					continue
				}
				return waitRes, waitErr

			default:
				phaseDone := s.phaseDone
				c.mu.Unlock()
				if err := waitPhase(ctx, phaseDone); err != nil {
					return res, err
				}
				continue
			}
		}

		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return res, err
		}
		if c.loadFn == nil {
			c.mu.Unlock()
			return res, ErrNotExists
		}
		loadCtx, cancelLoad := context.WithCancel(c.baseCtx)
		loadDone := make(chan struct{})
		s = &slot[K, V, A]{
			cache:       c,
			key:         key,
			cancelLoad:  cancelLoad,
			loadDone:    loadDone,
			lastUsed:    c.now(),
			loadWaiters: 1,
			state:       stateLoading,
			loadHasArg:  req.hasArg,
		}
		c.slots[key] = s
		c.mu.Unlock()

		go c.runLoad(loadCtx, cancelLoad, s, req.arg)
		if !counted {
			c.recordMetric(false)
			counted = true
		}

		waitRes, retry, waitErr := c.awaitLoad(ctx, loadWaitReq[K, V, A]{
			slot:           s,
			loadDone:       loadDone,
			foreignRetries: foreignRetries,
			myLoad:         true,
			hasArg:         req.hasArg,
			pin:            req.pin,
		})
		if retry {
			if waitRes.foreignRetry {
				foreignRetries++
			}
			continue
		}
		return waitRes, waitErr
	}
}

func (c *Cache[K, V, A]) awaitLoad(ctx context.Context, req loadWaitReq[K, V, A]) (res fetchResult[V], retry bool, err error) {
	s := req.slot
	select {
	case <-req.loadDone:
	default:
		select {
		case <-req.loadDone:
		case <-ctx.Done():
			c.leaveLoad(s)
			return res, false, ctx.Err()
		}
	}

	c.mu.Lock()
	s.loadWaiters--
	if c.slots[s.key] == s && s.state == stateActive && !c.closed {
		s.lastUsed = c.now()
		res.val = s.val
		if req.pin {
			s.pins++
			res.lease = &Lease[V]{slot: s, val: res.val}
		}
		c.mu.Unlock()
		return res, false, nil
	}
	loadErr := s.loadErr
	loadAborted := s.loadAborted
	loadHasArg := s.loadHasArg
	loadedVal := s.val
	stillMapped := c.slots[s.key] == s
	st := s.state
	phaseDone := s.phaseDone
	closed := c.closed
	c.mu.Unlock()

	if closed {
		if loadErr != nil && !errors.Is(loadErr, ErrClosed) && ctx.Err() != nil {
			return res, false, ctx.Err()
		}
		return res, false, ErrClosed
	}

	if loadErr == nil {
		if !req.pin {
			return fetchResult[V]{val: loadedVal}, false, nil
		}
		if stillMapped && phaseDone != nil {
			if err := waitPhase(ctx, phaseDone); err != nil {
				return res, false, err
			}
		}
		return res, true, nil
	}

	if ctx.Err() != nil {
		return res, false, loadErr
	}
	foreignRetry := req.hasArg && !req.myLoad && !loadHasArg && req.foreignRetries < maxForeignArgRetries
	if !loadAborted && !foreignRetry {
		return res, false, loadErr
	}
	if stillMapped && st == stateHeld && phaseDone != nil {
		if err := waitPhase(ctx, phaseDone); err != nil {
			return res, false, err
		}
	}
	res.foreignRetry = !loadAborted && foreignRetry
	return res, true, nil
}

func (c *Cache[K, V, A]) leaveLoad(s *slot[K, V, A]) {
	c.mu.Lock()
	s.loadWaiters--
	cancel := s.loadWaiters == 0 && s.state == stateLoading
	cancelFn := s.cancelLoad
	c.mu.Unlock()
	if cancel && cancelFn != nil {
		cancelFn()
	}
}

func (c *Cache[K, V, A]) runLoad(loadCtx context.Context, cancelLoad context.CancelFunc, s *slot[K, V, A], arg A) {
	var (
		val      V
		err      error
		aborted  bool
		panicked bool
	)
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			stack := debug.Stack()
			c.log.With("key", s.key).Errorf("load panicked: %v\n%s", r, stack)
			err = &LoadPanicError{Value: r, Stack: stack}
		}
		cancelLoad()
		c.finishLoad(s, val, err, aborted && !panicked)
	}()

	val, err = c.loadFn(loadCtx, s.key, arg)
	aborted = loadCtx.Err() != nil
}

func (c *Cache[K, V, A]) finishLoad(s *slot[K, V, A], val V, err error, aborted bool) {
	if err != nil {
		c.mu.Lock()
		s.loadErr = err
		s.loadAborted = aborted
		if !c.closed && s.preempters > 0 {
			s.state = stateHeld
			s.heldTaken = false
			s.rotatePhase(true)
		} else if c.slots[s.key] == s {
			delete(c.slots, s.key)
		}
		loadDone := s.loadDone
		s.loadDone = nil
		s.cancelLoad = nil
		close(loadDone)
		c.mu.Unlock()
		return
	}

	c.mu.Lock()
	if c.closed {
		s.loadErr = ErrClosed
		s.state = stateClosing
		s.rotatePhase(true)
		loadDone := s.loadDone
		s.loadDone = nil
		s.cancelLoad = nil
		c.mu.Unlock()

		func() {
			defer func() {
				if r := recover(); r != nil {
					c.log.With("key", s.key).Errorf("load after close: value close panicked: %v\n%s", r, debug.Stack())
				}
				c.mu.Lock()
				if c.slots[s.key] == s {
					delete(c.slots, s.key)
				}
				s.rotatePhase(false)
				close(loadDone)
				c.mu.Unlock()
			}()
			if cErr := closeValue(val); cErr != nil {
				c.log.With("key", s.key).Warnf("load after close: value close error: %v", cErr)
			}
		}()
		return
	}

	s.val = val
	s.state = stateActive
	s.lastUsed = c.now()
	loadDone := s.loadDone
	s.loadDone = nil
	s.cancelLoad = nil
	close(loadDone)
	c.mu.Unlock()
}

func (c *Cache[K, V, A]) pick(ctx context.Context, key K, pin bool) (val V, lease *Lease[V], err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return val, nil, ErrClosed
	}
	s, ok := c.slots[key]
	if !ok {
		c.mu.Unlock()
		return val, nil, ErrNotExists
	}
	switch s.state {
	case stateActive:
		val = s.val
		if pin {
			s.pins++
			lease = &Lease[V]{slot: s, val: val}
		}
		c.mu.Unlock()
		c.recordMetric(true)
		return val, lease, nil

	case stateLoading:
		loadDone := s.loadDone
		c.mu.Unlock()
		c.recordMetric(true)
		select {
		case <-loadDone:
		default:
			select {
			case <-loadDone:
			case <-ctx.Done():
				return val, nil, ctx.Err()
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return val, nil, ErrClosed
		}
		if s.loadErr != nil {
			return val, nil, s.loadErr
		}
		if c.slots[key] != s || s.state != stateActive {
			if !pin {
				return s.val, nil, nil
			}
			return val, nil, ErrNotExists
		}
		val = s.val
		if pin {
			s.pins++
			lease = &Lease[V]{slot: s, val: val}
		}
		return val, lease, nil

	default:
		c.mu.Unlock()
		return val, nil, ErrNotExists
	}
}

func (c *Cache[K, V, A]) releaseLease(s *slot[K, V, A]) {
	c.mu.Lock()
	if s.pins <= 0 {
		c.mu.Unlock()
		return
	}
	s.pins--
	if s.state == stateActive {
		s.lastUsed = c.now()
		c.mu.Unlock()
		return
	}
	if s.state == stateDraining && s.pins == 0 {
		s.closeDrain()
		if s.forfeited {
			s.state = stateClosing
			val := s.val
			c.mu.Unlock()
			c.closeForfeitedValue(s, val)
			return
		}
	}
	c.mu.Unlock()
}

func (c *Cache[K, V, A]) closeForfeitedValue(s *slot[K, V, A], val V) {
	defer func() {
		c.mu.Lock()
		if c.slots[s.key] == s {
			delete(c.slots, s.key)
		}
		s.rotatePhase(false)
		c.mu.Unlock()
	}()
	if err := closeValue(val); err != nil {
		c.log.With("key", s.key).Warnf("cache close: forfeited lease close error: %v", err)
	}
}

func (c *Cache[K, V, A]) evictSlot(ctx context.Context, s *slot[K, V, A]) (evicted bool, err error) {
	inDrain := false
	for {
		c.mu.Lock()
		if inDrain {
			if c.slots[s.key] == s && s.evicters > 0 {
				s.evicters--
			}
			inDrain = false
		}
		if c.slots[s.key] != s {
			c.mu.Unlock()
			return false, nil
		}
		switch s.state {
		case stateLoading:
			loadDone := s.loadDone
			c.mu.Unlock()
			select {
			case <-loadDone:
				continue
			case <-ctx.Done():
				return false, ctx.Err()
			}

		case stateActive:
			if s.pins == 0 {
				s.state = stateClosing
				s.rotatePhase(true)
				val := s.val
				c.mu.Unlock()
				return true, c.runCloseSlot(s, val)
			}
			s.state = stateDraining
			s.evicters++
			inDrain = true
			s.drainDone = make(chan struct{})
			s.rotatePhase(true)
			drainDone := s.drainDone
			c.mu.Unlock()
			if err := c.waitDrainForEvict(ctx, s, drainDone); err != nil {
				return false, err
			}

		case stateDraining:
			if s.pins == 0 {
				s.state = stateClosing
				val := s.val
				c.mu.Unlock()
				return true, c.runCloseSlot(s, val)
			}
			s.evicters++
			inDrain = true
			drainDone := s.drainDone
			c.mu.Unlock()
			if err := c.waitDrainForEvict(ctx, s, drainDone); err != nil {
				return false, err
			}

		default:
			phaseDone := s.phaseDone
			c.mu.Unlock()
			select {
			case <-phaseDone:
				continue
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
	}
}

func (c *Cache[K, V, A]) waitDrainForEvict(ctx context.Context, s *slot[K, V, A], drainDone chan struct{}) error {
	select {
	case <-drainDone:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		if c.slots[s.key] == s {
			if s.evicters > 0 {
				s.evicters--
			}
			if s.state == stateDraining && s.evicters == 0 && s.preempters == 0 && !c.closed {
				s.state = stateActive
				s.closeDrain()
				s.rotatePhase(false)
			}
		}
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *Cache[K, V, A]) runCloseSlot(s *slot[K, V, A], val V) error {
	defer func() {
		c.mu.Lock()
		c.finalizeClosedSlotLocked(s)
		c.mu.Unlock()
	}()
	return closeValue(val)
}

func (c *Cache[K, V, A]) finalizeClosedSlotLocked(s *slot[K, V, A]) {
	if c.slots[s.key] != s {
		s.rotatePhase(false)
		return
	}
	if !c.closed && s.preempters > 0 {
		s.state = stateHeld
		s.heldTaken = false
		s.rotatePhase(true)
		return
	}
	delete(c.slots, s.key)
	s.rotatePhase(false)
}

func (c *Cache[K, V, A]) finishTryClose(s *slot[K, V, A], val V, ttl time.Duration) (closed bool, err error) {
	completed := false
	defer func() {
		if !completed {
			c.mu.Lock()
			c.finalizeClosedSlotLocked(s)
			c.mu.Unlock()
		}
	}()

	closed, err = tryCloseValue(val, ttl)
	if closed {
		completed = true
		c.mu.Lock()
		c.finalizeClosedSlotLocked(s)
		c.mu.Unlock()
		return true, err
	}

	c.mu.Lock()
	if !c.closed {
		s.state = stateActive
		s.rotatePhase(false)
		completed = true
		c.mu.Unlock()
		return false, err
	}
	s.state = stateClosing
	c.mu.Unlock()

	closeErr := closeValue(val)
	completed = true
	c.mu.Lock()
	c.finalizeClosedSlotLocked(s)
	c.mu.Unlock()
	return true, joinErrs(err, closeErr)
}

func (c *Cache[K, V, A]) closeOwnedSlot(s *slot[K, V, A]) {
	if err := c.runCloseSlot(s, s.val); err != nil {
		c.log.With("key", s.key).Warnf("cache close: object close error: %v", err)
	}
}

func (c *Cache[K, V, A]) closeBusySlot(ctx context.Context, s *slot[K, V, A]) {
	for {
		c.mu.Lock()
		if c.slots[s.key] != s {
			c.mu.Unlock()
			return
		}
		switch s.state {
		case stateActive:
			if s.pins == 0 {
				s.state = stateClosing
				s.rotatePhase(true)
				val := s.val
				c.mu.Unlock()
				if err := c.runCloseSlot(s, val); err != nil {
					c.log.With("key", s.key).Warnf("cache close: object close error: %v", err)
				}
				return
			}
			s.state = stateDraining
			s.drainDone = make(chan struct{})
			s.rotatePhase(true)
			drainDone := s.drainDone
			c.mu.Unlock()
			if !c.waitDrainForCacheClose(ctx, s, drainDone) {
				return
			}

		case stateDraining:
			if s.pins == 0 {
				s.state = stateClosing
				val := s.val
				c.mu.Unlock()
				if err := c.runCloseSlot(s, val); err != nil {
					c.log.With("key", s.key).Warnf("cache close: object close error: %v", err)
				}
				return
			}
			drainDone := s.drainDone
			c.mu.Unlock()
			if !c.waitDrainForCacheClose(ctx, s, drainDone) {
				return
			}

		case stateLoading:
			loadDone := s.loadDone
			c.mu.Unlock()
			select {
			case <-loadDone:
			default:
				select {
				case <-loadDone:
				case <-ctx.Done():
					return
				}
			}

		default:
			phaseDone := s.phaseDone
			c.mu.Unlock()
			select {
			case <-phaseDone:
			default:
				select {
				case <-phaseDone:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

func (c *Cache[K, V, A]) waitDrainForCacheClose(ctx context.Context, s *slot[K, V, A], drainDone chan struct{}) bool {
	select {
	case <-drainDone:
		return true
	case <-ctx.Done():
		c.mu.Lock()
		if c.slots[s.key] == s && s.state == stateDraining {
			if s.pins == 0 {
				c.mu.Unlock()
				return true
			}
			s.forfeited = true
		}
		c.mu.Unlock()
		return false
	}
}

func (c *Cache[K, V, A]) gcLoop() {
	ticker := time.NewTicker(c.gcPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.runGCTick()
		case <-c.stopCh:
			return
		}
	}
}

func (c *Cache[K, V, A]) runGCTick() {
	defer func() {
		if r := recover(); r != nil {
			c.log.Errorf("GC: panicked: %v\n%s", r, debug.Stack())
		}
	}()
	c.EvictExpired()
}

func (c *Cache[K, V, A]) recordMetric(hit bool) {
	if c.observer == nil {
		return
	}
	if hit {
		c.observer.OnHit()
	} else {
		c.observer.OnMiss()
	}
}

type fetchReq[A any] struct {
	arg    A
	hasArg bool
	pin    bool
}

type fetchResult[V any] struct {
	lease        *Lease[V]
	val          V
	foreignRetry bool
}

type loadWaitReq[K comparable, V any, A any] struct {
	slot           *slot[K, V, A]
	loadDone       chan struct{}
	foreignRetries int
	myLoad         bool
	hasArg         bool
	pin            bool
}

// New creates a Cache whose loader takes only a context and key.
// Passing a nil load function is valid for caches populated via PutIfAbsent.
func New[K comparable, V any](load func(ctx context.Context, key K) (V, error), opts ...Option) *Cache[K, V, struct{}] {
	var wrapped func(context.Context, K, struct{}) (V, error)
	if load != nil {
		wrapped = func(ctx context.Context, key K, _ struct{}) (V, error) {
			return load(ctx, key)
		}
	}
	return NewWithArg[K, V, struct{}](wrapped, opts...)
}

// NewWithArg creates a Cache whose loader accepts a typed per-call argument.
// Passing a nil load function is valid for caches populated via PutIfAbsent.
func NewWithArg[K comparable, V any, A any](load func(ctx context.Context, key K, arg A) (V, error), opts ...Option) *Cache[K, V, A] {
	cfg := config{
		log: defaultLog.Sugar(),
		now: time.Now,
	}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	gcPeriod := cfg.gcPeriod
	if cfg.ttl > 0 && !cfg.gcSet {
		gcPeriod = defaultGCPeriod
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	c := &Cache[K, V, A]{
		slots:      make(map[K]*slot[K, V, A]),
		loadFn:     load,
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
		stopCh:     make(chan struct{}),
		log:        cfg.log,
		observer:   cfg.observer,
		now:        cfg.now,
		ttl:        cfg.ttl,
		gcPeriod:   gcPeriod,
	}
	if cfg.promReg != nil {
		pc := NewPrometheusCollectors(cfg.promNS, cfg.promSub, c.Len)
		pc.MustRegister(cfg.promReg)
		c.observer = pc
	}
	if c.ttl > 0 && c.gcPeriod > 0 {
		go c.gcLoop()
	}
	return c
}

func waitPhase(ctx context.Context, phaseDone chan struct{}) error {
	select {
	case <-phaseDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func waitPreemptedLoad(ctx context.Context, loadDone chan struct{}) error {
	select {
	case <-loadDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func joinErrs(a, b error) error {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return errors.Join(a, b)
	}
}
