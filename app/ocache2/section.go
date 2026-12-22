package ocache2

import (
	"context"
	"time"
)

type sectionAcquire[V any] struct {
	ticket   *keyTicket[V]
	value    V
	hasValue bool
}

// Section owns key while fn runs on the caller's goroutine. A successful
// non-zero result is published atomically as the key is released; a zero result
// leaves the key empty. Once admitted to run fn, Section still commits a
// non-zero successful result if ctx is cancelled while fn runs (unless the
// cache seals). If fn returns a non-nil error, the caller retains ownership of
// any returned value. Conditional modes return an existing value with ran=false.
// Under Exclusive, if closing an existing resident value fails, fn is skipped
// and Section returns (zero, false, closeErr). A nil fn is permitted only with
// Exclusive and performs removal. Because Exclusive removes an existing value
// from the cache before calling Close, that Close must not wait for background
// work that can Get or Section the same key with a context Close does not
// cancel.
func (c *Cache[K, A, V]) Section(
	ctx context.Context,
	key K,
	mode Mode,
	fn func(context.Context) (V, error),
) (value V, ran bool, err error) {
	if mode > Exclusive {
		return value, false, errUnknownMode
	}
	if fn == nil && mode != Exclusive {
		return value, false, errNilSectionFn
	}
	ctx = normalizeCtx(ctx)

	var acq sectionAcquire[V]
	if mode == TryIfIdle {
		acq, err = c.acquireTrySection(ctx, key)
	} else {
		acq, err = c.acquireSection(ctx, key, mode)
	}
	if err != nil {
		return value, false, err
	}
	if acq.hasValue {
		return acq.value, false, nil
	}
	if fn == nil {
		c.releaseTicket(key, acq.ticket)
		return value, false, nil
	}
	return c.runSectionFn(ctx, key, acq.ticket, fn)
}

// RemoveSame passively acquires key and closes the cached entry only if its
// value is the exact same non-nil pointer instance as want. RemoveSame does not
// wait for an in-flight load or section callback that may later publish want.
// It never leaves want resident afterwards when want was already resident
// before the call (obtained from Get, Pick, Peek, Snapshot, or a completed
// Section), or when want was built by a loader of key and the caller waited
// with Pick(ctx, key) first. Callers holding a value built inside a Section
// callback must not call RemoveSame for it until Section returns.
func (c *Cache[K, A, V]) RemoveSame(ctx context.Context, key K, want V) (err error) {
	ctx = normalizeCtx(ctx)
	t, skipped, err := c.lockKeyHead(ctx, key, false, func(e *entry[V], head *keyTicket[V]) bool {
		if e != nil && samePointer(e.value, want) {
			return false
		}
		if head != nil && head.claiming != nil && samePointer(head.claiming.value, want) {
			return false
		}
		return true
	})
	if err != nil || skipped {
		return err
	}

	// c.mu is held here and t is at the head of c.locks[key].
	e := c.ready[key]
	if e == nil || !samePointer(e.value, want) {
		c.locks.leave(key, t)
		c.work.Done()
		c.mu.Unlock()
		return nil
	}
	t.claiming = e
	delete(c.ready, key)
	oldVal := e.value
	c.mu.Unlock()

	return c.closeWithTicket(key, t, oldVal, false)
}

func (c *Cache[K, A, V]) acquireTrySection(
	ctx context.Context,
	key K,
) (acq sectionAcquire[V], err error) {
	callerDone := ctx.Done()
	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return acq, ErrClosed
	}
	if isCanceled(callerDone) {
		c.mu.Unlock()
		return acq, ctx.Err()
	}
	if e := c.ready[key]; e != nil {
		v := e.value
		c.mu.Unlock()
		return sectionAcquire[V]{value: v, hasValue: true}, nil
	}
	t := c.locks.try(key)
	if t == nil {
		c.mu.Unlock()
		return acq, ErrBusy
	}
	c.work.Add(1)
	c.mu.Unlock()
	return sectionAcquire[V]{ticket: t}, nil
}

func (c *Cache[K, A, V]) acquireSection(
	ctx context.Context,
	key K,
	mode Mode,
) (acq sectionAcquire[V], err error) {
	var fastVal V
	t, skipped, err := c.lockKeyHead(ctx, key, mode == Exclusive || mode == IfAbsent, func(e *entry[V], head *keyTicket[V]) bool {
		if head != nil || mode == Exclusive || e == nil {
			return false
		}
		fastVal = e.value
		return true
	})
	if err != nil {
		return acq, err
	}
	if skipped {
		return sectionAcquire[V]{value: fastVal, hasValue: true}, nil
	}

	// c.mu is held here and t is at the head of c.locks[key].
	if e := c.ready[key]; e != nil {
		if mode != Exclusive {
			v := e.value
			c.locks.leave(key, t)
			c.work.Done()
			c.mu.Unlock()
			return sectionAcquire[V]{value: v, hasValue: true}, nil
		}
		t.claiming = e
		delete(c.ready, key)
		oldVal := e.value
		c.mu.Unlock()

		if closeErr := c.closeWithTicket(key, t, oldVal, true); closeErr != nil {
			return acq, closeErr
		}
		return sectionAcquire[V]{ticket: t}, nil
	}
	c.mu.Unlock()
	return sectionAcquire[V]{ticket: t}, nil
}

