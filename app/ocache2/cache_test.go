package ocache2

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGet_SharedFlightAndError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		shared := &testRes{id: "v1"}

		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			<-release
			return shared, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		const n = 100
		results := make([]*testRes, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = c.Get(context.Background(), "k", struct{}{})
			}()
		}
		<-started
		synctest.Wait()
		close(release)
		wg.Wait()

		assert.Equal(t, int32(1), calls.Load())
		for i := range n {
			require.NoError(t, errs[i])
			assert.Same(t, shared, results[i])
		}

		errBoom := errors.New("load failed")
		var errCalls atomic.Int32
		started2 := make(chan struct{})
		release2 := make(chan struct{})
		c2 := New(func(context.Context, string, struct{}) (*testRes, error) {
			if errCalls.Add(1) == 1 {
				close(started2)
			}
			<-release2
			return nil, errBoom
		}, Options{})
		defer func() { require.NoError(t, c2.Close(context.Background())) }()

		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = c2.Get(context.Background(), "k", struct{}{})
			}()
		}
		<-started2
		synctest.Wait()
		close(release2)
		wg.Wait()

		assert.Equal(t, int32(1), errCalls.Load())
		for i := range n {
			require.ErrorIs(t, errs[i], errBoom)
			assert.Nil(t, results[i])
		}
		assert.Equal(t, 0, c2.Len())
	})
}

func TestGet_WaiterCancellationAndClose(t *testing.T) {
	t.Run("last waiter revokes and cancels load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			loadStarted := make(chan context.Context, 1)
			loadRelease := make(chan struct{})

			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				loadStarted <- ctx
				<-loadRelease
				return nil, ctx.Err()
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			ctx1, cancel1 := context.WithCancel(context.Background())
			ctx2, cancel2 := context.WithCancel(context.Background())
			err1Ch := make(chan error, 1)
			err2Ch := make(chan error, 1)

			go func() {
				_, err := c.Get(ctx1, "k", struct{}{})
				err1Ch <- err
			}()
			workCtx := <-loadStarted

			go func() {
				_, err := c.Get(ctx2, "k", struct{}{})
				err2Ch <- err
			}()
			synctest.Wait()

			cancel1()
			require.ErrorIs(t, <-err1Ch, context.Canceled)
			assert.NoError(t, workCtx.Err())

			cancel2()
			require.ErrorIs(t, <-err2Ch, context.Canceled)
			require.ErrorIs(t, workCtx.Err(), context.Canceled)
			close(loadRelease)
			synctest.Wait()
		})
	})

	t.Run("cache Close wakes both waiters and cancels load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			loadStarted := make(chan context.Context, 1)
			loadRelease := make(chan struct{})

			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				loadStarted <- ctx
				<-loadRelease
				return nil, ctx.Err()
			}, Options{})

			err1Ch := make(chan error, 1)
			err2Ch := make(chan error, 1)
			go func() { _, e := c.Get(context.Background(), "k", struct{}{}); err1Ch <- e }()
			workCtx := <-loadStarted
			go func() { _, e := c.Get(context.Background(), "k", struct{}{}); err2Ch <- e }()
			synctest.Wait()

			closeDone := make(chan error, 1)
			go func() { closeDone <- c.Close(context.Background()) }()
			synctest.Wait()

			require.ErrorIs(t, <-err1Ch, ErrClosed)
			require.ErrorIs(t, <-err2Ch, ErrClosed)
			require.ErrorIs(t, workCtx.Err(), context.Canceled)
			close(loadRelease)
			require.NoError(t, <-closeDone)
		})
	})
}

func TestGet_TypedInputFirstWinsAndNoCallerCtxValues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type ctxKey struct{}
		type loadInput struct{ peer string }

		gotInput := make(chan loadInput, 1)
		gotCtxVal := make(chan any, 1)
		release := make(chan struct{})
		res := &testRes{id: "loaded"}

		c := New(func(ctx context.Context, _ string, in loadInput) (*testRes, error) {
			gotInput <- in
			gotCtxVal <- ctx.Value(ctxKey{})
			<-release
			return res, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		ctxA := context.WithValue(context.Background(), ctxKey{}, "secret-tx")
		res1 := make(chan resOut, 1)
		res2 := make(chan resOut, 1)
		go func() {
			v, err := c.Get(ctxA, "k", loadInput{peer: "peer-A"})
			res1 <- resOut{val: v, err: err}
		}()
		assert.Equal(t, loadInput{peer: "peer-A"}, <-gotInput)
		assert.Nil(t, <-gotCtxVal)

		go func() {
			v, err := c.Get(context.Background(), "k", loadInput{peer: "peer-B"})
			res2 <- resOut{val: v, err: err}
		}()
		synctest.Wait()
		close(release)

		o1, o2 := <-res1, <-res2
		require.NoError(t, o1.err)
		require.NoError(t, o2.err)
		assert.Same(t, res, o1.val)
		assert.Same(t, res, o2.val)
	})
}

