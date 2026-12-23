package ocache2

import "time"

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
	t.claiming = ent
	delete(c.ready, key)
	c.work.Add(1)
	c.mu.Unlock()

	removed, _, err = c.finishClaim(key, ent, t, false)
	return removed, err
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

func (c *Cache[K, A, V]) sweepIdle(now time.Time, cand []gcCandidate[K, V]) (out []gcCandidate[K, V]) {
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
		t.claiming = e
		delete(c.ready, item.key)
		c.work.Add(1)
		c.mu.Unlock()

		if _, open, err := c.finishClaim(item.key, e, t, true); open && err != nil {
			go c.warnClose("gc close error", item.key, err)
		}
	}
	clear(cand)
	return cand[:0]
}

func (c *Cache[K, A, V]) finishClaim(
	key K,
	ent *entry[V],
	t *keyTicket[V],
	isGC bool,
) (removed, open bool, err error) {
	var (
		finalErr error
		released bool
	)
	defer func() {
		if !released {
			c.releaseTicketWithErr(key, t, finalErr)
		}
	}()

	var res tryCloseResult
	if tc, isTry := any(ent.value).(TryCloser); isTry {
		res = callTryClose(tc, c.ttl)
	} else {
		res = tryCloseResult{closed: true, err: closeValue(ent.value)}
	}
	if !res.closed && !res.panicked {
		// Vetoed: restore with original timestamp while open, or escalate to forced Close if sealed.
		c.mu.Lock()
		if c.ready != nil {
			c.ready[key] = ent
			released = true
			c.locks.leave(key, t)
			c.work.Done()
			c.mu.Unlock()
			return false, true, res.err
		}
		c.mu.Unlock()
		res.err = joinErrors(res.err, closeValue(ent.value))
	}

	finalErr = res.err
	released = true
	open = c.releaseTicketWithErr(key, t, finalErr)
	if isGC && (res.closed || res.panicked) {
		c.countGC(1)
	}
	return true, open, finalErr
}
