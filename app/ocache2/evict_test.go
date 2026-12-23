package ocache2

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestGC_ExpiryVetoTouchAndDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var vetoFirst atomic.Bool
		vetoFirst.Store(true)
		r1 := &testRes{
			id: "r1",
			tryCloseFn: func(ttl time.Duration) (bool, error) {
				assert.Equal(t, time.Minute, ttl)
				if vetoFirst.Swap(false) {
					return false, nil
				}
				return true, nil
			},
		}
		r2 := &testRes{id: "r2"}

		c := New(func(_ context.Context, key string, _ struct{}) (*testRes, error) {
			if key == "r1" {
				return r1, nil
			}
			return r2, nil
		}, Options{TTL: time.Minute, GCPeriod: 20 * time.Second})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, err := c.Get(context.Background(), "r1", struct{}{})
		require.NoError(t, err)
		_, err = c.Get(context.Background(), "r2", struct{}{})
		require.NoError(t, err)

		time.Sleep(50 * time.Second)
		synctest.Wait()
		_, st := c.Peek("r2", true)
		require.Equal(t, Hit, st)

		time.Sleep(10 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), r1.tryClosed.Load())
		_, st = c.Peek("r1", false)
		assert.Equal(t, Hit, st)
		assert.Equal(t, int32(0), r2.tryClosed.Load())

		time.Sleep(20 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(2), r1.tryClosed.Load())
		_, st = c.Peek("r1", false)
		assert.Equal(t, Miss, st)
		assert.Equal(t, int32(0), r2.tryClosed.Load())
	})

	t.Run("disabled GC starts no ticker and preserves negative TTL", func(t *testing.T) {
		c1 := New[string, struct{}, *testRes](nil, Options{TTL: time.Minute, GCPeriod: 0})
		assert.False(t, c1.hasTicker)
		require.NoError(t, c1.Close(context.Background()))

		c2 := New[string, struct{}, *testRes](nil, Options{TTL: 0, GCPeriod: time.Second})
		assert.False(t, c2.hasTicker)
		require.NoError(t, c2.Close(context.Background()))

		c3 := New[string, struct{}, *testRes](nil, Options{TTL: -5 * time.Second, GCPeriod: time.Second})
		assert.False(t, c3.hasTicker)
		res := &testRes{id: "neg-ttl"}
		_, _, err := c3.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return res, nil
		})
		require.NoError(t, err)
		removed, err := c3.TryRemove("k")
		require.NoError(t, err)
		assert.True(t, removed)
		assert.Equal(t, int64(-5*time.Second), res.lastTTL.Load())
		require.NoError(t, c3.Close(context.Background()))
	})
}

func TestGC_GetHitRefreshesTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		res := &testRes{id: "hot"}
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			return res, nil
		}, Options{TTL: time.Minute, GCPeriod: 20 * time.Second})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		got, err := c.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)
		require.Same(t, res, got)

		time.Sleep(50 * time.Second)
		synctest.Wait()
		// Refresh exclusively through Get (not Peek).
		got, err = c.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)
		require.Same(t, res, got)

		time.Sleep(20 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(0), res.tryClosed.Load())
		_, st := c.Peek("k", false)
		assert.Equal(t, Hit, st)

		time.Sleep(50 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), res.tryClosed.Load())
		_, st = c.Peek("k", false)
		assert.Equal(t, Miss, st)
	})
}

func TestGC_LogsDisposalErrorsAndPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.DebugLevel)
		cols := NewPrometheusCollectors("gc", "logs", nil)
		errTry := errors.New("gc tryclose fail")
		errVeto := errors.New("gc veto fail")
		errCloseOnly := errors.New("gc close-only fail")

		var vetoOnce atomic.Bool
		vetoOnce.Store(true)
		c := New[string, struct{}, any](nil, Options{
			TTL:      10 * time.Second,
			GCPeriod: 5 * time.Second,
			Logger:   zap.New(core),
			Metrics:  &cols,
		})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, _, err := c.Section(context.Background(), "k-try", TryIfIdle, func(context.Context) (any, error) {
			return &testRes{id: "try", tryCloseFn: func(time.Duration) (bool, error) { return true, errTry }}, nil
		})
		require.NoError(t, err)
		_, _, err = c.Section(context.Background(), "k-veto", TryIfIdle, func(context.Context) (any, error) {
			return &testRes{id: "veto", tryCloseFn: func(time.Duration) (bool, error) {
				if vetoOnce.Swap(false) {
					return false, errVeto
				}
				return true, nil
			}}, nil
		})
		require.NoError(t, err)
		_, _, err = c.Section(context.Background(), "k-panic", TryIfIdle, func(context.Context) (any, error) {
			return &testRes{id: "panic", tryCloseFn: func(time.Duration) (bool, error) { panic("gc boom") }}, nil
		})
		require.NoError(t, err)
		_, _, err = c.Section(context.Background(), "k-close", TryIfIdle, func(context.Context) (any, error) {
			return &closeOnlyErrRes{err: errCloseOnly}, nil
		})
		require.NoError(t, err)

		// At t=10s the first expired sweep runs once across all 4 keys (k-veto vetoes once).
		time.Sleep(10 * time.Second)
		synctest.Wait()

		entries := logs.All()
		require.Len(t, entries, 4)
		gotByKey := make(map[string]string, 4)
		counts := make(map[string]int, 4)
		for _, e := range entries {
			assert.Equal(t, zap.WarnLevel, e.Level)
			ctxMap := e.ContextMap()
			key, _ := ctxMap["key"].(string)
			errStr, _ := ctxMap["error"].(string)
			counts[key]++
			gotByKey[key] = errStr
		}
		assert.Equal(t, map[string]int{
			"k-try":   1,
			"k-veto":  1,
			"k-panic": 1,
			"k-close": 1,
		}, counts)
		assert.Contains(t, gotByKey["k-try"], errTry.Error())
		assert.Contains(t, gotByKey["k-veto"], errVeto.Error())
		assert.Contains(t, gotByKey["k-panic"], ErrCallbackPanic.Error())
		assert.Contains(t, gotByKey["k-close"], errCloseOnly.Error())
		// Consumed-with-error (k-try), panic (k-panic), and close-only (k-close) all count as GC.
		assert.Equal(t, 3.0, counterVal(cols.GC))
	})

	t.Run("GC logs outside cache mutex and pointer/named-string keys log safely", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var (
				c         *Cache[customStringKey, struct{}, *testRes]
				calledLen atomic.Bool
				buf       syncBuffer
			)
			enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
			core := &hookZapCore{
				onWrite: func(ent zapcore.Entry, fields []zapcore.Field) error {
					_ = c.Len()
					_, _ = c.Peek("named", false)
					calledLen.Store(true)
					b, err := enc.EncodeEntry(ent, fields)
					if err == nil {
						_, _ = buf.Write(b.Bytes())
						b.Free()
					}
					return nil
				},
			}
			c = New[customStringKey, struct{}, *testRes](nil, Options{
				TTL:      10 * time.Second,
				GCPeriod: 5 * time.Second,
				Logger:   zap.New(core),
			})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			_, _, err := c.Section(context.Background(), "named", TryIfIdle, func(context.Context) (*testRes, error) {
				return &testRes{id: "n", tryCloseFn: func(time.Duration) (bool, error) { return true, errors.New("named fail") }}, nil
			})
			require.NoError(t, err)
			time.Sleep(15 * time.Second)
			synctest.Wait()
			assert.True(t, calledLen.Load())
			assert.Contains(t, buf.String(), `"key":"named"`)
		})

		// Pointer keys must log key_type only without dereferencing pointee under -race.
		var (
			buf     syncBuffer
			logOnce sync.Once
		)
		logged := make(chan struct{})
		enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
		encCore := &hookZapCore{
			onWrite: func(ent zapcore.Entry, fields []zapcore.Field) error {
				b, err := enc.EncodeEntry(ent, fields)
				if err == nil {
					_, _ = buf.Write(b.Bytes())
					b.Free()
				}
				logOnce.Do(func() { close(logged) })
				return nil
			},
		}
		kVal := 1
		kPtr := &kVal
		var writeMu sync.Mutex
		stopWrite := make(chan struct{})
		doneWrite := make(chan struct{})
		go func() {
			defer close(doneWrite)
			for {
				select {
				case <-stopWrite:
					return
				default:
					writeMu.Lock()
					*kPtr++
					writeMu.Unlock()
				}
			}
		}()
		defer func() {
			close(stopWrite)
			<-doneWrite
		}()

		cPtr := New[*int, struct{}, *testRes](nil, Options{
			TTL:      10 * time.Millisecond,
			GCPeriod: 5 * time.Millisecond,
			Logger:   zap.New(encCore),
		})
		_, _, err := cPtr.Section(context.Background(), kPtr, TryIfIdle, func(context.Context) (*testRes, error) {
			return &testRes{id: "ptr", tryCloseFn: func(time.Duration) (bool, error) {
				return true, errors.New("ptr fail")
			}}, nil
		})
		require.NoError(t, err)
		<-logged
		require.NoError(t, cPtr.Close(context.Background()))
		assert.Contains(t, buf.String(), `"key_type":"*int"`)
		assert.NotContains(t, buf.String(), `"key":`)

		// Interface key K=any extracts dynamic named-string values and dynamic non-string types safely.
		assert.Equal(t, zap.String("key", "named"), keyLogField[any](customStringKey("named")))
		assert.Equal(t, zap.String("key_type", "*int"), keyLogField[any](kPtr))
		assert.Equal(t, zap.String("key_type", "interface {}"), keyLogField[any](nil))
	})

	t.Run("GC error finishing after Close seal goes to Close error without duplicate Warn log", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			errGC := errors.New("gc-after-seal")
			entered := make(chan struct{})
			release := make(chan struct{})

			c := New[string, struct{}, *testRes](nil, Options{
				TTL:      10 * time.Second,
				GCPeriod: 5 * time.Second,
				Logger:   zap.New(core),
			})
			_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
				return &testRes{
					id: "gc-seal",
					tryCloseFn: func(time.Duration) (bool, error) {
						close(entered)
						<-release
						return true, errGC
					},
				}, nil
			})
			require.NoError(t, err)

			time.Sleep(10 * time.Second)
			<-entered

			closeDone := make(chan error, 1)
			go func() { closeDone <- c.Close(context.Background()) }()
			synctest.Wait()

			close(release)
			require.ErrorIs(t, <-closeDone, errGC)
			synctest.Wait()
			assert.Empty(t, logs.All())
		})
	})

	t.Run("zero-value and panicking logger do not stop GC ticker", func(t *testing.T) {
		for _, l := range []*zap.Logger{
			{},
			zap.New(&hookZapCore{onWrite: func(zapcore.Entry, []zapcore.Field) error { panic("gc core boom") }}),
		} {
			synctest.Test(t, func(t *testing.T) {
				c := New[string, struct{}, *testRes](nil, Options{
					TTL:      10 * time.Second,
					GCPeriod: 5 * time.Second,
					Logger:   l,
				})
				defer func() { require.NoError(t, c.Close(context.Background())) }()

				r1 := &testRes{id: "a", tryCloseFn: func(time.Duration) (bool, error) { return true, errors.New("fail-a") }}
				_, _, err := c.Section(context.Background(), "a", TryIfIdle, func(context.Context) (*testRes, error) {
					return r1, nil
				})
				require.NoError(t, err)
				time.Sleep(15 * time.Second)
				synctest.Wait()
				assert.Equal(t, int32(1), r1.tryClosed.Load())

				r2 := &testRes{id: "b"}
				_, _, err = c.Section(context.Background(), "b", TryIfIdle, func(context.Context) (*testRes, error) {
					return r2, nil
				})
				require.NoError(t, err)
				time.Sleep(15 * time.Second)
				synctest.Wait()
				assert.Equal(t, int32(1), r2.tryClosed.Load())
			})
		}
	})

	t.Run("blocking GC log sink does not block Close", func(t *testing.T) {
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
			c := New[string, struct{}, *testRes](nil, Options{
				TTL:      10 * time.Second,
				GCPeriod: 5 * time.Second,
				Logger:   zap.New(core),
			})
			_, _, err := c.Section(context.Background(), "a", TryIfIdle, func(context.Context) (*testRes, error) {
				return &testRes{id: "a", tryCloseFn: func(time.Duration) (bool, error) { return true, errors.New("gc-fail") }}, nil
			})
			require.NoError(t, err)

			time.Sleep(10 * time.Second)
			<-logEntered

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

func TestPanicNil_CallbacksAndLoader(t *testing.T) {
	if os.Getenv("OCACHE2_TEST_PANICNIL") == "1" {
		recovered := func() (r any) {
			defer func() { r = recover() }()
			panic(nil)
		}()
		require.Nil(t, recovered, "GODEBUG=panicnil=1 must yield recover()==nil")
		runPanicNilChecks(t)
		return
	}

	runPanicNilChecks(t)

	t.Run("GODEBUG=panicnil=1", func(t *testing.T) {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.Command(exe, "-test.run=^TestPanicNil_CallbacksAndLoader$", "-test.count=1")
		env := append([]string(nil), os.Environ()...)
		godebugSet := false
		for i, kv := range env {
			if strings.HasPrefix(kv, "GODEBUG=") {
				val := strings.TrimPrefix(kv, "GODEBUG=")
				if val == "" {
					env[i] = "GODEBUG=panicnil=1"
				} else {
					env[i] = "GODEBUG=" + val + ",panicnil=1"
				}
				godebugSet = true
				break
			}
		}
		if !godebugSet {
			env = append(env, "GODEBUG=panicnil=1")
		}
		cmd.Env = append(env, "OCACHE2_TEST_PANICNIL=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "subprocess output:\n%s", string(out))
	})
}

func TestGC_NonTryCloserAndStopMidSweep(t *testing.T) {
	t.Run("non-TryCloser and plain values evicted by idle GC", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cols := NewPrometheusCollectors("gc", "nontry", nil)
			cClose := New[string, struct{}, *closeOnlyRes](nil, Options{
				TTL:      10 * time.Second,
				GCPeriod: 5 * time.Second,
				Metrics:  &cols,
			})
			defer func() { require.NoError(t, cClose.Close(context.Background())) }()

			r := &closeOnlyRes{}
			_, _, err := cClose.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*closeOnlyRes, error) {
				return r, nil
			})
			require.NoError(t, err)

			time.Sleep(15 * time.Second)
			synctest.Wait()
			assert.Equal(t, int32(1), r.closed.Load())
			assert.Equal(t, 1.0, counterVal(cols.GC))
			assert.Equal(t, 0, cClose.Len())

			cPlain := New[string, struct{}, *plainRes](nil, Options{
				TTL:      10 * time.Second,
				GCPeriod: 5 * time.Second,
				Metrics:  &cols,
			})
			defer func() { require.NoError(t, cPlain.Close(context.Background())) }()

			_, _, err = cPlain.Section(context.Background(), "p", TryIfIdle, func(context.Context) (*plainRes, error) {
				return &plainRes{id: "p"}, nil
			})
			require.NoError(t, err)
			time.Sleep(15 * time.Second)
			synctest.Wait()
			assert.Equal(t, 2.0, counterVal(cols.GC))
			assert.Equal(t, 0, cPlain.Len())
		})
	})

	t.Run("Close aborts multi-candidate GC sweep cleanly", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			firstEntered := make(chan struct{})
			releaseFirst := make(chan struct{})
			var firstOnce atomic.Bool

			makeRes := func(id string) *testRes {
				return &testRes{
					id: id,
					tryCloseFn: func(time.Duration) (bool, error) {
						if firstOnce.CompareAndSwap(false, true) {
							close(firstEntered)
							<-releaseFirst
						}
						return true, nil
					},
				}
			}
			rA := makeRes("a")
			rB := makeRes("b")

			c := New[string, struct{}, *testRes](nil, Options{TTL: 10 * time.Second, GCPeriod: 5 * time.Second})
			_, _, err := c.Section(context.Background(), "a", TryIfIdle, func(context.Context) (*testRes, error) {
				return rA, nil
			})
			require.NoError(t, err)
			_, _, err = c.Section(context.Background(), "b", TryIfIdle, func(context.Context) (*testRes, error) {
				return rB, nil
			})
			require.NoError(t, err)

			time.Sleep(15 * time.Second)
			<-firstEntered

			closeDone := make(chan error, 1)
			go func() { closeDone <- c.Close(context.Background()) }()
			synctest.Wait()

			close(releaseFirst)
			require.NoError(t, <-closeDone)
			// One entry was evicted by GC TryClose, the other by detached Close (never both).
			assert.Equal(t, int32(1), rA.tryClosed.Load()+rB.tryClosed.Load())
			assert.Equal(t, int32(1), rA.closed.Load()+rB.closed.Load())
			assert.Equal(t, int32(1), rA.tryClosed.Load()+rA.closed.Load())
			assert.Equal(t, int32(1), rB.tryClosed.Load()+rB.closed.Load())
		})
	})
}