func TestGet_HitIgnoresCanceledCtxAndMissRefusesCanceledCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		res := &testRes{id: "resident"}

		c := New(func(_ context.Context, key string, _ struct{}) (*testRes, error) {
			calls.Add(1)
			if key == "busy" {
				close(started)
				<-release
			}
			return res, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		v, err := c.Get(context.Background(), "hit", struct{}{})
		require.NoError(t, err)
		require.Same(t, res, v)

		canceled, cancel := context.WithCancel(context.Background())
		cancel()

		// Hit succeeds even with an already-canceled context.
		v, err = c.Get(canceled, "hit", struct{}{})
		require.NoError(t, err)
		assert.Same(t, res, v)

		// Miss with canceled context is refused without starting work.
		callsBefore := calls.Load()
		_, err = c.Get(canceled, "absent", struct{}{})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, callsBefore, calls.Load())

		// Loading key with canceled context is refused without joining or mutating waiters.
		doneBusy := make(chan error, 1)
		go func() {
			_, gErr := c.Get(context.Background(), "busy", struct{}{})
			doneBusy <- gErr
		}()
		<-started
		_, err = c.Get(canceled, "busy", struct{}{})
		require.ErrorIs(t, err, context.Canceled)
		c.mu.Lock()
		assert.Equal(t, 1, c.locks.front("busy").shared.waiters)
		assert.Len(t, c.locks["busy"], 1)
		c.mu.Unlock()
		// Canceled Exclusive section must not revoke the active load either.
		_, ran, err := c.Section(canceled, "busy", Exclusive, nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, ran)
		c.mu.Lock()
		assert.NotNil(t, c.locks.front("busy").shared)
		c.mu.Unlock()
		close(release)
		require.NoError(t, <-doneBusy)

		// Held key (section) with canceled context is refused immediately.
		secEntered := make(chan struct{})
		secRelease := make(chan struct{})
		secDone := make(chan error, 1)
		go func() {
			_, _, sErr := c.Section(context.Background(), "held", Exclusive, func(context.Context) (*testRes, error) {
				close(secEntered)
				<-secRelease
				return nil, nil
			})
			secDone <- sErr
		}()
		<-secEntered
		_, err = c.Get(canceled, "held", struct{}{})
		require.ErrorIs(t, err, context.Canceled)
		close(secRelease)
		require.NoError(t, <-secDone)

		// Closing key with canceled context is refused immediately.
		closeEntered := make(chan struct{})
		closeRelease := make(chan struct{})
		closingRes := &testRes{
			id: "closing",
			closeFn: func() error {
				close(closeEntered)
				<-closeRelease
				return nil
			},
		}
		_, _, err = c.Section(context.Background(), "closing", TryIfIdle, func(context.Context) (*testRes, error) {
			return closingRes, nil
		})
		require.NoError(t, err)
		rmDone := make(chan error, 1)
		go func() {
			_, _, rErr := c.Section(context.Background(), "closing", Exclusive, nil)
			rmDone <- rErr
		}()
		<-closeEntered
		_, err = c.Get(canceled, "closing", struct{}{})
		require.ErrorIs(t, err, context.Canceled)
		close(closeRelease)
		require.NoError(t, <-rmDone)
	})
}

func TestGet_LoaderErrorKeepsValueOwnership(t *testing.T) {
	errBoom := errors.New("partial failure")
	partial := &testRes{id: "partial"}

	c := New(func(context.Context, string, struct{}) (*testRes, error) {
		return partial, errBoom
	}, Options{})
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	v, err := c.Get(context.Background(), "k", struct{}{})
	require.ErrorIs(t, err, errBoom)
	assert.Nil(t, v)
	assert.Equal(t, int32(0), partial.closed.Load())
	assert.Equal(t, 0, c.Len())
}

