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

func TestSection_ModeValidationAndZeroMode(t *testing.T) {
	var zeroMode Mode
	assert.Equal(t, TryIfIdle, zeroMode)

	started := make(chan struct{})
	release := make(chan struct{})
	var loadCanceled atomic.Bool
	res := &testRes{id: "loaded"}

	c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
		close(started)
		select {
		case <-release:
			return res, nil
		case <-ctx.Done():
			loadCanceled.Store(true)
			return nil, ctx.Err()
		}
	}, Options{})
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	doneGet := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), "k", struct{}{})
		doneGet <- err
	}()
	<-started

	for _, m := range []Mode{TryIfIdle, IfIdle, IfAbsent} {
		_, ran, err := c.Section(context.Background(), "idle", m, nil)
		require.ErrorIs(t, err, errNilSectionFn)
		assert.False(t, ran)
		_, ran, err = c.Section(context.Background(), "k", m, nil)
		require.ErrorIs(t, err, errNilSectionFn)
		assert.False(t, ran)
	}
	_, ran, err := c.Section(context.Background(), "k", Mode(99), func(context.Context) (*testRes, error) {
		return nil, nil
	})
	require.ErrorIs(t, err, errUnknownMode)
	assert.False(t, ran)
	assert.False(t, loadCanceled.Load())

	_, ran, err = c.Section(context.Background(), "k", zeroMode, func(context.Context) (*testRes, error) {
		return nil, nil
	})
	require.ErrorIs(t, err, ErrBusy)
	assert.False(t, ran)
	assert.False(t, loadCanceled.Load())

	close(release)
	require.NoError(t, <-doneGet)

	_, ran, err = c.Section(context.Background(), "k", Exclusive, nil)
	require.NoError(t, err)
	assert.False(t, ran)
	assert.Equal(t, int32(1), res.closed.Load())
	assert.Equal(t, 0, c.Len())

	_, ran, err = c.Section(context.Background(), "k", Exclusive, nil)
	require.NoError(t, err)
	assert.False(t, ran)
}

func TestSection_ModesAndCrossKeyConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r1 := &testRes{id: "r1"}
		r2 := &testRes{id: "r2"}
		r3 := &testRes{id: "r3"}

		started := make(chan struct{})
		releaseLoad := make(chan struct{})
		c := New(func(_ context.Context, key string, _ struct{}) (*testRes, error) {
			if key == "load" {
				close(started)
				<-releaseLoad
				return r1, nil
			}
			return r3, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		doneGet := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "load", struct{}{})
			doneGet <- err
		}()
		<-started

		idleDone := make(chan secOut, 1)
		go func() {
			v, ran, err := c.Section(context.Background(), "load", IfIdle, func(context.Context) (*testRes, error) {
				assert.Fail(t, "IfIdle must not run when load succeeds")
				return nil, nil
			})
			idleDone <- secOut{val: v, ran: ran, err: err}
		}()
		synctest.Wait()

		other, ran, err := c.Section(context.Background(), "other", Exclusive, func(context.Context) (*testRes, error) {
			return r2, nil
		})
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Same(t, r2, other)

		close(releaseLoad)
		require.NoError(t, <-doneGet)
		io := <-idleDone
		require.NoError(t, io.err)
		assert.False(t, io.ran)
		assert.Same(t, r1, io.val)

		got, ran, err := c.Section(context.Background(), "load", IfAbsent, func(context.Context) (*testRes, error) {
			assert.Fail(t, "IfAbsent must not run when resident")
			return nil, nil
		})
		require.NoError(t, err)
		assert.False(t, ran)
		assert.Same(t, r1, got)

		got, ran, err = c.Section(context.Background(), "load", Exclusive, func(context.Context) (*testRes, error) {
			assert.Equal(t, int32(1), r1.closed.Load())
			return r3, nil
		})
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Same(t, r3, got)
		assert.Equal(t, int32(1), r1.closed.Load())

		// IfIdle runs fn (ran=true) on an empty key and publishes its result.
		r4 := &testRes{id: "r4"}
		got, ran, err = c.Section(context.Background(), "empty-idle", IfIdle, func(context.Context) (*testRes, error) {
			return r4, nil
		})
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Same(t, r4, got)

		// Pre-canceled TryIfIdle refuses even when a resident value exists.
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		_, ran, err = c.Section(canceled, "load", TryIfIdle, func(context.Context) (*testRes, error) {
			assert.Fail(t, "canceled TryIfIdle must not run")
			return nil, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, ran)

		// Closed cache refuses TryIfIdle and Exclusive sections with ErrClosed.
		require.NoError(t, c.Close(context.Background()))
		_, ran, err = c.Section(context.Background(), "load", TryIfIdle, func(context.Context) (*testRes, error) {
			return nil, nil
		})
		require.ErrorIs(t, err, ErrClosed)
		assert.False(t, ran)
		_, ran, err = c.Section(context.Background(), "load", Exclusive, nil)
		require.ErrorIs(t, err, ErrClosed)
		assert.False(t, ran)
	})
}

func TestSection_AtomicCommitBlocksQueuedGetAndSection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var loads atomic.Int32
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			loads.Add(1)
			return &testRes{id: "loaded"}, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		seedEntered := make(chan struct{})
		releaseSeed := make(chan struct{})
		seedVal := &testRes{id: "seeded"}

		seedDone := make(chan secOut, 1)
		go func() {
			v, ran, err := c.Section(context.Background(), "k", IfAbsent, func(context.Context) (*testRes, error) {
				close(seedEntered)
				<-releaseSeed
				return seedVal, nil
			})
			seedDone <- secOut{val: v, ran: ran, err: err}
		}()
		<-seedEntered

		// Queue both a plain Get and a second IfAbsent section while seed is running.
		getDone := make(chan resOut, 1)
		go func() {
			v, err := c.Get(context.Background(), "k", struct{}{})
			getDone <- resOut{val: v, err: err}
		}()
		sec2Done := make(chan secOut, 1)
		go func() {
			v, ran, err := c.Section(context.Background(), "k", IfAbsent, func(context.Context) (*testRes, error) {
				assert.Fail(t, "second IfAbsent must observe committed seed")
				return nil, nil
			})
			sec2Done <- secOut{val: v, ran: ran, err: err}
		}()
		synctest.Wait()

		close(releaseSeed)
		s1 := <-seedDone
		require.NoError(t, s1.err)
		assert.True(t, s1.ran)
		assert.Same(t, seedVal, s1.val)

		goOut := <-getDone
		require.NoError(t, goOut.err)
		assert.Same(t, seedVal, goOut.val)

		s2 := <-sec2Done
		require.NoError(t, s2.err)
		assert.False(t, s2.ran)
		assert.Same(t, seedVal, s2.val)
		assert.Equal(t, int32(0), loads.Load())
	})
}

