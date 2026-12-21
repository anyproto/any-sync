package ocache2

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

	t.Run("disabled GC starts no ticker and clamps negative TTL", func(t *testing.T) {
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
		assert.Equal(t, int64(0), res.lastTTL.Load())
		require.NoError(t, c3.Close(context.Background()))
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
