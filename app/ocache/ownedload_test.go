package ocache

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// TestOwnedLoad_CallerContext: no value, deadline or cancellation of the
// caller's ctx reaches the loadFunc.
func TestOwnedLoad_CallerContext(t *testing.T) {
	type key struct{}
	bubble(t, "values and deadline", func(t *testing.T) {
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
		callerCtx, cancel := context.WithTimeout(context.WithValue(ctx, key{}, "caller"), time.Hour)
		defer cancel()
		g := goGet(c, callerCtx, "id")
		call := recv(t, l.calls)
		assert.Nil(t, call.ctx.Value(key{}))
		_, hasDeadline := call.ctx.Deadline()
		assert.False(t, hasDeadline)
		obj := newProbe("id")
		call.ret(obj, nil)
		requireGot(t, g, obj)
		require.NoError(t, c.Close())
	})
	bubble(t, "first caller leaves, a live waiter keeps the load", func(t *testing.T) {
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
		firstCtx, leave := context.WithCancel(ctx)
		g1 := goGet(c, firstCtx, "id")
		call := recv(t, l.calls)
		g2 := goGet(c, ctx, "id")
		synctest.Wait()
		leave()
		require.ErrorIs(t, recv(t, g1).err, context.Canceled)
		synctest.Wait()
		assert.NoError(t, call.ctx.Err())
		obj := newProbe("id")
		call.ret(obj, nil)
		requireGot(t, g2, obj)
		assert.Equal(t, int32(1), l.count.Load())
		require.NoError(t, c.Close())
	})
}

// TestOwnedLoad_DoneCtx: a Get whose ctx has ended starts no load and gets
// the ctx's error; on an id that has an entry it is served like any Get.
func TestOwnedLoad_DoneCtx(t *testing.T) {
	bubble(t, "absent id", func(t *testing.T) {
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
		done, cancel := context.WithCancel(ctx)
		cancel()
		v, err := c.Get(done, "id")
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, v)
		synctest.Wait()
		assert.Zero(t, l.count.Load(), "no load starts")
		assert.Equal(t, 0, c.Len())
		require.NoError(t, c.Close())
	})
	bubble(t, "loaded id", func(t *testing.T) {
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
		obj := newProbe("id")
		require.NoError(t, c.Add("id", obj))
		done, cancel := context.WithCancel(ctx)
		cancel()
		v, err := c.Get(done, "id")
		require.NoError(t, err)
		assert.Same(t, obj, v)
		assert.Zero(t, l.count.Load())
		require.NoError(t, c.Close())
	})
	bubble(t, "loading id", func(t *testing.T) {
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
		g := goGet(c, ctx, "id")
		call := recv(t, l.calls)
		done, cancel := context.WithCancel(ctx)
		cancel()
		_, err := c.Get(done, "id")
		require.ErrorIs(t, err, context.Canceled)
		synctest.Wait()
		assert.NoError(t, call.ctx.Err(), "the load goes on for the live Get")
		obj := newProbe("id")
		call.ret(obj, nil)
		requireGot(t, g, obj)
		assert.Equal(t, int32(1), l.count.Load())
		require.NoError(t, c.Close())
	})
}