func TestGet_LoaderPanicAndGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempt atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		okRes := &testRes{id: "ok"}

		var c *Cache[string, struct{}, *testRes]
		c = New(func(context.Context, string, struct{}) (*testRes, error) {
			switch attempt.Add(1) {
			case 1:
				close(started)
				<-release
				panic(hostilePanicVal{onString: func() string {
					_, _ = c.Peek("k", false)
					return "hostile-detail"
				}})
			case 2:
				runtime.Goexit()
				return nil, nil
			case 3:
				panic(hostilePanicVal{onString: func() string {
					panic("stringer boom")
				}})
			default:
				return okRes, nil
			}
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		err1 := make(chan error, 1)
		err2 := make(chan error, 1)
		go func() { _, e := c.Get(context.Background(), "k", struct{}{}); err1 <- e }()
		<-started
		go func() { _, e := c.Get(context.Background(), "k", struct{}{}); err2 <- e }()
		synctest.Wait()
		close(release)
		e1, e2 := <-err1, <-err2
		require.ErrorIs(t, e1, ErrLoadPanic)
		require.ErrorIs(t, e2, ErrLoadPanic)
		assert.Contains(t, e1.Error(), "hostile-detail")

		_, err := c.Get(context.Background(), "k", struct{}{})
		require.ErrorIs(t, err, ErrLoadPanic)

		_, err = c.Get(context.Background(), "k", struct{}{})
		require.ErrorIs(t, err, ErrLoadPanic)
		assert.Contains(t, err.Error(), "PANIC=String method")

		got, err := c.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)
		assert.Same(t, okRes, got)
	})
}

