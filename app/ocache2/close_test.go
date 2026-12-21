package ocache2

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
}

func TestClose_FallbackTimeoutCompletedDrainWinsAndConcurrentCallers(t *testing.T) {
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
		fallbackErrCh := make(chan error, 1)
		go func() { fallbackErrCh <- c.Close(context.Background()) }()

		err = c.Close(shortCtx)
		require.ErrorIs(t, err, ErrIncomplete)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		// Context with no deadline uses the 10-second fallback timer.
		fbErr := <-fallbackErrCh
		elapsed := time.Since(start)
		require.ErrorIs(t, fbErr, ErrIncomplete)
		require.ErrorIs(t, fbErr, context.DeadlineExceeded)
		assert.Equal(t, defaultCloseTimeout, elapsed)

		close(release)
		longErr := <-longErrCh
		assert.NotErrorIs(t, longErr, ErrIncomplete)
		require.ErrorIs(t, longErr, ErrCallbackPanic)

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		err = c.Close(canceled)
		assert.NotErrorIs(t, err, ErrIncomplete)
		require.ErrorIs(t, err, ErrCallbackPanic)
	})

	t.Run("empty cache closes immediately even with canceled ctx", func(t *testing.T) {
		c := New[string, struct{}, *testRes](nil, Options{})
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		require.NoError(t, c.Close(canceled))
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
	synctest.Test(t, func(t *testing.T) {
		childCloseEntered := make(chan struct{})
		childCloseRelease := make(chan struct{})
		childVal := &testRes{
			id: "child-entry",
			closeFn: func() error {
				close(childCloseEntered)
				<-childCloseRelease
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

		shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err = parent.Close(shortCtx)
		require.ErrorIs(t, err, ErrIncomplete)
		<-childCloseEntered
		assert.False(t, depReleased.Load())

		close(childCloseRelease)
		require.NoError(t, parent.Close(context.Background()))
		assert.True(t, depReleased.Load())
		assert.Equal(t, int32(1), childVal.closed.Load())
		assert.Equal(t, int32(1), parentVal.closed.Load())
	})
}
