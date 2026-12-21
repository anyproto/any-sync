package keycache

import "context"

type sectionEnter[K comparable, V any, A any] struct {
	slot     *slot[K, V, A]
	closeErr error
	entered  bool
}

// Section runs fn exclusively for key while no value is active and no load can start.
// Mode controls how Section handles existing active, loading, draining, closing, or held slots.
// A nil fn performs only the requested state check or eviction without holding the key.
func (c *Cache[K, V, A]) Section(ctx context.Context, key K, mode SectionMode, fn func(ctx context.Context) error) error {
	res, err := c.enterSection(ctx, key, mode, fn != nil)
	if err != nil {
		return joinErrs(res.closeErr, err)
	}
	if !res.entered {
		return res.closeErr
	}
	defer c.leaveSection(res.slot)

	fnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.baseCtx, cancel)
	defer stop()
	if c.baseCtx.Err() != nil {
		cancel()
	}

	return joinErrs(res.closeErr, fn(fnCtx))
}

func (c *Cache[K, V, A]) enterSection(
	ctx context.Context,
	key K,
	mode SectionMode,
	hasFn bool,
) (res sectionEnter[K, V, A], err error) {
	var (
		tracked    *slot[K, V, A]
		hasPreempt bool
	)
	releaseTrackedLocked := func() {
		if !hasPreempt || tracked == nil {
			hasPreempt = false
			tracked = nil
			return
		}
		if c.slots[key] == tracked {
			if tracked.preempters > 0 {
				tracked.preempters--
			}
			if tracked.state == stateHeld && !tracked.heldTaken && tracked.preempters == 0 {
				delete(c.slots, key)
				tracked.rotatePhase(false)
			} else if tracked.state == stateDraining && tracked.preempters == 0 && tracked.evicters == 0 && !c.closed {
				tracked.state = stateActive
				tracked.closeDrain()
				tracked.rotatePhase(false)
			}
		}
		hasPreempt = false
		tracked = nil
	}

	for {
		c.mu.Lock()
		if cErr := ctx.Err(); cErr != nil {
			releaseTrackedLocked()
			c.mu.Unlock()
			return res, cErr
		}
		if c.closed {
			releaseTrackedLocked()
			c.mu.Unlock()
			return res, ErrClosed
		}

		s, ok := c.slots[key]
		if !ok {
			releaseTrackedLocked()
			if !hasFn {
				c.mu.Unlock()
				return res, nil
			}
			s = &slot[K, V, A]{
				cache:      c,
				key:        key,
				phaseDone:  make(chan struct{}),
				preempters: 1,
				state:      stateHeld,
				heldTaken:  true,
			}
			c.slots[key] = s
			c.mu.Unlock()
			return sectionEnter[K, V, A]{slot: s, entered: true}, nil
		}

		if tracked != nil && tracked != s {
			releaseTrackedLocked()
		}

		switch s.state {
		case stateLoading:
			if mode.OnLoading == SectionAbortIfLoading {
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, ErrExists
			}
			if !hasPreempt {
				s.preempters++
				tracked = s
				hasPreempt = true
			}
			cancelLoad := s.cancelLoad
			loadDone := s.loadDone
			c.mu.Unlock()
			if cancelLoad != nil {
				cancelLoad()
			}
			if err := waitPreemptedLoad(ctx, loadDone); err != nil {
				c.mu.Lock()
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, err
			}
			continue

		case stateActive:
			if mode.OnActive == SectionAbortIfActive {
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, ErrExists
			}
			if s.pins > 0 && mode.OnBusy == SectionFail {
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, ErrExists
			}
			if !hasPreempt {
				s.preempters++
				tracked = s
				hasPreempt = true
			}
			if s.pins == 0 {
				return c.closeActiveForSectionLocked(ctx, s, hasFn)
			}
			s.state = stateDraining
			s.drainDone = make(chan struct{})
			s.rotatePhase(true)
			drainDone := s.drainDone
			c.mu.Unlock()
			select {
			case <-drainDone:
				continue
			case <-ctx.Done():
				c.mu.Lock()
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, ctx.Err()
			}

		case stateDraining:
			if mode.OnBusy == SectionFail {
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, ErrExists
			}
			if mode.OnActive == SectionCloseActive {
				if !hasPreempt {
					s.preempters++
					tracked = s
					hasPreempt = true
				}
				if s.pins == 0 {
					return c.closeActiveForSectionLocked(ctx, s, hasFn)
				}
				drainDone := s.drainDone
				c.mu.Unlock()
				select {
				case <-drainDone:
					continue
				case <-ctx.Done():
					c.mu.Lock()
					releaseTrackedLocked()
					c.mu.Unlock()
					return res, ctx.Err()
				}
			}
			if hasPreempt {
				releaseTrackedLocked()
				c.mu.Unlock()
				continue
			}
			phaseDone := s.phaseDone
			c.mu.Unlock()
			if err := waitPhase(ctx, phaseDone); err != nil {
				c.mu.Lock()
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, err
			}
			continue

		case stateTryingClose:
			if mode.OnBusy == SectionFail {
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, ErrExists
			}
			phaseDone := s.phaseDone
			c.mu.Unlock()
			if err := waitPhase(ctx, phaseDone); err != nil {
				c.mu.Lock()
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, err
			}
			continue

		case stateHeld:
			if !s.heldTaken && (mode.OnBusy != SectionFail || hasPreempt) {
				if !hasPreempt {
					s.preempters++
					tracked = s
					hasPreempt = true
				}
				if !hasFn {
					releaseTrackedLocked()
					c.mu.Unlock()
					return res, nil
				}
				s.heldTaken = true
				c.mu.Unlock()
				return sectionEnter[K, V, A]{slot: s, entered: true}, nil
			}
			if mode.OnBusy == SectionFail {
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, ErrExists
			}
			phaseDone := s.phaseDone
			c.mu.Unlock()
			if err := waitPhase(ctx, phaseDone); err != nil {
				c.mu.Lock()
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, err
			}
			continue

		default: // stateClosing
			if mode.OnBusy == SectionFail {
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, ErrExists
			}
			phaseDone := s.phaseDone
			c.mu.Unlock()
			if err := waitPhase(ctx, phaseDone); err != nil {
				c.mu.Lock()
				releaseTrackedLocked()
				c.mu.Unlock()
				return res, err
			}
			continue
		}
	}
}

