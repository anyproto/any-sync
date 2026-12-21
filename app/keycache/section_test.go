package keycache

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

func TestSection_ModesOnLoading(t *testing.T) {
	t.Run("honours cancel", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			mode        SectionMode
			expectEnter bool
		}{
			{"Exclusive", ModeExclusive, true},
			{"IfAbsent", ModeIfAbsent, true},
			{"IfIdle", ModeIfIdle, false},
			{"TryIfIdle", ModeTryIfIdle, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					started := make(chan struct{})
					release := make(chan struct{})
					var calls atomic.Int32
					c := New(func(loadCtx context.Context, key string) (*probeObj, error) {
						if calls.Add(1) == 1 {
							close(started)
							select {
							case <-loadCtx.Done():
								return nil, loadCtx.Err()
							case <-release:
								return newProbe("v1"), nil
							}
						}
						return newProbe("v2"), nil
					})

					getDone := make(chan *probeObj, 1)
					go func() {
						v, err := c.Get(context.Background(), "k")
						assert.NoError(t, err)
						getDone <- v
					}()
					<-started

					entered := make(chan struct{})
					secRelease := make(chan struct{})
					secDone := make(chan error, 1)
					go func() {
						secDone <- c.Section(context.Background(), "k", tc.mode, func(fnCtx context.Context) error {
							close(entered)
							<-secRelease
							return nil
						})
					}()

					if tc.expectEnter {
						<-entered
						// Get must remain blocked while Section runs fn.
						synctest.Wait()
						assert.Empty(t, getDone)
						close(secRelease)
						require.NoError(t, <-secDone)
						v := <-getDone
						assert.Equal(t, "v2", v.id)
						assert.Equal(t, int32(2), calls.Load())
					} else {
						require.ErrorIs(t, <-secDone, ErrExists)
						close(release)
						v := <-getDone
						assert.Equal(t, "v1", v.id)
						assert.Equal(t, int32(1), calls.Load())
					}
					require.NoError(t, c.Close(context.Background()))
				})
			})
		}
	})

	t.Run("ignores cancel and publishes value", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mode SectionMode
		}{
			{"Exclusive", ModeExclusive},
			{"IfAbsent", ModeIfAbsent},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					obj1 := newProbe("v1")
					started := make(chan struct{})
					loadCanceled := make(chan struct{})
					release := make(chan struct{})
					c := New(func(loadCtx context.Context, key string) (*probeObj, error) {
						close(started)
						<-loadCtx.Done()
						close(loadCanceled)
						<-release
						return obj1, nil
					})

					getDone := make(chan *probeObj, 1)
					go func() {
						v, err := c.Get(context.Background(), "k")
						assert.NoError(t, err)
						getDone <- v
					}()
					<-started

					entered := make(chan struct{})
					secDone := make(chan error, 1)
					go func() {
						secDone <- c.Section(context.Background(), "k", tc.mode, func(fnCtx context.Context) error {
							close(entered)
							return nil
						})
					}()
					<-loadCanceled
					close(release)

					v := <-getDone
					require.Same(t, obj1, v)
					if tc.mode == ModeIfAbsent {
						require.ErrorIs(t, <-secDone, ErrExists)
						assert.Zero(t, obj1.closes.Load())
					} else {
						<-entered
						require.NoError(t, <-secDone)
						assert.Equal(t, int32(1), obj1.closes.Load())
					}
					require.NoError(t, c.Close(context.Background()))
					assert.Equal(t, int32(1), obj1.closes.Load())
				})
			})
		}
	})
}

