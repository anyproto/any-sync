package ocache2

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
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
			c.mu.Lock()
			head := c.locks.front("k")
			var headShared *flight[*testRes]
			if head != nil {
				headShared = head.shared
			}
			c.mu.Unlock()
			require.NotNil(t, head)
			assert.Nil(t, headShared)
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
		var loadCalls atomic.Int32

		c := New(func(ctx context.Context, _ string, in loadInput) (*testRes, error) {
			loadCalls.Add(1)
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
		assert.Equal(t, int32(1), loadCalls.Load())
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
		synctest.Wait()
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
	require.NoError(t, c.Close(context.Background()))
	assert.Equal(t, int32(0), partial.closed.Load())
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
					// Key must already be released before panic formatting runs.
					_, st := c.Peek("k", false)
					assert.Equal(t, Miss, st)
					_, pickErr := c.Pick(context.Background(), "k")
					assert.ErrorIs(t, pickErr, ErrMissing)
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

func TestGet_SharedPanicErrorConcurrentFormatting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := 0
		started := make(chan struct{})
		release := make(chan struct{})
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			close(started)
			<-release
			panic(statefulStringer{n: &n})
		}, Options{Logger: zap.NewNop()})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		e1 := make(chan error, 1)
		e2 := make(chan error, 1)
		go func() { _, e := c.Get(context.Background(), "k", struct{}{}); e1 <- e }()
		<-started
		go func() { _, e := c.Get(context.Background(), "k", struct{}{}); e2 <- e }()
		synctest.Wait()
		close(release)

		err1, err2 := <-e1, <-e2
		require.ErrorIs(t, err1, ErrLoadPanic)
		assert.Same(t, err1, err2)

		var wg sync.WaitGroup
		msgs := make([]string, 3)
		for i, fn := range []func() string{
			func() string { return err1.Error() },
			func() string { return err2.Error() },
			func() string { return fmt.Sprintf("%#v", err1) },
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				msgs[i] = fn()
			}()
		}
		wg.Wait()
		assert.Equal(t, msgs[0], msgs[1])
		assert.Equal(t, msgs[0], msgs[2])
		assert.Contains(t, msgs[0], "stateful")
		assert.Equal(t, 1, n)
	})
}

