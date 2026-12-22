package ocache2

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestClose_CombinedActiveWorkAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stuckLoadEntered := make(chan struct{})
		stuckLoadRelease := make(chan struct{})
		lateVal := &testRes{id: "late"}

		stuckCloseEntered := make(chan struct{})
		stuckCloseRelease := make(chan struct{})
		stuckVal := &testRes{
			id: "stuck-close",
			closeFn: func() error {
				close(stuckCloseEntered)
				<-stuckCloseRelease
				return nil
			},
		}

		healthyVal := &testRes{id: "healthy"}
		secEntered := make(chan struct{})
		secRelease := make(chan struct{})
		secVal := &testRes{id: "sec-val"}

		gcEntered := make(chan struct{})
		gcRelease := make(chan struct{})
		vetoVal := &testRes{
			id: "veto",
			tryCloseFn: func(time.Duration) (bool, error) {
				close(gcEntered)
				<-gcRelease
				return false, nil
			},
		}

		c := New(func(_ context.Context, key string, _ struct{}) (*testRes, error) {
			if key == "stuck-load" {
				close(stuckLoadEntered)
				<-stuckLoadRelease
				return lateVal, nil
			}
			return healthyVal, nil
		}, Options{TTL: 10 * time.Second, GCPeriod: 5 * time.Second})

		_, _, err := c.Section(context.Background(), "veto", TryIfIdle, func(context.Context) (*testRes, error) {
			return vetoVal, nil
		})
		require.NoError(t, err)

		// Advance clock so GC claims vetoVal and blocks inside TryClose.
		time.Sleep(15 * time.Second)
		<-gcEntered

		_, err = c.Get(context.Background(), "healthy", struct{}{})
		require.NoError(t, err)
		_, _, err = c.Section(context.Background(), "stuck-close", TryIfIdle, func(context.Context) (*testRes, error) {
			return stuckVal, nil
		})
		require.NoError(t, err)

		loadErr := make(chan error, 1)
		go func() { _, e := c.Get(context.Background(), "stuck-load", struct{}{}); loadErr <- e }()
		<-stuckLoadEntered

		secErr := make(chan error, 1)
		go func() {
			_, _, e := c.Section(context.Background(), "sec", Exclusive, func(context.Context) (*testRes, error) {
				close(secEntered)
				<-secRelease
				return secVal, nil
			})
			secErr <- e
		}()
		<-secEntered

		shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err = c.Close(shortCtx)
		require.ErrorIs(t, err, ErrIncomplete)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		<-stuckCloseEntered
		assert.Equal(t, int32(1), healthyVal.closed.Load())
		require.ErrorIs(t, <-loadErr, ErrClosed)

		close(stuckLoadRelease)
		close(stuckCloseRelease)
		close(secRelease)
		close(gcRelease)

		require.ErrorIs(t, <-secErr, ErrClosed)
		require.NoError(t, c.Close(context.Background()))

		for _, r := range []*testRes{healthyVal, stuckVal, lateVal, secVal, vetoVal} {
			assert.Equal(t, int32(1), r.closed.Load(), "resource %s", r.id)
		}
	})
}

func TestClose_IndependentDispatchUnderOneBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const n = 20
		entered := make(chan struct{}, n)
		release := make(chan struct{})

		c := New[string, struct{}, *testRes](nil, Options{})
		vals := make([]*testRes, n)
		for i := range n {
			v := &testRes{
				id: fmt.Sprintf("k%d", i),
				closeFn: func() error {
					entered <- struct{}{}
					<-release
					return nil
				},
			}
			vals[i] = v
			_, _, err := c.Section(context.Background(), v.id, TryIfIdle, func(context.Context) (*testRes, error) {
				return v, nil
			})
			require.NoError(t, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		closeErr := make(chan error, 1)
		go func() { closeErr <- c.Close(ctx) }()

		for range n {
			<-entered
		}
		err := <-closeErr
		require.ErrorIs(t, err, ErrIncomplete)

		close(release)
		require.NoError(t, c.Close(context.Background()))
		for _, v := range vals {
			assert.Equal(t, int32(1), v.closed.Load())
		}
	})
}