func TestSection_TryIfIdleReturnsResidentWithQueuedWriter(t *testing.T) {
	res := &testRes{id: "resident"}
	c := New(func(context.Context, string, struct{}) (*testRes, error) {
		return res, nil
	}, Options{})
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	_, ran, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
		return res, nil
	})
	require.NoError(t, err)
	require.True(t, ran)

	// Install a reserved writer ticket while the resident entry is still available.
	c.mu.Lock()
	tk, _ := c.locks.reserve("k")
	c.work.Add(1)
	c.mu.Unlock()
	defer c.releaseTicket("k", tk)

	got, ran, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
		assert.Fail(t, "TryIfIdle must not run when resident exists")
		return nil, nil
	})
	require.NoError(t, err)
	assert.False(t, ran)
	assert.Same(t, res, got)
}

func TestSection_IfIdleAndIfAbsentWaitBehindQueuedHeadWithResident(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode Mode
	}{
		{name: "IfIdle", mode: IfIdle},
		{name: "IfAbsent", mode: IfAbsent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				oldRes := &testRes{id: "old"}
				newRes := &testRes{id: "new"}
				c := New[string, struct{}, *testRes](nil, Options{})
				defer func() { require.NoError(t, c.Close(context.Background())) }()

				_, ran, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
					return oldRes, nil
				})
				require.NoError(t, err)
				require.True(t, ran)

				// Simulate a promoted head ticket sitting in locks while oldRes is in ready.
				c.mu.Lock()
				tk, _ := c.locks.reserve("k")
				c.work.Add(1)
				c.mu.Unlock()

				type secOut struct {
					val *testRes
					err error
					ran bool
				}
				done := make(chan secOut, 1)
				go func() {
					v, didRun, sErr := c.Section(context.Background(), "k", tc.mode, func(context.Context) (*testRes, error) {
						return newRes, nil
					})
					done <- secOut{val: v, ran: didRun, err: sErr}
				}()
				synctest.Wait()
				require.Empty(t, done, "%s must queue behind head ticket even when ready[k] is non-nil", tc.name)

				// Head removes oldRes before releasing; queued section now sees absent key and runs fn.
				c.mu.Lock()
				delete(c.ready, "k")
				c.locks.leave("k", tk)
				c.work.Done()
				c.mu.Unlock()

				out := <-done
				require.NoError(t, out.err)
				assert.True(t, out.ran)
				assert.Same(t, newRes, out.val)
			})
		})
	}
}

func TestSection_MultipleQueuedWritersWithdrawal(t *testing.T) {
	t.Run("middle writer withdraws", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var loads atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				if loads.Add(1) == 1 {
					close(started)
					<-release
					return nil, ctx.Err()
				}
				return &testRes{id: "new-load"}, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			getDone := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				getDone <- resOut{val: v, err: err}
			}()
			<-started

			ctx1, cancel1 := context.WithCancel(context.Background())
			s1Err := make(chan error, 1)
			go func() {
				_, _, err := c.Section(ctx1, "k", IfAbsent, func(context.Context) (*testRes, error) {
					assert.Fail(t, "cancelled S1 must not run")
					return nil, nil
				})
				s1Err <- err
			}()
			synctest.Wait()

			seedRes := &testRes{id: "s2"}
			s2Done := make(chan secOut, 1)
			go func() {
				v, ran, err := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
					assert.Equal(t, int32(1), loads.Load())
					return seedRes, nil
				})
				s2Done <- secOut{val: v, ran: ran, err: err}
			}()
			synctest.Wait()

			cancel1()
			require.ErrorIs(t, <-s1Err, context.Canceled)

			// Insert a fresh getter after S1 withdraws; S2 must still run before a second load.
			get2Done := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				get2Done <- resOut{val: v, err: err}
			}()
			synctest.Wait()
			close(release)

			s2 := <-s2Done
			require.NoError(t, s2.err)
			assert.True(t, s2.ran)
			assert.Same(t, seedRes, s2.val)

			g1, g2 := <-getDone, <-get2Done
			require.NoError(t, g1.err)
			require.NoError(t, g2.err)
			assert.Same(t, seedRes, g1.val)
			assert.Same(t, seedRes, g2.val)
			assert.Equal(t, int32(1), loads.Load())
		})
	})

	t.Run("tail writer withdraws", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var loads atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				if loads.Add(1) == 1 {
					close(started)
					<-release
					return nil, ctx.Err()
				}
				return &testRes{id: "new-load"}, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			getDone := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				getDone <- resOut{val: v, err: err}
			}()
			<-started

			seedRes := &testRes{id: "s1"}
			s1Done := make(chan secOut, 1)
			go func() {
				v, ran, err := c.Section(context.Background(), "k", IfAbsent, func(context.Context) (*testRes, error) {
					assert.Equal(t, int32(1), loads.Load())
					return seedRes, nil
				})
				s1Done <- secOut{val: v, ran: ran, err: err}
			}()
			synctest.Wait()

			ctx2, cancel2 := context.WithCancel(context.Background())
			s2Err := make(chan error, 1)
			go func() {
				_, _, err := c.Section(ctx2, "k", Exclusive, func(context.Context) (*testRes, error) {
					assert.Fail(t, "cancelled S2 must not run")
					return nil, nil
				})
				s2Err <- err
			}()
			synctest.Wait()

			cancel2()
			require.ErrorIs(t, <-s2Err, context.Canceled)
			close(release)

			s1 := <-s1Done
			require.NoError(t, s1.err)
			assert.True(t, s1.ran)
			assert.Same(t, seedRes, s1.val)
			g1 := <-getDone
			require.NoError(t, g1.err)
			assert.Same(t, seedRes, g1.val)
			assert.Equal(t, int32(1), loads.Load())
		})
	})
}