func TestGet_LoaderPanicStackLogging(t *testing.T) {
	t.Run("shared panic logs once at Error with stack; Goexit logs once; ordinary error and ErrNilValue emit nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			started := make(chan struct{})
			release := make(chan struct{})
			errBoom := errors.New("ordinary load failure")
			var mode atomic.Int32

			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				switch mode.Load() {
				case 1:
					close(started)
					<-release
					panic("boom-detail")
				case 2:
					runtime.Goexit()
					return nil, nil
				case 3:
					return nil, errBoom
				default:
					return nil, nil
				}
			}, Options{Logger: zap.New(core)})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			// Ordinary error and ErrNilValue emit no Error log.
			mode.Store(3)
			_, err := c.Get(context.Background(), "err-key", struct{}{})
			require.ErrorIs(t, err, errBoom)
			mode.Store(4)
			_, err = c.Get(context.Background(), "nil-key", struct{}{})
			require.ErrorIs(t, err, ErrNilValue)
			synctest.Wait()
			assert.Empty(t, logs.All())

			// Shared flight with two getters logs loader panic exactly once with stack.
			mode.Store(1)
			e1 := make(chan error, 1)
			e2 := make(chan error, 1)
			go func() { _, gErr := c.Get(context.Background(), "k", struct{}{}); e1 <- gErr }()
			<-started
			go func() { _, gErr := c.Get(context.Background(), "k", struct{}{}); e2 <- gErr }()
			synctest.Wait()
			close(release)

			require.ErrorIs(t, <-e1, ErrLoadPanic)
			require.ErrorIs(t, <-e2, ErrLoadPanic)
			synctest.Wait()

			entries := logs.TakeAll()
			require.Len(t, entries, 1)
			assert.Equal(t, zap.ErrorLevel, entries[0].Level)
			assert.Equal(t, "loader panicked", entries[0].Message)
			assert.Equal(t, "k", entries[0].ContextMap()["key"])
			assert.Contains(t, entries[0].ContextMap()["error"], "boom-detail")
			stackStr, _ := entries[0].ContextMap()["stack"].(string)
			assert.Contains(t, stackStr, "TestGet_LoaderPanicStackLogging")

			// Abnormal runtime.Goexit also logs once at Error with a stack trace.
			mode.Store(2)
			_, err = c.Get(context.Background(), "goexit-key", struct{}{})
			require.ErrorIs(t, err, ErrLoadPanic)
			synctest.Wait()

			entries = logs.TakeAll()
			require.Len(t, entries, 1)
			assert.Equal(t, zap.ErrorLevel, entries[0].Level)
			assert.Equal(t, "loader panicked", entries[0].Message)
			assert.Equal(t, "goexit-key", entries[0].ContextMap()["key"])
			assert.Contains(t, entries[0].ContextMap()["error"], ErrLoadPanic.Error())
			goexitStack, _ := entries[0].ContextMap()["stack"].(string)
			assert.Contains(t, goexitStack, "TestGet_LoaderPanicStackLogging")
		})
	})

	t.Run("non-string pointer key logs key_type cleanly under race", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			c := New(func(context.Context, *int, struct{}) (*testRes, error) {
				panic("ptr-key-boom")
			}, Options{Logger: zap.New(core)})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			k := new(int)
			_, err := c.Get(context.Background(), k, struct{}{})
			require.ErrorIs(t, err, ErrLoadPanic)
			*k = 42
			synctest.Wait()

			entries := logs.All()
			require.Len(t, entries, 1)
			assert.Equal(t, zap.ErrorLevel, entries[0].Level)
			assert.Equal(t, "*int", entries[0].ContextMap()["key_type"])
			_, hasKey := entries[0].ContextMap()["key"]
			assert.False(t, hasKey)
		})
	})

	t.Run("encoding core formats hostile panic value after releasing key without deadlocking", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var buf syncBuffer
			encCore := zapcore.NewCore(
				zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
				zapcore.AddSync(&buf),
				zap.ErrorLevel,
			)
			var (
				c        *Cache[string, struct{}, *testRes]
				calls    atomic.Int32
				pickDone atomic.Bool
			)
			c = New(func(context.Context, string, struct{}) (*testRes, error) {
				panic(hostilePanicVal{onString: func() string {
					calls.Add(1)
					_, st := c.Peek("k", false)
					assert.Equal(t, Miss, st)
					_, pErr := c.Pick(context.Background(), "k")
					assert.ErrorIs(t, pErr, ErrMissing)
					pickDone.Store(true)
					return "hostile-logged"
				}})
			}, Options{Logger: zap.New(encCore)})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			_, err := c.Get(context.Background(), "k", struct{}{})
			require.ErrorIs(t, err, ErrLoadPanic)
			synctest.Wait()
			assert.True(t, pickDone.Load())
			assert.Contains(t, err.Error(), "hostile-logged")
			assert.Equal(t, int32(1), calls.Load())
			logged := buf.String()
			assert.Contains(t, logged, "loader panicked")
			assert.Contains(t, logged, "hostile-logged")
			assert.Contains(t, logged, "TestGet_LoaderPanicStackLogging")
		})
	})

	t.Run("zero-value, panicking, and blocking log sinks do not hold key or block Close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for _, l := range []*zap.Logger{
				{},
				zap.New(&hookZapCore{onWrite: func(zapcore.Entry, []zapcore.Field) error { panic("core boom") }}),
			} {
				c := New(func(context.Context, string, struct{}) (*testRes, error) {
					panic("sink-panic")
				}, Options{Logger: l})
				_, err := c.Get(context.Background(), "k", struct{}{})
				require.ErrorIs(t, err, ErrLoadPanic)
				synctest.Wait()
				require.NoError(t, c.Close(context.Background()))
			}

			logEntered := make(chan struct{})
			logRelease := make(chan struct{})
			var logDone atomic.Bool
			core := &hookZapCore{
				onWrite: func(zapcore.Entry, []zapcore.Field) error {
					close(logEntered)
					<-logRelease
					logDone.Store(true)
					return nil
				},
			}
			var attempt atomic.Int32
			fresh := &testRes{id: "fresh"}
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				if attempt.Add(1) == 1 {
					panic("first-panic")
				}
				return fresh, nil
			}, Options{Logger: zap.New(core)})

			_, err := c.Get(context.Background(), "k", struct{}{})
			require.ErrorIs(t, err, ErrLoadPanic)
			<-logEntered

			got, err := c.Get(context.Background(), "k", struct{}{})
			require.NoError(t, err)
			assert.Same(t, fresh, got)

			shortCtx, shortCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer shortCancel()
			require.NoError(t, c.Close(shortCtx))
			assert.False(t, logDone.Load())

			close(logRelease)
			synctest.Wait()
			assert.True(t, logDone.Load())
		})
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
		cols := NewPrometheusCollectors("nil", "loader", nil)
		c := New[string, struct{}, *testRes](nil, Options{Metrics: &cols})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, err := c.Get(context.Background(), "absent", struct{}{})
		require.ErrorIs(t, err, ErrMissing)
		assert.Equal(t, 1.0, counterVal(cols.Miss))

		// Cancelled ctx on a settled nil-loader absence returns ErrMissing and counts a miss.
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = c.Get(canceled, "absent", struct{}{})
		require.ErrorIs(t, err, ErrMissing)
		assert.Equal(t, 2.0, counterVal(cols.Miss))

		// Cancelled ctx on a busy key refuses waiting with ctx.Err() without counting a miss.
		secEntered := make(chan struct{})
		secRelease := make(chan struct{})
		secDone := make(chan error, 1)
		go func() {
			_, _, sErr := c.Section(context.Background(), "busy", Exclusive, func(context.Context) (*testRes, error) {
				close(secEntered)
				<-secRelease
				return nil, nil
			})
			secDone <- sErr
		}()
		<-secEntered
		_, err = c.Get(canceled, "busy", struct{}{})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 2.0, counterVal(cols.Miss))
		close(secRelease)
		require.NoError(t, <-secDone)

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
		assert.Equal(t, 1.0, counterVal(cols.Hit))
		assert.Equal(t, 2.0, counterVal(cols.Miss))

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
		assert.Equal(t, 1.0, counterVal(cols.Hit))
		assert.Equal(t, 3.0, counterVal(cols.Miss))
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