func TestClose_AdaptivePoolGrowthBeyondBase(t *testing.T) {
	t.Run("default base 128 grows past 135 hung closers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const (
				hungCount    = 135
				healthyCount = 10
			)
			releaseHung := make(chan struct{})
			var (
				hungEntered   atomic.Int32
				healthyClosed atomic.Int32
			)

			c := New[string, struct{}, *testRes](nil, Options{})
			hungVals := make([]*testRes, hungCount)
			for i := range hungCount {
				v := &testRes{
					id: fmt.Sprintf("hung-%d", i),
					closeFn: func() error {
						hungEntered.Add(1)
						<-releaseHung
						return nil
					},
				}
				hungVals[i] = v
				_, _, err := c.Section(context.Background(), v.id, TryIfIdle, func(context.Context) (*testRes, error) {
					return v, nil
				})
				require.NoError(t, err)
			}
			for i := range healthyCount {
				v := &testRes{
					id: fmt.Sprintf("ok-%d", i),
					closeFn: func() error {
						healthyClosed.Add(1)
						return nil
					},
				}
				_, _, err := c.Section(context.Background(), v.id, TryIfIdle, func(context.Context) (*testRes, error) {
					return v, nil
				})
				require.NoError(t, err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := c.Close(ctx)
			require.ErrorIs(t, err, ErrIncomplete)
			// All 135 hung closers entering simultaneously is impossible without growing past base 128.
			assert.Equal(t, int32(hungCount), hungEntered.Load())
			assert.Equal(t, int32(healthyCount), healthyClosed.Load())

			close(releaseHung)
			require.NoError(t, c.Close(context.Background()))
			for _, v := range hungVals {
				assert.Equal(t, int32(1), v.closed.Load())
			}
		})
	})

	t.Run("custom CloseWorkers base behavior", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const (
				hungCount    = 10
				healthyCount = 4
			)
			releaseHung := make(chan struct{})
			var (
				hungEntered   atomic.Int32
				healthyClosed atomic.Int32
			)
			c := New[string, struct{}, *testRes](nil, Options{CloseWorkers: 4})
			for i := range hungCount {
				v := &testRes{
					id: fmt.Sprintf("h-%d", i),
					closeFn: func() error {
						hungEntered.Add(1)
						<-releaseHung
						return nil
					},
				}
				_, _, err := c.Section(context.Background(), v.id, TryIfIdle, func(context.Context) (*testRes, error) {
					return v, nil
				})
				require.NoError(t, err)
			}
			for i := range healthyCount {
				v := &testRes{
					id: fmt.Sprintf("ok-%d", i),
					closeFn: func() error {
						healthyClosed.Add(1)
						return nil
					},
				}
				_, _, err := c.Section(context.Background(), v.id, TryIfIdle, func(context.Context) (*testRes, error) {
					return v, nil
				})
				require.NoError(t, err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := c.Close(ctx)
			require.ErrorIs(t, err, ErrIncomplete)
			assert.Equal(t, int32(hungCount), hungEntered.Load())
			assert.Equal(t, int32(healthyCount), healthyClosed.Load())

			close(releaseHung)
			require.NoError(t, c.Close(context.Background()))
		})
	})

	t.Run("exact initial concurrency bound and 50ms growth step", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// Custom CloseWorkers: 4 with 10 blocking closers.
			releaseCustom := make(chan struct{})
			var enteredCustom atomic.Int32
			cCustom := New[string, struct{}, *testRes](nil, Options{CloseWorkers: 4})
			for i := range 10 {
				v := &testRes{
					id: fmt.Sprintf("c-%d", i),
					closeFn: func() error {
						enteredCustom.Add(1)
						<-releaseCustom
						return nil
					},
				}
				_, _, err := cCustom.Section(context.Background(), v.id, TryIfIdle, func(context.Context) (*testRes, error) {
					return v, nil
				})
				require.NoError(t, err)
			}

			customDone := make(chan error, 1)
			go func() { customDone <- cCustom.Close(context.Background()) }()
			synctest.Wait()
			assert.Equal(t, int32(4), enteredCustom.Load())

			time.Sleep(49 * time.Millisecond)
			synctest.Wait()
			assert.Equal(t, int32(4), enteredCustom.Load())

			time.Sleep(time.Millisecond)
			synctest.Wait()
			assert.Equal(t, int32(5), enteredCustom.Load())

			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
			assert.Equal(t, int32(6), enteredCustom.Load())

			close(releaseCustom)
			require.NoError(t, <-customDone)

			// Default CloseWorkers (128) with 140 blocking closers.
			releaseDef := make(chan struct{})
			var enteredDef atomic.Int32
			cDef := New[string, struct{}, *testRes](nil, Options{})
			for i := range 140 {
				v := &testRes{
					id: fmt.Sprintf("d-%d", i),
					closeFn: func() error {
						enteredDef.Add(1)
						<-releaseDef
						return nil
					},
				}
				_, _, err := cDef.Section(context.Background(), v.id, TryIfIdle, func(context.Context) (*testRes, error) {
					return v, nil
				})
				require.NoError(t, err)
			}

			defDone := make(chan error, 1)
			go func() { defDone <- cDef.Close(context.Background()) }()
			synctest.Wait()
			assert.Equal(t, int32(128), enteredDef.Load())

			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
			assert.Equal(t, int32(129), enteredDef.Load())

			close(releaseDef)
			require.NoError(t, <-defDone)
		})
	})
}