func TestSection_CanceledWhileMuHeldDoesNotMutateOrRevoke(t *testing.T) {
	started := make(chan context.Context, 1)
	releaseLoad := make(chan struct{})
	loadedRes := &testRes{id: "loaded"}
	residentRes := &testRes{id: "resident"}

	c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
		started <- ctx
		<-releaseLoad
		return loadedRes, nil
	}, Options{})
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	_, _, err := c.Section(context.Background(), "res", TryIfIdle, func(context.Context) (*testRes, error) {
		return residentRes, nil
	})
	require.NoError(t, err)

	getDone := make(chan resOut, 1)
	go func() {
		v, gErr := c.Get(context.Background(), "load", struct{}{})
		getDone <- resOut{val: v, err: gErr}
	}()
	workCtx := <-started

	// Hold c.mu, start Exclusive callers on both keys, cancel before releasing c.mu.
	ctxLoad, cancelLoad := context.WithCancel(context.Background())
	ctxRes, cancelRes := context.WithCancel(context.Background())
	errLoadSec := make(chan error, 1)
	errResSec := make(chan error, 1)
	var ready sync.WaitGroup
	ready.Add(2)

	c.mu.Lock()
	go func() {
		ready.Done()
		_, ran, sErr := c.Section(ctxLoad, "load", Exclusive, func(context.Context) (*testRes, error) {
			assert.Fail(t, "cancelled Exclusive must not run")
			return nil, nil
		})
		assert.False(t, ran)
		errLoadSec <- sErr
	}()
	go func() {
		ready.Done()
		_, ran, sErr := c.Section(ctxRes, "res", Exclusive, func(context.Context) (*testRes, error) {
			assert.Fail(t, "cancelled Exclusive must not run")
			return nil, nil
		})
		assert.False(t, ran)
		errResSec <- sErr
	}()
	ready.Wait()
	for range 10 {
		runtime.Gosched()
	}
	cancelLoad()
	cancelRes()
	c.mu.Unlock()

	require.ErrorIs(t, <-errLoadSec, context.Canceled)
	require.ErrorIs(t, <-errResSec, context.Canceled)
	assert.NoError(t, workCtx.Err())
	assert.Equal(t, int32(0), residentRes.closed.Load())
	v, st := c.Peek("res", false)
	assert.Equal(t, Hit, st)
	assert.Same(t, residentRes, v)

	close(releaseLoad)
	goOut := <-getDone
	require.NoError(t, goOut.err)
	assert.Same(t, loadedRes, goOut.val)
}

func TestSection_CanceledAndSealedBeforeAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		closeEntered := make(chan struct{})
		closeRelease := make(chan struct{})
		res := &testRes{
			id: "old",
			closeFn: func() error {
				close(closeEntered)
				<-closeRelease
				return nil
			},
		}
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			return res, nil
		}, Options{})

		_, err := c.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		secErr := make(chan error, 1)
		go func() {
			_, ran, err := c.Section(ctx, "k", Exclusive, func(context.Context) (*testRes, error) {
				assert.Fail(t, "callback must not run after cancellation during close")
				return nil, nil
			})
			assert.False(t, ran)
			secErr <- err
		}()
		<-closeEntered
		cancel()
		close(closeRelease)
		require.ErrorIs(t, <-secErr, context.Canceled)

		closeEntered2 := make(chan struct{})
		closeRelease2 := make(chan struct{})
		res2 := &testRes{
			id: "old2",
			closeFn: func() error {
				close(closeEntered2)
				<-closeRelease2
				return nil
			},
		}
		_, _, err = c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return res2, nil
		})
		require.NoError(t, err)

		secErr2 := make(chan error, 1)
		go func() {
			_, ran, err := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
				assert.Fail(t, "callback must not run after cache seal")
				return nil, nil
			})
			assert.False(t, ran)
			secErr2 <- err
		}()
		<-closeEntered2

		closeDone := make(chan error, 1)
		go func() { closeDone <- c.Close(context.Background()) }()
		synctest.Wait()
		close(closeRelease2)

		require.ErrorIs(t, <-secErr2, ErrClosed)
		require.NoError(t, <-closeDone)
	})
}

func TestSection_NoCallbacksUnderLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sem := make(chan struct{}, 1)
		sem <- struct{}{}
		loadEntered := make(chan struct{})

		c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
			<-sem
			defer func() { sem <- struct{}{} }()
			close(loadEntered)
			<-ctx.Done()
			return nil, ctx.Err()
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		ctxA, cancelA := context.WithCancel(context.Background())
		getErr := make(chan error, 1)
		go func() {
			_, err := c.Get(ctxA, "A", struct{}{})
			getErr <- err
		}()
		<-loadEntered

		secDone := make(chan error, 1)
		go func() {
			_, ran, err := c.Section(context.Background(), "B", Exclusive, func(context.Context) (*testRes, error) {
				<-sem
				defer func() { sem <- struct{}{} }()
				return nil, nil
			})
			assert.True(t, ran)
			secDone <- err
		}()
		synctest.Wait()

		cancelA()
		require.ErrorIs(t, <-getErr, context.Canceled)
		require.NoError(t, <-secDone)
	})
}

func TestSection_ExclusiveCloseErrorSkipsFnAndFollowersProceed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errClose := errors.New("close failed")
		closeEntered := make(chan struct{})
		closeRelease := make(chan struct{})
		res := &testRes{
			id: "bad-close",
			closeFn: func() error {
				close(closeEntered)
				<-closeRelease
				return errClose
			},
		}
		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			return res, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, err := c.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)

		firstErr := make(chan error, 1)
		go func() {
			_, ran, sErr := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
				assert.Fail(t, "fn must be skipped when taken close fails")
				return nil, nil
			})
			assert.False(t, ran)
			firstErr <- sErr
		}()
		<-closeEntered

		nextRes := &testRes{id: "next"}
		followerDone := make(chan secOut, 1)
		go func() {
			v, ran, sErr := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
				return nextRes, nil
			})
			followerDone <- secOut{val: v, ran: ran, err: sErr}
		}()
		synctest.Wait()

		close(closeRelease)
		require.ErrorIs(t, <-firstErr, errClose)
		fo := <-followerDone
		require.NoError(t, fo.err)
		assert.True(t, fo.ran)
		assert.Same(t, nextRes, fo.val)

		// Panicking close in Exclusive is recovered as ErrCallbackPanic, skips fn, and frees key.
		nextRes.closeFn = func() error { panic("close boom") }
		_, ran, err := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
			assert.Fail(t, "fn must be skipped after panicking close")
			return nil, nil
		})
		require.ErrorIs(t, err, ErrCallbackPanic)
		assert.False(t, ran)

		afterRes := &testRes{id: "after-panic"}
		got, ran, err := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
			return afterRes, nil
		})
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Same(t, afterRes, got)
	})
}