func TestGC_TouchBetweenScanAndClaimSkipsTouchedEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c *Cache[string, struct{}, *testRes]
		var touchedKey atomic.Pointer[string]

		makeRes := func(self, other string) *testRes {
			return &testRes{
				id: self,
				tryCloseFn: func(time.Duration) (bool, error) {
					// Touch the sibling key after both were scanned into the same GC pass.
					if touchedKey.CompareAndSwap(nil, &other) {
						_, st := c.Peek(other, true)
						assert.Equal(t, Hit, st)
					}
					return true, nil
				},
			}
		}
		resA := makeRes("a", "b")
		resB := makeRes("b", "a")

		c = New[string, struct{}, *testRes](nil, Options{TTL: time.Minute, GCPeriod: 20 * time.Second})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, _, err := c.Section(context.Background(), "a", TryIfIdle, func(context.Context) (*testRes, error) {
			return resA, nil
		})
		require.NoError(t, err)
		_, _, err = c.Section(context.Background(), "b", TryIfIdle, func(context.Context) (*testRes, error) {
			return resB, nil
		})
		require.NoError(t, err)

		// At t=60s both entries expire and enter cand; the touched sibling must be skipped.
		time.Sleep(time.Minute)
		synctest.Wait()

		saved := touchedKey.Load()
		require.NotNil(t, saved)
		if *saved == "b" {
			assert.Equal(t, int32(1), resA.tryClosed.Load())
			assert.Equal(t, int32(0), resB.tryClosed.Load())
			_, st := c.Peek("b", false)
			assert.Equal(t, Hit, st)
		} else {
			assert.Equal(t, int32(1), resB.tryClosed.Load())
			assert.Equal(t, int32(0), resA.tryClosed.Load())
			_, st := c.Peek("a", false)
			assert.Equal(t, Hit, st)
		}
	})
}