// TestOwnedLoad_LastWaiterLeaves: the load's ctx ends when its last waiting
// Get leaves; a Get arriving afterwards gets a value of a fresh load, unless
// the cancelled loadFunc returned a value anyway.
func TestOwnedLoad_LastWaiterLeaves(t *testing.T) {
	bubble(t, "Get after the load ended", func(t *testing.T) {
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
		gctx, leave := context.WithCancel(ctx)
		g1 := goGet(c, gctx, "id")
		call1 := recv(t, l.calls)
		leave()
		require.ErrorIs(t, recv(t, g1).err, context.Canceled)
		recv(t, call1.done)
		synctest.Wait()
		assert.Equal(t, 0, c.Len())
		obj := newProbe("id")
		g2 := goGet(c, ctx, "id")
		recv(t, l.calls).ret(obj, nil)
		requireGot(t, g2, obj)
		assert.Equal(t, int32(2), l.count.Load())
		require.NoError(t, c.Close())
	})
	for _, late := range []string{"fails", "returns a value"} {
		bubble(t, "Get joins the cancelled load, which "+late, func(t *testing.T) {
			l := newStepLoader(false)
			c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
			gctx, leave := context.WithCancel(ctx)
			g1 := goGet(c, gctx, "id")
			call1 := recv(t, l.calls)
			leave()
			require.ErrorIs(t, recv(t, g1).err, context.Canceled)
			recv(t, call1.ctx.Done())
			g2 := goGet(c, ctx, "id")
			synctest.Wait()
			obj1, obj2 := newProbe("id"), newProbe("id")
			if late == "fails" {
				call1.ret(nil, call1.ctx.Err())
				recv(t, l.calls).ret(obj2, nil)
				requireGot(t, g2, obj2)
				assert.Equal(t, int32(2), l.count.Load())
			} else {
				call1.ret(obj1, nil)
				requireGot(t, g2, obj1)
				assert.Equal(t, int32(1), l.count.Load())
			}
			require.NoError(t, c.Close())
		})
	}
}

// TestOwnedLoad_PickDoesNotKeepLoad: a Pick waiting on a load is no waiter;
// when the last Get leaves the load is cancelled and Pick returns the load's
// cancellation.
func TestOwnedLoad_PickDoesNotKeepLoad(t *testing.T) {
	bubble(t, "pick", func(t *testing.T) {
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
		gctx, leave := context.WithCancel(ctx)
		g := goGet(c, gctx, "id")
		call := recv(t, l.calls)
		pick := async(func() getResult { v, err := c.Pick(ctx, "id"); return getResult{v, err} })
		synctest.Wait()
		leave()
		require.ErrorIs(t, recv(t, g).err, context.Canceled)
		recv(t, call.done)
		r := recv(t, pick)
		assert.Nil(t, r.obj)
		assert.ErrorIs(t, r.err, context.Canceled, "Pick with a live ctx gets the abandoned load's error")
		assert.Equal(t, 0, c.Len())
		require.NoError(t, c.Close())
	})
}

// TestOwnedLoad_Close: Close cancels a load in flight; its waiters get
// ErrClosed. A loadFunc that ignores the cancel bounds Close by its timeout,
// and the value it returns late is closed.
func TestOwnedLoad_Close(t *testing.T) {
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, mode)
		g1 := goGet(c, ctx, "id")
		call := recv(t, l.calls)
		g2 := goGet(c, ctx, "id")
		synctest.Wait()
		start := time.Now()
		require.NoError(t, recv(t, async(c.Close)))
		assert.Zero(t, time.Since(start))
		recv(t, call.done)
		require.ErrorIs(t, recv(t, g1).err, ErrClosed)
		require.ErrorIs(t, recv(t, g2).err, ErrClosed)
		assert.Equal(t, int32(1), l.count.Load())
	})
	bubble(t, "loadFunc ignores the cancel", func(t *testing.T) {
		l := newStepLoader(false)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad(), WithCloseTimeout(time.Second))
		g := goGet(c, ctx, "id")
		call := recv(t, l.calls)
		synctest.Wait()
		start := time.Now()
		closed := async(c.Close)
		recv(t, call.ctx.Done())
		require.NoError(t, recv(t, closed))
		assert.Equal(t, time.Second, time.Since(start), "Close spends its timeout on the wedged load")
		obj := newProbe("id")
		call.ret(obj, nil)
		require.ErrorIs(t, recv(t, g).err, ErrClosed)
		assert.Equal(t, int32(1), obj.closes.Load(), "the late value is closed")
		assert.Equal(t, 0, c.Len())
	})
}