func TestSection_FnErrorPanicGoexitAndNilValues(t *testing.T) {
	t.Run("error keeps ownership", func(t *testing.T) {
		c := New[string, struct{}, *testRes](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		owned := &testRes{id: "owned"}
		errFn := errors.New("fn failed")
		got, ran, err := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
			return owned, errFn
		})
		require.ErrorIs(t, err, errFn)
		assert.True(t, ran)
		assert.Nil(t, got)
		assert.Equal(t, int32(0), owned.closed.Load())
		assert.Equal(t, 0, c.Len())
	})

	t.Run("fn panic unwinds in caller and releases key", func(t *testing.T) {
		c := New[string, struct{}, *testRes](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		assert.PanicsWithValue(t, "caller boom", func() {
			_, _, _ = c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
				panic("caller boom")
			})
		})

		_, st := c.Peek("k", false)
		assert.Equal(t, Miss, st)
	})

	t.Run("fn Goexit releases key", func(t *testing.T) {
		c := New[string, struct{}, *testRes](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
				runtime.Goexit()
				return nil, nil
			})
		}()
		wg.Wait()

		_, st := c.Peek("k", false)
		assert.Equal(t, Miss, st)
	})

	t.Run("interface zero, typed nil, and unsafe.Pointer", func(t *testing.T) {
		c := New[string, struct{}, any](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		got, ran, err := c.Section(context.Background(), "empty", Exclusive, func(context.Context) (any, error) {
			return nil, nil
		})
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Nil(t, got)
		assert.Equal(t, 0, c.Len())

		var typedNil *testRes
		got, ran, err = c.Section(context.Background(), "typed", Exclusive, func(context.Context) (any, error) {
			return typedNil, nil
		})
		require.ErrorIs(t, err, ErrNilValue)
		assert.True(t, ran)
		assert.Nil(t, got)

		got, ran, err = c.Section(context.Background(), "unsafe-nil", Exclusive, func(context.Context) (any, error) {
			return unsafe.Pointer(nil), nil
		})
		require.ErrorIs(t, err, ErrNilValue)
		assert.True(t, ran)
		assert.Nil(t, got)

		x := 99
		got, ran, err = c.Section(context.Background(), "unsafe-ok", Exclusive, func(context.Context) (any, error) {
			return unsafe.Pointer(&x), nil
		})
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Equal(t, unsafe.Pointer(&x), got)
	})

	t.Run("concrete zero primitive leaves key empty while non-zero publishes", func(t *testing.T) {
		c := New[string, struct{}, int](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		got, ran, err := c.Section(context.Background(), "z", Exclusive, func(context.Context) (int, error) {
			return 0, nil
		})
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Equal(t, 0, got)
		assert.Equal(t, 0, c.Len())

		got, ran, err = c.Section(context.Background(), "z", Exclusive, func(context.Context) (int, error) {
			return 42, nil
		})
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Equal(t, 42, got)
		assert.Equal(t, 1, c.Len())
	})
}

func TestSection_CallerCtxValuesAndCommitAfterCallerCancel(t *testing.T) {
	type txKey struct{}
	c := New[string, struct{}, *testRes](nil, Options{})
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), txKey{}, "tx-1"))
	built := &testRes{id: "built"}
	got, ran, err := c.Section(ctx, "k", Exclusive, func(work context.Context) (*testRes, error) {
		assert.Equal(t, "tx-1", work.Value(txKey{}))
		cancel()
		assert.ErrorIs(t, work.Err(), context.Canceled)
		return built, nil
	})
	require.NoError(t, err)
	assert.True(t, ran)
	assert.Same(t, built, got)

	v, st := c.Peek("k", false)
	assert.Equal(t, Hit, st)
	assert.Same(t, built, v)
}

func TestSection_TryRefusalLeavesLoadJoinable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		res := &testRes{id: "v"}

		c := New(func(context.Context, string, struct{}) (*testRes, error) {
			calls.Add(1)
			close(started)
			<-release
			return res, nil
		}, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		g1 := make(chan resOut, 1)
		go func() {
			v, err := c.Get(context.Background(), "k", struct{}{})
			g1 <- resOut{val: v, err: err}
		}()
		<-started

		_, ran, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			assert.Fail(t, "must not run")
			return nil, nil
		})
		require.ErrorIs(t, err, ErrBusy)
		assert.False(t, ran)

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