func TestGC_TryClosePanicSurvivesAndFreesKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		panicker := &testRes{
			id: "panic-gc",
			tryCloseFn: func(time.Duration) (bool, error) {
				panic("gc tryclose boom")
			},
		}
		healthy := &testRes{id: "healthy-gc"}

		c := New[string, struct{}, *testRes](nil, Options{TTL: 10 * time.Second, GCPeriod: 5 * time.Second})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, _, err := c.Section(context.Background(), "bad", TryIfIdle, func(context.Context) (*testRes, error) {
			return panicker, nil
		})
		require.NoError(t, err)

		time.Sleep(15 * time.Second)
		synctest.Wait()

		// Panicking TryClose is terminal (no Close follow-up) and frees the key.
		assert.Equal(t, int32(0), panicker.closed.Load())
		_, st := c.Peek("bad", false)
		assert.Equal(t, Miss, st)

		// Re-acquiring "bad" succeeds and the GC ticker stays alive to evict later entries.
		_, _, err = c.Section(context.Background(), "bad", TryIfIdle, func(context.Context) (*testRes, error) {
			return healthy, nil
		})
		require.NoError(t, err)

		time.Sleep(15 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), healthy.tryClosed.Load())
		_, st = c.Peek("bad", false)
		assert.Equal(t, Miss, st)
	})
}