// TestOwnedLoad_Panic: a panicking loadFunc gives ErrLoadPanic to every
// waiter, does not crash the process and leaves the id loadable.
func TestOwnedLoad_Panic(t *testing.T) {
	bubble(t, "panic", func(t *testing.T) {
		var (
			calls   atomic.Int32
			started = make(chan struct{})
			boom    = make(chan struct{})
		)
		c, _ := newTestCache(t, func(ctx context.Context, id string) (Object, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-boom
				panic("boom")
			}
			return newProbe(id), nil
		}, WithCacheOwnedLoad(), WithLogger(zap.NewNop().Sugar()))
		g1 := goGet(c, ctx, "id")
		<-started
		g2 := goGet(c, ctx, "id")
		synctest.Wait()
		close(boom)
		require.ErrorIs(t, recv(t, g1).err, ErrLoadPanic)
		require.ErrorIs(t, recv(t, g2).err, ErrLoadPanic)
		r := recv(t, goGet(c, ctx, "id"))
		require.NoError(t, r.err)
		assert.NotNil(t, r.obj)
		assert.Equal(t, int32(2), calls.Load())
		require.NoError(t, c.Close())
	})
}

// TestOwnedLoad_Verdict: an error the loadFunc returns with a live ctx goes to
// every waiter and is not retried.
func TestOwnedLoad_Verdict(t *testing.T) {
	bubble(t, "verdict", func(t *testing.T) {
		errVerdict := errors.New("not found")
		l := newStepLoader(true)
		c, _ := newTestCache(t, l.load, WithCacheOwnedLoad())
		g1 := goGet(c, ctx, "id")
		call := recv(t, l.calls)
		g2 := goGet(c, ctx, "id")
		synctest.Wait()
		call.ret(nil, errVerdict)
		require.ErrorIs(t, recv(t, g1).err, errVerdict)
		require.ErrorIs(t, recv(t, g2).err, errVerdict)
		assert.Equal(t, int32(1), l.count.Load())
		assert.Equal(t, 0, c.Len())
		require.NoError(t, c.Close())
	})
}

// TestOwnedLoad_ManyIDs: concurrent Gets on many ids load each id once, and a
// second round with random deadlines and Removes returns the asked id's value
// or the deadline error.
func TestOwnedLoad_ManyIDs(t *testing.T) {
	const ids, getters = 64, 8
	var (
		mu      sync.Mutex
		loads   = map[string]int{}
		objects []*probeObject
	)
	c, _ := newTestCache(t, func(ctx context.Context, id string) (Object, error) {
		runtime.Gosched()
		obj := newProbe(id)
		mu.Lock()
		loads[id]++
		objects = append(objects, obj)
		mu.Unlock()
		return obj, nil
	}, WithCacheOwnedLoad())
	var wg sync.WaitGroup
	for i := range ids {
		for range getters {
			wg.Go(func() {
				id := fmt.Sprint("id", i)
				v, err := c.Get(ctx, id)
				assert.NoError(t, err)
				if assert.NotNil(t, v) {
					assert.Equal(t, id, v.(*probeObject).name)
				}
			})
		}
	}
	wg.Wait()
	mu.Lock()
	for i := range ids {
		assert.Equal(t, 1, loads[fmt.Sprint("id", i)])
	}
	mu.Unlock()

	for i := range ids {
		for range getters {
			wg.Go(func() {
				id := fmt.Sprint("id", rand.IntN(ids*2))
				gctx, cancel := context.WithTimeout(ctx, time.Duration(rand.IntN(50))*time.Microsecond)
				defer cancel()
				_, _ = c.Remove(gctx, fmt.Sprint("id", i))
				v, err := c.Get(gctx, id)
				if err != nil {
					// the loadFunc never fails: the only error is gctx's
					assert.ErrorIs(t, err, context.DeadlineExceeded, "Get %s", id)
					assert.ErrorIs(t, gctx.Err(), context.DeadlineExceeded, "Get %s failed before gctx ended", id)
					return
				}
				if assert.NotNil(t, v, "Get %s", id) {
					assert.Equal(t, id, v.(*probeObject).name)
				}
			})
		}
	}
	wg.Wait()
	require.NoError(t, c.Close())
	mu.Lock()
	defer mu.Unlock()
	for _, o := range objects {
		assert.Equal(t, int32(1), o.closes.Load(), o.name)
	}
}
