package ocache2

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultCloseWorkers = 128
	defaultCloseTimeout = 10 * time.Second
	closeWorkerGrowth   = 50 * time.Millisecond
)

// Close initiates cache shutdown once and waits until all active operations and
// detached entry closes drain or ctx expires. If ctx has no deadline, a
// 10-second fallback bounds the wait. ErrIncomplete describes only this call's
// wait; cleanup continues in the background. Calling runtime.Goexit inside a
// value's Close or TryClose method is unsupported.
func (c *Cache[K, A, V]) Close(ctx context.Context) error {
	ctx = normalizeCtx(ctx)
	var timerC <-chan time.Time
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && ctx.Err() == nil {
		timer := time.NewTimer(defaultCloseTimeout)
		defer timer.Stop()
		timerC = timer.C
	}

	var (
		first          bool
		immediateDrain bool
		batch          map[K]*entry[V]
	)
	c.mu.Lock()
	if c.ready != nil {
		first = true
		batch = c.ready
		c.ready = nil
		close(c.stop)
		c.work.Add(len(batch))
		immediateDrain = len(batch) == 0 && len(c.locks) == 0 && !c.hasTicker
	}
	c.mu.Unlock()

	if first {
		if immediateDrain {
			c.cancel()
			close(c.drained)
		} else {
			go c.runShutdownCoordinator(batch)
		}
	}

	select {
	case <-c.drained:
		return c.closeErr
	default:
	}

	var cause error
	select {
	case <-c.drained:
		return c.closeErr
	case <-ctx.Done():
		cause = ctx.Err()
	case <-timerC:
		cause = context.DeadlineExceeded
	}

	select {
	case <-c.drained:
		return c.closeErr
	default:
		return errors.Join(ErrIncomplete, cause)
	}
}

func (c *Cache[K, A, V]) runShutdownCoordinator(batch map[K]*entry[V]) {
	c.cancel()
	if len(batch) > 0 {
		c.dispatchDetachedCloses(batch)
	}
	c.work.Wait()

	c.mu.Lock()
	errs := c.closeErrors
	c.closeErrors = nil
	c.mu.Unlock()

	c.closeErr = errors.Join(errs...)
	close(c.drained)
}

func (c *Cache[K, A, V]) dispatchDetachedCloses(batch map[K]*entry[V]) {
	items := make([]V, 0, len(batch))
	for _, e := range batch {
		items = append(items, e.value)
	}
	clear(batch)

	n := len(items)
	var (
		nextIdx     atomic.Int64
		claimedOnce sync.Once
		zero        V
	)
	allClaimed := make(chan struct{})
	progress := make(chan struct{}, 1)

	spawnWorker := func() {
		go func() {
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= n {
					claimedOnce.Do(func() { close(allClaimed) })
					return
				}
				if idx == n-1 {
					claimedOnce.Do(func() { close(allClaimed) })
				}
				v := items[idx]
				items[idx] = zero
				c.closeDetachedValue(v)
				select {
				case progress <- struct{}{}:
				default:
				}
			}
		}()
	}

	initial := min(c.closeWorkers, n)
	for range initial {
		spawnWorker()
	}
	if initial >= n || int(nextIdx.Load()) >= n {
		return
	}

	ticker := time.NewTicker(closeWorkerGrowth)
	defer ticker.Stop()

	hadProgress := false
	for int(nextIdx.Load()) < n {
		select {
		case <-allClaimed:
			return
		case <-progress:
			hadProgress = true
		case <-ticker.C:
			if !hadProgress && int(nextIdx.Load()) < n {
				spawnWorker()
			}
			hadProgress = false
		}
	}
}

func (c *Cache[K, A, V]) closeDetachedValue(v V) {
	defer c.work.Done()
	if err := closeValue(v); err != nil {
		c.mu.Lock()
		c.closeErrors = append(c.closeErrors, err)
		c.mu.Unlock()
	}
}
