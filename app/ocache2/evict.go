package ocache2

import (
	"errors"
	"time"
)

type gcCandidate[K comparable, V any] struct {
	entry *entry[V]
	key   K
}

// TryRemove claims an available, unreserved entry without waiting and runs its
// TryClose (or Close) synchronously on the caller's goroutine. A busy key
// returns (false, nil); an absent key returns (false, ErrMissing).
func (c *Cache[K, A, V]) TryRemove(key K) (removed bool, err error) {
	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return false, ErrClosed
	}
	if c.locks.front(key) != nil {
		c.mu.Unlock()
		return false, nil
	}
	ent := c.ready[key]
	if ent == nil {
		c.mu.Unlock()
		return false, ErrMissing
	}
	t := c.locks.try(key)
	delete(c.ready, key)
	c.work.Add(1)
	c.mu.Unlock()

	return c.finishClaim(key, ent, t, false)
}

func (c *Cache[K, A, V]) runGC() {
	defer c.work.Done()
	ticker := time.NewTicker(c.gcPeriod)
	defer ticker.Stop()

	var cand []gcCandidate[K, V]
	for {
		select {
		case <-c.stop:
			return
		case now := <-ticker.C:
			cand = c.sweepIdle(now, cand)
		}
	}
}

func (c *Cache[K, A, V]) sweepIdle(now time.Time, cand []gcCandidate[K, V]) []gcCandidate[K, V] {
	cand = cand[:0]
	c.mu.Lock()
	if c.ready == nil {
		c.mu.Unlock()
		return cand
	}
	for k, e := range c.ready {
		if now.Sub(e.used) >= c.ttl && c.locks.front(k) == nil {
			cand = append(cand, gcCandidate[K, V]{key: k, entry: e})
		}
	}
	c.mu.Unlock()

	for _, item := range cand {
		select {
		case <-c.stop:
			clear(cand)
			return cand[:0]
		default:
		}
		c.mu.Lock()
		if c.ready == nil {
			c.mu.Unlock()
			clear(cand)
			return cand[:0]
		}
		e := c.ready[item.key]
		if e == nil || e != item.entry || c.locks.front(item.key) != nil || time.Since(e.used) < c.ttl {
			c.mu.Unlock()
			continue
		}
		t := c.locks.try(item.key)
		delete(c.ready, item.key)
		c.work.Add(1)
		c.mu.Unlock()

		_, _ = c.finishClaim(item.key, e, t, true)
	}
	clear(cand)
	return cand[:0]
}

func (c *Cache[K, A, V]) finishClaim(
	key K,
	ent *entry[V],
	t *ticket[flight[V]],
	isGC bool,
) (removed bool, err error) {
	var (
		finalErr error
		released bool
	)
	defer func() {
		if !released {
			c.releaseTicketWithErr(key, t, finalErr)
		}
	}()

	tc, isTry := any(ent.value).(TryCloser)
	if !isTry {
		finalErr = closeValue(ent.value)
		released = true
		c.releaseTicketWithErr(key, t, finalErr)
		if isGC {
			c.countGC(1)
		}
		return true, finalErr
	}

	res := callTryClose(tc, c.ttl)
	if res.panicked || res.closed {
		finalErr = res.err
		released = true
		c.releaseTicketWithErr(key, t, finalErr)
		if isGC {
			c.countGC(1)
		}
		return true, finalErr
	}

	// Vetoed: restore with original timestamp while open, or escalate to forced Close if sealed.
	c.mu.Lock()
	if c.ready != nil {
		c.ready[key] = ent
		released = true
		c.locks.leave(key, t)
		c.work.Done()
		c.mu.Unlock()
		return false, res.err
	}
	c.mu.Unlock()

	closeErr := closeValue(ent.value)
	finalErr = errors.Join(res.err, closeErr)
	released = true
	c.releaseTicketWithErr(key, t, finalErr)
	return true, finalErr
}