func TestGet_NilAndTypedNilValues(t *testing.T) {
	t.Run("pointer nil", func(t *testing.T) {
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			return nil, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()
		_, err := c.Get(context.Background(), "k", struct{}{})
		require.ErrorIs(t, err, ErrNilValue)
	})

	t.Run("interface untyped, typed nil, and unsafe.Pointer", func(t *testing.T) {
		x := 42
		c := New(func(_ context.Context, key string, _ struct{}) (any, error) {
			switch key {
			case "untyped":
				return nil, nil
			case "typed":
				var p *testRes
				return p, nil
			case "unsafe-nil":
				return unsafe.Pointer(nil), nil
			default:
				return unsafe.Pointer(&x), nil
			}
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, err := c.Get(context.Background(), "untyped", struct{}{})
		require.ErrorIs(t, err, ErrNilValue)
		_, err = c.Get(context.Background(), "typed", struct{}{})
		require.ErrorIs(t, err, ErrNilValue)
		_, err = c.Get(context.Background(), "unsafe-nil", struct{}{})
		require.ErrorIs(t, err, ErrNilValue)

		got, err := c.Get(context.Background(), "unsafe-ok", struct{}{})
		require.NoError(t, err)
		assert.Equal(t, unsafe.Pointer(&x), got)
	})

	t.Run("concrete unsafe.Pointer", func(t *testing.T) {
		x := 7
		c := New(func(_ context.Context, key string, _ struct{}) (unsafe.Pointer, error) {
			if key == "nil" {
				return nil, nil
			}
			return unsafe.Pointer(&x), nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, err := c.Get(context.Background(), "nil", struct{}{})
		require.ErrorIs(t, err, ErrNilValue)
		got, err := c.Get(context.Background(), "ok", struct{}{})
		require.NoError(t, err)
		assert.Equal(t, unsafe.Pointer(&x), got)
	})

	t.Run("slice nil vs empty non-nil", func(t *testing.T) {
		c := New(func(_ context.Context, key string, _ struct{}) ([]byte, error) {
			if key == "nil" {
				return nil, nil
			}
			return []byte{}, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, err := c.Get(context.Background(), "nil", struct{}{})
		require.ErrorIs(t, err, ErrNilValue)

		got, err := c.Get(context.Background(), "empty", struct{}{})
		require.NoError(t, err)
		assert.NotNil(t, got)
	})

	t.Run("zero primitive int allowed", func(t *testing.T) {
		c := New(func(context.Context, string, struct{}) (int, error) {
			return 0, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		got, err := c.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)
		assert.Equal(t, 0, got)
		assert.Equal(t, 1, c.Len())
	})
}

func TestGet_NilLoader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New[string, struct{}, *testRes](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, err := c.Get(context.Background(), "absent", struct{}{})
		require.ErrorIs(t, err, ErrMissing)

		tryEntered := make(chan struct{})
		tryRelease := make(chan bool)
		res := &testRes{
			id: "in",
			tryCloseFn: func(time.Duration) (bool, error) {
				close(tryEntered)
				return <-tryRelease, nil
			},
		}
		_, ran, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return res, nil
		})
		require.NoError(t, err)
		require.True(t, ran)

		rmDone := make(chan tryOut, 1)
		go func() {
			removed, rmErr := c.TryRemove("k")
			rmDone <- tryOut{removed: removed, err: rmErr}
		}()
		<-tryEntered

		getRes := make(chan resOut, 1)
		go func() {
			v, gErr := c.Get(context.Background(), "k", struct{}{})
			getRes <- resOut{val: v, err: gErr}
		}()
		synctest.Wait()

		tryRelease <- false
		ro := <-rmDone
		require.NoError(t, ro.err)
		assert.False(t, ro.removed)
		go1 := <-getRes
		require.NoError(t, go1.err)
		assert.Same(t, res, go1.val)

		tryEntered2 := make(chan struct{})
		tryRelease2 := make(chan bool)
		res.tryCloseFn = func(time.Duration) (bool, error) {
			close(tryEntered2)
			return <-tryRelease2, nil
		}
		go func() {
			removed, rmErr := c.TryRemove("k")
			rmDone <- tryOut{removed: removed, err: rmErr}
		}()
		<-tryEntered2

		getErr := make(chan error, 1)
		go func() {
			_, gErr := c.Get(context.Background(), "k", struct{}{})
			getErr <- gErr
		}()
		synctest.Wait()

		tryRelease2 <- true
		ro2 := <-rmDone
		require.NoError(t, ro2.err)
		assert.True(t, ro2.removed)
		require.ErrorIs(t, <-getErr, ErrMissing)
	})
}

func TestGet_UnlimitedRetriesAndVerdictBoundaries(t *testing.T) {
	t.Run("20 consecutive preempted flights under one live waiter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const preemptions = 20
			var attempts atomic.Int32
			started := make(chan int32, 1)
			proceed := make(chan struct{})
			finalRes := &testRes{id: "final"}

			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				n := attempts.Add(1)
				if n <= preemptions {
					started <- n
					<-ctx.Done()
					return nil, ctx.Err()
				}
				<-proceed
				return finalRes, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			gotCh := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				gotCh <- resOut{val: v, err: err}
			}()

			for range preemptions {
				<-started
				_, _, err := c.Section(context.Background(), "k", Exclusive, nil)
				require.NoError(t, err)
			}
			close(proceed)
			out := <-gotCh
			require.NoError(t, out.err)
			assert.Same(t, finalRes, out.val)
			assert.Equal(t, int32(preemptions+1), attempts.Load())
		})
	})

	t.Run("starter cancellation preserves flight for live joiner", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			finalRes := &testRes{id: "ok"}

			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				attempts.Add(1)
				close(started)
				<-release
				return finalRes, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			starterCtx, cancelStarter := context.WithCancel(context.Background())
			starterErr := make(chan error, 1)
			go func() {
				_, err := c.Get(starterCtx, "k", struct{}{})
				starterErr <- err
			}()
			<-started

			joinerCh := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				joinerCh <- resOut{val: v, err: err}
			}()
			synctest.Wait()

			cancelStarter()
			require.ErrorIs(t, <-starterErr, context.Canceled)

			close(release)
			out := <-joinerCh
			require.NoError(t, out.err)
			assert.Same(t, finalRes, out.val)
			assert.Equal(t, int32(1), attempts.Load())
		})
	})

	t.Run("internal DeadlineExceeded with live workCtx is a single-attempt verdict", func(t *testing.T) {
		var attempts atomic.Int32
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			attempts.Add(1)
			return nil, context.DeadlineExceeded
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, err := c.Get(context.Background(), "k", struct{}{})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, int32(1), attempts.Load())
	})

	t.Run("cancellation after sample and before commit preserves genuine verdict", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			errGenuine := errors.New("genuine backend error")
			var attempts atomic.Int32
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				attempts.Add(1)
				return nil, errGenuine
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			// Install a joinable flight and park a real Get waiter on it, then revoke and
			// cancel workCtx before finishLoad commits a pre-sampled genuine error.
			workCtx, workCancel := context.WithCancel(c.root)
			f := &flight[*testRes]{cancel: workCancel}
			c.mu.Lock()
			tk := c.locks.share("k", f)
			c.work.Add(1)
			c.mu.Unlock()

			gotCh := make(chan error, 1)
			go func() {
				_, err := c.Get(context.Background(), "k", struct{}{})
				gotCh <- err
			}()
			synctest.Wait()

			c.mu.Lock()
			revoked := c.locks.revoke("k")
			c.mu.Unlock()
			require.Same(t, f, revoked)
			workCancel()

			c.finishLoad(
				loadJob[string, struct{}, *testRes]{
					workCtx: workCtx,
					ticket:  tk,
					flight:  f,
					key:     "k",
				},
				loadOutcome[*testRes]{
					err:       errGenuine,
					ctxLive:   true,
					completed: true,
				},
			)

			require.ErrorIs(t, <-gotCh, errGenuine)
			assert.Equal(t, int32(0), attempts.Load())
		})
	})

	t.Run("cancellation before sample retries cleanly without foreign error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			errAborted := errors.New("wrapped cancel error")
			okRes := &testRes{id: "fresh"}
			var attempts atomic.Int32
			var c *Cache[string, struct{}, *testRes]

			c = New(func(context.Context, string, struct{}) (*testRes, error) {
				if attempts.Add(1) == 1 {
					// Simulate revocation cancelling workCtx right before sample runs.
					c.mu.Lock()
					cancelFn := c.locks.revoke("k").cancel
					c.mu.Unlock()
					cancelFn()
					return nil, errAborted
				}
				return okRes, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			got, err := c.Get(context.Background(), "k", struct{}{})
			require.NoError(t, err)
			assert.Same(t, okRes, got)
			assert.Equal(t, int32(2), attempts.Load())
		})
	})
}

