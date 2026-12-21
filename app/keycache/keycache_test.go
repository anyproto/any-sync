package keycache

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type probeObj struct {
	id         string
	closeErr   error
	tryCloseFn func(ttl time.Duration) (bool, error)
	closeFn    func() error
	closes     atomic.Int32
	pinned     atomic.Int32
	closedPin  atomic.Bool
}

func (p *probeObj) Close() error {
	if p.pinned.Load() > 0 {
		p.closedPin.Store(true)
	}
	p.closes.Add(1)
	if p.closeFn != nil {
		return p.closeFn()
	}
	return p.closeErr
}

func (p *probeObj) TryClose(ttl time.Duration) (bool, error) {
	if p.tryCloseFn != nil {
		return p.tryCloseFn(ttl)
	}
	return true, p.Close()
}

func newProbe(id string) *probeObj {
	return &probeObj{id: id}
}

func TestCache_AcquireAndLeasePinSafety(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obj := newProbe("k")
		reloaded := newProbe("k2")
		var loads atomic.Int32
		c := New(func(ctx context.Context, key string) (*probeObj, error) {
			if loads.Add(1) == 1 {
				return obj, nil
			}
			return reloaded, nil
		}, WithTTL(time.Second), WithGCPeriod(0))

		lease1, err := c.Acquire(context.Background(), "k")
		require.NoError(t, err)
		require.Same(t, obj, lease1.Value())
		obj.pinned.Add(1)

		lease2, state := c.TryAcquire("k", false)
		require.Equal(t, PeekHit, state)
		require.Same(t, obj, lease2.Value())
		obj.pinned.Add(1)

		// TryEvict and EvictExpired must skip while pinned.
		evicted, err := c.TryEvict("k")
		require.NoError(t, err)
		assert.False(t, evicted)
		time.Sleep(2 * time.Second)
		assert.Equal(t, 0, c.EvictExpired())
		assert.Zero(t, obj.closes.Load())

		// Evict transitions to Draining and blocks until both leases release.
		evictDone := make(chan error, 1)
		go func() {
			ok, eErr := c.Evict(context.Background(), "k")
			if eErr == nil && !ok {
				eErr = errors.New("expected evicted=true")
			}
			evictDone <- eErr
		}()
		synctest.Wait()
		select {
		case err := <-evictDone:
			require.FailNowf(t, "Evict returned while pinned", "err=%v", err)
		default:
		}
		assert.Zero(t, obj.closes.Load())

		// New Acquire must park behind Draining instead of pinning a draining slot.
		waiterDone := make(chan *Lease[*probeObj], 1)
		go func() {
			l, aErr := c.Acquire(context.Background(), "k")
			assert.NoError(t, aErr)
			waiterDone <- l
		}()
		synctest.Wait()
		assert.Empty(t, waiterDone)

		// Releasing lease1 leaves lease2 pinned: Evict still waits.
		obj.pinned.Add(-1)
		lease1.Release()
		synctest.Wait()
		assert.Empty(t, evictDone)
		assert.Zero(t, obj.closes.Load())

		// Releasing lease2 allows Evict to close obj and wakes waiter to reload.
		obj.pinned.Add(-1)
		lease2.Release()
		require.NoError(t, <-evictDone)
		assert.Equal(t, int32(1), obj.closes.Load())
		assert.False(t, obj.closedPin.Load())

		l3 := <-waiterDone
		require.Same(t, reloaded, l3.Value())
		assert.Equal(t, int32(2), loads.Load())
		l3.Release()

		require.NoError(t, c.Close(context.Background()))
		assert.Equal(t, int32(1), reloaded.closes.Load())
	})
}

func TestCache_EvictCancelRevertsDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obj := newProbe("k")
		c := New(func(ctx context.Context, key string) (*probeObj, error) {
			return obj, nil
		})

		lease, err := c.Acquire(context.Background(), "k")
		require.NoError(t, err)

		evCtx, cancelEv := context.WithCancel(context.Background())
		evDone := make(chan error, 1)
		go func() {
			_, eErr := c.Evict(evCtx, "k")
			evDone <- eErr
		}()
		synctest.Wait()

		// Park a second Acquire behind Draining.
		acqDone := make(chan *Lease[*probeObj], 1)
		go func() {
			l, aErr := c.Acquire(context.Background(), "k")
			assert.NoError(t, aErr)
			acqDone <- l
		}()
		synctest.Wait()
		assert.Empty(t, acqDone)

		// Cancel Evict: Draining reverts to Active and wakes the parked Acquire.
		cancelEv()
		require.ErrorIs(t, <-evDone, context.Canceled)

		l2 := <-acqDone
		require.Same(t, obj, l2.Value())
		assert.Zero(t, obj.closes.Load())

		lease.Release()
		l2.Release()
		require.NoError(t, c.Close(context.Background()))
		assert.Equal(t, int32(1), obj.closes.Load())
	})
}