func TestGet_RetiredFlightResultRetriesOrSeesReplacement(t *testing.T) {
	t.Run("reloads when watcher removes flight result before joiner reads it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r1 := &testRes{id: "r1"}
			r2 := &testRes{id: "r2"}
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
					return r1, nil
				}
				return r2, nil
			}, Options{Metrics: &PrometheusCollectors{Hit: hitCounter}})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			g1 := make(chan resOut, 1)
			go func() { v, err := c.Get(context.Background(), "k", struct{}{}); g1 <- resOut{val: v, err: err} }()
			<-started

			g2 := make(chan resOut, 1)
			go func() { v, err := c.Get(context.Background(), "k", struct{}{}); g2 <- resOut{val: v, err: err} }()
			<-hitEntered

			close(releaseLoad)
			o1 := <-g1
			require.NoError(t, o1.err)
			require.Same(t, r1, o1.val)

			// Watcher removes and closes r1 before g2 wakes in waitFlight.
			require.NoError(t, c.RemoveSame(context.Background(), "k", r1))
			assert.Equal(t, int32(1), r1.closed.Load())

			close(releaseHit)
			o2 := <-g2
			require.NoError(t, o2.err)
			assert.Same(t, r2, o2.val)
			assert.Equal(t, int32(2), attempts.Load())
		})
	})

	t.Run("returns replacement when flight result was removed and replaced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r1 := &testRes{id: "r1"}
			rSeed := &testRes{id: "seed"}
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
				attempts.Add(1)
				close(started)
				<-releaseLoad
				return r1, nil
			}, Options{Metrics: &PrometheusCollectors{Hit: hitCounter}})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			g1 := make(chan resOut, 1)
			go func() { v, err := c.Get(context.Background(), "k", struct{}{}); g1 <- resOut{val: v, err: err} }()
			<-started

			g2 := make(chan resOut, 1)
			go func() { v, err := c.Get(context.Background(), "k", struct{}{}); g2 <- resOut{val: v, err: err} }()
			<-hitEntered

			close(releaseLoad)
			o1 := <-g1
			require.NoError(t, o1.err)
			require.Same(t, r1, o1.val)

			require.NoError(t, c.RemoveSame(context.Background(), "k", r1))
			_, ran, err := c.Section(context.Background(), "k", IfAbsent, func(context.Context) (*testRes, error) {
				return rSeed, nil
			})
			require.NoError(t, err)
			require.True(t, ran)

			close(releaseHit)
			o2 := <-g2
			require.NoError(t, o2.err)
			assert.Same(t, rSeed, o2.val)
			assert.Equal(t, int32(1), attempts.Load())
		})
	})
}

