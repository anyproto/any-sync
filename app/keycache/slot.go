package keycache

import (
	"context"
	"io"
	"sync/atomic"
	"time"
)

type slotState uint8

const (
	stateLoading slotState = iota
	stateActive
	stateDraining
	stateTryingClose
	stateClosing
	stateHeld
)

type leaseSlot interface {
	release()
	evict(ctx context.Context) (bool, error)
}

// Lease pins a cached value so TTL eviction, Evict, Section, and Close wait
// until Release is called before closing the value.
type Lease[V any] struct {
	slot     leaseSlot
	val      V
	released atomic.Bool
}

// Value returns the leased cached value, or the zero value for a nil Lease.
func (l *Lease[V]) Value() V {
	if l == nil {
		var zero V
		return zero
	}
	return l.val
}

// Release unpins the cached value. Calling Release more than once or on a nil
// or zero-value Lease is a safe no-op.
func (l *Lease[V]) Release() {
	if l == nil || l.slot == nil {
		return
	}
	if l.released.CompareAndSwap(false, true) {
		l.slot.release()
	}
}

// Evict releases this lease and evicts its exact cached slot instance without
// affecting any newer value installed later under the same key.
func (l *Lease[V]) Evict(ctx context.Context) (bool, error) {
	if l == nil || l.slot == nil {
		return false, ErrNotExists
	}
	if l.released.CompareAndSwap(false, true) {
		l.slot.release()
	}
	return l.slot.evict(ctx)
}

// slot holds all per-key lifecycle state guarded exclusively by cache.mu.
type slot[K comparable, V any, A any] struct {
	cache       *Cache[K, V, A]
	cancelLoad  context.CancelFunc
	loadDone    chan struct{}
	drainDone   chan struct{}
	phaseDone   chan struct{}
	loadErr     error
	lastUsed    time.Time
	val         V
	key         K
	pins        int32
	loadWaiters int32
	preempters  int32
	evicters    int32
	state       slotState
	loadAborted bool
	loadHasArg  bool
	heldTaken   bool
	forfeited   bool
}

func (s *slot[K, V, A]) release() {
	s.cache.releaseLease(s)
}

func (s *slot[K, V, A]) evict(ctx context.Context) (bool, error) {
	return s.cache.evictSlot(ctx, s)
}

// rotatePhase closes the current phaseDone channel and installs a fresh open
// channel when keepOpen is true. Must be called with s.cache.mu held.
func (s *slot[K, V, A]) rotatePhase(keepOpen bool) {
	if s.phaseDone != nil {
		close(s.phaseDone)
		s.phaseDone = nil
	}
	if keepOpen {
		s.phaseDone = make(chan struct{})
	}
}

// closeDrain closes drainDone if open. Must be called with s.cache.mu held.
func (s *slot[K, V, A]) closeDrain() {
	if s.drainDone != nil {
		close(s.drainDone)
		s.drainDone = nil
	}
}

func closeValue[V any](v V) error {
	if closer, ok := any(v).(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

func tryCloseValue[V any](v V, ttl time.Duration) (bool, error) {
	if tc, ok := any(v).(TryCloser); ok {
		return tc.TryClose(ttl)
	}
	return true, closeValue(v)
}