func TestCache_CloseForfeitsLeakedLeaseAndClosesHealthy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		leaked := newProbe("leaked")
		healthy := newProbe("healthy")
		c := New(func(ctx context.Context, key string) (*probeObj, error) {
			if key == "leaked" {
				return leaked, nil
			}
			return healthy, nil
		})

		l, err := c.Acquire(context.Background(), "leaked")
		require.NoError(t, err)
		leaked.pinned.Add(1)

		_, err = c.Get(context.Background(), "healthy")
		require.NoError(t, err)

		closeCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		require.NoError(t, c.Close(closeCtx))
		assert.Equal(t, 50*time.Millisecond, time.Since(start))

		// Healthy key closed immediately; leaked key was NOT closed while pinned!
		assert.Equal(t, int32(1), healthy.closes.Load())
		assert.Zero(t, leaked.closes.Load())
		assert.False(t, leaked.closedPin.Load())

		// When the slow caller finally releases the forfeited lease, it closes leaked cleanly.
		leaked.pinned.Add(-1)
		l.Release()
		assert.Equal(t, int32(1), leaked.closes.Load())
		assert.False(t, leaked.closedPin.Load())
		assert.Equal(t, 0, c.Len())
	})
}

func TestCache_LeaseDoubleReleaseAndInstanceEvict(t *testing.T) {
	var nilLease *Lease[*probeObj]
	require.NotPanics(t, func() { nilLease.Release() })
	ok, err := nilLease.Evict(context.Background())
	assert.False(t, ok)
	require.ErrorIs(t, err, ErrNotExists)

	obj1 := newProbe("v1")
	obj2 := newProbe("v2")
	var seq atomic.Int32
	c := New(func(ctx context.Context, key string) (*probeObj, error) {
		if seq.Add(1) == 1 {
			return obj1, nil
		}
		return obj2, nil
	})

	l1, err := c.Acquire(context.Background(), "k")
	require.NoError(t, err)
	l1Dup, err := c.Acquire(context.Background(), "k")
	require.NoError(t, err)

	// Double release of l1 must not decrement l1Dup's pin.
	l1.Release()
	l1.Release()

	// Evicting via l1Dup releases l1Dup's pin and closes obj1.
	evicted, err := l1Dup.Evict(context.Background())
	require.NoError(t, err)
	assert.True(t, evicted)
	assert.Equal(t, int32(1), obj1.closes.Load())

	// Load obj2 under the same key; calling l1.Evict again must NOT touch obj2!
	l2, err := c.Acquire(context.Background(), "k")
	require.NoError(t, err)
	require.Same(t, obj2, l2.Value())

	evicted, err = l1.Evict(context.Background())
	require.NoError(t, err)
	assert.False(t, evicted)
	assert.Zero(t, obj2.closes.Load())

	l2.Release()
	require.NoError(t, c.Close(context.Background()))
	assert.Equal(t, int32(1), obj2.closes.Load())
}