func TestClose_NoDeadlineWaitCompletedDrainWinsAndConcurrentCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		stuck := &testRes{
			id: "stuck",
			closeFn: func() error {
				<-release
				return nil
			},
		}
		panicker := &testRes{
			id: "panic",
			closeFn: func() error {
				panic("detached close boom")
			},
		}
		c := New[string, struct{}, *testRes](nil, Options{})
		_, _, err := c.Section(context.Background(), "stuck", TryIfIdle, func(context.Context) (*testRes, error) {
			return stuck, nil
		})
		require.NoError(t, err)
		_, _, err = c.Section(context.Background(), "panic", TryIfIdle, func(context.Context) (*testRes, error) {
			return panicker, nil
		})
		require.NoError(t, err)

		// Concurrent Close callers: short caller times out with ErrIncomplete; long caller waits for drain.
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer shortCancel()
		longCtx, longCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer longCancel()

		longErrCh := make(chan error, 1)
		go func() { longErrCh <- c.Close(longCtx) }()

		start := time.Now()
		noDeadlineErrCh := make(chan error, 1)
		go func() { noDeadlineErrCh <- c.Close(context.Background()) }()

		err = c.Close(shortCtx)
		require.ErrorIs(t, err, ErrIncomplete)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 20*time.Millisecond, time.Since(start))

		// Context with no deadline waits past 10 seconds until drain completes.
		time.Sleep(15 * time.Second)
		synctest.Wait()
		require.Empty(t, noDeadlineErrCh, "Close without deadline must wait until drained")

		close(release)
		noDeadlineErr := <-noDeadlineErrCh
		assert.NotErrorIs(t, noDeadlineErr, ErrIncomplete)
		require.ErrorIs(t, noDeadlineErr, ErrCallbackPanic)
		assert.Equal(t, 15*time.Second+20*time.Millisecond, time.Since(start))

		longErr := <-longErrCh
		assert.NotErrorIs(t, longErr, ErrIncomplete)
		require.ErrorIs(t, longErr, ErrCallbackPanic)

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		err = c.Close(canceled)
		assert.NotErrorIs(t, err, ErrIncomplete)
		require.ErrorIs(t, err, ErrCallbackPanic)
	})

	t.Run("completed drain wins over simultaneous deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			res := &testRes{
				id: "simultaneous",
				closeFn: func() error {
					close(entered)
					<-release
					return nil
				},
			}
			c := New[string, struct{}, *testRes](nil, Options{})
			_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
				return res, nil
			})
			require.NoError(t, err)

			customCtx, cancelCustom := newCustomDoneCtx()
			var hookOnce sync.Once
			customCtx.onErr = func() {
				hookOnce.Do(func() {
					close(release)
					<-c.drained
				})
			}

			closeErr := make(chan error, 1)
			go func() { closeErr <- c.Close(customCtx) }()
			<-entered
			synctest.Wait()

			cancelCustom(context.DeadlineExceeded)
			require.NoError(t, <-closeErr)
		})
	})

	t.Run("aggregates all detached close errors and panics", func(t *testing.T) {
		errA := errors.New("close A failed")
		errB := errors.New("close B failed")
		c := New[string, struct{}, *testRes](nil, Options{})
		for k, fn := range map[string]func() error{
			"a": func() error { return errA },
			"b": func() error { return errB },
			"p": func() error { panic("close P boom") },
		} {
			v := &testRes{id: k, closeFn: fn}
			_, _, err := c.Section(context.Background(), k, TryIfIdle, func(context.Context) (*testRes, error) {
				return v, nil
			})
			require.NoError(t, err)
		}

		err := c.Close(context.Background())
		require.ErrorIs(t, err, errA)
		require.ErrorIs(t, err, errB)
		require.ErrorIs(t, err, ErrCallbackPanic)
	})

	t.Run("empty cache closes immediately even with canceled ctx", func(t *testing.T) {
		c := New[string, struct{}, *testRes](nil, Options{})
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		require.NoError(t, c.Close(canceled))
	})

	t.Run("zero-value cache Close returns nil immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var c Cache[string, struct{}, *testRes]
			start := time.Now()
			require.NoError(t, c.Close(nil))
			assert.Equal(t, time.Duration(0), time.Since(start))
			_, err := c.Get(context.Background(), "k", struct{}{})
			require.ErrorIs(t, err, ErrClosed)
		})
	})
}