func TestRemoveSame_IdentityPassivePanicAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r1 := &testRes{id: "r1"}
		r2 := &testRes{id: "r2"}
		started := make(chan context.Context, 1)
		release := make(chan struct{})
		var loadCalls atomic.Int32

		c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
			if loadCalls.Add(1) == 1 {
				started <- ctx
				<-release
				return r1, nil
			}
			return &testRes{id: "r1-retry"}, nil
		}, Options{})

		getDone := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "k", struct{}{})
			getDone <- err
		}()
		workCtx := <-started

		// Direct RemoveSame does not queue behind an in-flight load.
		require.NoError(t, c.RemoveSame(context.Background(), "k", r1))
		assert.NoError(t, workCtx.Err())
		c.mu.Lock()
		qLen := len(c.locks["k"])
		head := c.locks.front("k")
		var headShared *flight[*testRes]
		if head != nil {
			headShared = head.shared
		}
		c.mu.Unlock()
		assert.Equal(t, 1, qLen)
		assert.NotNil(t, headShared)

		close(release)
		require.NoError(t, <-getDone)
		assert.Equal(t, int32(0), r1.closed.Load())

		// Queued RemoveSame cancelled while waiting behind TryRemove on the same instance.
		tryEntered := make(chan struct{})
		tryRelease := make(chan struct{})
		r1.tryCloseFn = func(time.Duration) (bool, error) {
			close(tryEntered)
			<-tryRelease
			return false, nil
		}
		tryDone := make(chan error, 1)
		go func() {
			_, tErr := c.TryRemove("k")
			tryDone <- tErr
		}()
		<-tryEntered

		cancelCtx, cancel := context.WithCancel(context.Background())
		rmCancelDone := make(chan error, 1)
		go func() { rmCancelDone <- c.RemoveSame(cancelCtx, "k", r1) }()
		synctest.Wait()
		c.mu.Lock()
		queuedDuringTry := len(c.locks["k"])
		c.mu.Unlock()
		assert.Equal(t, 2, queuedDuringTry)
		cancel()
		require.ErrorIs(t, <-rmCancelDone, context.Canceled)
		close(tryRelease)
		require.NoError(t, <-tryDone)
		r1.tryCloseFn = nil

		// Remove r1 cleanly before testing r2/r3.
		require.NoError(t, c.RemoveSame(context.Background(), "k", r1))
		assert.Equal(t, int32(1), r1.closed.Load())
		assert.Equal(t, 0, c.Len())

		// Pre-canceled RemoveSame refuses without removing a matching entry.
		_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return r2, nil
		})
		require.NoError(t, err)
		preCanceled, preCancel := context.WithCancel(context.Background())
		preCancel()
		require.ErrorIs(t, c.RemoveSame(preCanceled, "k", r2), context.Canceled)
		assert.Equal(t, int32(0), r2.closed.Load())

		// Typed-nil pointer and stale pointer are safe no-ops; matching pointer closes.
		require.NoError(t, c.RemoveSame(context.Background(), "k", nil))
		require.NoError(t, c.RemoveSame(context.Background(), "k", r1))
		assert.Equal(t, int32(0), r2.closed.Load())

		errClose := errors.New("remove close err")
		r2.closeFn = func() error { return errClose }
		require.ErrorIs(t, c.RemoveSame(context.Background(), "k", r2), errClose)
		assert.Equal(t, int32(1), r2.closed.Load())

		r3 := &testRes{id: "r3", closeFn: func() error { panic("remove boom") }}
		_, _, err = c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return r3, nil
		})
		require.NoError(t, err)
		require.ErrorIs(t, c.RemoveSame(context.Background(), "k", r3), ErrCallbackPanic)
		_, st := c.Peek("k", false)
		assert.Equal(t, Miss, st)

		// Queued RemoveSame behind Exclusive closing the same instance wakes with ErrClosed when cache seals.
		closeEntered := make(chan struct{})
		closeRelease := make(chan struct{})
		r4 := &testRes{
			id: "r4",
			closeFn: func() error {
				close(closeEntered)
				<-closeRelease
				return nil
			},
		}
		_, _, err = c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return r4, nil
		})
		require.NoError(t, err)
		secDone := make(chan error, 1)
		go func() {
			_, _, sErr := c.Section(context.Background(), "k", Exclusive, nil)
			secDone <- sErr
		}()
		<-closeEntered
		rmSealDone := make(chan error, 1)
		go func() { rmSealDone <- c.RemoveSame(context.Background(), "k", r4) }()
		synctest.Wait()
		require.Empty(t, rmSealDone, "RemoveSame must queue while Exclusive is closing r4")
		closeDone := make(chan error, 1)
		go func() { closeDone <- c.Close(context.Background()) }()
		require.ErrorIs(t, <-rmSealDone, ErrClosed)
		close(closeRelease)
		require.NoError(t, <-secDone)
		require.NoError(t, <-closeDone)

		// Closed cache refuses RemoveSame with ErrClosed.
		require.ErrorIs(t, c.RemoveSame(context.Background(), "k", r4), ErrClosed)
	})

	t.Run("non-comparable, untyped nil, and distinct zero-sized pointer types", func(t *testing.T) {
		type zeroA struct{}
		type zeroB struct{}
		c := New[string, struct{}, any](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, _, err := c.Section(context.Background(), "nc", TryIfIdle, func(context.Context) (any, error) {
			return nonCompVal("abc"), nil
		})
		require.NoError(t, err)
		require.NoError(t, c.RemoveSame(context.Background(), "nc", nonCompVal("abc")))
		require.NoError(t, c.RemoveSame(context.Background(), "nc", nil))
		assert.Equal(t, 1, c.Len())

		aPtr := &zeroA{}
		bPtr := &zeroB{}
		_, _, err = c.Section(context.Background(), "zero", TryIfIdle, func(context.Context) (any, error) {
			return aPtr, nil
		})
		require.NoError(t, err)
		// Different dynamic pointer types never match even if they share zerobase address.
		require.NoError(t, c.RemoveSame(context.Background(), "zero", bPtr))
		_, st := c.Peek("zero", false)
		assert.Equal(t, Hit, st)
		require.NoError(t, c.RemoveSame(context.Background(), "zero", aPtr))
		_, st = c.Peek("zero", false)
		assert.Equal(t, Miss, st)
	})
}

func TestRemoveSame_QueuedStaleWatcherDoesNotRemoveReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		closeEntered := make(chan struct{})
		closeRelease := make(chan struct{})
		r1 := &testRes{
			id: "r1",
			closeFn: func() error {
				close(closeEntered)
				<-closeRelease
				return nil
			},
		}
		r2 := &testRes{id: "r2"}
		other := &testRes{id: "other"}
		c := New[string, struct{}, *testRes](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
			return r1, nil
		})
		require.NoError(t, err)

		secEntered := make(chan struct{})
		secRelease := make(chan struct{})
		secDone := make(chan error, 1)
		go func() {
			_, _, sErr := c.Section(context.Background(), "k", Exclusive, func(context.Context) (*testRes, error) {
				close(secEntered)
				<-secRelease
				return r2, nil
			})
			secDone <- sErr
		}()
		<-closeEntered

		// RemoveSame for a different instance returns immediately during r1.Close().
		require.NoError(t, c.RemoveSame(context.Background(), "k", other))

		// RemoveSame for r1 arriving during Exclusive's close of r1 queues and does not return early.
		rmDone := make(chan error, 1)
		go func() { rmDone <- c.RemoveSame(context.Background(), "k", r1) }()
		synctest.Wait()

		require.Empty(t, rmDone)
		c.mu.Lock()
		qLen := len(c.locks["k"])
		c.mu.Unlock()
		assert.Equal(t, 2, qLen)

		// Once r1.Close() finishes and Exclusive runs fn, claiming is cleared so a new
		// RemoveSame(r1) returns immediately without queueing behind fn.
		close(closeRelease)
		<-secEntered
		require.NoError(t, c.RemoveSame(context.Background(), "k", r1))
		c.mu.Lock()
		qLenDuringFn := len(c.locks["k"])
		c.mu.Unlock()
		assert.Equal(t, 2, qLenDuringFn)

		close(secRelease)
		require.NoError(t, <-secDone)
		require.NoError(t, <-rmDone)

		assert.Equal(t, int32(1), r1.closed.Load())
		assert.Equal(t, int32(0), r2.closed.Load())
		got, st := c.Peek("k", false)
		assert.Equal(t, Hit, st)
		assert.Same(t, r2, got)
	})
}