func TestGC_IgnoresLoadingKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		res := &testRes{id: "slow"}

		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			close(started)
			<-release
			return res, nil
		}, Options{TTL: 10 * time.Second, GCPeriod: 5 * time.Second})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		done := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "k", struct{}{})
			done <- err
		}()
		<-started

		time.Sleep(45 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(0), res.tryClosed.Load())
		assert.Equal(t, int32(0), res.closed.Load())

		close(release)
		require.NoError(t, <-done)
		assert.Equal(t, 1, c.Len())
	})
}

func TestTryRemove_StatesTTLAndValueKinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 42 * time.Second
		c := New[string, struct{}, *testRes](nil, Options{TTL: ttl})

		removed, err := c.TryRemove("missing")
		assert.False(t, removed)
		require.ErrorIs(t, err, ErrMissing)

		entered := make(chan struct{})
		release := make(chan struct{})
		secDone := make(chan error, 1)
		go func() {
			_, _, sErr := c.Section(context.Background(), "busy", Exclusive, func(context.Context) (*testRes, error) {
				close(entered)
				<-release
				return nil, nil
			})
			secDone <- sErr
		}()
		<-entered
		removed, err = c.TryRemove("busy")
		assert.False(t, removed)
		require.NoError(t, err)
		close(release)
		require.NoError(t, <-secDone)

		errVeto := errors.New("busy tree")
		res := &testRes{
			id: "v",
			tryCloseFn: func(gotTTL time.Duration) (bool, error) {
				assert.Equal(t, ttl, gotTTL)
				return false, errVeto
			},
		}
		_, _, err = c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return res, nil
		})
		require.NoError(t, err)

		removed, err = c.TryRemove("k")
		assert.False(t, removed)
		require.ErrorIs(t, err, errVeto)
		assert.Equal(t, int64(ttl), res.lastTTL.Load())
		_, st := c.Peek("k", false)
		assert.Equal(t, Hit, st)

		errConsumed := errors.New("close err after accept")
		res.tryCloseFn = func(time.Duration) (bool, error) { return true, errConsumed }
		removed, err = c.TryRemove("k")
		assert.True(t, removed)
		require.ErrorIs(t, err, errConsumed)
		assert.Equal(t, int32(0), res.closed.Load())
		_, st = c.Peek("k", false)
		assert.Equal(t, Miss, st)

		require.NoError(t, c.Close(context.Background()))
		removed, err = c.TryRemove("k")
		assert.False(t, removed)
		require.ErrorIs(t, err, ErrClosed)
	})

	t.Run("close-only and plain values", func(t *testing.T) {
		cClose := New[string, struct{}, *closeOnlyRes](nil, Options{})
		defer func() { require.NoError(t, cClose.Close(context.Background())) }()
		r := &closeOnlyRes{}
		_, _, err := cClose.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*closeOnlyRes, error) {
			return r, nil
		})
		require.NoError(t, err)
		removed, err := cClose.TryRemove("k")
		require.NoError(t, err)
		assert.True(t, removed)
		assert.Equal(t, int32(1), r.closed.Load())

		cPlain := New[string, struct{}, *plainRes](nil, Options{})
		defer func() { require.NoError(t, cPlain.Close(context.Background())) }()
		_, _, err = cPlain.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*plainRes, error) {
			return &plainRes{id: "p"}, nil
		})
		require.NoError(t, err)
		removed, err = cPlain.TryRemove("k")
		require.NoError(t, err)
		assert.True(t, removed)
		assert.Equal(t, 0, cPlain.Len())
	})
}

