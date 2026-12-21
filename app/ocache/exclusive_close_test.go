package ocache

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExclusive_CtxEndsAsValueIsTaken: a section's ctx ends right after the
// section takes an active value. On an open cache the value goes back to
// active and stays alive; on a cache whose Close gave up on the taken entry
// the section closes the value and drops the entry.
func TestExclusive_CtxEndsAsValueIsTaken(t *testing.T) {
	t.Run("cache open", func(t *testing.T) {
		eachMode(t, func(t *testing.T, mode Option) {
			c, ex := newTestCache(t, newStepLoader(true).load, mode)
			obj := newProbe("id")
			require.NoError(t, c.Add("id", obj))
			ec, looking, resume := pauseAfterTake(true)
			s := goSection(ex, Exclusive.Exclusive, ec, "id")
			recv(t, looking)
			requireTaken(t, c, "id")
			resume()
			require.ErrorIs(t, recv(t, s.done), context.Canceled)
			assert.Empty(t, s.entered, "fn does not run")
			assert.Zero(t, obj.closes.Load(), "the value stays alive")
			requireGot(t, goGet(c, ctx, "id"), obj)
			require.NoError(t, c.Close())
			assert.Equal(t, int32(1), obj.closes.Load())
		})
	})
	t.Run("cache closed", func(t *testing.T) {
		eachMode(t, func(t *testing.T, mode Option) {
			c, ex := newTestCache(t, newStepLoader(true).load, mode, WithCloseTimeout(time.Second))
			obj := newProbe("id")
			require.NoError(t, c.Add("id", obj))
			ec, looking, resume := pauseAfterTake(true)
			s := goSection(ex, Exclusive.Exclusive, ec, "id")
			recv(t, looking)
			requireTaken(t, c, "id")
			start := time.Now()
			require.NoError(t, recv(t, async(c.Close)))
			assert.Equal(t, time.Second, time.Since(start), "Close gives up on the taken entry")
			resume()
			require.ErrorIs(t, recv(t, s.done), context.Canceled)
			assert.Empty(t, s.entered, "fn does not run")
			assert.Equal(t, int32(1), obj.closes.Load(), "the section closes the value")
			assert.Equal(t, 0, c.Len())
		})
	})
}

// TestExclusive_CloseAsValueIsTaken: Close starts right after a section with
// a live ctx takes an active value. The section closes the value, runs no
// fn and returns ErrClosed, and Close returns without spending its timeout.
func TestExclusive_CloseAsValueIsTaken(t *testing.T) {
	for _, withFn := range []bool{true, false} {
		t.Run(fmt.Sprintf("fn=%v", withFn), func(t *testing.T) {
			eachMode(t, func(t *testing.T, mode Option) {
				c, ex := newTestCache(t, newStepLoader(true).load, mode)
				obj := newProbe("id")
				require.NoError(t, c.Add("id", obj))
				var ran atomic.Bool
				var fn func(context.Context) error
				if withFn {
					fn = func(context.Context) error { ran.Store(true); return nil }
				}
				ec, looking, resume := pauseAfterTake(false)
				s := async(func() error { return ex.Exclusive(ec, "id", fn) })
				recv(t, looking)
				requireTaken(t, c, "id")
				start := time.Now()
				closed := async(c.Close)
				requireBlocked(t, closed, "Close while the section holds the taken value")
				resume()
				require.ErrorIs(t, recv(t, s), ErrClosed)
				assert.False(t, ran.Load(), "fn does not run")
				require.NoError(t, recv(t, closed))
				assert.Zero(t, time.Since(start))
				assert.Equal(t, int32(1), obj.closes.Load())
				assert.Equal(t, 0, c.Len())
			})
		})
	}
}

// TestExclusive_CloseWhileSectionClosesValue: Close runs while a section
// closes the value it took. fn does not start, the section returns ErrClosed
// joined with the value's close error, and Close waits for the section.
func TestExclusive_CloseWhileSectionClosesValue(t *testing.T) {
	errClose := errors.New("close failed")
	eachMode(t, func(t *testing.T, mode Option) {
		c, ex := newTestCache(t, newStepLoader(true).load, mode)
		obj := gatedProbe("id", true)
		obj.closeErr = errClose
		require.NoError(t, c.Add("id", obj))
		var ran atomic.Bool
		s := async(func() error {
			return ex.Exclusive(ctx, "id", func(context.Context) error { ran.Store(true); return nil })
		})
		assert.Equal(t, "close", recv(t, obj.entered))
		start := time.Now()
		closed := async(c.Close)
		requireBlocked(t, closed, "Close while the section closes the value")
		close(obj.gate)
		err := recv(t, s)
		require.ErrorIs(t, err, ErrClosed)
		assert.ErrorIs(t, err, errClose)
		assert.False(t, ran.Load(), "fn does not start")
		require.NoError(t, recv(t, closed))
		assert.Zero(t, time.Since(start))
		assert.Equal(t, int32(1), obj.closes.Load())
		assert.Equal(t, 0, c.Len())
	})
}