func TestRemoveSame_ClaimingVetoAndPrePublicationWatcher(t *testing.T) {
	t.Run("vetoed TryRemove claim queues matching RemoveSame and closes after restore", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tryEntered := make(chan struct{})
			tryRelease := make(chan struct{})
			want := &testRes{
				id: "want",
				tryCloseFn: func(time.Duration) (bool, error) {
					close(tryEntered)
					<-tryRelease
					return false, nil
				},
			}
			other := &testRes{id: "other"}
			c := New[string, struct{}, *testRes](nil, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
				return want, nil
			})
			require.NoError(t, err)

			tryDone := make(chan tryOut, 1)
			go func() {
				removed, tErr := c.TryRemove("k")
				tryDone <- tryOut{removed: removed, err: tErr}
			}()
			<-tryEntered

			// Unrelated instance returns immediately during TryRemove.
			require.NoError(t, c.RemoveSame(context.Background(), "k", other))

			// Matching instance must queue behind TryRemove and remove want after veto restore.
			rmDone := make(chan error, 1)
			go func() { rmDone <- c.RemoveSame(context.Background(), "k", want) }()
			synctest.Wait()
			require.Empty(t, rmDone)
			c.mu.Lock()
			qLen := len(c.locks["k"])
			c.mu.Unlock()
			assert.Equal(t, 2, qLen)

			close(tryRelease)
			to := <-tryDone
			require.NoError(t, to.err)
			assert.False(t, to.removed)
			require.NoError(t, <-rmDone)
			assert.Equal(t, int32(1), want.closed.Load())
			assert.Equal(t, 0, c.Len())
		})
	})

	t.Run("vetoed idle GC claim queues matching RemoveSame and closes after restore", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gcEntered := make(chan struct{})
			gcRelease := make(chan struct{})
			var enteredOnce sync.Once
			want := &testRes{
				id: "gc-want",
				tryCloseFn: func(time.Duration) (bool, error) {
					enteredOnce.Do(func() { close(gcEntered) })
					<-gcRelease
					return false, nil
				},
			}
			c := New[string, struct{}, *testRes](nil, Options{
				TTL:      10 * time.Second,
				GCPeriod: 5 * time.Second,
			})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
				return want, nil
			})
			require.NoError(t, err)

			time.Sleep(10 * time.Second)
			<-gcEntered

			rmDone := make(chan error, 1)
			go func() { rmDone <- c.RemoveSame(context.Background(), "k", want) }()
			synctest.Wait()
			require.Empty(t, rmDone)

			close(gcRelease)
			require.NoError(t, <-rmDone)
			assert.Equal(t, int32(1), want.closed.Load())
			assert.Equal(t, 0, c.Len())
		})
	})

	t.Run("concurrent RemoveSame waits while first RemoveSame is closing want", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			closeEntered := make(chan struct{})
			closeRelease := make(chan struct{})
			want := &testRes{
				id: "rs-want",
				closeFn: func() error {
					close(closeEntered)
					<-closeRelease
					return nil
				},
			}
			c := New[string, struct{}, *testRes](nil, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			_, _, err := c.Section(context.Background(), "k", TryIfIdle, func(context.Context) (*testRes, error) {
				return want, nil
			})
			require.NoError(t, err)

			rm1 := make(chan error, 1)
			go func() { rm1 <- c.RemoveSame(context.Background(), "k", want) }()
			<-closeEntered

			rm2 := make(chan error, 1)
			go func() { rm2 <- c.RemoveSame(context.Background(), "k", want) }()
			synctest.Wait()
			require.Empty(t, rm2, "second RemoveSame must wait until want.Close finishes")

			close(closeRelease)
			require.NoError(t, <-rm1)
			require.NoError(t, <-rm2)
			assert.Equal(t, int32(1), want.closed.Load())
		})
	})

	t.Run("outgoing watcher Pick then RemoveSame across load outcomes", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			withVeto bool
		}{
			{name: "load publishes no veto", withVeto: false},
			{name: "load publishes across TryRemove veto", withVeto: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					loadRelease := make(chan struct{})
					watcherStarted := make(chan struct{})
					pickRes := make(chan resOut, 1)
					proceedRemove := make(chan struct{})
					watcherDone := make(chan error, 1)
					peer1 := &testRes{id: "peer1"}

					var c *Cache[string, struct{}, *testRes]
					c = New(func(context.Context, string, struct{}) (*testRes, error) {
						go func() {
							close(watcherStarted)
							v, pErr := c.Pick(context.Background(), "k")
							pickRes <- resOut{val: v, err: pErr}
							<-proceedRemove
							watcherDone <- c.RemoveSame(context.Background(), "k", peer1)
						}()
						<-watcherStarted
						<-loadRelease
						return peer1, nil
					}, Options{})
					defer func() { require.NoError(t, c.Close(context.Background())) }()

					getDone := make(chan error, 1)
					go func() {
						_, err := c.Get(context.Background(), "k", struct{}{})
						getDone <- err
					}()
					<-watcherStarted
					synctest.Wait()
					require.Empty(t, pickRes, "Pick must wait while the load is running")

					close(loadRelease)
					require.NoError(t, <-getDone)
					po := <-pickRes
					require.NoError(t, po.err)
					assert.Same(t, peer1, po.val)

					if tc.withVeto {
						tryEntered := make(chan struct{})
						tryRelease := make(chan struct{})
						peer1.tryCloseFn = func(time.Duration) (bool, error) {
							close(tryEntered)
							<-tryRelease
							return false, nil
						}
						tryDone := make(chan error, 1)
						go func() {
							_, tErr := c.TryRemove("k")
							tryDone <- tErr
						}()
						<-tryEntered
						close(proceedRemove)
						synctest.Wait()
						require.Empty(t, watcherDone)
						close(tryRelease)
						require.NoError(t, <-tryDone)
					} else {
						close(proceedRemove)
					}

					require.NoError(t, <-watcherDone)
					assert.Equal(t, int32(1), peer1.closed.Load())
					assert.Equal(t, 0, c.Len())
				})
			})
		}

		t.Run("load revoked by IfAbsent publishes replacement without blocking watcher", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				loadRelease := make(chan struct{})
				watcherStarted := make(chan struct{})
				pickRes := make(chan resOut, 1)
				watcherDone := make(chan error, 1)
				secEntered := make(chan struct{})
				secRelease := make(chan struct{})
				peer1 := &testRes{id: "peer1"}
				peer2 := &testRes{id: "peer2"}
				workCtxCh := make(chan context.Context, 1)

				var c *Cache[string, struct{}, *testRes]
				c = New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
					workCtxCh <- ctx
					go func() {
						close(watcherStarted)
						v, pErr := c.Pick(context.Background(), "k")
						pickRes <- resOut{val: v, err: pErr}
						watcherDone <- c.RemoveSame(context.Background(), "k", peer1)
					}()
					<-watcherStarted
					<-loadRelease
					return peer1, nil
				}, Options{})
				defer func() { require.NoError(t, c.Close(context.Background())) }()

				getDone := make(chan error, 1)
				go func() {
					_, err := c.Get(context.Background(), "k", struct{}{})
					getDone <- err
				}()
				workCtx := <-workCtxCh
				synctest.Wait()
				require.Empty(t, pickRes)

				secDone := make(chan error, 1)
				go func() {
					_, _, err := c.Section(context.Background(), "k", IfAbsent, func(context.Context) (*testRes, error) {
						close(secEntered)
						<-secRelease
						return peer2, nil
					})
					secDone <- err
				}()
				<-workCtx.Done()
				synctest.Wait()
				require.Empty(t, watcherDone)

				close(loadRelease)
				<-secEntered
				// Watcher finishes without blocking on IfAbsent's callback; finishLoad closed peer1.
				po := <-pickRes
				require.ErrorIs(t, po.err, ErrMissing)
				assert.Nil(t, po.val)
				require.NoError(t, <-watcherDone)
				assert.Equal(t, int32(1), peer1.closed.Load())

				close(secRelease)
				require.NoError(t, <-secDone)
				require.NoError(t, <-getDone)
				got, st := c.Peek("k", false)
				assert.Equal(t, Hit, st)
				assert.Same(t, peer2, got)
				assert.Equal(t, int32(0), peer2.closed.Load())
			})
		})

		t.Run("load abandoned by last waiter closes peer1 and leaves cache empty", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				loadRelease := make(chan struct{})
				watcherStarted := make(chan struct{})
				pickRes := make(chan resOut, 1)
				watcherDone := make(chan error, 1)
				peer1 := &testRes{id: "peer1"}

				var c *Cache[string, struct{}, *testRes]
				c = New(func(context.Context, string, struct{}) (*testRes, error) {
					go func() {
						close(watcherStarted)
						v, pErr := c.Pick(context.Background(), "k")
						pickRes <- resOut{val: v, err: pErr}
						watcherDone <- c.RemoveSame(context.Background(), "k", peer1)
					}()
					<-watcherStarted
					<-loadRelease
					return peer1, nil
				}, Options{})
				defer func() { require.NoError(t, c.Close(context.Background())) }()

				ctx, cancel := context.WithCancel(context.Background())
				getDone := make(chan error, 1)
				go func() {
					_, err := c.Get(ctx, "k", struct{}{})
					getDone <- err
				}()
				<-watcherStarted
				synctest.Wait()
				require.Empty(t, pickRes)

				cancel()
				require.ErrorIs(t, <-getDone, context.Canceled)
				synctest.Wait()
				require.Empty(t, watcherDone)
				close(loadRelease)
				po := <-pickRes
				require.ErrorIs(t, po.err, ErrMissing)
				assert.Nil(t, po.val)
				require.NoError(t, <-watcherDone)
				synctest.Wait()
				assert.Equal(t, int32(1), peer1.closed.Load())
				assert.Equal(t, 0, c.Len())
			})
		})

		t.Run("load failure wakes watcher and leaves cache empty", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				loadRelease := make(chan struct{})
				watcherStarted := make(chan struct{})
				pickRes := make(chan resOut, 1)
				watcherDone := make(chan error, 1)
				peer1 := &testRes{id: "peer1"}
				errDial := errors.New("dial failed")

				var c *Cache[string, struct{}, *testRes]
				c = New(func(context.Context, string, struct{}) (*testRes, error) {
					go func() {
						close(watcherStarted)
						v, pErr := c.Pick(context.Background(), "k")
						pickRes <- resOut{val: v, err: pErr}
						watcherDone <- c.RemoveSame(context.Background(), "k", peer1)
					}()
					<-watcherStarted
					<-loadRelease
					return nil, errDial
				}, Options{})
				defer func() { require.NoError(t, c.Close(context.Background())) }()

				getDone := make(chan error, 1)
				go func() {
					_, err := c.Get(context.Background(), "k", struct{}{})
					getDone <- err
				}()
				<-watcherStarted
				synctest.Wait()
				require.Empty(t, pickRes)

				close(loadRelease)
				require.ErrorIs(t, <-getDone, errDial)
				po := <-pickRes
				require.ErrorIs(t, po.err, ErrMissing)
				assert.Nil(t, po.val)
				require.NoError(t, <-watcherDone)
				assert.Equal(t, 0, c.Len())
			})
		})
	})
}