func TestTryRemove_DuringGCAndWithQueuedWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gcEntered := make(chan struct{})
		gcRelease := make(chan struct{})
		res := &testRes{
			id: "gc-held",
			tryCloseFn: func(time.Duration) (bool, error) {
				close(gcEntered)
				<-gcRelease
				return true, nil
			},
		}
		c := New[string, struct{}, *testRes](nil, Options{TTL: 10 * time.Second, GCPeriod: 5 * time.Second})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return res, nil
		})
		require.NoError(t, err)

		time.Sleep(15 * time.Second)
		<-gcEntered

		// TryRemove during active GC returns (false, nil) immediately without waiting.
		removed, err := c.TryRemove("k")
		require.NoError(t, err)
		assert.False(t, removed)
		close(gcRelease)
		synctest.Wait()

		// TryRemove on a resident entry with a queued writer returns (false, nil) without claiming.
		res2 := &testRes{id: "reserved"}
		_, _, err = c.Section(context.Background(), "k2", TryIfIdle, func(context.Context) (*testRes, error) {
			return res2, nil
		})
		require.NoError(t, err)

		c.mu.Lock()
		tk, _ := c.locks.reserve("k2")
		c.work.Add(1)
		c.mu.Unlock()

		removed, err = c.TryRemove("k2")
		require.NoError(t, err)
		assert.False(t, removed)
		assert.Equal(t, int32(0), res2.tryClosed.Load())
		c.releaseTicket("k2", tk)
	})
}