func TestClose_LateLoadDisposalPanic(t *testing.T) {
	t.Run("revoked late load close panic frees key", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			lateVal := &testRes{
				id:      "late-panic",
				closeFn: func() error { panic("late close boom") },
			}
			seedVal := &testRes{id: "seed"}

			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				close(started)
				<-release
				return lateVal, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			getDone := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				getDone <- resOut{val: v, err: err}
			}()
			<-started

			secDone := make(chan secOut, 1)
			go func() {
				v, ran, err := c.Section(context.Background(), "k", IfAbsent, func(context.Context) (*testRes, error) {
					return seedVal, nil
				})
				secDone <- secOut{val: v, ran: ran, err: err}
			}()
			synctest.Wait()

			close(release)
			so := <-secDone
			require.NoError(t, so.err)
			assert.True(t, so.ran)
			assert.Same(t, seedVal, so.val)
			goOut := <-getDone
			require.NoError(t, goOut.err)
			assert.Same(t, seedVal, goOut.val)
			assert.Equal(t, int32(1), lateVal.closed.Load())
		})
	})

	t.Run("sealed late load close panic reported by Close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			lateVal := &testRes{
				id:      "sealed-late-panic",
				closeFn: func() error { panic("sealed late boom") },
			}
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				close(started)
				<-release
				return lateVal, nil
			}, Options{})

			getErr := make(chan error, 1)
			go func() { _, e := c.Get(context.Background(), "k", struct{}{}); getErr <- e }()
			<-started

			closeErr := make(chan error, 1)
			go func() { closeErr <- c.Close(context.Background()) }()
			synctest.Wait()

			require.ErrorIs(t, <-getErr, ErrClosed)
			close(release)
			require.ErrorIs(t, <-closeErr, ErrCallbackPanic)
			assert.Equal(t, int32(1), lateVal.closed.Load())
		})
	})
}