func TestGet_RevokedLoadKeepsKeyAndClearsSharing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		errLate := errors.New("late revoked close fail")
		lateVal := &testRes{id: "late", closeFn: func() error { return errLate }}
		freshVal := &testRes{id: "fresh"}

		var loadCalls atomic.Int32
		started1 := make(chan struct{})
		release1 := make(chan struct{})

		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			if loadCalls.Add(1) == 1 {
				close(started1)
				<-release1
				return lateVal, nil
			}
			return freshVal, nil
		}, Options{Logger: zap.New(core)})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		ctx1, cancel1 := context.WithCancel(context.Background())
		g1Err := make(chan error, 1)
		go func() { _, e := c.Get(ctx1, "k", struct{}{}); g1Err <- e }()
		<-started1

		cancel1()
		require.ErrorIs(t, <-g1Err, context.Canceled)

		// Abandoned flight must no longer be joinable, yet must still retain the key.
		c.mu.Lock()
		head := c.locks.front("k")
		var shared *flight[*testRes]
		if head != nil {
			shared = head.shared
		}
		c.mu.Unlock()
		require.NotNil(t, head)
		assert.Nil(t, shared)

		g2 := make(chan resOut, 1)
		go func() { v, e := c.Get(context.Background(), "k", struct{}{}); g2 <- resOut{val: v, err: e} }()
		synctest.Wait()
		assert.Equal(t, int32(1), loadCalls.Load())

		close(release1)
		o2 := <-g2
		require.NoError(t, o2.err)
		assert.Same(t, freshVal, o2.val)
		assert.Equal(t, int32(2), loadCalls.Load())
		assert.Equal(t, int32(1), lateVal.closed.Load())
		synctest.Wait()

		entries := logs.All()
		require.Len(t, entries, 1)
		assert.Equal(t, zap.WarnLevel, entries[0].Level)
		assert.Equal(t, "k", entries[0].ContextMap()["key"])
		assert.Contains(t, entries[0].ContextMap()["error"], errLate.Error())
	})

	t.Run("clean revoked late-load close emits no warning", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			started := make(chan struct{})
			release := make(chan struct{})
			lateVal := &testRes{id: "late-clean"}
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				close(started)
				<-release
				return lateVal, nil
			}, Options{Logger: zap.New(core)})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			ctx1, cancel1 := context.WithCancel(context.Background())
			g1Err := make(chan error, 1)
			go func() { _, e := c.Get(ctx1, "k", struct{}{}); g1Err <- e }()
			<-started
			cancel1()
			require.ErrorIs(t, <-g1Err, context.Canceled)

			close(release)
			synctest.Wait()
			assert.Equal(t, int32(1), lateVal.closed.Load())
			assert.Empty(t, logs.All())
		})
	})

	t.Run("encoding core formats late panic after releasing key without deadlocking", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var buf syncBuffer
			encCore := zapcore.NewCore(
				zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
				zapcore.AddSync(&buf),
				zap.WarnLevel,
			)
			var (
				c         *Cache[string, struct{}, *testRes]
				loadCalls atomic.Int32
				pickDone  atomic.Bool
			)
			started := make(chan struct{})
			release := make(chan struct{})
			freshVal := &testRes{id: "fresh"}
			lateVal := &testRes{
				id: "late-hostile",
				closeFn: func() error {
					panic(hostilePanicVal{onString: func() string {
						_, st := c.Peek("k", false)
						assert.Equal(t, Miss, st)
						_, pErr := c.Pick(context.Background(), "k")
						assert.ErrorIs(t, pErr, ErrMissing)
						pickDone.Store(true)
						return "late-hostile"
					}})
				},
			}

			c = New(func(context.Context, string, struct{}) (*testRes, error) {
				if loadCalls.Add(1) == 1 {
					close(started)
					<-release
					return lateVal, nil
				}
				return freshVal, nil
			}, Options{Logger: zap.New(encCore)})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			ctx1, cancel1 := context.WithCancel(context.Background())
			g1Err := make(chan error, 1)
			go func() { _, e := c.Get(ctx1, "k", struct{}{}); g1Err <- e }()
			<-started
			cancel1()
			require.ErrorIs(t, <-g1Err, context.Canceled)

			close(release)
			synctest.Wait()
			assert.True(t, pickDone.Load())
			assert.Contains(t, buf.String(), "revoked load close error")
			assert.Contains(t, buf.String(), "late-hostile")

			got, err := c.Get(context.Background(), "k", struct{}{})
			require.NoError(t, err)
			assert.Same(t, freshVal, got)
		})
	})

	t.Run("default logger without Options.Logger logs GC error and revoked late-load panic at Warn", func(t *testing.T) {
		origLogger := defaultLog.Logger
		core, logs := observer.New(zap.DebugLevel)
		defaultLog.Logger = zap.New(core)
		t.Cleanup(func() { defaultLog.Logger = origLogger })

		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			latePanic := &testRes{
				id:      "late-panic",
				closeFn: func() error { panic("late-default-boom") },
			}
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				close(started)
				<-release
				return latePanic, nil
			}, Options{TTL: 10 * time.Second, GCPeriod: 5 * time.Second})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			errGC := errors.New("default-gc-err")
			_, _, err := c.Section(context.Background(), "gc-k", TryIfIdle, func(context.Context) (*testRes, error) {
				return &testRes{id: "gc", tryCloseFn: func(time.Duration) (bool, error) { return true, errGC }}, nil
			})
			require.NoError(t, err)
			time.Sleep(15 * time.Second)
			synctest.Wait()

			ctx1, cancel1 := context.WithCancel(context.Background())
			g1Err := make(chan error, 1)
			go func() { _, e := c.Get(ctx1, "late-k", struct{}{}); g1Err <- e }()
			<-started
			cancel1()
			require.ErrorIs(t, <-g1Err, context.Canceled)
			close(release)
			synctest.Wait()

			entries := logs.All()
			require.Len(t, entries, 2)
			counts := make(map[string]int, 2)
			errsByKey := make(map[string]string, 2)
			for _, e := range entries {
				assert.Equal(t, zap.WarnLevel, e.Level)
				ctxMap := e.ContextMap()
				k, _ := ctxMap["key"].(string)
				counts[k]++
				errsByKey[k], _ = ctxMap["error"].(string)
			}
			assert.Equal(t, map[string]int{"gc-k": 1, "late-k": 1}, counts)
			assert.Contains(t, errsByKey["gc-k"], errGC.Error())
			assert.Contains(t, errsByKey["late-k"], ErrCallbackPanic.Error())
		})
	})

	t.Run("blocking sink frees key immediately and Close does not wait for warnClose, and hostile logger does not crash", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logEntered := make(chan struct{})
			logRelease := make(chan struct{})
			var logDone atomic.Bool
			core := &hookZapCore{
				onWrite: func(zapcore.Entry, []zapcore.Field) error {
					close(logEntered)
					<-logRelease
					logDone.Store(true)
					return nil
				},
			}
			started := make(chan struct{})
			release := make(chan struct{})
			var loadCalls atomic.Int32
			lateVal := &testRes{id: "late", closeFn: func() error { return errors.New("late err") }}
			freshVal := &testRes{id: "fresh"}
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				if loadCalls.Add(1) == 1 {
					close(started)
					<-release
					return lateVal, nil
				}
				return freshVal, nil
			}, Options{Logger: zap.New(core)})

			ctx1, cancel1 := context.WithCancel(context.Background())
			g1Err := make(chan error, 1)
			go func() { _, e := c.Get(ctx1, "k", struct{}{}); g1Err <- e }()
			<-started
			cancel1()
			require.ErrorIs(t, <-g1Err, context.Canceled)

			close(release)
			<-logEntered

			// Key ticket is already released while warnClose blocks on the slow sink.
			_, st := c.Peek("k", false)
			assert.Equal(t, Miss, st)
			got, err := c.Get(context.Background(), "k", struct{}{})
			require.NoError(t, err)
			assert.Same(t, freshVal, got)
			assert.False(t, logDone.Load())

			// Keep freshVal in ready so Close runs runShutdownCoordinator and c.work.Wait()
			// rather than immediateDrain, proving c.work.Done() ran before warnClose.
			require.Equal(t, 1, c.Len())

			shortCtx, shortCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer shortCancel()
			require.NoError(t, c.Close(shortCtx))
			assert.Equal(t, int32(1), freshVal.closed.Load())
			assert.False(t, logDone.Load())

			close(logRelease)
			synctest.Wait()
			assert.True(t, logDone.Load())

			// Zero-value &zap.Logger{} (nil core) and panicking zap.Core are safely handled.
			for _, l := range []*zap.Logger{
				{},
				zap.New(&hookZapCore{onWrite: func(zapcore.Entry, []zapcore.Field) error { panic("core boom") }}),
			} {
				s2 := make(chan struct{})
				r2 := make(chan struct{})
				c2 := New(func(context.Context, string, struct{}) (*testRes, error) {
					close(s2)
					<-r2
					return &testRes{id: "late2", closeFn: func() error { return errors.New("err2") }}, nil
				}, Options{Logger: l})
				ctx2, cancel2 := context.WithCancel(context.Background())
				e2 := make(chan error, 1)
				go func() { _, e := c2.Get(ctx2, "k", struct{}{}); e2 <- e }()
				<-s2
				cancel2()
				require.ErrorIs(t, <-e2, context.Canceled)
				close(r2)
				synctest.Wait()
				require.NoError(t, c2.Close(context.Background()))
			}
		})
	})
}