func TestGet_DelayedVerdict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errOrig := errors.New("genuine flight failure")
		freshRes := &testRes{id: "fresh"}
		var attempts atomic.Int32
		started := make(chan struct{})
		releaseLoad := make(chan struct{})
		hitEntered := make(chan struct{})
		releaseHit := make(chan struct{})
		var blockOnce atomic.Bool
		blockOnce.Store(true)

		hitCounter := &hostileCounter{
			onInc: func() {
				if blockOnce.Swap(false) {
					close(hitEntered)
					<-releaseHit
				}
			},
		}

		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			if attempts.Add(1) == 1 {
				close(started)
				<-releaseLoad
				return nil, errOrig
			}
			return freshRes, nil
		}, Options{Metrics: &PrometheusCollectors{Hit: hitCounter}})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		// Getter 1 starts flight 1.
		g1Err := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "k", struct{}{})
			g1Err <- err
		}()
		<-started

		// Getter 2 joins flight 1 and pauses after registration inside Hit.Inc().
		g2Err := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "k", struct{}{})
			g2Err <- err
		}()
		<-hitEntered

		// Flight 1 fails with errOrig; an Exclusive section and a fresh Get publish freshRes.
		close(releaseLoad)
		require.ErrorIs(t, <-g1Err, errOrig)

		_, ran, err := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
			return nil, nil
		})
		require.NoError(t, err)
		require.True(t, ran)

		got3, err := c.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)
		require.Same(t, freshRes, got3)

		// Unblock Getter 2 while c.ready["k"] holds freshRes; it must still receive errOrig.
		close(releaseHit)
		require.ErrorIs(t, <-g2Err, errOrig)
	})
}

func TestGet_CancelledSuccessfulPullDisposesLateValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		releasePull := make(chan struct{})
		lateVal := &testRes{id: "late"}
		seedVal := &testRes{id: "seed"}

		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			close(started)
			<-releasePull
			return lateVal, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		gotCh := make(chan resOut, 1)
		go func() {
			v, err := c.Get(context.Background(), "k", struct{}{})
			gotCh <- resOut{val: v, err: err}
		}()
		<-started

		secDone := make(chan secOut, 1)
		go func() {
			v, ran, err := c.Section(context.Background(), "k", IfAbsent, func(context.Context) (*testRes, error) {
				assert.Equal(t, int32(1), lateVal.closed.Load())
				return seedVal, nil
			})
			secDone <- secOut{val: v, ran: ran, err: err}
		}()
		synctest.Wait()

		close(releasePull)
		so := <-secDone
		require.NoError(t, so.err)
		assert.True(t, so.ran)
		assert.Same(t, seedVal, so.val)

		goOut := <-gotCh
		require.NoError(t, goOut.err)
		assert.Same(t, seedVal, goOut.val)
		assert.Equal(t, int32(1), lateVal.closed.Load())
	})
}