func TestSection_MultiPreempterBatonHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		loadCanceled := make(chan struct{})
		releaseLoad := make(chan struct{})
		var calls atomic.Int32
		c := New(func(loadCtx context.Context, key string) (*probeObj, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-loadCtx.Done()
				close(loadCanceled)
				<-releaseLoad
				return nil, loadCtx.Err()
			}
			return newProbe("after"), nil
		})

		getDone := make(chan *probeObj, 1)
		go func() {
			v, err := c.Get(context.Background(), "k")
			assert.NoError(t, err)
			getDone <- v
		}()
		<-started

		// Two sections preempt the same load; s1 cancels before the load exits,
		// so s2 must STILL receive Held without letting Get sneak a fresh load in between.
		s1Ctx, cancelS1 := context.WithCancel(context.Background())
		s1Done := make(chan error, 1)
		go func() {
			s1Done <- c.Section(s1Ctx, "k", ModeExclusive, func(context.Context) error {
				return errors.New("s1 should not run")
			})
		}()
		<-loadCanceled

		enteredS2 := make(chan struct{})
		releaseS2 := make(chan struct{})
		s2Done := make(chan error, 1)
		go func() {
			s2Done <- c.Section(context.Background(), "k", ModeIfAbsent, func(context.Context) error {
				close(enteredS2)
				<-releaseS2
				return nil
			})
		}()
		synctest.Wait()
		cancelS1()
		require.ErrorIs(t, <-s1Done, context.Canceled)

		// Now let the cancelled load fail: slot transitions in-place to Held for s2!
		close(releaseLoad)
		<-enteredS2
		assert.Equal(t, int32(1), calls.Load(), "Get must not sneak in before s2 finishes")
		assert.Empty(t, getDone)

		close(releaseS2)
		require.NoError(t, <-s2Done)
		v := <-getDone
		assert.Equal(t, "after", v.id)
		assert.Equal(t, int32(2), calls.Load())
		require.NoError(t, c.Close(context.Background()))
	})
}

func TestSection_ModeTryIfIdleNeverBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New[string, *probeObj](nil)

		entered := make(chan struct{})
		release := make(chan struct{})
		done1 := make(chan error, 1)
		go func() {
			done1 <- c.Section(context.Background(), "k1", ModeExclusive, func(context.Context) error {
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered

		// TryIfIdle on held k1 returns ErrExists immediately without blocking.
		require.ErrorIs(t, c.Section(context.Background(), "k1", ModeTryIfIdle, func(context.Context) error {
			return errors.New("must not run")
		}), ErrExists)

		// TryIfIdle on absent k2 runs concurrently without waiting on k1.
		ranK2 := false
		require.NoError(t, c.Section(context.Background(), "k2", ModeTryIfIdle, func(context.Context) error {
			ranK2 = true
			return nil
		}))
		assert.True(t, ranK2)

		close(release)
		require.NoError(t, <-done1)
		require.NoError(t, c.Close(context.Background()))
	})
}

func TestSection_CloseWaitsAndBlocksQueuedSections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New[string, *probeObj](nil)
		entered := make(chan struct{})
		release := make(chan struct{})
		var fnCtxCanceled atomic.Bool

		s1Done := make(chan error, 1)
		go func() {
			s1Done <- c.Section(context.Background(), "k", ModeExclusive, func(fnCtx context.Context) error {
				close(entered)
				<-fnCtx.Done()
				fnCtxCanceled.Store(true)
				<-release
				return nil
			})
		}()
		<-entered

		var s2Ran atomic.Bool
		s2Done := make(chan error, 1)
		go func() {
			s2Done <- c.Section(context.Background(), "k", ModeExclusive, func(context.Context) error {
				s2Ran.Store(true)
				return nil
			})
		}()
		synctest.Wait()

		closeCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		require.NoError(t, c.Close(closeCtx))
		assert.Equal(t, 50*time.Millisecond, time.Since(start))
		assert.True(t, fnCtxCanceled.Load(), "Close must cancel running section fnCtx")

		// Queued s2 stays blocked until s1 actually finishes fn, then gets ErrClosed without running!
		synctest.Wait()
		assert.Empty(t, s2Done)
		assert.False(t, s2Ran.Load())

		close(release)
		require.NoError(t, <-s1Done)
		require.ErrorIs(t, <-s2Done, ErrClosed)
		assert.False(t, s2Ran.Load())
		assert.Equal(t, 0, c.Len())
	})
}