func TestGet_RevokedLateValueCloseOwnsKey(t *testing.T) {
	for _, sealMid := range []bool{false, true} {
		name := "open"
		if sealMid {
			name = "seal during close"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				core, logs := observer.New(zap.DebugLevel)
				closeEntered := make(chan struct{})
				closeRelease := make(chan struct{})
				errLate := errors.New("late close fail")
				lateVal := &testRes{
					id: "late",
					closeFn: func() error {
						close(closeEntered)
						<-closeRelease
						return errLate
					},
				}
				freshVal := &testRes{id: "fresh"}
				started := make(chan struct{})
				release := make(chan struct{})
				var loadCalls atomic.Int32
				c := New(func(context.Context, string, struct{}) (*testRes, error) {
					if loadCalls.Add(1) == 1 {
						close(started)
						<-release
						return lateVal, nil
					}
					return freshVal, nil
				}, Options{Logger: zap.New(core)})

				ctx1, cancel1 := context.WithCancel(context.Background())
				g1 := make(chan error, 1)
				go func() { _, e := c.Get(ctx1, "k", struct{}{}); g1 <- e }()
				<-started
				cancel1()
				require.ErrorIs(t, <-g1, context.Canceled)
				close(release)
				<-closeEntered

				g2 := make(chan resOut, 1)
				go func() { v, e := c.Get(context.Background(), "k", struct{}{}); g2 <- resOut{val: v, err: e} }()
				synctest.Wait()
				_, st := c.Peek("k", false)
				assert.Equal(t, Held, st)
				assert.Equal(t, int32(1), loadCalls.Load())
				assert.Empty(t, logs.All())

				var closeDone chan error
				if sealMid {
					closeDone = make(chan error, 1)
					go func() { closeDone <- c.Close(context.Background()) }()
					synctest.Wait()
					require.Len(t, g2, 1, "passive Get must wake on seal before the late close ends")
				}
				close(closeRelease)
				if sealMid {
					require.ErrorIs(t, (<-g2).err, ErrClosed)
					cErr := <-closeDone
					require.ErrorIs(t, cErr, errLate)
					assert.Empty(t, logs.All())
					return
				}
				o2 := <-g2
				require.NoError(t, o2.err)
				assert.Same(t, freshVal, o2.val)
				synctest.Wait()
				assert.Len(t, logs.All(), 1)
				require.NoError(t, c.Close(context.Background()))
			})
		})
	}
}