func TestReads_PeekPickSnapshotLen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var failNext atomic.Bool
		r1 := &testRes{id: "r1"}

		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			close(started)
			<-release
			if failNext.Load() {
				return nil, errors.New("boom")
			}
			return r1, nil
		}, Options{})

		_, st := c.Peek("a", false)
		assert.Equal(t, Miss, st)
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := c.Pick(canceled, "a")
		require.ErrorIs(t, err, ErrMissing)

		doneGet := make(chan error, 1)
		go func() {
			_, gErr := c.Get(context.Background(), "a", struct{}{})
			doneGet <- gErr
		}()
		<-started

		_, st = c.Peek("a", false)
		assert.Equal(t, Busy, st)
		assert.Equal(t, 0, c.Len())
		assert.Empty(t, c.Snapshot())

		_, err = c.Pick(canceled, "a")
		require.ErrorIs(t, err, context.Canceled)

		pickCh := make(chan resOut, 1)
		go func() {
			v, pErr := c.Pick(context.Background(), "a")
			pickCh <- resOut{val: v, err: pErr}
		}()
		synctest.Wait()
		close(release)
		require.NoError(t, <-doneGet)
		po := <-pickCh
		require.NoError(t, po.err)
		assert.Same(t, r1, po.val)

		v, st := c.Peek("a", true)
		assert.Equal(t, Hit, st)
		assert.Same(t, r1, v)
		assert.Equal(t, 1, c.Len())

		v, err = c.Pick(canceled, "a")
		require.NoError(t, err)
		assert.Same(t, r1, v)

		snap := c.Snapshot()
		assert.Equal(t, map[string]*testRes{"a": r1}, snap)

		// Peek, Pick, and Len while entry is actively closing.
		closeEntered := make(chan struct{})
		closeRelease := make(chan struct{})
		r1.closeFn = func() error {
			close(closeEntered)
			<-closeRelease
			return nil
		}
		rmDone := make(chan error, 1)
		go func() {
			_, _, rErr := c.Section(context.Background(), "a", Exclusive, nil)
			rmDone <- rErr
		}()
		<-closeEntered
		_, st = c.Peek("a", false)
		assert.Equal(t, Busy, st)
		assert.Equal(t, 0, c.Len())
		pickClosingErr := make(chan error, 1)
		go func() {
			_, pErr := c.Pick(context.Background(), "a")
			pickClosingErr <- pErr
		}()
		synctest.Wait()
		close(closeRelease)
		require.NoError(t, <-rmDone)
		require.ErrorIs(t, <-pickClosingErr, ErrMissing)
		assert.Len(t, snap, 1)

		// Pick does not inherit a failed flight's error; it returns ErrMissing.
		started = make(chan struct{})
		release = make(chan struct{})
		failNext.Store(true)
		go func() {
			_, gErr := c.Get(context.Background(), "b", struct{}{})
			doneGet <- gErr
		}()
		<-started
		pickErrCh := make(chan error, 1)
		go func() {
			_, pErr := c.Pick(context.Background(), "b")
			pickErrCh <- pErr
		}()
		synctest.Wait()
		close(release)
		require.Error(t, <-doneGet)
		require.ErrorIs(t, <-pickErrCh, ErrMissing)

		// Mid-wait cancellation on Pick and Get behind a private Exclusive section.
		secEntered := make(chan struct{})
		secRelease := make(chan struct{})
		secDone := make(chan error, 1)
		go func() {
			_, _, sErr := c.Section(context.Background(), "mid", Exclusive, func(context.Context) (*testRes, error) {
				close(secEntered)
				<-secRelease
				return nil, nil
			})
			secDone <- sErr
		}()
		<-secEntered

		pickCancelCtx, cancelPick := context.WithCancel(context.Background())
		getCancelCtx, cancelGet := context.WithCancel(context.Background())
		pickMidErr := make(chan error, 1)
		getMidErr := make(chan error, 1)
		go func() { _, pErr := c.Pick(pickCancelCtx, "mid"); pickMidErr <- pErr }()
		go func() { _, gErr := c.Get(getCancelCtx, "mid", struct{}{}); getMidErr <- gErr }()
		synctest.Wait()

		cancelPick()
		cancelGet()
		require.ErrorIs(t, <-pickMidErr, context.Canceled)
		require.ErrorIs(t, <-getMidErr, context.Canceled)
		close(secRelease)
		require.NoError(t, <-secDone)

		// Pick blocked on a busy key wakes promptly with ErrClosed on Close.
		started = make(chan struct{})
		release = make(chan struct{})
		go func() {
			_, gErr := c.Get(context.Background(), "c", struct{}{})
			doneGet <- gErr
		}()
		<-started
		pickCloseCh := make(chan error, 1)
		go func() {
			_, pErr := c.Pick(context.Background(), "c")
			pickCloseCh <- pErr
		}()
		synctest.Wait()
		closeDone := make(chan error, 1)
		go func() { closeDone <- c.Close(context.Background()) }()
		require.ErrorIs(t, <-pickCloseCh, ErrClosed)
		require.ErrorIs(t, <-doneGet, ErrClosed)
		close(release)
		require.NoError(t, <-closeDone)

		_, st = c.Peek("a", false)
		assert.Equal(t, Closed, st)
		_, err = c.Pick(context.Background(), "a")
		require.ErrorIs(t, err, ErrClosed)
		_, err = c.Get(context.Background(), "a", struct{}{})
		require.ErrorIs(t, err, ErrClosed)
		assert.Empty(t, c.Snapshot())
	})
}

func TestGetAndPeek_ZeroAllocsOnHit(t *testing.T) {
	res := &testRes{id: "hot"}
	c := New(func(context.Context, string, struct{}) (*testRes, error) {
		return res, nil
	}, Options{})
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	_, err := c.Get(context.Background(), "k", struct{}{})
	require.NoError(t, err)

	ctx := context.Background()
	var badGet, badCustom, badPeek bool
	getAllocs := testing.AllocsPerRun(1000, func() {
		v, gErr := c.Get(ctx, "k", struct{}{})
		if gErr != nil || v != res {
			badGet = true
		}
	})
	require.False(t, badGet)
	assert.Equal(t, 0.0, getAllocs)

	customCtx, _ := newCustomDoneCtx()
	customAllocs := testing.AllocsPerRun(1000, func() {
		v, gErr := c.Get(customCtx, "k", struct{}{})
		if gErr != nil || v != res {
			badCustom = true
		}
	})
	require.False(t, badCustom)
	assert.Equal(t, 0.0, customAllocs)

	peekAllocs := testing.AllocsPerRun(1000, func() {
		v, st := c.Peek("k", true)
		if st != Hit || v != res {
			badPeek = true
		}
	})
	require.False(t, badPeek)
	assert.Equal(t, 0.0, peekAllocs)
}