func TestSection_CloseWhileClosingActiveValueAndPanicRecovery(t *testing.T) {
	t.Run("Close overtakes Section closing active value", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			errClose := errors.New("close err")
			enteredClose := make(chan struct{})
			releaseClose := make(chan struct{})
			obj := newProbe("k")
			obj.closeFn = func() error {
				close(enteredClose)
				<-releaseClose
				return errClose
			}

			c := New[string, *probeObj](nil)
			require.NoError(t, c.PutIfAbsent("k", obj))

			var ran atomic.Bool
			secDone := make(chan error, 1)
			go func() {
				secDone <- c.Section(context.Background(), "k", ModeExclusive, func(context.Context) error {
					ran.Store(true)
					return nil
				})
			}()
			<-enteredClose

			closeDone := make(chan error, 1)
			go func() {
				closeDone <- c.Close(context.Background())
			}()
			synctest.Wait()
			assert.Empty(t, closeDone)

			close(releaseClose)
			secErr := <-secDone
			require.ErrorIs(t, secErr, ErrClosed)
			require.ErrorIs(t, secErr, errClose)
			assert.False(t, ran.Load())
			require.NoError(t, <-closeDone)
			assert.Equal(t, int32(1), obj.closes.Load())
			assert.Equal(t, 0, c.Len())
		})
	})

	t.Run("panic in val.Close cleans up slot and wakes Close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			enteredClose := make(chan struct{})
			releaseClose := make(chan struct{})
			obj := newProbe("k")
			obj.closeFn = func() error {
				close(enteredClose)
				<-releaseClose
				panic("close boom")
			}

			c := New[string, *probeObj](nil)
			require.NoError(t, c.PutIfAbsent("k", obj))

			panicVal := make(chan any, 1)
			go func() {
				defer func() { panicVal <- recover() }()
				_ = c.Section(context.Background(), "k", ModeExclusive, nil)
			}()
			<-enteredClose

			closeDone := make(chan error, 1)
			go func() {
				closeDone <- c.Close(context.Background())
			}()
			synctest.Wait()
			assert.Empty(t, closeDone)

			close(releaseClose)
			assert.Equal(t, "close boom", <-panicVal)
			require.NoError(t, <-closeDone)
			assert.Equal(t, 0, c.Len())
		})
	})

	t.Run("panic in fn passes baton to queued section", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := New[string, *probeObj](nil)
			entered := make(chan struct{})
			boom := make(chan struct{})
			panicVal := make(chan any, 1)
			go func() {
				defer func() { panicVal <- recover() }()
				_ = c.Section(context.Background(), "k", ModeExclusive, func(context.Context) error {
					close(entered)
					<-boom
					panic("fn boom")
				})
			}()
			<-entered

			s2Ran := make(chan struct{})
			s2Done := make(chan error, 1)
			go func() {
				s2Done <- c.Section(context.Background(), "k", ModeExclusive, func(context.Context) error {
					close(s2Ran)
					return nil
				})
			}()
			synctest.Wait()

			close(boom)
			assert.Equal(t, "fn boom", <-panicVal)
			<-s2Ran
			require.NoError(t, <-s2Done)
			assert.Equal(t, 0, c.Len())
			require.NoError(t, c.Close(context.Background()))
		})
	})
}

func TestSection_IfAbsentPreemptThenDrainingCancelNoWedge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		releaseLoad := make(chan struct{})
		obj := newProbe("k")
		c := New(func(loadCtx context.Context, key string) (*probeObj, error) {
			close(started)
			<-releaseLoad // deliberately ignores loadCtx cancel
			return obj, nil
		})

		acqDone := make(chan *Lease[*probeObj], 1)
		go func() {
			l, err := c.Acquire(context.Background(), "k")
			assert.NoError(t, err)
			acqDone <- l
		}()
		<-started

		// ModeIfAbsent preempts the in-flight load (hasPreempt = true).
		secDone := make(chan error, 1)
		go func() {
			secDone <- c.Section(context.Background(), "k", ModeIfAbsent, func(context.Context) error {
				return nil
			})
		}()
		synctest.Wait()

		// Load ignores cancellation and publishes Active; Acquire pins it, then Evict starts Draining.
		close(releaseLoad)
		l := <-acqDone
		evCtx, cancelEv := context.WithCancel(context.Background())
		evDone := make(chan error, 1)
		go func() {
			_, err := c.Evict(evCtx, "k")
			evDone <- err
		}()
		synctest.Wait()

		// Cancel Evict: ModeIfAbsent must NOT hold s.preempters on Draining, so Draining reverts to Active.
		cancelEv()
		require.ErrorIs(t, <-evDone, context.Canceled)
		require.ErrorIs(t, <-secDone, ErrExists)

		l.Release()
		require.NoError(t, c.Close(context.Background()))
		assert.Equal(t, int32(1), obj.closes.Load())
		assert.Equal(t, 0, c.Len())
	})
}