func TestTryRemove_RefusesLoadingKeyAndLeavesFlightJoinable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan context.Context, 1)
		release := make(chan struct{})
		res := &testRes{id: "loading"}

		c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
			calls.Add(1)
			started <- ctx
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return res, nil
			}
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		g1 := make(chan resOut, 1)
		go func() {
			v, err := c.Get(context.Background(), "k", struct{}{})
			g1 <- resOut{val: v, err: err}
		}()
		workCtx := <-started

		// TryRemove on a loading key must return (false, nil) without cancelling the load.
		removed, err := c.TryRemove("k")
		require.NoError(t, err)
		assert.False(t, removed)
		assert.NoError(t, workCtx.Err())

		g2 := make(chan resOut, 1)
		go func() {
			v, err := c.Get(context.Background(), "k", struct{}{})
			g2 <- resOut{val: v, err: err}
		}()
		synctest.Wait()

		close(release)
		o1, o2 := <-g1, <-g2
		require.NoError(t, o1.err)
		require.NoError(t, o2.err)
		assert.Same(t, res, o1.val)
		assert.Same(t, res, o2.val)
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestTryRemove_VetoEscalatesToForcedCloseOnSeal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tryEntered := make(chan struct{})
		tryRelease := make(chan struct{})
		errVeto := errors.New("veto err")
		errForce := errors.New("forced close err")

		res := &testRes{
			id: "v",
			tryCloseFn: func(time.Duration) (bool, error) {
				close(tryEntered)
				<-tryRelease
				return false, errVeto
			},
			closeFn: func() error { return errForce },
		}

		c := New[string, struct{}, *testRes](nil, Options{})
		_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return res, nil
		})
		require.NoError(t, err)

		rmDone := make(chan tryOut, 1)
		go func() {
			removed, rErr := c.TryRemove("k")
			rmDone <- tryOut{err: rErr, removed: removed}
		}()
		<-tryEntered

		shortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		defer cancel()
		err = c.Close(shortCtx)
		require.ErrorIs(t, err, ErrIncomplete)

		close(tryRelease)
		got := <-rmDone
		assert.True(t, got.removed)
		require.ErrorIs(t, got.err, errVeto)
		require.ErrorIs(t, got.err, errForce)
		assert.Equal(t, int32(1), res.closed.Load())
		assert.Equal(t, 0, c.Len())

		err = c.Close(context.Background())
		assert.NotErrorIs(t, err, ErrIncomplete)
		require.ErrorIs(t, err, errVeto)
		require.ErrorIs(t, err, errForce)
	})
}