func TestSection_AggressiveBehindPassiveRevokesStuckLoad(t *testing.T) {
	for _, mode := range []Mode{IfAbsent, Exclusive} {
		t.Run(modeName(mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan context.Context, 1)
				c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
					started <- ctx
					<-ctx.Done()
					return nil, ctx.Err()
				}, Options{})
				defer func() { require.NoError(t, c.Close(context.Background())) }()

				getDone := make(chan resOut, 1)
				go func() {
					v, err := c.Get(context.Background(), "k", struct{}{})
					getDone <- resOut{val: v, err: err}
				}()
				workCtx := <-started

				idleVal := &testRes{id: "idle-seed"}
				idleDone := make(chan secOut, 1)
				go func() {
					v, ran, err := c.Section(context.Background(), "k", IfIdle, func(context.Context) (*testRes, error) {
						return idleVal, nil
					})
					idleDone <- secOut{val: v, ran: ran, err: err}
				}()
				synctest.Wait()
				assert.NoError(t, workCtx.Err())

				aggVal := &testRes{id: "agg-seed"}
				aggDone := make(chan secOut, 1)
				go func() {
					v, ran, err := c.Section(context.Background(), "k", mode, func(context.Context) (*testRes, error) {
						return aggVal, nil
					})
					aggDone <- secOut{val: v, ran: ran, err: err}
				}()

				io := <-idleDone
				require.NoError(t, io.err)
				assert.True(t, io.ran)
				assert.Same(t, idleVal, io.val)
				require.ErrorIs(t, workCtx.Err(), context.Canceled)

				ao := <-aggDone
				require.NoError(t, ao.err)
				if mode == IfAbsent {
					assert.False(t, ao.ran)
					assert.Same(t, idleVal, ao.val)
				} else {
					assert.True(t, ao.ran)
					assert.Same(t, aggVal, ao.val)
					assert.Equal(t, int32(1), idleVal.closed.Load())
				}

				goOut := <-getDone
				require.NoError(t, goOut.err)
				assert.NotNil(t, goOut.val)
			})
		})
	}
}