func TestCache_AcquireWithTypedArg(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errNotFound := errors.New("not found")
		pullStarted := make(chan struct{})
		pullRelease := make(chan struct{})
		var calls atomic.Int32

		c := NewWithArg(func(ctx context.Context, key string, seed *string) (*probeObj, error) {
			calls.Add(1)
			if seed == nil {
				close(pullStarted)
				<-pullRelease
				return nil, errNotFound
			}
			return newProbe(key + ":" + *seed), nil
		})

		// Caller 1 starts a no-arg load (sync pull) that will fail.
		pullDone := make(chan error, 1)
		go func() {
			_, err := c.Acquire(context.Background(), "obj")
			pullDone <- err
		}()
		<-pullStarted

		// Caller 2 joins with a creation payload via AcquireWith.
		seed := "created"
		seedDone := make(chan *Lease[*probeObj], 1)
		go func() {
			l, err := c.AcquireWith(context.Background(), "obj", &seed)
			assert.NoError(t, err)
			seedDone <- l
		}()
		synctest.Wait()

		close(pullRelease)
		require.ErrorIs(t, <-pullDone, errNotFound)

		// Caller 2 retried once with its seed and succeeded!
		l := <-seedDone
		require.Equal(t, "obj:created", l.Value().id)
		assert.Equal(t, int32(2), calls.Load())
		l.Release()

		// A failing AcquireWith started with its own arg must NOT retry.
		errSeed := errors.New("bad seed")
		var seedCalls atomic.Int32
		c2 := NewWithArg(func(ctx context.Context, key string, seed string) (*probeObj, error) {
			seedCalls.Add(1)
			return nil, errSeed
		})
		_, err := c2.AcquireWith(context.Background(), "k", "bad")
		require.ErrorIs(t, err, errSeed)
		assert.Equal(t, int32(1), seedCalls.Load())

		require.NoError(t, c.Close(context.Background()))
		require.NoError(t, c2.Close(context.Background()))
	})
}

func TestCache_CacheOwnedLoadSemantics(t *testing.T) {
	t.Run("caller ctx values stripped and last waiter leaving cancels load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			type ctxKey struct{}
			started := make(chan struct{})
			loadCanceled := make(chan struct{})
			var seenVal any
			c := New(func(loadCtx context.Context, key string) (*probeObj, error) {
				seenVal = loadCtx.Value(ctxKey{})
				close(started)
				<-loadCtx.Done()
				close(loadCanceled)
				return nil, loadCtx.Err()
			})

			ctx1, cancel1 := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "secret"))
			ctx2, cancel2 := context.WithCancel(context.Background())

			done1 := make(chan error, 1)
			go func() {
				_, err := c.Get(ctx1, "k")
				done1 <- err
			}()
			<-started
			assert.Nil(t, seenVal, "cache-owned load must not inherit caller ctx values")

			done2 := make(chan error, 1)
			go func() {
				_, err := c.Get(ctx2, "k")
				done2 <- err
			}()
			synctest.Wait()

			// Pick must not keep load alive after both Get waiters leave.
			pickDone := make(chan error, 1)
			go func() {
				_, err := c.Pick(context.Background(), "k")
				pickDone <- err
			}()
			synctest.Wait()

			// First waiter leaves -> load keeps running for ctx2.
			cancel1()
			require.ErrorIs(t, <-done1, context.Canceled)
			synctest.Wait()
			assert.Empty(t, loadCanceled)

			// Last Get waiter leaves -> load cancels (Pick does not keep it alive).
			cancel2()
			require.ErrorIs(t, <-done2, context.Canceled)
			<-loadCanceled
			require.ErrorIs(t, <-pickDone, context.Canceled)
			require.NoError(t, c.Close(context.Background()))
		})
	})

	t.Run("done caller ctx starts no load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls atomic.Int32
			c := New(func(loadCtx context.Context, key string) (*probeObj, error) {
				calls.Add(1)
				return newProbe(key), nil
			})
			dctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, err := c.Acquire(dctx, "k")
			require.ErrorIs(t, err, context.Canceled)
			assert.Zero(t, calls.Load())
			require.NoError(t, c.Close(context.Background()))
		})
	})

	t.Run("load panic returns LoadPanicError without wedging key", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls atomic.Int32
			c := New(func(loadCtx context.Context, key string) (*probeObj, error) {
				if calls.Add(1) == 1 {
					panic("loader boom")
				}
				return newProbe(key), nil
			})
			_, err := c.Acquire(context.Background(), "k")
			require.ErrorIs(t, err, ErrLoadPanic)
			var lpe *LoadPanicError
			require.ErrorAs(t, err, &lpe)
			assert.Equal(t, "loader boom", lpe.Value)
			assert.NotEmpty(t, lpe.Stack)

			l, err := c.Acquire(context.Background(), "k")
			require.NoError(t, err)
			assert.Equal(t, "k", l.Value().id)
			l.Release()
			require.NoError(t, c.Close(context.Background()))
		})
	})
}