func TestClose_RaceWithCommitSingleOwnership(t *testing.T) {
	t.Run("deterministic seal right before commit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			res := &testRes{id: "before-commit"}

			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				close(started)
				<-release
				return res, nil
			}, Options{})

			getErr := make(chan error, 1)
			go func() { _, e := c.Get(context.Background(), "k", struct{}{}); getErr <- e }()
			<-started

			expired, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorIs(t, c.Close(expired), ErrIncomplete)
			require.ErrorIs(t, <-getErr, ErrClosed)

			close(release)
			require.NoError(t, c.Close(context.Background()))
			assert.Equal(t, int32(1), res.closed.Load())
		})
	})

	t.Run("deterministic seal right after commit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			res := &testRes{id: "after-commit"}
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				return res, nil
			}, Options{})

			got, err := c.Get(context.Background(), "k", struct{}{})
			require.NoError(t, err)
			require.Same(t, res, got)

			expired, cancel := context.WithCancel(context.Background())
			cancel()
			_ = c.Close(expired)
			_, st := c.Peek("k", false)
			assert.Equal(t, Closed, st)
			require.NoError(t, c.Close(context.Background()))
			assert.Equal(t, int32(1), res.closed.Load())
		})
	})

	t.Run("deterministic seal while flight still joinable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			res := &testRes{id: "joinable-on-seal"}
			c := New[string, struct{}, *testRes](nil, Options{})
			workCtx, workCancel := context.WithCancel(c.root)
			f := &flight[*testRes]{cancel: workCancel, waiters: 1}
			c.mu.Lock()
			tk := c.locks.share("k", f)
			c.work.Add(1)
			c.mu.Unlock()

			expired, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorIs(t, c.Close(expired), ErrIncomplete)

			// tk.shared is still non-nil while c.ready is nil; finishLoad must dispose res cleanly.
			c.finishLoad(
				loadJob[string, struct{}, *testRes]{
					workCtx: workCtx,
					ticket:  tk,
					flight:  f,
					key:     "k",
				},
				loadOutcome[*testRes]{
					val:       res,
					ctxLive:   true,
					completed: true,
				},
			)
			require.NoError(t, c.Close(context.Background()))
			assert.Equal(t, int32(1), res.closed.Load())
		})
	})

	t.Run("concurrent commit vs seal race", func(t *testing.T) {
		for range 100 {
			res := &testRes{id: "r"}
			var loaded atomic.Bool
			goLoad := make(chan struct{})
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				<-goLoad
				loaded.Store(true)
				return res, nil
			}, Options{})

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = c.Get(context.Background(), "k", struct{}{})
			}()
			go func() {
				defer wg.Done()
				close(goLoad)
				expired, cancel := context.WithCancel(context.Background())
				cancel()
				_ = c.Close(expired)
			}()
			wg.Wait()
			require.NoError(t, c.Close(context.Background()))
			if loaded.Load() {
				assert.Equal(t, int32(1), res.closed.Load())
			} else {
				assert.Equal(t, int32(0), res.closed.Load())
			}
		}
	})
}

