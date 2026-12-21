package ocache2

import (
	"context"
	"errors"
	"time"
)

type sectionAcquire[V any] struct {
	ticket   *ticket[flight[V]]
	value    V
	hasValue bool
}

type ticketWaitReq[K comparable, V any] struct {
	predDone   <-chan struct{}
	callerDone <-chan struct{}
	ticket     *ticket[flight[V]]
	key        K
}

// Section owns key while fn runs on the caller's goroutine. A successful
// non-zero result is published atomically as the key is released; a zero result
// leaves the key empty. Conditional modes return an existing value with
// ran=false. A nil fn is permitted only with Exclusive and performs removal.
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
	callerDone := ctx.Done()

	var acq sectionAcquire[V]
	if mode == TryIfIdle {
		acq, err = c.acquireTrySection(ctx, key, callerDone)
	} else {
		acq, err = c.acquireSection(ctx, key, mode, callerDone)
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
// value is the exact same non-nil pointer instance as want.
func (c *Cache[K, A, V]) RemoveSame(ctx context.Context, key K, want V) error {
	ctx = normalizeCtx(ctx)
	callerDone := ctx.Done()
	reentrantDone := c.reentrantTicket(ctx)

	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return ErrClosed
	}
	if head := c.locks.front(key); head != nil && reentrantDone != nil && head.done == reentrantDone {
		c.mu.Unlock()
		return ErrReentrant
	}
	if isCanceled(callerDone) {
		c.mu.Unlock()
		return ctx.Err()
	}
	if c.locks.front(key) == nil {
		e := c.ready[key]
		if e == nil || !samePointer(e.value, want) {
			c.mu.Unlock()
			return nil
		}
	}
	t, pred := c.locks.reserve(key)
	c.work.Add(1)
	if pred != nil {
		predDone := pred.done
		c.mu.Unlock()
		ok, closed := c.waitTicketHead(ticketWaitReq[K, V]{
			predDone:   predDone,
			callerDone: callerDone,
			ticket:     t,
			key:        key,
		})
		if !ok {
			if closed {
				return ErrClosed
			}
			return ctx.Err()
		}
	}

	// c.mu is held here and t is at the head of c.locks[key].
	e := c.ready[key]
	if e == nil || !samePointer(e.value, want) {
		c.locks.leave(key, t)
		c.work.Done()
		c.mu.Unlock()
		return nil
	}
	delete(c.ready, key)
	oldVal := e.value
	c.mu.Unlock()

	var (
		closeErr error
		released bool
	)
	defer func() {
		if !released {
			c.releaseTicketWithErr(key, t, closeErr)
		}
	}()
	closeErr = closeValue(oldVal)
	released = true
	c.releaseTicketWithErr(key, t, closeErr)
	return closeErr
}

func (c *Cache[K, A, V]) acquireTrySection(
	ctx context.Context,
	key K,
	callerDone <-chan struct{},
) (acq sectionAcquire[V], err error) {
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
	callerDone <-chan struct{},
) (acq sectionAcquire[V], err error) {
	reentrantDone := c.reentrantTicket(ctx)

	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return acq, ErrClosed
	}
	if head := c.locks.front(key); head != nil && reentrantDone != nil && head.done == reentrantDone {
		c.mu.Unlock()
		return acq, ErrReentrant
	}
	if isCanceled(callerDone) {
		c.mu.Unlock()
		return acq, ctx.Err()
	}
	if c.locks.front(key) == nil && mode != Exclusive {
		if e := c.ready[key]; e != nil {
			v := e.value
			c.mu.Unlock()
			return sectionAcquire[V]{value: v, hasValue: true}, nil
		}
	}

	t, pred := c.locks.reserve(key)
	c.work.Add(1)
	if pred != nil {
		predDone := pred.done
		var revokeCancel context.CancelFunc
		if mode == Exclusive || mode == IfAbsent {
			if f := c.locks.revoke(key); f != nil {
				revokeCancel = f.cancel
			}
		}
		c.mu.Unlock()
		if revokeCancel != nil {
			revokeCancel()
		}
		ok, closed := c.waitTicketHead(ticketWaitReq[K, V]{
			predDone:   predDone,
			callerDone: callerDone,
			ticket:     t,
			key:        key,
		})
		if !ok {
			if closed {
				return acq, ErrClosed
			}
			return acq, ctx.Err()
		}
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
		delete(c.ready, key)
		oldVal := e.value
		c.mu.Unlock()

		var (
			closeErr   error
			keepTicket bool
		)
		defer func() {
			if !keepTicket {
				c.releaseTicketWithErr(key, t, closeErr)
			}
		}()
		closeErr = closeValue(oldVal)
		if closeErr != nil {
			return acq, closeErr
		}
		keepTicket = true
		return sectionAcquire[V]{ticket: t}, nil
	}
	c.mu.Unlock()
	return sectionAcquire[V]{ticket: t}, nil
}

// waitTicketHead blocks until req.ticket is head of its queue and returns with
// c.mu held when ok is true. On seal or cancellation it unlinks req.ticket and
// returns with c.mu unlocked.
func (c *Cache[K, A, V]) waitTicketHead(req ticketWaitReq[K, V]) (ok, closed bool) {
	predDone := req.predDone
	for {
		select {
		case <-predDone:
		case <-req.callerDone:
		case <-c.stop:
		}
		c.mu.Lock()
		if c.ready == nil {
			c.locks.leave(req.key, req.ticket)
			c.work.Done()
			c.mu.Unlock()
			return false, true
		}
		if isCanceled(req.callerDone) {
			c.locks.leave(req.key, req.ticket)
			c.work.Done()
			c.mu.Unlock()
			return false, false
		}
		if c.locks.front(req.key) == req.ticket {
			return true, false
		}
		predDone = c.locks.predecessorDone(req.key, req.ticket)
		c.mu.Unlock()
	}
}

func (c *Cache[K, A, V]) runSectionFn(
	ctx context.Context,
	key K,
	t *ticket[flight[V]],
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
	stop := context.AfterFunc(c.root, cancel)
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
	stop()
	cancel()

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

	ent := &entry[V]{used: time.Now(), value: res}
	c.mu.Lock()
	if c.ready != nil {
		c.ready[key] = ent
		released = true
		c.locks.leave(key, t)
		c.work.Done()
		c.mu.Unlock()
		return res, true, nil
	}
	// Cache sealed while fn ran: keep t until res is closed outside mu.
	c.mu.Unlock()

	closeErr := closeValue(res)
	released = true
	c.releaseTicketWithErr(key, t, closeErr)
	return value, true, errors.Join(ErrClosed, closeErr)
}