func TestCache_PickCanceledCtxPrecedence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		c := New(func(ctx context.Context, key string) (*probeObj, error) {
			close(started)
			<-release
			return newProbe(key), nil
		})
		active := newProbe("active")
		require.NoError(t, c.PutIfAbsent("active", active))

		loadDone := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "loading")
			loadDone <- err
		}()
		<-started

		cctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := c.Pick(cctx, "missing")
		require.ErrorIs(t, err, ErrNotExists)

		l, err := c.Pick(cctx, "active")
		require.NoError(t, err)
		require.Same(t, active, l.Value())
		l.Release()

		_, err = c.Pick(cctx, "loading")
		require.ErrorIs(t, err, context.Canceled)

		close(release)
		require.NoError(t, <-loadDone)
		require.NoError(t, c.Close(context.Background()))

		_, err = c.Pick(cctx, "active")
		require.ErrorIs(t, err, ErrClosed)
	})
}

func TestCache_PlainNonComparableAndNilLoader(t *testing.T) {
	type sliceVal struct {
		items []int
	}
	c := New[string, sliceVal](nil)
	_, err := c.Get(context.Background(), "missing")
	require.ErrorIs(t, err, ErrNotExists)

	require.NoError(t, c.PutIfAbsent("k", sliceVal{items: []int{1, 2, 3}}))
	require.ErrorIs(t, c.PutIfAbsent("k", sliceVal{items: []int{4}}), ErrExists)

	v, st := c.Peek("k", false)
	require.Equal(t, PeekHit, st)
	assert.Equal(t, []int{1, 2, 3}, v.items)

	evicted, err := c.EvictIf(context.Background(), "k", func(cur sliceVal) bool {
		return len(cur.items) == 3
	})
	require.NoError(t, err)
	assert.True(t, evicted)
	require.NoError(t, c.Close(context.Background()))
}

func TestCache_TryEvictDeclineAndCloseEscalation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		obj := newProbe("k")
		obj.tryCloseFn = func(ttl time.Duration) (bool, error) {
			close(entered)
			<-release
			return false, nil
		}
		c := New(func(ctx context.Context, key string) (*probeObj, error) {
			return obj, nil
		})
		require.NoError(t, c.PutIfAbsent("k", obj))

		tryDone := make(chan bool, 1)
		go func() {
			ok, err := c.TryEvict("k")
			assert.NoError(t, err)
			tryDone <- ok
		}()
		<-entered

		closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		require.NoError(t, c.Close(closeCtx))
		assert.Zero(t, obj.closes.Load())

		// Declining after Close timed out escalates to Close() instead of resurrecting.
		close(release)
		assert.True(t, <-tryDone)
		assert.Equal(t, int32(1), obj.closes.Load())
		assert.Equal(t, 0, c.Len())
	})
}

func TestCache_ForEachLockFreeAndEarlyStop(t *testing.T) {
	c := New[string, *probeObj](nil)
	for i := range 5 {
		require.NoError(t, c.PutIfAbsent(fmt.Sprintf("k%d", i), newProbe(fmt.Sprintf("k%d", i))))
	}
	visited := 0
	c.ForEach(func(k string, v *probeObj) bool {
		// Re-entering cache methods inside ForEach must not deadlock.
		assert.Equal(t, 5, c.Len())
		_, st := c.Peek(k, false)
		assert.Equal(t, PeekHit, st)
		visited++
		return visited < 2
	})
	assert.Equal(t, 2, visited)
	require.NoError(t, c.Close(context.Background()))
}