func TestPick_DoesNotSustainLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan context.Context, 1)
		c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
			started <- ctx
			<-ctx.Done()
			return nil, ctx.Err()
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		ctx1, cancel1 := context.WithCancel(context.Background())
		g1Err := make(chan error, 1)
		go func() { _, e := c.Get(ctx1, "k", struct{}{}); g1Err <- e }()
		workCtx := <-started

		pickErr := make(chan error, 1)
		go func() { _, e := c.Pick(context.Background(), "k"); pickErr <- e }()
		synctest.Wait()

		cancel1()
		require.ErrorIs(t, <-g1Err, context.Canceled)
		require.ErrorIs(t, <-pickErr, ErrMissing)
		require.ErrorIs(t, workCtx.Err(), context.Canceled)
	})
}

func TestPick_LoadOnlyDoesNotWaitForQueuedSectionAndCancelsMidLoad(t *testing.T) {
	t.Run("mid-wait cancel during active load does not revoke load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan context.Context, 1)
			release := make(chan struct{})
			res := &testRes{id: "loaded"}
			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				started <- ctx
				<-release
				return res, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			getDone := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				getDone <- resOut{val: v, err: err}
			}()
			workCtx := <-started

			pickCtx, pickCancel := context.WithCancel(context.Background())
			pickDone := make(chan error, 1)
			go func() {
				_, pErr := c.Pick(pickCtx, "k")
				pickDone <- pErr
			}()
			synctest.Wait()

			pickCancel()
			require.ErrorIs(t, <-pickDone, context.Canceled)
			assert.NoError(t, workCtx.Err())

			close(release)
			got := <-getDone
			require.NoError(t, got.err)
			assert.Same(t, res, got.val)
		})
	})

	t.Run("Pick wakes on revoked load exit without waiting for queued Exclusive section body", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			loadStarted := make(chan context.Context, 1)
			loadRelease := make(chan struct{})
			secEntered := make(chan struct{})
			secRelease := make(chan struct{})
			secRes := &testRes{id: "sec"}

			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				loadStarted <- ctx
				<-loadRelease
				return nil, ctx.Err()
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			getDone := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				getDone <- resOut{val: v, err: err}
			}()
			workCtx := <-loadStarted

			pickDone := make(chan error, 1)
			go func() {
				_, pErr := c.Pick(context.Background(), "k")
				pickDone <- pErr
			}()
			synctest.Wait()

			secDone := make(chan error, 1)
			go func() {
				_, _, sErr := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
					close(secEntered)
					<-secRelease
					return secRes, nil
				})
				secDone <- sErr
			}()
			<-workCtx.Done()
			synctest.Wait()

			// Load exits; Exclusive enters fn and blocks. Pick must return ErrMissing immediately.
			close(loadRelease)
			<-secEntered
			require.ErrorIs(t, <-pickDone, ErrMissing)

			// Direct Pick while section fn runs also returns ErrMissing without waiting.
			_, pErr := c.Pick(context.Background(), "k")
			require.ErrorIs(t, pErr, ErrMissing)

			close(secRelease)
			require.NoError(t, <-secDone)
			got := <-getDone
			require.NoError(t, got.err)
			assert.Same(t, secRes, got.val)
		})
	})
}