// TestExclusive_CloseAsTakenValueClosePanics: Close starts right after a
// section takes an active value whose Close panics. The panic reaches the
// section's caller, the entry is gone, a waiter on the id is released and
// Close returns without spending its timeout.
func TestExclusive_CloseAsTakenValueClosePanics(t *testing.T) {
	eachMode(t, func(t *testing.T, mode Option) {
		c, ex := newTestCache(t, newStepLoader(true).load, mode, WithCloseTimeout(time.Second))
		obj := newProbe("id")
		obj.closePanic = "close boom"
		require.NoError(t, c.Add("id", obj))
		ec, looking, resume := pauseAfterTake(false)
		s := async(func() (p any) {
			defer func() { p = recover() }()
			_ = ex.Exclusive(ec, "id", nil)
			return nil
		})
		recv(t, looking)
		requireTaken(t, c, "id")
		waiter := async(func() error { return c.WaitClosing(ctx, "id") })
		start := time.Now()
		closed := async(c.Close)
		requireBlocked(t, closed, "Close while the section holds the taken value")
		resume()
		assert.Equal(t, "close boom", recv(t, s))
		require.NoError(t, recv(t, waiter))
		require.NoError(t, recv(t, closed))
		assert.Zero(t, time.Since(start), "Close does not spend its timeout")
		assert.Equal(t, int32(1), obj.closes.Load())
		assert.Equal(t, 0, c.Len())
	})
}

// TestExclusive_ClosedCacheReturnsErrClosed: a section that Close overtakes
// returns ErrClosed itself, not wrapped, when the value it took closes
// without an error, whether Close comes as the section takes the value or
// while the section closes it.
func TestExclusive_ClosedCacheReturnsErrClosed(t *testing.T) {
	t.Run("as the value is taken", func(t *testing.T) {
		eachMode(t, func(t *testing.T, mode Option) {
			c, ex := newTestCache(t, newStepLoader(true).load, mode)
			require.NoError(t, c.Add("id", newProbe("id")))
			ec, looking, resume := pauseAfterTake(false)
			s := async(func() error { return ex.Exclusive(ec, "id", nil) })
			recv(t, looking)
			closed := async(c.Close)
			requireBlocked(t, closed, "Close while the section holds the taken value")
			resume()
			assert.Same(t, ErrClosed, recv(t, s))
			require.NoError(t, recv(t, closed))
		})
	})
	t.Run("while the value closes", func(t *testing.T) {
		eachMode(t, func(t *testing.T, mode Option) {
			c, ex := newTestCache(t, newStepLoader(true).load, mode)
			obj := gatedProbe("id", true)
			require.NoError(t, c.Add("id", obj))
			s := async(func() error {
				return ex.Exclusive(ctx, "id", func(context.Context) error { return nil })
			})
			assert.Equal(t, "close", recv(t, obj.entered))
			closed := async(c.Close)
			requireBlocked(t, closed, "Close while the section closes the value")
			close(obj.gate)
			assert.Same(t, ErrClosed, recv(t, s))
			require.NoError(t, recv(t, closed))
		})
	})
}

// pauseAfterTake returns the ctx for a section on an active value. The
// section looks at its ctx once before it takes the value and once after;
// the second look closes looking and waits for resume, and with end the ctx
// ends as that look returns.
func pauseAfterTake(end bool) (ec *endingCtx, looking chan struct{}, resume func()) {
	ec = newEndingCtx()
	looking = make(chan struct{})
	resumed := make(chan struct{})
	ec.lookThen(func() {
		ec.lookThen(func() {
			close(looking)
			<-resumed
			if end {
				ec.cancel()
			}
		})
	})
	return ec, looking, func() { close(resumed) }
}

// requireTaken fails unless the entry of id is closing: a section took it.
func requireTaken(t *testing.T, c *oCache, id string) {
	t.Helper()
	st, ok := entryStateOf(c, id)
	require.True(t, ok)
	require.Equal(t, entryStateClosing, st, "the section has taken the value")
}
