package ocache

import (
	"context"
	"errors"
)

// Exclusive is the per-id exclusive section the cache returned by New offers
// on top of OCache; kept off that interface so other implementations stay
// valid.
//
// A section holds one id: while its fn runs the id has no value and cannot
// load. Get, Remove and the other sections on the id wait and go on when the
// section ends; Pick and Peek see no value; Len counts the id, and Add and
// DoLockedIfNotExists return ErrExists for it. fn gets ctx, cancelled as
// well when the cache closes, and must not call Close, which waits for the
// section up to its close timeout, nor Get, Remove, RemoveSame, WaitClosing
// or a section on the same id: they wait for the section. A loadFunc must
// not open a section on its own id: the section cancels the load and waits
// for it. A nil fn holds the id for no time. The error is fn's, joined with
// the Close error of a value the section closed.
//
// A section whose ctx ends before it takes the id returns the context's
// error and leaves a loaded value alone; a load it cancelled stays
// cancelled. A section returns ErrClosed on a closed cache, once what it
// waits for has ended: its fn does not start, and a value it took is
// closed.
//
// A Get that waits on a load a section cancels loads again after the
// section; without WithCacheOwnedLoad it does so a few times and then
// returns the load's error. A Get that meets a section after joining a
// load loads again after it. A Pick that waits on such a load returns the
// load's error.
type Exclusive interface {
	// Exclusive takes id whatever its state: a load in flight is cancelled
	// and awaited, a loaded value is closed, then fn runs.
	Exclusive(ctx context.Context, id string, fn func(ctx context.Context) error) error
	// ExclusiveIfAbsent is Exclusive that leaves a loaded value alone and
	// returns ErrExists for it. A load in flight is cancelled and awaited.
	ExclusiveIfAbsent(ctx context.Context, id string, fn func(ctx context.Context) error) error
	// ExclusiveIfIdle takes id only when it has no value and no load in
	// flight. It waits for a value that is closing and for another
	// section's fn, returns ErrExists for a value or a load, and cancels
	// nothing.
	ExclusiveIfIdle(ctx context.Context, id string, fn func(ctx context.Context) error) error
}

// sectionMode is what a section does about a load in flight and a loaded
// value.
type sectionMode int

const (
	// sectionTake cancels a load and closes a value.
	sectionTake sectionMode = iota
	// sectionIfAbsent cancels a load and refuses a value.
	sectionIfAbsent
	// sectionIfIdle refuses both.
	sectionIfIdle
)

func (c *oCache) Exclusive(ctx context.Context, id string, fn func(ctx context.Context) error) error {
	return c.section(ctx, id, sectionTake, fn)
}

func (c *oCache) ExclusiveIfAbsent(ctx context.Context, id string, fn func(ctx context.Context) error) error {
	return c.section(ctx, id, sectionIfAbsent, fn)
}

func (c *oCache) ExclusiveIfIdle(ctx context.Context, id string, fn func(ctx context.Context) error) error {
	return c.section(ctx, id, sectionIfIdle, fn)
}

// section holds id, runs fn and releases the id, also when fn panics.
func (c *oCache) section(ctx context.Context, id string, mode sectionMode, fn func(ctx context.Context) error) error {
	e, loaded, err := c.hold(ctx, id, mode)
	if err != nil {
		return err
	}
	defer c.closeAndDelete(e)
	var closeErr error
	if loaded {
		closeErr = e.value.Close()
	}
	if c.ctx.Err() != nil {
		return joinErrs(closeErr, ErrClosed)
	}
	if fn == nil {
		return closeErr
	}
	fnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)()
	return joinErrs(closeErr, fn(fnCtx))
}

// hold returns the entry of id in the closing state, owned by the caller,
// who releases it with closeAndDelete. loaded reports an entry that holds a
// value the caller has to close. A ctx that ended, also during a wait,
// takes nothing.
func (c *oCache) hold(ctx context.Context, id string, mode sectionMode) (e *entry, loaded bool, err error) {
	for {
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return nil, false, err
		}
		if c.closed {
			c.mu.Unlock()
			return nil, false, ErrClosed
		}
		e, ok := c.data[id]
		if !ok {
			e = newHeldEntry(id)
			c.data[id] = e
			c.mu.Unlock()
			return e, false, nil
		}
		switch e.getState() {
		case entryStateLoading:
			if mode == sectionIfIdle {
				c.mu.Unlock()
				return nil, false, ErrExists
			}
			// one section preempts a load; the others wait behind it
			owner := !e.preempted
			e.preempted = true
			c.mu.Unlock()
			e.cancelLoad()
			taken, err := c.awaitPreempted(ctx, e, owner)
			if err != nil {
				return nil, false, err
			}
			if taken {
				return e, false, nil
			}
		case entryStateActive:
			if mode != sectionTake {
				c.mu.Unlock()
				return nil, false, ErrExists
			}
			c.mu.Unlock()
			_, curState, err := e.setClosing(ctx, true)
			if err != nil {
				return nil, false, err
			}
			if curState == entryStateClosing {
				if err := c.confirmTaken(ctx, e); err != nil {
					return nil, false, err
				}
				return e, true, nil
			}
		default:
			c.mu.Unlock()
			if _, err := e.waitClose(ctx, id); err != nil {
				return nil, false, err
			}
		}
	}
}

// confirmTaken gives up a value hold has just taken when ctx ended as the
// wait did or the cache closed meanwhile. The value goes back to active
// under the c.mu hold that reads c.closed, so Close's pass either precedes
// the check or finds the entry active. On a closed cache nothing is left to
// close a restored value: it is closed here.
func (c *oCache) confirmTaken(ctx context.Context, e *entry) error {
	err := ctx.Err()
	c.mu.Lock()
	closed := c.closed
	if err != nil && !closed {
		e.setActive(true)
	}
	c.mu.Unlock()
	if !closed {
		return err
	}
	if err == nil {
		err = ErrClosed
	}
	defer c.closeAndDelete(e)
	return joinErrs(err, e.value.Close())
}

// awaitPreempted waits for a cancelled load to end. taken reports that the
// load failed and left its entry to the caller, the section that preempted
// it. A load that completed anyway keeps its value; a caller that leaves on
// ctx gives the entry up.
func (c *oCache) awaitPreempted(ctx context.Context, e *entry, owner bool) (taken bool, err error) {
	select {
	case <-e.load:
	case <-ctx.Done():
	}
	// a ctx that ended as the load did takes nothing
	err = ctx.Err()
	if !owner {
		return false, err
	}
	c.mu.Lock()
	// a failed load that stays in the cache was left to its preempter
	held := c.data[e.id] == e && e.isHeld()
	if !held {
		// still loading, or loaded: the next section preempts on its own
		e.preempted = false
	}
	closed := c.closed
	c.mu.Unlock()
	switch {
	case !held:
		return false, err
	case err != nil || closed:
		c.closeAndDelete(e)
		if err == nil {
			err = ErrClosed
		}
		return false, err
	}
	return true, nil
}

// joinErrs joins a and b; one of them alone is returned as it is.
func joinErrs(a, b error) error {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return errors.Join(a, b)
}