func TestCache_EvictExpiredVsEvictIdleAndNegativeOptions(t *testing.T) {
	now := time.Now()
	var seenTTL time.Duration
	obj := newProbe("k")
	obj.tryCloseFn = func(ttl time.Duration) (bool, error) {
		seenTTL = ttl
		return false, nil
	}

	// Negative TTL and GCPeriod clamp to 0; EvictExpired is a no-op when TTL == 0.
	c := New[string, *probeObj](nil,
		WithTTL(-time.Minute),
		WithGCPeriod(-time.Second),
		WithNow(func() time.Time { return now }),
	)
	require.NoError(t, c.PutIfAbsent("k", obj))
	assert.Equal(t, 0, c.EvictExpired())
	assert.Equal(t, 1, c.Len())

	// TryEvict sees clamped non-negative TTL (0).
	evicted, err := c.TryEvict("k")
	require.NoError(t, err)
	assert.False(t, evicted)
	assert.Equal(t, time.Duration(0), seenTTL)

	// EvictIdle(0) targets active unpinned entries even when cache TTL == 0.
	obj.tryCloseFn = nil
	assert.Equal(t, 1, c.EvictIdle(0))
	assert.Equal(t, int32(1), obj.closes.Load())
	require.NoError(t, c.Close(context.Background()))

	// Declining TryClose must NOT refresh lastUsed (next sweep still sees entry as expired).
	var tryCalls atomic.Int32
	obj2 := newProbe("k2")
	obj2.tryCloseFn = func(ttl time.Duration) (bool, error) {
		if tryCalls.Add(1) == 1 {
			return false, nil
		}
		return true, obj2.Close()
	}
	c2 := New[string, *probeObj](nil,
		WithTTL(time.Minute),
		WithGCPeriod(0),
		WithNow(func() time.Time { return now }),
	)
	require.NoError(t, c2.PutIfAbsent("k2", obj2))
	now = now.Add(time.Minute)
	assert.Equal(t, 0, c2.EvictExpired())
	assert.Equal(t, int32(1), tryCalls.Load())
	// Without advancing clock further, second sweep still retries immediately!
	assert.Equal(t, 1, c2.EvictExpired())
	assert.Equal(t, int32(2), tryCalls.Load())
	assert.Equal(t, int32(1), obj2.closes.Load())
	require.NoError(t, c2.Close(context.Background()))
}

func TestCache_EvictIfLockFreeAndClosingStates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		obj := newProbe("k")
		obj.tryCloseFn = func(ttl time.Duration) (bool, error) {
			close(entered)
			<-release
			return false, nil
		}
		c := New[string, *probeObj](nil)
		require.NoError(t, c.PutIfAbsent("k", obj))

		// Panic inside match must not deadlock cache mutex.
		require.Panics(t, func() {
			_, _ = c.EvictIf(context.Background(), "k", func(v *probeObj) bool {
				panic("match boom")
			})
		})
		assert.Equal(t, 1, c.Len())

		// Re-entering cache inside match must not deadlock.
		ok, err := c.EvictIf(context.Background(), "k", func(v *probeObj) bool {
			assert.Equal(t, 1, c.Len())
			return false
		})
		assert.False(t, ok)
		require.ErrorIs(t, err, ErrNotExists)

		// EvictIf matches a slot in stateTryingClose and closes it after TryClose declines.
		tryDone := make(chan bool, 1)
		go func() {
			closed, tErr := c.TryEvict("k")
			assert.NoError(t, tErr)
			tryDone <- closed
		}()
		<-entered

		evictDone := make(chan bool, 1)
		go func() {
			evicted, eErr := c.EvictIf(context.Background(), "k", func(v *probeObj) bool {
				return v == obj
			})
			assert.NoError(t, eErr)
			evictDone <- evicted
		}()
		synctest.Wait()
		assert.Empty(t, evictDone)

		close(release)
		assert.False(t, <-tryDone)
		assert.True(t, <-evictDone)
		assert.Equal(t, int32(1), obj.closes.Load())
		assert.Equal(t, 0, c.Len())

		// EvictIf rejects Loading and Held slots with ErrNotExists.
		secEntered := make(chan struct{})
		secRelease := make(chan struct{})
		secDone := make(chan error, 1)
		go func() {
			secDone <- c.Section(context.Background(), "held", ModeExclusive, func(context.Context) error {
				close(secEntered)
				<-secRelease
				return nil
			})
		}()
		<-secEntered
		ok, err = c.EvictIf(context.Background(), "held", func(*probeObj) bool { return true })
		assert.False(t, ok)
		require.ErrorIs(t, err, ErrNotExists)
		close(secRelease)
		require.NoError(t, <-secDone)

		require.NoError(t, c.Close(context.Background()))
	})
}