func TestClose_NestedChildCacheDrain(t *testing.T) {
	t.Run("unbounded child Close drains past 10s in a single call", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			childCloseEntered := make(chan struct{})
			childVal := &testRes{
				id: "child-entry",
				closeFn: func() error {
					close(childCloseEntered)
					time.Sleep(25 * time.Second)
					return nil
				},
			}
			child := New[string, struct{}, *testRes](nil, Options{})
			_, _, err := child.Section(context.Background(), "obj", TryIfIdle, func(context.Context) (*testRes, error) {
				return childVal, nil
			})
			require.NoError(t, err)

			var depReleased atomic.Bool
			parentVal := &testRes{
				id: "parent-runtime",
				closeFn: func() error {
					cErr := child.Close(context.Background())
					if cErr == nil {
						depReleased.Store(true)
					}
					return cErr
				},
			}
			parent := New[string, struct{}, *testRes](nil, Options{})
			_, _, err = parent.Section(context.Background(), "space", TryIfIdle, func(context.Context) (*testRes, error) {
				return parentVal, nil
			})
			require.NoError(t, err)

			start := time.Now()
			shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer shortCancel()
			err = parent.Close(shortCtx)
			require.ErrorIs(t, err, ErrIncomplete)
			<-childCloseEntered
			assert.False(t, depReleased.Load())

			outerCtx, outerCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer outerCancel()
			require.NoError(t, parent.Close(outerCtx))
			assert.Equal(t, 25*time.Second, time.Since(start))
			assert.True(t, depReleased.Load())
			assert.Equal(t, int32(1), childVal.closed.Load())
			assert.Equal(t, int32(1), parentVal.closed.Load())
			require.NoError(t, parent.Close(context.Background()))
		})
	})

	t.Run("stored value close errors never leak ErrIncomplete after drain", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			errReal := errors.New("real child close error")
			childVal := &testRes{
				id: "slow-child",
				closeFn: func() error {
					time.Sleep(11 * time.Second)
					return nil
				},
			}
			child := New[string, struct{}, *testRes](nil, Options{})
			_, _, err := child.Section(context.Background(), "obj", TryIfIdle, func(context.Context) (*testRes, error) {
				return childVal, nil
			})
			require.NoError(t, err)

			parent := New[string, struct{}, *testRes](nil, Options{})
			for k, fn := range map[string]func() error{
				"bounded-child": func() error {
					shortChildCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cCancel()
					return child.Close(shortChildCtx)
				},
				"joined": func() error {
					return errors.Join(errors.Join(ErrIncomplete, context.DeadlineExceeded), errReal)
				},
				"wrapped": func() error { return fmt.Errorf("wrapped child: %w", ErrIncomplete) },
			} {
				v := &testRes{id: k, closeFn: fn}
				_, _, err = parent.Section(context.Background(), k, TryIfIdle, func(context.Context) (*testRes, error) {
					return v, nil
				})
				require.NoError(t, err)
			}

			outerCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			err = parent.Close(outerCtx)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrIncomplete)
			assert.NotErrorIs(t, err, ErrClosed)
			require.ErrorIs(t, err, errReal)
			assert.Contains(t, err.Error(), "wrapped child:")

			// Subsequent Close calls also never report ErrIncomplete.
			time.Sleep(7 * time.Second)
			synctest.Wait()
			require.NoError(t, child.Close(context.Background()))
			err2 := parent.Close(context.Background())
			require.Error(t, err2)
			assert.NotErrorIs(t, err2, ErrIncomplete)
			require.ErrorIs(t, err2, errReal)

			// Sealed holder disposal via releaseTicketWithErr also isolates ErrIncomplete.
			entered := make(chan struct{})
			release := make(chan struct{})
			c2 := New[string, struct{}, *testRes](nil, Options{})
			secErr := make(chan error, 1)
			go func() {
				_, _, sErr := c2.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
					close(entered)
					<-release
					return &testRes{id: "late", closeFn: func() error { return ErrIncomplete }}, nil
				})
				secErr <- sErr
			}()
			<-entered
			closeDone := make(chan error, 1)
			go func() { closeDone <- c2.Close(context.Background()) }()
			synctest.Wait()
			close(release)
			require.ErrorIs(t, <-secErr, ErrClosed)
			c2Err := <-closeDone
			require.Error(t, c2Err)
			assert.NotErrorIs(t, c2Err, ErrIncomplete)
			assert.NotErrorIs(t, c2Err, ErrClosed)

			// Sealed late load disposal via releaseTicketWithErr also isolates ErrIncomplete
			// and does not emit an open-cache Warn log.
			logCore, logs := observer.New(zap.DebugLevel)
			loadStarted := make(chan struct{})
			loadRelease := make(chan struct{})
			c3 := New(func(context.Context, string, struct{}) (*testRes, error) {
				close(loadStarted)
				<-loadRelease
				return &testRes{
					id:      "sealed-late",
					closeFn: func() error { return errors.Join(ErrIncomplete, errReal) },
				}, nil
			}, Options{Logger: zap.New(logCore)})
			getErr := make(chan error, 1)
			go func() { _, gErr := c3.Get(context.Background(), "k", struct{}{}); getErr <- gErr }()
			<-loadStarted

			c3CloseDone := make(chan error, 1)
			go func() { c3CloseDone <- c3.Close(context.Background()) }()
			synctest.Wait()
			require.ErrorIs(t, <-getErr, ErrClosed)

			close(loadRelease)
			c3Err := <-c3CloseDone
			require.Error(t, c3Err)
			assert.NotErrorIs(t, c3Err, ErrIncomplete)
			assert.NotErrorIs(t, c3Err, ErrClosed)
			require.ErrorIs(t, c3Err, errReal)
			assert.Empty(t, logs.All())
		})
	})

	t.Run("cleanupErr isolates ErrIncomplete lazily without calling user error methods during Close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			errReal := &customTypedErr{code: 42}
			pathErr := &fs.PathError{
				Op:   "close",
				Path: "space.db",
				Err:  errors.Join(ErrIncomplete, errReal),
			}
			var isCalls, errCalls atomic.Int32
			statefulIncomplete := &callbackErr{
				onIs: func(target error) bool {
					return isCalls.Add(1) > 1 && target == ErrIncomplete
				},
				onError: func() string {
					errCalls.Add(1)
					return "stateful incomplete"
				},
			}
			panickyIs := &callbackErr{
				onIs:    func(error) bool { panic("error Is boom") },
				onError: func() string { return "panicky is" },
			}
			var cyc *callbackErr
			cyc = &callbackErr{
				onIs:     func(target error) bool { return target == ErrIncomplete },
				onError:  func() string { errCalls.Add(1); return "branching cycle" },
				onUnwrap: func() []error { return []error{cyc, cyc} },
			}

			c := New[string, struct{}, *testRes](nil, Options{})
			for k, errVal := range map[string]error{
				"path":     pathErr,
				"stateful": statefulIncomplete,
				"panicky":  panickyIs,
				"cycle":    cyc,
				"single":   fmt.Errorf("outer single: %w", errors.Join(ErrIncomplete, errReal)),
				"multi":    fmt.Errorf("outer multi: %w / %w", ErrIncomplete, errReal),
			} {
				v := &testRes{id: k, closeFn: func() error { return errVal }}
				_, _, err := c.Section(context.Background(), k, TryIfIdle, func(context.Context) (*testRes, error) {
					return v, nil
				})
				require.NoError(t, err)
			}

			// Sealed holder disposal via releaseTicketWithErr also wraps lazily.
			entered := make(chan struct{})
			release := make(chan struct{})
			var heldCalls atomic.Int32
			secErr := make(chan error, 1)
			go func() {
				_, _, sErr := c.Section(context.Background(), "held", Exclusive, func(context.Context) (*testRes, error) {
					close(entered)
					<-release
					return &testRes{
						id: "held",
						closeFn: func() error {
							return &callbackErr{
								onIs: func(target error) bool {
									heldCalls.Add(1)
									return target == ErrIncomplete
								},
								onError: func() string {
									heldCalls.Add(1)
									return "held incomplete"
								},
							}
						},
					}, nil
				})
				secErr <- sErr
			}()
			<-entered

			closeDone := make(chan error, 1)
			go func() { closeDone <- c.Close(context.Background()) }()
			synctest.Wait()
			close(release)
			require.ErrorIs(t, <-secErr, ErrClosed)

			gotErr := <-closeDone
			require.Error(t, gotErr)
			// No user error methods ran during shutdown cleanup.
			assert.Equal(t, int32(0), isCalls.Load())
			assert.Equal(t, int32(0), errCalls.Load())
			assert.Equal(t, int32(0), heldCalls.Load())

			// ErrIncomplete short-circuits before calling stateful/panicky/cyclic Is.
			for range 3 {
				assert.NotErrorIs(t, gotErr, ErrIncomplete)
			}
			assert.Equal(t, int32(0), isCalls.Load())
			assert.Equal(t, int32(0), heldCalls.Load())

			// Direct wrapper checks for Is, As, and Error preservation.
			wPath := &cleanupErr{err: pathErr}
			assert.NotErrorIs(t, wPath, ErrIncomplete)
			assert.NotErrorIs(t, wPath, ErrClosed)
			require.ErrorIs(t, wPath, errReal)
			var gotPath *fs.PathError
			require.ErrorAs(t, wPath, &gotPath)
			assert.Equal(t, "space.db", gotPath.Path)
			var gotTyped *customTypedErr
			require.ErrorAs(t, wPath, &gotTyped)
			assert.Equal(t, 42, gotTyped.code)

			wSingle := &cleanupErr{err: fmt.Errorf("outer single: %w", errors.Join(ErrIncomplete, errReal))}
			assert.NotErrorIs(t, wSingle, ErrIncomplete)
			require.ErrorIs(t, wSingle, errReal)
			assert.Contains(t, wSingle.Error(), "outer single:")

			wMulti := &cleanupErr{err: fmt.Errorf("outer multi: %w / %w", ErrIncomplete, errReal)}
			assert.NotErrorIs(t, wMulti, ErrIncomplete)
			require.ErrorIs(t, wMulti, errReal)
			assert.Contains(t, wMulti.Error(), "outer multi:")
		})
	})
}