func TestGet_NoPropagationGoroutinesOnCustomCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		res := &testRes{id: "shared"}
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			close(started)
			<-release
			return res, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		const waiters = 1000
		baseG := runtime.NumGoroutine()

		results := make([]resOut, waiters)
		var doneWg sync.WaitGroup
		doneWg.Add(waiters)
		cancels := make([]func(error), waiters)
		for i := range waiters {
			ctx, cancel := newCustomDoneCtx()
			cancels[i] = cancel
			go func() {
				defer doneWg.Done()
				v, err := c.Get(ctx, "k", struct{}{})
				results[i] = resOut{val: v, err: err}
			}()
		}
		<-started
		synctest.Wait()

		c.mu.Lock()
		registered := c.locks.front("k").shared.waiters
		c.mu.Unlock()
		require.Equal(t, waiters, registered)

		// Cancel one custom-Done waiter to confirm cancellation works without helper goroutines.
		cancels[0](context.Canceled)
		synctest.Wait()
		peakG := runtime.NumGoroutine()

		close(release)
		doneWg.Wait()

		require.ErrorIs(t, results[0].err, context.Canceled)
		for i := 1; i < waiters; i++ {
			require.NoError(t, results[i].err)
			assert.Same(t, res, results[i].val)
		}
		slack := min(waiters/2, max(30, runtime.GOMAXPROCS(0)*2))
		assert.Less(t, peakG-baseG, waiters+slack)
	})
}

func TestReentrant_DirectDerivedAndCrossCache(t *testing.T) {
	var c *Cache[string, struct{}, *testRes]
	resA := &testRes{id: "A"}
	resB := &testRes{id: "B"}
	otherCache := New(func(context.Context, string, struct{}) (*testRes, error) {
		return &testRes{id: "other-A"}, nil
	}, Options{})
	defer func() { require.NoError(t, otherCache.Close(context.Background())) }()

	c = New(func(ctx context.Context, key string, _ struct{}) (*testRes, error) {
		if key == "B" {
			return resB, nil
		}
		derived, cancel := context.WithCancel(ctx)
		defer cancel()

		_, err := c.Get(ctx, "A", struct{}{})
		assert.ErrorIs(t, err, ErrReentrant)
		_, err = c.Get(derived, "A", struct{}{})
		assert.ErrorIs(t, err, ErrReentrant)
		_, err = c.Pick(derived, "A")
		assert.ErrorIs(t, err, ErrReentrant)
		_, _, err = c.Section(derived, "A", Exclusive, nil)
		assert.ErrorIs(t, err, ErrReentrant)
		assert.ErrorIs(t, c.RemoveSame(derived, "A", resA), ErrReentrant)
		assert.NoError(t, ctx.Err())

		// Peek and unsuccessful TryIfIdle remain safe.
		_, st := c.Peek("A", false)
		assert.Equal(t, Busy, st)
		_, ran, err := c.Section(derived, "A", TryIfIdle, func(context.Context) (*testRes, error) {
			return nil, nil
		})
		assert.ErrorIs(t, err, ErrBusy)
		assert.False(t, ran)

		// Cross-key Get on same cache and same-key Get on a different cache succeed.
		b, err := c.Get(derived, "B", struct{}{})
		assert.NoError(t, err)
		assert.Same(t, resB, b)
		otherV, err := otherCache.Get(derived, "A", struct{}{})
		assert.NoError(t, err)
		assert.NotNil(t, otherV)
		return resA, nil
	}, Options{})
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	got, err := c.Get(context.Background(), "A", struct{}{})
	require.NoError(t, err)
	assert.Same(t, resA, got)

	// Closing A while reading B succeeds without lock inversion.
	resA.closeFn = func() error {
		b, bErr := c.Get(context.Background(), "B", struct{}{})
		assert.NoError(t, bErr)
		assert.Same(t, resB, b)
		return nil
	}
	_, _, err = c.Section(context.Background(), "A", Exclusive, nil)
	require.NoError(t, err)

	// Re-entrancy inside Section callback is detected directly, across nested keys,
	// and across nested caches.
	_, ran, err := c.Section(context.Background(), "S", Exclusive, func(secCtx context.Context) (*testRes, error) {
		_, gErr := c.Get(secCtx, "S", struct{}{})
		require.ErrorIs(t, gErr, ErrReentrant)
		_, _, sErr := c.Section(secCtx, "S", IfAbsent, func(context.Context) (*testRes, error) {
			return nil, nil
		})
		require.ErrorIs(t, sErr, ErrReentrant)
		_, tryRan, tryErr := c.Section(secCtx, "S", TryIfIdle, func(context.Context) (*testRes, error) {
			return nil, nil
		})
		require.ErrorIs(t, tryErr, ErrBusy)
		assert.False(t, tryRan)

		// Same-cache nested section: c[S] -> c[T] -> c[S].
		_, nestedRan, nestedErr := c.Section(secCtx, "T", Exclusive, func(innerCtx context.Context) (*testRes, error) {
			_, recErr := c.Get(innerCtx, "S", struct{}{})
			require.ErrorIs(t, recErr, ErrReentrant)
			_, recPickErr := c.Pick(innerCtx, "S")
			require.ErrorIs(t, recPickErr, ErrReentrant)
			_, _, recSecErr := c.Section(innerCtx, "S", Exclusive, nil)
			require.ErrorIs(t, recSecErr, ErrReentrant)
			require.ErrorIs(t, c.RemoveSame(innerCtx, "S", resA), ErrReentrant)
			return nil, nil
		})
		require.NoError(t, nestedErr)
		assert.True(t, nestedRan)

		// Cross-cache nested section: outer[S] -> otherCache[X] -> outer[S].
		_, crossRan, crossErr := otherCache.Section(secCtx, "X", Exclusive, func(otherCtx context.Context) (*testRes, error) {
			_, recErr := c.Get(otherCtx, "S", struct{}{})
			require.ErrorIs(t, recErr, ErrReentrant)
			return nil, nil
		})
		require.NoError(t, crossErr)
		assert.True(t, crossRan)
		return nil, nil
	})
	require.NoError(t, err)
	assert.True(t, ran)

	// Cross-cache re-entrancy starting from an outer Get loader: outer[L] -> otherCache[Y] -> outer[L].
	var outerL *Cache[string, struct{}, *testRes]
	outerL = New(func(loadCtx context.Context, _ string, _ struct{}) (*testRes, error) {
		_, _, sErr := otherCache.Section(loadCtx, "Y", Exclusive, func(otherCtx context.Context) (*testRes, error) {
			_, recErr := outerL.Get(otherCtx, "L", struct{}{})
			assert.ErrorIs(t, recErr, ErrReentrant)
			return nil, nil
		})
		assert.NoError(t, sErr)
		return &testRes{id: "L"}, nil
	}, Options{})
	defer func() { require.NoError(t, outerL.Close(context.Background())) }()
	lVal, err := outerL.Get(context.Background(), "L", struct{}{})
	require.NoError(t, err)
	assert.NotNil(t, lVal)
}

func TestUnpinnedResourceGateWithNestedLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Unpinned value uses its own gate; Exclusive removal blocks on the gate while the
		// gate holder performs a nested Peek without cache-level deadlock.
		gateRelease := make(chan struct{})
		closeEntered := make(chan struct{})
		var closing atomic.Bool
		res := &testRes{
			id: "gated",
			closeFn: func() error {
				closing.Store(true)
				close(closeEntered)
				<-gateRelease
				return nil
			},
		}
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			return res, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		got, err := c.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)
		require.Same(t, res, got)

		evictDone := make(chan error, 1)
		go func() {
			_, _, sErr := c.Section(context.Background(), "k", Exclusive, nil)
			evictDone <- sErr
		}()
		<-closeEntered

		// Holder checks non-blocking Peek while eviction awaits the resource gate.
		_, st := c.Peek("k", false)
		assert.Equal(t, Busy, st)
		assert.True(t, closing.Load())

		close(gateRelease)
		require.NoError(t, <-evictDone)
		assert.Equal(t, int32(1), res.closed.Load())
	})
}

func TestNilCtxNormalization(t *testing.T) {
	res := &testRes{id: "ok"}
	c := New(func(context.Context, string, struct{}) (*testRes, error) {
		return res, nil
	}, Options{})

	var nilCtx context.Context
	got, err := c.Get(nilCtx, "k", struct{}{})
	require.NoError(t, err)
	assert.Same(t, res, got)

	picked, err := c.Pick(nilCtx, "k")
	require.NoError(t, err)
	assert.Same(t, res, picked)

	got, ran, err := c.Section(nilCtx, "k", IfIdle, func(context.Context) (*testRes, error) {
		return nil, nil
	})
	require.NoError(t, err)
	assert.False(t, ran)
	assert.Same(t, res, got)

	require.NoError(t, c.RemoveSame(nilCtx, "k", res))
	require.NoError(t, c.Close(nilCtx))
}