func TestPublish_TimestampStampedUnderLock(t *testing.T) {
	const stall = 80 * time.Millisecond

	t.Run("section publication", func(t *testing.T) {
		c := New[string, struct{}, *testRes](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		returning := make(chan struct{})
		locked := make(chan struct{})
		v := &testRes{id: "sec"}
		done := make(chan error, 1)
		go func() {
			_, _, err := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
				close(returning)
				<-locked
				return v, nil
			})
			done <- err
		}()
		<-returning
		c.mu.Lock()
		close(locked)
		time.Sleep(stall)
		unlockAt := time.Now()
		c.mu.Unlock()

		require.NoError(t, <-done)
		c.mu.Lock()
		ent := c.ready["k"]
		var used time.Time
		if ent != nil {
			used = ent.used
		}
		c.mu.Unlock()
		require.NotNil(t, ent)
		assert.False(t, used.Before(unlockAt))
	})

	t.Run("load publication", func(t *testing.T) {
		returning := make(chan struct{})
		locked := make(chan struct{})
		missEntered := make(chan struct{})
		releaseMiss := make(chan struct{})
		var releaseMissOnce sync.Once
		unblockMiss := func() { releaseMissOnce.Do(func() { close(releaseMiss) }) }
		v := &testRes{id: "load"}
		miss := &hostileCounter{
			onInc: func() {
				close(missEntered)
				<-releaseMiss
			},
		}
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			close(returning)
			<-locked
			return v, nil
		}, Options{Metrics: &PrometheusCollectors{Miss: miss}})
		defer func() { require.NoError(t, c.Close(context.Background())) }()
		defer unblockMiss()

		done := make(chan error, 1)
		go func() { _, err := c.Get(context.Background(), "k", struct{}{}); done <- err }()
		<-missEntered
		<-returning

		c.mu.Lock()
		ticketDone := c.locks.front("k").done
		close(locked)
		time.Sleep(stall)
		unlockAt := time.Now()
		c.mu.Unlock()

		// Wait for finishLoad to publish while the Get waiter is still parked in Miss.Inc(),
		// so ent.used is observed before waitFlight refreshes it.
		<-ticketDone
		c.mu.Lock()
		ent := c.ready["k"]
		var used time.Time
		if ent != nil {
			used = ent.used
		}
		c.mu.Unlock()
		unblockMiss()
		require.NotNil(t, ent)
		assert.False(t, used.IsZero())
		assert.False(t, used.Before(unlockAt))
		require.NoError(t, <-done)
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

		assert.Equal(t, State(0), Miss)
		assert.Equal(t, State(1), Loading)
		assert.Equal(t, State(2), Hit)
		assert.Equal(t, State(3), Closed)
		assert.Equal(t, State(4), Held)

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
		assert.Equal(t, Loading, st)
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

		rz := &testRes{id: "z"}
		_, _, err = c.Section(context.Background(), "z", TryIfIdle, func(context.Context) (*testRes, error) { return rz, nil })
		require.NoError(t, err)
		assert.Equal(t, map[string]*testRes{"a": r1, "z": rz}, c.Snapshot())
		_, _, err = c.Section(context.Background(), "z", Exclusive, nil)
		require.NoError(t, err)
		snap := c.Snapshot()
		assert.Equal(t, map[string]*testRes{"a": r1}, snap)

		// Peek reports Held during TryRemove TryClose and returns to Hit on veto.
		tryEntered := make(chan struct{})
		tryRelease := make(chan struct{})
		r1.tryCloseFn = func(time.Duration) (bool, error) {
			close(tryEntered)
			<-tryRelease
			return false, nil
		}
		tryDone := make(chan error, 1)
		go func() {
			_, tErr := c.TryRemove("a")
			tryDone <- tErr
		}()
		<-tryEntered
		_, st = c.Peek("a", false)
		assert.Equal(t, Held, st)
		_, err = c.Pick(context.Background(), "a")
		require.ErrorIs(t, err, ErrMissing)
		close(tryRelease)
		require.NoError(t, <-tryDone)
		r1.tryCloseFn = nil
		_, st = c.Peek("a", false)
		assert.Equal(t, Hit, st)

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
		assert.Equal(t, Held, st)
		assert.Equal(t, 0, c.Len())
		_, err = c.Pick(context.Background(), "a")
		require.ErrorIs(t, err, ErrMissing)
		close(closeRelease)
		require.NoError(t, <-rmDone)
		r1.closeFn = nil
		assert.Len(t, snap, 1)

		// Peek transitions Loading -> Held when the last Get waiter revokes the load,
		// and Pick returns ErrMissing without waiting on a revoked load.
		started = make(chan struct{})
		release = make(chan struct{})
		revCtx, revCancel := context.WithCancel(context.Background())
		revDone := make(chan error, 1)
		go func() {
			_, gErr := c.Get(revCtx, "rev", struct{}{})
			revDone <- gErr
		}()
		<-started
		_, st = c.Peek("rev", false)
		assert.Equal(t, Loading, st)
		revCancel()
		require.ErrorIs(t, <-revDone, context.Canceled)
		_, st = c.Peek("rev", false)
		assert.Equal(t, Held, st)
		_, err = c.Pick(context.Background(), "rev")
		require.ErrorIs(t, err, ErrMissing)
		close(release)
		synctest.Wait()
		_, st = c.Peek("rev", false)
		assert.Equal(t, Miss, st)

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

		// Behind a private Exclusive section, Pick returns ErrMissing immediately while Get waits.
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

		_, err = c.Pick(context.Background(), "mid")
		require.ErrorIs(t, err, ErrMissing)

		getCancelCtx, cancelGet := context.WithCancel(context.Background())
		getMidErr := make(chan error, 1)
		go func() { _, gErr := c.Get(getCancelCtx, "mid", struct{}{}); getMidErr <- gErr }()
		synctest.Wait()

		cancelGet()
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
		assert.Equal(t, Loading, st)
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
		_, st := c.Peek("S", false)
		assert.Equal(t, Held, st)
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
			// Pick does not wait on a section-held key and returns ErrMissing.
			_, recPickErr := c.Pick(innerCtx, "S")
			require.ErrorIs(t, recPickErr, ErrMissing)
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
		assert.Equal(t, Held, st)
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