func TestTryRemove_QueuedWritersCancelBehindVeto(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tryEntered := make(chan struct{})
		tryRelease := make(chan struct{})
		res := &testRes{
			id: "r1",
			tryCloseFn: func(time.Duration) (bool, error) {
				close(tryEntered)
				<-tryRelease
				return false, nil
			},
		}
		c := New[string, struct{}, *testRes](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return res, nil
		})
		require.NoError(t, err)

		rmDone := make(chan tryOut, 1)
		go func() {
			removed, rErr := c.TryRemove("k")
			rmDone <- tryOut{removed: removed, err: rErr}
		}()
		<-tryEntered

		ctx1, cancel1 := context.WithCancel(context.Background())
		ctx2, cancel2 := context.WithCancel(context.Background())
		e1 := make(chan error, 1)
		e2 := make(chan error, 1)
		w3Done := make(chan secOut, 1)
		nextRes := &testRes{id: "r2"}

		go func() {
			_, _, sErr := c.Section(ctx1, "k", Exclusive, func(context.Context) (*testRes, error) {
				return nil, nil
			})
			e1 <- sErr
		}()
		synctest.Wait()
		go func() {
			_, _, sErr := c.Section(ctx2, "k", Exclusive, func(context.Context) (*testRes, error) {
				return nil, nil
			})
			e2 <- sErr
		}()
		synctest.Wait()
		go func() {
			v, ran, sErr := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
				return nextRes, nil
			})
			w3Done <- secOut{val: v, ran: ran, err: sErr}
		}()
		synctest.Wait()

		cancel1()
		cancel2()
		require.ErrorIs(t, <-e1, context.Canceled)
		require.ErrorIs(t, <-e2, context.Canceled)

		close(tryRelease)
		ro := <-rmDone
		require.NoError(t, ro.err)
		assert.False(t, ro.removed)
		w3 := <-w3Done
		require.NoError(t, w3.err)
		assert.True(t, w3.ran)
		assert.Same(t, nextRes, w3.val)
		assert.Equal(t, int32(1), res.closed.Load())
	})
}

func TestTryRemove_TryClosePanicIsTerminalAndReacquirable(t *testing.T) {
	res := &testRes{
		id: "panic-try",
		tryCloseFn: func(time.Duration) (bool, error) {
			panic("tryclose boom")
		},
	}
	c := New[string, struct{}, *testRes](nil, Options{})
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
		return res, nil
	})
	require.NoError(t, err)

	removed, err := c.TryRemove("k")
	assert.True(t, removed)
	require.ErrorIs(t, err, ErrCallbackPanic)
	assert.Equal(t, int32(0), res.closed.Load())
	_, st := c.Peek("k", false)
	assert.Equal(t, Miss, st)

	nextRes := &testRes{id: "after-try-panic"}
	got, ran, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
		return nextRes, nil
	})
	require.NoError(t, err)
	assert.True(t, ran)
	assert.Same(t, nextRes, got)
}

func runPanicNilChecks(t *testing.T) {
	t.Helper()

	c1 := New[string, struct{}, *nilPanicTryRes](nil, Options{})
	defer func() { require.NoError(t, c1.Close(context.Background())) }()
	v := &nilPanicTryRes{}
	_, _, err := c1.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*nilPanicTryRes, error) {
		return v, nil
	})
	require.NoError(t, err)
	removed, err := c1.TryRemove("k")
	assert.True(t, removed)
	require.ErrorIs(t, err, ErrCallbackPanic)
	assert.True(t, v.consumed.Load())
	assert.Equal(t, int32(0), v.closed.Load())
	_, st := c1.Peek("k", false)
	assert.Equal(t, Miss, st)

	c2 := New[string, struct{}, *testRes](nil, Options{})
	defer func() { require.NoError(t, c2.Close(context.Background())) }()
	bad := &testRes{id: "bad", closeFn: func() error { panic(nil) }}
	_, _, err = c2.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
		return bad, nil
	})
	require.NoError(t, err)
	_, ran, err := c2.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
		assert.Fail(t, "fn must not run after panicking Close")
		return nil, nil
	})
	assert.False(t, ran)
	require.ErrorIs(t, err, ErrCallbackPanic)

	c3 := New(func(context.Context, string, struct{}) (*testRes, error) {
		panic(nil)
	}, Options{})
	defer func() { require.NoError(t, c3.Close(context.Background())) }()
	_, err = c3.Get(context.Background(), "k", struct{}{})
	require.ErrorIs(t, err, ErrLoadPanic)

	assert.Equal(t, "<panic formatting panic value>", formatPanicValue(nestedPanicStringer{}))
	panicNilLegacy := func() (r any) {
		defer func() { r = recover() }()
		panic(nil)
	}() == nil
	gotNilStringer := formatPanicValue(hostilePanicVal{onString: func() string { panic(nil) }})
	if panicNilLegacy {
		assert.Empty(t, gotNilStringer)
	} else {
		assert.Contains(t, gotNilStringer, "PANIC=String method")
	}
}