func TestCache_CloseNilCtxAndPanicUnwind(t *testing.T) {
	t.Run("Close(nil) succeeds with busy slot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := New[string, *probeObj](nil)
			obj := newProbe("k")
			require.NoError(t, c.PutIfAbsent("k", obj))
			l, st := c.TryAcquire("k", false)
			require.Equal(t, PeekHit, st)

			closeDone := make(chan error, 1)
			go func() {
				var nilCtx context.Context
				closeDone <- c.Close(nilCtx)
			}()
			synctest.Wait()
			assert.Empty(t, closeDone)

			l.Release()
			require.NoError(t, <-closeDone)
			assert.Equal(t, int32(1), obj.closes.Load())
		})
	})

	t.Run("panic in owned Close unwinds remaining owned and forfeits pinned busy slots", func(t *testing.T) {
		c := New[string, *probeObj](nil)
		boom := newProbe("boom")
		boom.closeFn = func() error { panic("close boom") }
		pinned := newProbe("pinned")
		other := newProbe("other")
		require.NoError(t, c.PutIfAbsent("boom", boom))
		require.NoError(t, c.PutIfAbsent("pinned", pinned))
		require.NoError(t, c.PutIfAbsent("other", other))

		l, st := c.TryAcquire("pinned", false)
		require.Equal(t, PeekHit, st)
		pinned.pinned.Add(1)

		require.PanicsWithValue(t, "close boom", func() {
			_ = c.Close(context.Background())
		})
		// Pinned entry was NOT closed while held, and forfeits to Release.
		assert.Zero(t, pinned.closes.Load())
		assert.False(t, pinned.closedPin.Load())
		pinned.pinned.Add(-1)
		l.Release()
		assert.Equal(t, int32(1), pinned.closes.Load())
		assert.Equal(t, 0, c.Len())
	})
}

func TestCache_FinishLoadClosePanicOnClosedCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		obj := newProbe("late")
		obj.closeFn = func() error { panic("late close boom") }
		c := New(func(ctx context.Context, key string) (*probeObj, error) {
			close(started)
			<-release
			return obj, nil
		})

		getDone := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "k")
			getDone <- err
		}()
		<-started

		closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		require.NoError(t, c.Close(closeCtx))

		// Late load finishes and its val.Close() panics: must recover, clean slot, wake waiter.
		close(release)
		require.ErrorIs(t, <-getDone, ErrClosed)
		assert.Equal(t, 0, c.Len())
	})
}

func TestCache_WaitClosingAllStates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		releaseLoad := make(chan struct{})
		c := New(func(ctx context.Context, key string) (*probeObj, error) {
			close(started)
			<-releaseLoad
			return newProbe(key), nil
		})
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		// Absent -> nil even with pre-canceled ctx.
		require.NoError(t, c.WaitClosing(canceledCtx, "missing"))

		// Active -> nil even with pre-canceled ctx.
		active := newProbe("active")
		require.NoError(t, c.PutIfAbsent("active", active))
		require.NoError(t, c.WaitClosing(canceledCtx, "active"))

		// Loading -> nil even with pre-canceled ctx.
		loadDone := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "loading")
			loadDone <- err
		}()
		<-started
		require.NoError(t, c.WaitClosing(canceledCtx, "loading"))
		close(releaseLoad)
		require.NoError(t, <-loadDone)

		// Closing -> WaitClosing blocks until close completes (even if cache closes meanwhile).
		closingEntered := make(chan struct{})
		closingRelease := make(chan struct{})
		closingObj := newProbe("closing")
		closingObj.closeFn = func() error {
			close(closingEntered)
			<-closingRelease
			return nil
		}
		require.NoError(t, c.PutIfAbsent("closing", closingObj))
		evDone := make(chan error, 1)
		go func() {
			_, err := c.Evict(context.Background(), "closing")
			evDone <- err
		}()
		<-closingEntered

		require.ErrorIs(t, c.WaitClosing(canceledCtx, "closing"), context.Canceled)
		waitDone := make(chan error, 1)
		go func() {
			waitDone <- c.WaitClosing(context.Background(), "closing")
		}()
		synctest.Wait()
		assert.Empty(t, waitDone)

		// Cache.Close times out while closingObj is still closing; WaitClosing MUST keep waiting!
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer closeCancel()
		require.NoError(t, c.Close(closeCtx))
		synctest.Wait()
		assert.Empty(t, waitDone)

		close(closingRelease)
		require.NoError(t, <-evDone)
		require.NoError(t, <-waitDone)
		require.NoError(t, c.WaitClosing(canceledCtx, "closing"))
	})
}

func TestCache_NilGuards(t *testing.T) {
	var nilLease *Lease[*probeObj]
	assert.Nil(t, nilLease.Value())
	require.NotPanics(t, func() { nilLease.Release() })

	zeroLease := &Lease[*probeObj]{}
	assert.Nil(t, zeroLease.Value())
	require.NotPanics(t, func() { zeroLease.Release() })
	ok, err := zeroLease.Evict(context.Background())
	assert.False(t, ok)
	require.ErrorIs(t, err, ErrNotExists)

	c := New[string, *probeObj](nil)
	require.NoError(t, c.PutIfAbsent("k", newProbe("k")))
	require.NotPanics(t, func() { c.ForEach(nil) })
	require.NoError(t, c.Close(context.Background()))
}