// lockKeyHead reserves a ticket on key and waits until it reaches the queue
// head, returning with c.mu held when err == nil and skipped is false.
func (c *Cache[K, A, V]) lockKeyHead(
	ctx context.Context,
	key K,
	revokeLoad bool,
	fastSkip func(*entry[V], *keyTicket[V]) bool,
) (t *keyTicket[V], skipped bool, err error) {
	callerDone := ctx.Done()
	tag := reentrantTagFrom(ctx)

	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return nil, false, ErrClosed
	}
	head := c.locks.front(key)
	if head != nil && c.isReentrant(tag, head.done) {
		c.mu.Unlock()
		return nil, false, ErrReentrant
	}
	if isCanceled(callerDone) {
		c.mu.Unlock()
		return nil, false, ctx.Err()
	}
	if fastSkip(c.ready[key], head) {
		c.mu.Unlock()
		return nil, true, nil
	}

	t, pred := c.locks.reserve(key)
	c.work.Add(1)
	if pred != nil {
		predDone := pred.done
		var revokeCancel context.CancelFunc
		if revokeLoad {
			if f := c.locks.revoke(key); f != nil {
				revokeCancel = f.cancel
			}
		}
		c.mu.Unlock()
		if revokeCancel != nil {
			revokeCancel()
		}
		ok, closed := c.waitTicketHead(key, t, predDone, callerDone)
		if !ok {
			if closed {
				return nil, false, ErrClosed
			}
			return nil, false, ctx.Err()
		}
	}
	return t, false, nil
}

// waitTicketHead blocks until t is head of its queue and returns with c.mu held
// when ok is true. On seal or cancellation it unlinks t and returns unlocked.
func (c *Cache[K, A, V]) waitTicketHead(
	key K,
	t *keyTicket[V],
	predDone <-chan struct{},
	callerDone <-chan struct{},
) (ok, closed bool) {
	for {
		select {
		case <-predDone:
		case <-callerDone:
		case <-c.stop:
		}
		c.mu.Lock()
		if c.ready == nil {
			c.locks.leave(key, t)
			c.work.Done()
			c.mu.Unlock()
			return false, true
		}
		if isCanceled(callerDone) {
			c.locks.leave(key, t)
			c.work.Done()
			c.mu.Unlock()
			return false, false
		}
		if c.locks.front(key) == t {
			return true, false
		}
		predDone = c.locks.predecessorDone(key, t)
		c.mu.Unlock()
	}
}

func (c *Cache[K, A, V]) runSectionFn(
	ctx context.Context,
	key K,
	t *keyTicket[V],
	fn func(context.Context) (V, error),
) (value V, ran bool, err error) {
	released := false
	defer func() {
		if !released {
			c.releaseTicket(key, t)
		}
	}()

	callerDone := ctx.Done()
	taggedCtx := c.withReentrantTicket(ctx, t.done)
	fnCtx, cancel := context.WithCancel(taggedCtx)
	defer cancel()
	stop := context.AfterFunc(c.root, func() {
		defer func() {
			_ = recover()
		}()
		cancel()
	})
	defer stop()

	// Callback admission linearization point under mu.
	c.mu.Lock()
	if c.ready == nil {
		released = true
		c.locks.leave(key, t)
		c.work.Done()
		c.mu.Unlock()
		return value, false, ErrClosed
	}
	if isCanceled(callerDone) {
		released = true
		c.locks.leave(key, t)
		c.work.Done()
		c.mu.Unlock()
		return value, false, ctx.Err()
	}
	c.mu.Unlock()

	ran = true
	res, fnErr := fn(fnCtx)

	if fnErr != nil {
		released = true
		c.releaseTicket(key, t)
		return value, true, fnErr
	}

	publish, valErr := classifySectionValue(res, c.vIsIface)
	if valErr != nil {
		released = true
		c.releaseTicket(key, t)
		return value, true, valErr
	}
	if !publish {
		released = true
		c.releaseTicket(key, t)
		return value, true, nil
	}

	c.mu.Lock()
	if c.ready != nil {
		c.ready[key] = &entry[V]{used: time.Now(), value: res}
		released = true
		c.locks.leave(key, t)
		c.work.Done()
		c.mu.Unlock()
		return res, true, nil
	}
	// Cache sealed while fn ran: keep t until res is closed outside mu.
	released = true
	c.mu.Unlock()

	closeErr := c.closeWithTicket(key, t, res, false)
	return value, true, joinErrors(ErrClosed, closeErr)
}