func TestSection_CancelDuringCloseSkipsFnAndHandsOffBaton(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		closeEntered := make(chan struct{})
		closeRelease := make(chan struct{})
		errClose := errors.New("close failed")
		obj := newProbe("k")
		obj.closeFn = func() error {
			close(closeEntered)
			<-closeRelease
			return errClose
		}
		c := New[string, *probeObj](nil)
		require.NoError(t, c.PutIfAbsent("k", obj))

		s1Ctx, cancelS1 := context.WithCancel(context.Background())
		var s1Ran atomic.Bool
		s1Done := make(chan error, 1)
		go func() {
			s1Done <- c.Section(s1Ctx, "k", ModeExclusive, func(context.Context) error {
				s1Ran.Store(true)
				return nil
			})
		}()
		<-closeEntered

		// Queue a second exclusive section waiting for close to finish.
		s2Ran := make(chan struct{})
		s2Done := make(chan error, 1)
		go func() {
			s2Done <- c.Section(context.Background(), "k", ModeExclusive, func(context.Context) error {
				close(s2Ran)
				return nil
			})
		}()
		synctest.Wait()

		// Cancel s1 while closeValue is still running.
		cancelS1()
		close(closeRelease)

		s1Err := <-s1Done
		require.ErrorIs(t, s1Err, errClose)
		require.ErrorIs(t, s1Err, context.Canceled)
		assert.False(t, s1Ran.Load(), "canceled section must not enter fn after closeValue")

		// Queued s2 still runs cleanly via baton handoff.
		<-s2Ran
		require.NoError(t, <-s2Done)
		assert.Equal(t, 0, c.Len())
		require.NoError(t, c.Close(context.Background()))
	})
}

func TestSection_CustomOnBusyFailRespectsOnActiveAndOnLoading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		custom := SectionMode{
			OnActive:  SectionCloseActive,
			OnLoading: SectionCancelLoad,
			OnBusy:    SectionFail,
		}
		c := New(func(loadCtx context.Context, key string) (*probeObj, error) {
			<-loadCtx.Done()
			return nil, loadCtx.Err()
		})

		// Unpinned active slot IS closed and entered despite OnBusy: SectionFail.
		obj := newProbe("unpinned")
		require.NoError(t, c.PutIfAbsent("a", obj))
		var ran bool
		require.NoError(t, c.Section(context.Background(), "a", custom, func(context.Context) error {
			ran = true
			return nil
		}))
		assert.True(t, ran)
		assert.Equal(t, int32(1), obj.closes.Load())

		// Pinned active slot requires draining (busy), so OnBusy: SectionFail returns ErrExists.
		objPinned := newProbe("pinned")
		require.NoError(t, c.PutIfAbsent("p", objPinned))
		l, st := c.TryAcquire("p", false)
		require.Equal(t, PeekHit, st)
		require.ErrorIs(t, c.Section(context.Background(), "p", custom, func(context.Context) error { return nil }), ErrExists)
		l.Release()

		// Loading slot IS canceled and entered despite OnBusy: SectionFail.
		getDone := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "l")
			getDone <- err
		}()
		synctest.Wait()
		var ranL bool
		require.NoError(t, c.Section(context.Background(), "l", custom, func(context.Context) error {
			ranL = true
			return nil
		}))
		assert.True(t, ranL)

		require.NoError(t, c.Close(context.Background()))
		<-getDone
	})
}