// closeActiveForSectionLocked transitions s from Active/Draining (pins == 0) to
// Closing, closes s.val outside c.mu, and either enters stateHeld or cleans up.
// Caller must hold c.mu and already own +1 in s.preempters.
func (c *Cache[K, V, A]) closeActiveForSectionLocked(
	ctx context.Context,
	s *slot[K, V, A],
	hasFn bool,
) (res sectionEnter[K, V, A], err error) {
	s.state = stateClosing
	if s.phaseDone == nil {
		s.phaseDone = make(chan struct{})
	}
	val := s.val
	c.mu.Unlock()

	finished := false
	defer func() {
		if !finished {
			c.mu.Lock()
			if c.slots[s.key] == s && s.preempters > 0 {
				s.preempters--
			}
			c.finalizeClosedSlotLocked(s)
			c.mu.Unlock()
		}
	}()

	closeErr := closeValue(val)
	finished = true

	c.mu.Lock()
	if c.closed {
		if c.slots[s.key] == s && s.preempters > 0 {
			s.preempters--
		}
		c.finalizeClosedSlotLocked(s)
		c.mu.Unlock()
		return sectionEnter[K, V, A]{closeErr: closeErr}, ErrClosed
	}
	if !hasFn {
		if c.slots[s.key] == s && s.preempters > 0 {
			s.preempters--
		}
		c.finalizeClosedSlotLocked(s)
		c.mu.Unlock()
		return sectionEnter[K, V, A]{closeErr: closeErr}, nil
	}
	if cErr := ctx.Err(); cErr != nil {
		if c.slots[s.key] == s && s.preempters > 0 {
			s.preempters--
		}
		c.finalizeClosedSlotLocked(s)
		c.mu.Unlock()
		return sectionEnter[K, V, A]{closeErr: closeErr}, cErr
	}
	s.state = stateHeld
	s.heldTaken = true
	c.mu.Unlock()
	return sectionEnter[K, V, A]{slot: s, closeErr: closeErr, entered: true}, nil
}

func (c *Cache[K, V, A]) leaveSection(s *slot[K, V, A]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.slots[s.key] != s {
		s.rotatePhase(false)
		return
	}
	if s.preempters > 0 {
		s.preempters--
	}
	if !c.closed && s.preempters > 0 {
		s.heldTaken = false
		s.rotatePhase(true)
		return
	}
	delete(c.slots, s.key)
	s.rotatePhase(false)
}