func TestSection_RevokeAndWorkerUnshareBeforeCancel(t *testing.T) {
	t.Run("IfAbsent clears shared before cancelling flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			lateVal := &testRes{id: "late"}
			seedVal := &testRes{id: "seed"}
			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				close(started)
				<-ctx.Done()
				return lateVal, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			getDone := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				getDone <- resOut{val: v, err: err}
			}()
			<-started

			var (
				cancelCalled   atomic.Bool
				sharedAtCancel atomic.Bool
			)
			c.mu.Lock()
			head := c.locks.front("k")
			origCancel := head.shared.cancel
			head.shared.cancel = func() {
				// Locking c.mu here also confirms cancel runs outside c.mu; sticky latch
				// ensures a later cancelWork() call in finishLoad cannot erase an earlier violation.
				c.mu.Lock()
				if head.shared != nil {
					sharedAtCancel.Store(true)
				}
				c.mu.Unlock()
				cancelCalled.Store(true)
				origCancel()
			}
			c.mu.Unlock()

			got, ran, err := c.Section(context.Background(), "k", IfAbsent, func(context.Context) (*testRes, error) {
				return seedVal, nil
			})
			require.NoError(t, err)
			assert.True(t, ran)
			assert.Same(t, seedVal, got)
			assert.True(t, cancelCalled.Load())
			assert.False(t, sharedAtCancel.Load())

			goOut := <-getDone
			require.NoError(t, goOut.err)
			assert.Same(t, seedVal, goOut.val)
			assert.Equal(t, int32(1), lateVal.closed.Load())
		})
	})

	t.Run("finishLoad clears shared before self-cancelling workCtx", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			res := &testRes{id: "ok"}
			c := New(func(context.Context, string, struct{}) (*testRes, error) {
				close(started)
				<-release
				return res, nil
			}, Options{})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			getDone := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				getDone <- resOut{val: v, err: err}
			}()
			<-started

			var (
				cancelCalled   atomic.Bool
				sharedAtCancel atomic.Bool
			)
			c.mu.Lock()
			head := c.locks.front("k")
			origCancel := head.shared.cancel
			head.shared.cancel = func() {
				c.mu.Lock()
				if head.shared != nil {
					sharedAtCancel.Store(true)
				}
				c.mu.Unlock()
				cancelCalled.Store(true)
				origCancel()
			}
			c.mu.Unlock()

			close(release)
			goOut := <-getDone
			synctest.Wait()
			require.NoError(t, goOut.err)
			assert.Same(t, res, goOut.val)
			assert.True(t, cancelCalled.Load())
			assert.False(t, sharedAtCancel.Load())
		})
	})
}

func TestSection_CallerCtxTeardownPanicAfterCommit(t *testing.T) {
	t.Run("deferred teardown panic runs after commit", func(t *testing.T) {
		c := New[string, struct{}, *testRes](nil, Options{})
		defer func() { require.NoError(t, c.Close(context.Background())) }()

		base, cancelBase := context.WithCancel(context.Background())
		defer cancelBase()
		pctx := &panickyValueCtx{Context: base}
		built := &testRes{id: "built"}

		assert.PanicsWithValue(t, "custom ctx Value boom", func() {
			_, _, _ = c.Section(pctx, "k", Exclusive, func(context.Context) (*testRes, error) {
				pctx.armed.Store(true)
				return built, nil
			})
		})

		// Deferred ctx teardown panicked only after commit, so built is published and key is free.
		got, st := c.Peek("k", false)
		assert.Equal(t, Hit, st)
		assert.Same(t, built, got)
		assert.Equal(t, int32(0), built.closed.Load())

		_, ran, err := c.Section(context.Background(), "k", Exclusive, nil)
		require.NoError(t, err)
		assert.False(t, ran)
		assert.Equal(t, int32(1), built.closed.Load())
	})

	t.Run("shutdown AfterFunc recovers panicking caller ctx Value", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := New[string, struct{}, *testRes](nil, Options{})
			base, cancelBase := context.WithCancel(context.Background())
			defer cancelBase()
			pctx := &panickyValueCtx{Context: base}

			entered := make(chan struct{})
			secDone := make(chan error, 1)
			go func() {
				_, _, err := c.Section(pctx, "k", Exclusive, func(work context.Context) (*testRes, error) {
					pctx.armed.Store(true)
					close(entered)
					<-work.Done()
					return nil, work.Err()
				})
				secDone <- err
			}()
			<-entered

			// Close cancels c.root -> AfterFunc invokes cancel() -> removeChild panics in pctx.Value;
			// recovery inside AfterFunc prevents crashing the process and cancels work cleanly.
			require.NoError(t, c.Close(context.Background()))
			require.ErrorIs(t, <-secDone, context.Canceled)
		})
	})
}

func TestSection_SealDuringFnDisposesBuiltValue(t *testing.T) {
	t.Run("with close error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			errDisp := errors.New("dispose fail")
			built := &testRes{
				id:      "built",
				closeFn: func() error { return errDisp },
			}

			c := New[string, struct{}, *testRes](nil, Options{})
			secRes := make(chan secOut, 1)
			go func() {
				got, ran, err := c.Section(context.Background(), "k", Exclusive, func(work context.Context) (*testRes, error) {
					close(entered)
					<-work.Done()
					<-release
					return built, nil
				})
				secRes <- secOut{val: got, ran: ran, err: err}
			}()
			<-entered

			closeRes := make(chan error, 1)
			go func() { closeRes <- c.Close(context.Background()) }()
			synctest.Wait()

			close(release)
			so := <-secRes
			assert.True(t, so.ran)
			assert.Nil(t, so.val)
			require.ErrorIs(t, so.err, ErrClosed)
			require.ErrorIs(t, so.err, errDisp)
			require.ErrorIs(t, <-closeRes, errDisp)
			assert.Equal(t, int32(1), built.closed.Load())
		})
	})

	t.Run("without close error returns bare ErrClosed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			built := &testRes{id: "clean-built"}

			c := New[string, struct{}, *testRes](nil, Options{})
			secRes := make(chan secOut, 1)
			go func() {
				got, ran, err := c.Section(context.Background(), "k", Exclusive, func(work context.Context) (*testRes, error) {
					close(entered)
					<-work.Done()
					<-release
					return built, nil
				})
				secRes <- secOut{val: got, ran: ran, err: err}
			}()
			<-entered

			closeRes := make(chan error, 1)
			go func() { closeRes <- c.Close(context.Background()) }()
			synctest.Wait()

			close(release)
			so := <-secRes
			assert.True(t, so.ran)
			assert.Nil(t, so.val)
			assert.Equal(t, ErrClosed, so.err)
			require.NoError(t, <-closeRes)
			assert.Equal(t, int32(1), built.closed.Load())
		})
	})
}

func modeName(m Mode) string {
	switch m {
	case IfAbsent:
		return "IfAbsent"
	case Exclusive:
		return "Exclusive"
	default:
		return "other"
	}
}