func TestCache_Stress(t *testing.T) {
	const (
		numKeys    = 6
		numWorkers = 16
		opsPerW    = 120
	)
	var (
		mu      sync.Mutex
		created []*probeObj
	)
	c := NewWithArg(func(ctx context.Context, key int, arg int) (*probeObj, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if arg == 0 && rand.IntN(4) == 0 {
			return nil, errors.New("transient")
		}
		p := newProbe(fmt.Sprintf("%d:%d", key, arg))
		mu.Lock()
		created = append(created, p)
		mu.Unlock()
		return p, nil
	}, WithTTL(5*time.Millisecond), WithGCPeriod(2*time.Millisecond))

	var wg sync.WaitGroup
	for w := range numWorkers {
		wg.Add(1)
		go func(seed uint64) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed+1, seed+99))
			for range opsPerW {
				k := r.IntN(numKeys)
				opCtx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
				switch r.IntN(10) {
				case 0, 1:
					if l, err := c.Acquire(opCtx, k); err == nil {
						l.Value().pinned.Add(1)
						if r.IntN(3) == 0 {
							l.Value().pinned.Add(-1)
							_, _ = l.Evict(opCtx)
						} else {
							l.Value().pinned.Add(-1)
							l.Release()
						}
					}
				case 2:
					if l, err := c.AcquireWith(opCtx, k, 1); err == nil {
						l.Value().pinned.Add(1)
						l.Value().pinned.Add(-1)
						l.Release()
					}
				case 3:
					if l, st := c.TryAcquire(k, r.IntN(2) == 0); st == PeekHit {
						l.Value().pinned.Add(1)
						l.Value().pinned.Add(-1)
						l.Release()
					}
				case 4:
					_, _ = c.Get(opCtx, k)
				case 5:
					if l, err := c.Pick(opCtx, k); err == nil {
						l.Release()
					}
				case 6:
					_, _ = c.Evict(opCtx, k)
				case 7:
					_, _ = c.TryEvict(k)
				case 8:
					modes := []SectionMode{ModeExclusive, ModeIfAbsent, ModeIfIdle, ModeTryIfIdle}
					_ = c.Section(opCtx, k, modes[r.IntN(len(modes))], func(fnCtx context.Context) error {
						return nil
					})
				case 9:
					c.ForEach(func(_ int, _ *probeObj) bool { return true })
				}
				cancel()
			}
		}(uint64(w))
	}
	wg.Wait()

	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, c.Close(closeCtx))
	assert.Equal(t, 0, c.Len())

	mu.Lock()
	defer mu.Unlock()
	for _, p := range created {
		assert.Equal(t, int32(1), p.closes.Load(), "value %s must be closed exactly once", p.id)
		assert.False(t, p.closedPin.Load(), "value %s was closed while pinned", p.id)
	}
}

func BenchmarkAcquireRelease_Hit(b *testing.B) {
	c := New(func(ctx context.Context, key string) (*probeObj, error) {
		return newProbe(key), nil
	})
	defer func() { _ = c.Close(context.Background()) }()
	ctx := context.Background()
	l, err := c.Acquire(ctx, "hot")
	require.NoError(b, err)
	l.Release()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		lease, aErr := c.Acquire(ctx, "hot")
		if aErr != nil {
			b.Fatal(aErr)
		}
		lease.Release()
	}
}

func BenchmarkGet_Hit(b *testing.B) {
	c := New(func(ctx context.Context, key string) (*probeObj, error) {
		return newProbe(key), nil
	})
	defer func() { _ = c.Close(context.Background()) }()
	ctx := context.Background()
	_, err := c.Get(ctx, "hot")
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, gErr := c.Get(ctx, "hot"); gErr != nil {
			b.Fatal(gErr)
		}
	}
}

func BenchmarkPeek_Hit(b *testing.B) {
	c := New(func(ctx context.Context, key string) (*probeObj, error) {
		return newProbe(key), nil
	})
	defer func() { _ = c.Close(context.Background()) }()
	_, err := c.Get(context.Background(), "hot")
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, st := c.Peek("hot", false)
		if st != PeekHit {
			b.Fatalf("unexpected state %v", st)
		}
	}
}
