package ocache

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// sectionCall is one of the three section methods of Exclusive.
type sectionCall func(ex Exclusive, ctx context.Context, id string, fn func(context.Context) error) error

type sectionKind struct {
	name string
	run  sectionCall
}

var sectionKinds = []sectionKind{
	{"Exclusive", Exclusive.Exclusive},
	{"IfAbsent", Exclusive.ExclusiveIfAbsent},
	{"IfIdle", Exclusive.ExclusiveIfIdle},
}

// loadModes are the two load ownership modes; New skips the nil option.
var loadModes = []struct {
	name string
	opt  Option
}{
	{"legacy", nil},
	{"owned", WithCacheOwnedLoad()},
}

// newTestCache builds a cache without a GC ticker and returns its Exclusive view.
func newTestCache(t *testing.T, load LoadFunc, opts ...Option) (*oCache, Exclusive) {
	t.Helper()
	oc := New(load, append([]Option{WithGCPeriod(0)}, opts...)...)
	ex, ok := oc.(Exclusive)
	require.True(t, ok, "the cache New returns implements Exclusive")
	return oc.(*oCache), ex
}

// bubble runs f as subtest name inside a synctest bubble.
func bubble(t *testing.T, name string, f func(t *testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, f) })
}

// eachMode runs f in a bubble for every load mode.
func eachMode(t *testing.T, f func(t *testing.T, mode Option)) {
	for _, m := range loadModes {
		bubble(t, m.name, func(t *testing.T) { f(t, m.opt) })
	}
}

// eachModeKind runs f in a bubble for every load mode and section method.
func eachModeKind(t *testing.T, f func(t *testing.T, mode Option, kind sectionKind)) {
	for _, m := range loadModes {
		for _, k := range sectionKinds {
			bubble(t, m.name+"/"+k.name, func(t *testing.T) { f(t, m.opt, k) })
		}
	}
}

// loadCall is one loadFunc invocation, parked until the test replies.
type loadCall struct {
	ctx   context.Context
	id    string
	reply chan loadResult
	done  chan struct{} // closed when the loadFunc returns
}

func (lc *loadCall) ret(obj Object, err error) { lc.reply <- loadResult{obj: obj, err: err} }

// panics makes the loadFunc panic with v.
func (lc *loadCall) panics(v any) { lc.reply <- loadResult{panic: v} }

// loadResult is what a loadCall returns, or the value it panics with.
type loadResult struct {
	obj   Object
	err   error
	panic any
}

// stepLoader is a loadFunc that announces each call on calls and returns what
// the test replies; with honour it returns ctx.Err() as soon as its ctx ends.
type stepLoader struct {
	calls  chan *loadCall
	count  atomic.Int32
	honour bool
}

func newStepLoader(honour bool) *stepLoader {
	return &stepLoader{calls: make(chan *loadCall, 64), honour: honour}
}

func (l *stepLoader) load(ctx context.Context, id string) (Object, error) {
	l.count.Add(1)
	call := &loadCall{ctx: ctx, id: id, reply: make(chan loadResult, 1), done: make(chan struct{})}
	defer close(call.done)
	l.calls <- call
	var ctxDone <-chan struct{}
	if l.honour {
		ctxDone = ctx.Done()
	}
	select {
	case <-ctxDone:
		return nil, ctx.Err()
	case r := <-call.reply:
		if r.panic != nil {
			panic(r.panic)
		}
		return r.obj, r.err
	}
}

// probeObject counts its closes; with a gate, Close and TryClose announce
// themselves on entered and block until the gate closes. With closePanic,
// Close panics with it after counting the close.
type probeObject struct {
	name       string
	closeErr   error
	closePanic any
	entered    chan string
	gate       chan struct{}
	closes     atomic.Int32
	tries      atomic.Int32
	tryRes     bool
}

func newProbe(name string) *probeObject { return &probeObject{name: name, tryRes: true} }

func gatedProbe(name string, tryRes bool) *probeObject {
	return &probeObject{name: name, tryRes: tryRes, entered: make(chan string, 4), gate: make(chan struct{})}
}

func (o *probeObject) block(op string) {
	if o.entered != nil {
		o.entered <- op
	}
	if o.gate != nil {
		<-o.gate
	}
}

func (o *probeObject) Close() error {
	o.block("close")
	o.closes.Add(1)
	if o.closePanic != nil {
		panic(o.closePanic)
	}
	return o.closeErr
}

func (o *probeObject) TryClose(time.Duration) (bool, error) {
	o.block("try")
	o.tries.Add(1)
	if o.tryRes {
		o.closes.Add(1)
	}
	return o.tryRes, nil
}

type getResult struct {
	obj Object
	err error
}

// goGet runs Get on its own goroutine.
func goGet(c OCache, ctx context.Context, id string) chan getResult {
	return async(func() getResult {
		v, err := c.Get(ctx, id)
		return getResult{v, err}
	})
}

// async runs f on its own goroutine and delivers its result.
func async[T any](f func() T) chan T {
	ch := make(chan T, 1)
	go func() { ch <- f() }()
	return ch
}

// heldSection is a section on its own goroutine whose fn announces its ctx on
// entered and returns when release closes or that ctx ends.
type heldSection struct {
	entered chan context.Context
	release chan struct{}
	done    chan error
}

func goSection(ex Exclusive, run sectionCall, ctx context.Context, id string) *heldSection {
	s := &heldSection{entered: make(chan context.Context, 1), release: make(chan struct{}), done: make(chan error, 1)}
	go func() {
		s.done <- run(ex, ctx, id, func(fnCtx context.Context) error {
			s.entered <- fnCtx
			select {
			case <-s.release:
				return nil
			case <-fnCtx.Done():
				return fnCtx.Err()
			}
		})
	}()
	return s
}

// recv returns the next value of ch and fails when the bubble deadlocks first.
func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Hour):
		require.FailNow(t, "nothing arrived: every goroutine is blocked")
	}
	var zero T
	return zero
}

// recvWithin returns the next value of ch and fails after d of real time.
func recvWithin[T any](t *testing.T, ch <-chan T, d time.Duration) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		require.FailNow(t, "nothing arrived in time")
	}
	var zero T
	return zero
}

// requireBlocked fails when ch holds a value once every goroutine of the
// bubble is blocked.
func requireBlocked[T any](t *testing.T, ch chan T, what string) {
	t.Helper()
	synctest.Wait()
	select {
	case v := <-ch:
		require.Failf(t, "not blocked", "%s returned %v", what, v)
	default:
	}
}

// requireGot asserts that a Get delivered want without error.
func requireGot(t *testing.T, g chan getResult, want Object) {
	t.Helper()
	r := recv(t, g)
	require.NoError(t, r.err)
	assert.Same(t, want, r.obj)
}

// visited returns the values ForEach visits.
func visited(c OCache) (values []Object) {
	c.ForEach(func(v Object) bool {
		values = append(values, v)
		return true
	})
	return values
}

// parkedIn counts goroutines whose stack holds the frame fn.
func parkedIn(fn string) int {
	buf := make([]byte, 4<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), fn)
}

// cacheWaiters counts goroutines waiting inside the cache.
func cacheWaiters() int {
	return parkedIn("ocache.(*entry).wait") + parkedIn("ocache.(*entry).setClosing(") +
		parkedIn("ocache.(*oCache).awaitPreempted(")
}

// TestExclusive_AbsentID: a section on an absent id holds it while fn runs and
// leaves it absent.
func TestExclusive_AbsentID(t *testing.T) {
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		s := goSection(ex, kind.run, ctx, "id")
		recv(t, s.entered)
		_, state := c.Peek("id", false)
		assert.Equal(t, PeekBusy, state)
		close(s.release)
		require.NoError(t, recv(t, s.done))
		assert.Equal(t, 0, c.Len())

		obj := newProbe("id")
		g := goGet(c, ctx, "id")
		recv(t, l.calls).ret(obj, nil)
		requireGot(t, g, obj)
		assert.Equal(t, int32(1), l.count.Load())
		require.NoError(t, c.Close())
		assert.Equal(t, int32(1), obj.closes.Load())
	})
}

// TestExclusive_LoadingHonoursCancel: Exclusive and IfAbsent cancel the load
// and hold the id; the Get waiting on that load loads afresh after the
// section. IfIdle refuses and cancels nothing.
func TestExclusive_LoadingHonoursCancel(t *testing.T) {
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		g := goGet(c, ctx, "id")
		call1 := recv(t, l.calls)
		synctest.Wait()
		s := goSection(ex, kind.run, ctx, "id")
		obj := newProbe("id")
		if kind.name == "IfIdle" {
			require.ErrorIs(t, recv(t, s.done), ErrExists)
			assert.NoError(t, call1.ctx.Err(), "IfIdle cancels nothing")
			call1.ret(obj, nil)
			requireGot(t, g, obj)
			assert.Equal(t, int32(1), l.count.Load())
		} else {
			recv(t, call1.done)
			recv(t, s.entered)
			requireBlocked(t, g, "Get during the section")
			assert.Equal(t, int32(1), l.count.Load(), "no load starts during the section")
			close(s.release)
			require.NoError(t, recv(t, s.done))
			recv(t, l.calls).ret(obj, nil)
			requireGot(t, g, obj)
			assert.Equal(t, int32(2), l.count.Load())
		}
		require.NoError(t, c.Close())
	})
}

// TestExclusive_LoadingIgnoresCancel: the loadFunc returns a value despite
// the cancel. Its waiters get that value; Exclusive then closes it before fn,
// IfAbsent leaves it and returns ErrExists, IfIdle refuses at once.
func TestExclusive_LoadingIgnoresCancel(t *testing.T) {
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		l := newStepLoader(false)
		c, ex := newTestCache(t, l.load, mode)
		g := goGet(c, ctx, "id")
		call1 := recv(t, l.calls)
		synctest.Wait()
		s := goSection(ex, kind.run, ctx, "id")
		obj1 := newProbe("id")
		switch kind.name {
		case "IfIdle":
			require.ErrorIs(t, recv(t, s.done), ErrExists)
			assert.NoError(t, call1.ctx.Err(), "IfIdle cancels nothing")
			call1.ret(obj1, nil)
			requireGot(t, g, obj1)
		case "IfAbsent":
			recv(t, call1.ctx.Done())
			call1.ret(obj1, nil)
			require.ErrorIs(t, recv(t, s.done), ErrExists)
			requireGot(t, g, obj1)
			v, state := c.Peek("id", false)
			assert.Equal(t, PeekHit, state)
			assert.Same(t, obj1, v)
			assert.Zero(t, obj1.closes.Load())
		case "Exclusive":
			recv(t, call1.ctx.Done())
			call1.ret(obj1, nil)
			// the waiter gets the value the section closes next
			requireGot(t, g, obj1)
			recv(t, s.entered)
			assert.Equal(t, int32(1), obj1.closes.Load(), "the value is closed before fn")
			close(s.release)
			require.NoError(t, recv(t, s.done))
			obj2 := newProbe("id")
			g2 := goGet(c, ctx, "id")
			recv(t, l.calls).ret(obj2, nil)
			requireGot(t, g2, obj2)
		}
		require.NoError(t, c.Close())
		assert.Equal(t, int32(1), obj1.closes.Load())
	})
}

// TestExclusive_LoadingFailsOnItsOwn: the cancelled loadFunc returns an error
// of its own. The section takes the id, and the waiter, whose load ended with
// a done ctx, loads afresh after it. IfIdle refuses and the error stays a
// verdict for the waiter.
func TestExclusive_LoadingFailsOnItsOwn(t *testing.T) {
	errOwn := errors.New("load failed")
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		l := newStepLoader(false)
		c, ex := newTestCache(t, l.load, mode)
		g := goGet(c, ctx, "id")
		call1 := recv(t, l.calls)
		synctest.Wait()
		s := goSection(ex, kind.run, ctx, "id")
		if kind.name == "IfIdle" {
			require.ErrorIs(t, recv(t, s.done), ErrExists)
			call1.ret(nil, errOwn)
			r := recv(t, g)
			require.ErrorIs(t, r.err, errOwn, "a load verdict is not retried")
			assert.Equal(t, int32(1), l.count.Load())
		} else {
			recv(t, call1.ctx.Done())
			call1.ret(nil, errOwn)
			recv(t, s.entered)
			requireBlocked(t, g, "Get during the section")
			close(s.release)
			require.NoError(t, recv(t, s.done))
			obj := newProbe("id")
			recv(t, l.calls).ret(obj, nil)
			requireGot(t, g, obj)
			assert.Equal(t, int32(2), l.count.Load())
		}
		require.NoError(t, c.Close())
	})
}

// TestExclusive_ActiveValue: Exclusive closes a loaded value and runs fn;
// IfAbsent and IfIdle leave it and return ErrExists.
func TestExclusive_ActiveValue(t *testing.T) {
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		obj1 := newProbe("id")
		g := goGet(c, ctx, "id")
		recv(t, l.calls).ret(obj1, nil)
		requireGot(t, g, obj1)

		s := goSection(ex, kind.run, ctx, "id")
		if kind.name == "Exclusive" {
			recv(t, s.entered)
			assert.Equal(t, int32(1), obj1.closes.Load())
			g2 := goGet(c, ctx, "id")
			requireBlocked(t, g2, "Get during the section")
			close(s.release)
			require.NoError(t, recv(t, s.done))
			obj2 := newProbe("id")
			recv(t, l.calls).ret(obj2, nil)
			requireGot(t, g2, obj2)
		} else {
			require.ErrorIs(t, recv(t, s.done), ErrExists)
			assert.Zero(t, obj1.closes.Load())
			v, state := c.Peek("id", false)
			assert.Equal(t, PeekHit, state)
			assert.Same(t, obj1, v)
		}
		require.NoError(t, c.Close())
		assert.Equal(t, int32(1), obj1.closes.Load())
	})
}

// TestExclusive_ClosingByRemove: a section waits for a Remove whose Close
// blocks, then holds the absent id.
func TestExclusive_ClosingByRemove(t *testing.T) {
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		c, ex := newTestCache(t, newStepLoader(true).load, mode)
		obj := gatedProbe("id", true)
		require.NoError(t, c.Add("id", obj))
		rm := async(func() error { _, err := c.Remove(ctx, "id"); return err })
		assert.Equal(t, "close", recv(t, obj.entered))

		s := goSection(ex, kind.run, ctx, "id")
		requireBlocked(t, s.done, "section while Remove closes")
		assert.Empty(t, s.entered)
		close(obj.gate)
		require.NoError(t, recv(t, rm))
		recv(t, s.entered)
		close(s.release)
		require.NoError(t, recv(t, s.done))
		assert.Equal(t, int32(1), obj.closes.Load())
		require.NoError(t, c.Close())
	})
}

// TestExclusive_ClosingByGC: a section waits for a GC TryClose. A decline
// leaves the value active (Exclusive closes it, the others refuse); an accept
// leaves the id absent for every method.
func TestExclusive_ClosingByGC(t *testing.T) {
	for _, accept := range []bool{false, true} {
		t.Run(fmt.Sprintf("accept=%v", accept), func(t *testing.T) {
			eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
				c, ex := newTestCache(t, newStepLoader(true).load, mode)
				obj := gatedProbe("id", accept)
				require.NoError(t, c.Add("id", obj))
				c.timeNow = func() time.Time { return time.Now().Add(time.Hour) }
				gc := async(func() struct{} { c.GC(); return struct{}{} })
				assert.Equal(t, "try", recv(t, obj.entered))

				s := goSection(ex, kind.run, ctx, "id")
				requireBlocked(t, s.done, "section while GC closes")
				close(obj.gate)
				recv(t, gc)
				if accept || kind.name == "Exclusive" {
					recv(t, s.entered)
					assert.Equal(t, int32(1), obj.closes.Load())
					close(s.release)
					require.NoError(t, recv(t, s.done))
				} else {
					require.ErrorIs(t, recv(t, s.done), ErrExists)
					v, state := c.Peek("id", false)
					assert.Equal(t, PeekHit, state)
					assert.Same(t, obj, v)
				}
				require.NoError(t, c.Close())
				assert.Equal(t, int32(1), obj.closes.Load())
			})
		})
	}
}

// TestExclusive_HeldByAnotherSection: a section on an id another section holds
// waits for it and then holds the absent id.
func TestExclusive_HeldByAnotherSection(t *testing.T) {
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		c, ex := newTestCache(t, newStepLoader(true).load, mode)
		require.NoError(t, c.Add("id", newProbe("id")))
		s1 := goSection(ex, Exclusive.Exclusive, ctx, "id")
		recv(t, s1.entered)
		s2 := goSection(ex, kind.run, ctx, "id")
		requireBlocked(t, s2.done, "second section")
		assert.Empty(t, s2.entered)
		close(s1.release)
		require.NoError(t, recv(t, s1.done))
		recv(t, s2.entered)
		close(s2.release)
		require.NoError(t, recv(t, s2.done))
		require.NoError(t, c.Close())
	})
}

// TestExclusive_ClosedCache: a section on a closed cache returns ErrClosed
// without running fn; Close during fn cancels fn's ctx and returns without
// spending its timeout.
func TestExclusive_ClosedCache(t *testing.T) {
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		c, ex := newTestCache(t, newStepLoader(true).load, mode)
		require.NoError(t, c.Close())
		called := false
		err := kind.run(ex, ctx, "id", func(context.Context) error { called = true; return nil })
		require.ErrorIs(t, err, ErrClosed)
		assert.False(t, called)
	})
	for _, state := range []string{"absent", "active", "preempted load"} {
		t.Run("close during fn/"+state, func(t *testing.T) {
			eachMode(t, func(t *testing.T, mode Option) {
				l := newStepLoader(true)
				c, ex := newTestCache(t, l.load, mode)
				obj := newProbe("id")
				var g chan getResult
				switch state {
				case "active":
					require.NoError(t, c.Add("id", obj))
				case "preempted load":
					g = goGet(c, ctx, "id")
					recv(t, l.calls)
					synctest.Wait()
				}
				s := goSection(ex, Exclusive.Exclusive, ctx, "id")
				fnCtx := recv(t, s.entered)
				start := time.Now()
				closed := async(c.Close)
				require.ErrorIs(t, recv(t, s.done), context.Canceled)
				require.Error(t, fnCtx.Err())
				require.NoError(t, recv(t, closed))
				assert.Zero(t, time.Since(start), "Close waits for the section, not for its timeout")
				assert.Equal(t, 0, c.Len())
				if state == "active" {
					assert.Equal(t, int32(1), obj.closes.Load(), "the section alone closes the value")
				}
				if g != nil {
					require.ErrorIs(t, recv(t, g).err, ErrClosed)
				}
			})
		})
	}
}

// TestExclusive_WhileHeld pins what the other calls do on an id a section
// holds.
func TestExclusive_WhileHeld(t *testing.T) {
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		s := goSection(ex, Exclusive.Exclusive, ctx, "id")
		recv(t, s.entered)

		g := goGet(c, ctx, "id")
		leaveCtx, leave := context.WithCancel(ctx)
		gLeave := goGet(c, leaveCtx, "id")
		rm := async(func() removeResult { ok, err := c.Remove(ctx, "id"); return removeResult{ok, err} })
		wc := async(func() error { return c.WaitClosing(ctx, "id") })

		_, err := c.Pick(ctx, "id")
		assert.ErrorIs(t, err, ErrNotExists)
		v, state := c.Peek("id", true)
		assert.Nil(t, v)
		assert.Equal(t, PeekBusy, state)
		assert.Empty(t, visited(c), "ForEach visits no held id")
		assert.Equal(t, 1, c.Len(), "Len counts the held id")
		assert.ErrorIs(t, c.Add("id", newProbe("added")), ErrExists)
		called := false
		assert.ErrorIs(t, c.DoLockedIfNotExists("id", func() error { called = true; return nil }), ErrExists)
		assert.False(t, called)
		ok, err := c.RemoveSame(ctx, "id", newProbe("other"))
		assert.False(t, ok)
		assert.ErrorIs(t, err, ErrNotExists)
		ok, err = c.TryRemove("id")
		assert.False(t, ok)
		assert.NoError(t, err)
		c.timeNow = func() time.Time { return time.Now().Add(time.Hour) }
		c.GC()
		st, ok := entryStateOf(c, "id")
		require.True(t, ok)
		assert.Equal(t, entryStateClosing, st, "GC leaves a held id alone")

		leave()
		require.ErrorIs(t, recv(t, gLeave).err, context.Canceled)
		requireBlocked(t, g, "Get")
		requireBlocked(t, rm, "Remove")
		requireBlocked(t, wc, "WaitClosing")
		assert.Zero(t, l.count.Load())

		close(s.release)
		require.NoError(t, recv(t, s.done))
		assert.Equal(t, removeResult{false, nil}, recv(t, rm), "Remove waits out the section and removes nothing")
		require.NoError(t, recv(t, wc))
		obj := newProbe("id")
		recv(t, l.calls).ret(obj, nil)
		requireGot(t, g, obj)
		assert.Equal(t, int32(1), l.count.Load())
		require.NoError(t, c.Close())
	})
	bubble(t, "taken value", func(t *testing.T) {
		c, ex := newTestCache(t, newStepLoader(true).load)
		obj := newProbe("id")
		require.NoError(t, c.Add("id", obj))
		s := goSection(ex, Exclusive.Exclusive, ctx, "id")
		recv(t, s.entered)
		_, err := c.Pick(ctx, "id")
		assert.ErrorIs(t, err, ErrNotExists)
		assert.Empty(t, visited(c), "ForEach visits no held id")
		rs := async(func() removeResult { ok, err := c.RemoveSame(ctx, "id", obj); return removeResult{ok, err} })
		requireBlocked(t, rs, "RemoveSame of the taken value")
		close(s.release)
		require.NoError(t, recv(t, s.done))
		assert.Equal(t, removeResult{false, nil}, recv(t, rs))
		assert.Equal(t, int32(1), obj.closes.Load())
		require.NoError(t, c.Close())
	})
	t.Run("preempted load", func(t *testing.T) {
		// the id is held through the entry of the load the section cancelled
		eachMode(t, func(t *testing.T, mode Option) {
			l := newStepLoader(true)
			c, ex := newTestCache(t, l.load, mode)
			gctx, gcancel := context.WithCancel(ctx)
			g := goGet(c, gctx, "id")
			recv(t, l.calls)
			synctest.Wait()
			s := goSection(ex, Exclusive.Exclusive, ctx, "id")
			recv(t, s.entered)
			gcancel()
			require.ErrorIs(t, recv(t, g).err, context.Canceled)
			_, err := c.Pick(ctx, "id")
			assert.ErrorIs(t, err, ErrNotExists)
			_, state := c.Peek("id", false)
			assert.Equal(t, PeekBusy, state)
			rm := async(func() removeResult { ok, err := c.Remove(ctx, "id"); return removeResult{ok, err} })
			requireBlocked(t, rm, "Remove")
			close(s.release)
			require.NoError(t, recv(t, s.done))
			assert.Equal(t, removeResult{false, nil}, recv(t, rm), "Remove waits out the section and removes nothing")
			require.NoError(t, c.Close())
		})
	})
}

type removeResult struct {
	ok  bool
	err error
}

// TestExclusive_DifferentIDs: sections on different ids run at once.
func TestExclusive_DifferentIDs(t *testing.T) {
	bubble(t, "concurrent", func(t *testing.T) {
		c, ex := newTestCache(t, newStepLoader(true).load)
		a := goSection(ex, Exclusive.Exclusive, ctx, "a")
		b := goSection(ex, Exclusive.Exclusive, ctx, "b")
		recv(t, a.entered)
		recv(t, b.entered)
		close(a.release)
		close(b.release)
		require.NoError(t, recv(t, a.done))
		require.NoError(t, recv(t, b.done))
		require.NoError(t, c.Close())
	})
}

// TestExclusive_Results pins the error and panic a section returns.
func TestExclusive_Results(t *testing.T) {
	errFn := errors.New("fn failed")
	errClose := errors.New("close failed")
	bubble(t, "fn error", func(t *testing.T) {
		_, ex := newTestCache(t, newStepLoader(true).load)
		for _, k := range sectionKinds {
			err := k.run(ex, ctx, "id", func(context.Context) error { return errFn })
			require.ErrorIs(t, err, errFn, k.name)
		}
	})
	bubble(t, "fn gets the caller's ctx values", func(t *testing.T) {
		type key struct{}
		_, ex := newTestCache(t, newStepLoader(true).load)
		var got any
		require.NoError(t, ex.Exclusive(context.WithValue(ctx, key{}, "caller"), "id", func(fnCtx context.Context) error {
			got = fnCtx.Value(key{})
			return nil
		}))
		assert.Equal(t, "caller", got)
	})
	bubble(t, "nil fn", func(t *testing.T) {
		c, ex := newTestCache(t, newStepLoader(true).load)
		for _, k := range sectionKinds {
			require.NoError(t, k.run(ex, ctx, "id", nil), k.name)
		}
		assert.Equal(t, 0, c.Len())
		require.NoError(t, c.Add("id", newProbe("id")))
		require.ErrorIs(t, ex.ExclusiveIfAbsent(ctx, "id", nil), ErrExists)
	})
	// a lone error comes back as itself, two come back joined
	fns := []struct {
		name string
		fn   func(context.Context) error
		err  error
	}{
		{"nil fn", nil, nil},
		{"fn returns nil", func(context.Context) error { return nil }, nil},
		{"fn returns an error", func(context.Context) error { return errFn }, errFn},
	}
	for _, closeErr := range []error{nil, errClose} {
		for _, f := range fns {
			bubble(t, fmt.Sprintf("error identity/%s/close fails=%v", f.name, closeErr != nil), func(t *testing.T) {
				c, ex := newTestCache(t, newStepLoader(true).load)
				obj := newProbe("id")
				obj.closeErr = closeErr
				require.NoError(t, c.Add("id", obj))
				err := ex.Exclusive(ctx, "id", f.fn)
				assert.Equal(t, int32(1), obj.closes.Load())
				assert.Equal(t, 0, c.Len())
				switch {
				case closeErr == nil && f.err == nil:
					require.NoError(t, err)
				case closeErr == nil:
					assert.Same(t, f.err, err)
				case f.err == nil:
					assert.Same(t, closeErr, err)
				default:
					joined, ok := err.(interface{ Unwrap() []error })
					require.True(t, ok, "%v is not a joined error", err)
					assert.ElementsMatch(t, []error{closeErr, f.err}, joined.Unwrap())
				}
			})
		}
	}
	t.Run("fn panics", func(t *testing.T) {
		testSectionPanic(t)
	})
}

// testSectionPanic: a panicking fn releases the id and the panic propagates.
func testSectionPanic(t *testing.T) {
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		require.PanicsWithValue(t, "boom", func() {
			_ = ex.Exclusive(ctx, "id", func(context.Context) error { panic("boom") })
		})
		_, state := c.Peek("id", false)
		assert.Equal(t, PeekMiss, state)
		obj := newProbe("id")
		g := goGet(c, ctx, "id")
		recv(t, l.calls).ret(obj, nil)
		requireGot(t, g, obj)
		require.NoError(t, c.Close())
	})
}

// TestExclusive_ValueClosePanics: a panic in the Close of the value a section
// takes propagates without running fn, releases the id and wakes the Get
// waiting on it, which loads afresh.
func TestExclusive_ValueClosePanics(t *testing.T) {
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		obj := gatedProbe("id", true)
		obj.closePanic = "close boom"
		require.NoError(t, c.Add("id", obj))
		var ran atomic.Bool
		s := async(func() (p any) {
			defer func() { p = recover() }()
			_ = ex.Exclusive(ctx, "id", func(context.Context) error { ran.Store(true); return nil })
			return nil
		})
		assert.Equal(t, "close", recv(t, obj.entered))
		g := goGet(c, ctx, "id")
		requireBlocked(t, g, "Get while the section closes the value")
		close(obj.gate)
		assert.Equal(t, "close boom", recv(t, s))
		assert.False(t, ran.Load())
		obj2 := newProbe("id")
		recv(t, l.calls).ret(obj2, nil)
		requireGot(t, g, obj2)
		assert.Equal(t, int32(1), obj.closes.Load())
		require.NoError(t, c.Close())
	})
}

// TestExclusive_LeavesWhileLoadIsPreempted: the caller's ctx ends while the
// section waits for the load it cancelled. The section returns the ctx error,
// the id is not left held, and a section waiting behind it proceeds.
func TestExclusive_LeavesWhileLoadIsPreempted(t *testing.T) {
	t.Run("alone", func(t *testing.T) {
		eachMode(t, func(t *testing.T, mode Option) {
			l := newStepLoader(false)
			c, ex := newTestCache(t, l.load, mode)
			g := goGet(c, ctx, "id")
			call1 := recv(t, l.calls)
			synctest.Wait()
			sctx, scancel := context.WithCancel(ctx)
			s := goSection(ex, Exclusive.Exclusive, sctx, "id")
			recv(t, call1.ctx.Done())
			synctest.Wait()
			scancel()
			require.ErrorIs(t, recv(t, s.done), context.Canceled)
			assert.Empty(t, s.entered)
			call1.ret(nil, context.Canceled)
			obj := newProbe("id")
			recv(t, l.calls).ret(obj, nil)
			requireGot(t, g, obj)
			v, state := c.Peek("id", false)
			assert.Equal(t, PeekHit, state)
			assert.Same(t, obj, v)
			require.NoError(t, c.Close())
		})
	})
	t.Run("with a second section behind", func(t *testing.T) {
		eachMode(t, func(t *testing.T, mode Option) {
			l := newStepLoader(false)
			c, ex := newTestCache(t, l.load, mode)
			gctx, gcancel := context.WithCancel(ctx)
			g := goGet(c, gctx, "id")
			call1 := recv(t, l.calls)
			synctest.Wait()
			sctx, scancel := context.WithCancel(ctx)
			s1 := goSection(ex, Exclusive.Exclusive, sctx, "id")
			recv(t, call1.ctx.Done())
			synctest.Wait()
			s2 := goSection(ex, Exclusive.Exclusive, ctx, "id")
			synctest.Wait()
			require.Equal(t, 2, parkedIn("ocache.(*oCache).awaitPreempted("), "both sections wait on the load")
			scancel()
			require.ErrorIs(t, recv(t, s1.done), context.Canceled)
			gcancel()
			call1.ret(nil, context.Canceled)
			require.ErrorIs(t, recv(t, g).err, context.Canceled)
			recv(t, s2.entered)
			close(s2.release)
			require.NoError(t, recv(t, s2.done))
			assert.Empty(t, s1.entered)
			assert.Equal(t, 0, c.Len())
			obj := newProbe("id")
			g2 := goGet(c, ctx, "id")
			recv(t, l.calls).ret(obj, nil)
			requireGot(t, g2, obj)
			require.NoError(t, c.Close())
		})
	})
	t.Run("ctx ends as the section starts", func(t *testing.T) {
		// the section's ctx and the cancelled load race; whichever wins, the
		// id must not stay held
		for _, m := range loadModes {
			t.Run(m.name, func(t *testing.T) {
				for range 200 {
					l := newStepLoader(true)
					c, ex := newTestCache(t, l.load, m.opt)
					g := goGet(c, ctx, "id")
					first := recvWithin(t, l.calls, 5*time.Second)
					sctx, cancel := context.WithCancel(ctx)
					go cancel()
					err := ex.Exclusive(sctx, "id", func(context.Context) error { return nil })
					if err != nil {
						require.ErrorIs(t, err, context.Canceled)
					}
					// the first load is either still running or cancelled
					// and started again
					obj := newProbe("id")
					first.ret(obj, nil)
					var r getResult
					for got := false; !got; {
						select {
						case r = <-g:
							got = true
						case call := <-l.calls:
							call.ret(obj, nil)
						case <-time.After(5 * time.Second):
							require.FailNow(t, "Get did not return")
						}
					}
					require.NoError(t, r.err)
					assert.Same(t, obj, r.obj)
					require.NoError(t, c.Close())
				}
			})
		}
	})
}

// TestExclusive_TwoSectionsPreemptOneLoad: two sections wait on the one load
// they cancel, then run one after the other; the loadFunc runs once.
func TestExclusive_TwoSectionsPreemptOneLoad(t *testing.T) {
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(false)
		c, ex := newTestCache(t, l.load, mode)
		gctx, gcancel := context.WithCancel(ctx)
		g := goGet(c, gctx, "id")
		call1 := recv(t, l.calls)
		synctest.Wait()
		var inFn atomic.Int32
		run := func() chan error {
			return async(func() error {
				return ex.Exclusive(ctx, "id", func(context.Context) error {
					if n := inFn.Add(1); n != 1 {
						return fmt.Errorf("%d sections in fn at once", n)
					}
					runtime.Gosched()
					inFn.Add(-1)
					return nil
				})
			})
		}
		s1, s2 := run(), run()
		recv(t, call1.ctx.Done())
		synctest.Wait()
		require.Equal(t, 2, parkedIn("ocache.(*oCache).awaitPreempted("), "both sections wait on the load")
		gcancel()
		call1.ret(nil, context.Canceled)
		require.NoError(t, recv(t, s1))
		require.NoError(t, recv(t, s2))
		require.ErrorIs(t, recv(t, g).err, context.Canceled)
		assert.Equal(t, int32(1), l.count.Load())
		assert.Equal(t, 0, c.Len())
		require.NoError(t, c.Close())
	})
}

// TestExclusive_PreemptedWaiters: every Get with a live ctx that waited on the
// cancelled load, the loading caller included, gets a value loaded after the
// section, never the cancellation.
func TestExclusive_PreemptedWaiters(t *testing.T) {
	for _, k := range sectionKinds[:2] {
		t.Run(k.name, func(t *testing.T) {
			eachMode(t, func(t *testing.T, mode Option) {
				l := newStepLoader(true)
				c, ex := newTestCache(t, l.load, mode)
				gs := []chan getResult{goGet(c, ctx, "id")}
				call1 := recv(t, l.calls)
				gs = append(gs, goGet(c, ctx, "id"), goGet(c, ctx, "id"))
				synctest.Wait()
				s := goSection(ex, k.run, ctx, "id")
				recv(t, call1.done)
				recv(t, s.entered)
				for _, g := range gs {
					requireBlocked(t, g, "Get during the section")
				}
				assert.Equal(t, int32(1), l.count.Load(), "no load starts during the section")
				close(s.release)
				require.NoError(t, recv(t, s.done))
				obj := newProbe("id")
				recv(t, l.calls).ret(obj, nil)
				for _, g := range gs {
					requireGot(t, g, obj)
				}
				assert.Equal(t, int32(2), l.count.Load())
				require.NoError(t, c.Close())
			})
		})
	}
}

// TestExclusive_PreemptionAndOtherCallers: a Pick with a live ctx waiting on
// the load a section cancels returns the load's cancellation; a Remove waits
// out the section and removes nothing.
func TestExclusive_PreemptionAndOtherCallers(t *testing.T) {
	for _, op := range []string{"Remove", "Pick"} {
		t.Run(op, func(t *testing.T) {
			eachMode(t, func(t *testing.T, mode Option) {
				l := newStepLoader(true)
				c, ex := newTestCache(t, l.load, mode)
				g := goGet(c, ctx, "id")
				recv(t, l.calls)
				res := async(func() error {
					if op == "Remove" {
						_, err := c.Remove(ctx, "id")
						return err
					}
					_, err := c.Pick(ctx, "id")
					return err
				})
				synctest.Wait()
				s := goSection(ex, Exclusive.Exclusive, ctx, "id")
				recv(t, s.entered)
				if op == "Pick" {
					assert.ErrorIs(t, recv(t, res), context.Canceled)
				} else {
					requireBlocked(t, res, "Remove")
				}
				close(s.release)
				require.NoError(t, recv(t, s.done))
				if op == "Remove" {
					require.NoError(t, recv(t, res))
				}
				obj := newProbe("id")
				recv(t, l.calls).ret(obj, nil)
				requireGot(t, g, obj)
				require.NoError(t, c.Close())
			})
		})
	}
}

// TestExclusive_RemoveOnFailedPreemptedLoad: a Remove on an id a section
// holds through a load that failed with its own error returns the error of
// Remove's ctx, whether that ctx ended before the call or during the wait.
func TestExclusive_RemoveOnFailedPreemptedLoad(t *testing.T) {
	errOwn := errors.New("load failed")
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(false)
		c, ex := newTestCache(t, l.load, mode)
		g := goGet(c, ctx, "id")
		call := recv(t, l.calls)
		s := goSection(ex, Exclusive.Exclusive, ctx, "id")
		recv(t, call.ctx.Done())
		call.ret(nil, errOwn)
		recv(t, s.entered)

		done, cancel := context.WithCancel(ctx)
		cancel()
		ok, err := c.Remove(done, "id")
		assert.False(t, ok)
		assert.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, errOwn)

		bounded, cancelBounded := context.WithTimeout(ctx, time.Second)
		defer cancelBounded()
		ok, err = c.Remove(bounded, "id")
		assert.False(t, ok)
		assert.ErrorIs(t, err, context.DeadlineExceeded)

		close(s.release)
		require.NoError(t, recv(t, s.done))
		obj := newProbe("id")
		recv(t, l.calls).ret(obj, nil)
		requireGot(t, g, obj)
		require.NoError(t, c.Close())
	})
}

// TestExclusive_RemoveSpentCtxAfterHeldSection: a remove whose ctx is spent,
// as Close's is when an earlier entry used up its deadline, reaching the
// entry of a section that took over a failed load and has ended, removes
// nothing and returns no error.
func TestExclusive_RemoveSpentCtxAfterHeldSection(t *testing.T) {
	errOwn := errors.New("load failed")
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(false)
		c, ex := newTestCache(t, l.load, mode)
		g := goGet(c, ctx, "id")
		call := recv(t, l.calls)
		s := goSection(ex, Exclusive.Exclusive, ctx, "id")
		recv(t, call.ctx.Done())
		call.ret(nil, errOwn)
		recv(t, s.entered)
		c.mu.Lock()
		e := c.data["id"]
		c.mu.Unlock()
		require.True(t, e.isHeld(), "the section holds the failed load's entry")
		close(s.release)
		require.NoError(t, recv(t, s.done))
		require.Equal(t, entryStateClosed, e.getState(), "the section released the entry")

		spent, cancel := context.WithDeadline(ctx, time.Now())
		defer cancel()
		require.ErrorIs(t, spent.Err(), context.DeadlineExceeded)
		ok, err := c.removeCtx(spent, e)
		assert.False(t, ok)
		assert.NoError(t, err)

		obj := newProbe("id")
		recv(t, l.calls).ret(obj, nil)
		requireGot(t, g, obj)
		require.NoError(t, c.Close())
	})
}

// TestExclusive_CloseAndHeldIDs: Close spends its timeout on a section whose
// fn ignores its ctx, whether the section holds an absent id, a value it
// took or a load it cancelled, and ends neither that section nor one
// waiting behind it; the waiting one returns ErrClosed after the first.
func TestExclusive_CloseAndHeldIDs(t *testing.T) {
	// ignoring is an fn that returns only when release closes
	ignoring := func(entered, release chan struct{}) func(context.Context) error {
		return func(context.Context) error {
			close(entered)
			<-release
			return nil
		}
	}
	for _, state := range []string{"absent", "taken value", "cancelled load"} {
		t.Run(state, func(t *testing.T) {
			eachMode(t, func(t *testing.T, mode Option) {
				l := newStepLoader(true)
				c, ex := newTestCache(t, l.load, mode, WithCloseTimeout(time.Second))
				obj := newProbe("id")
				var g chan getResult
				switch state {
				case "taken value":
					require.NoError(t, c.Add("id", obj))
				case "cancelled load":
					g = goGet(c, ctx, "id")
					recv(t, l.calls)
					synctest.Wait()
				}
				entered, release := make(chan struct{}), make(chan struct{})
				s1 := async(func() error { return ex.Exclusive(ctx, "id", ignoring(entered, release)) })
				recv(t, entered)
				s2 := goSection(ex, Exclusive.Exclusive, ctx, "id")
				synctest.Wait()
				start := time.Now()
				require.NoError(t, recv(t, async(c.Close)))
				assert.Equal(t, time.Second, time.Since(start))
				requireBlocked(t, s2.done, "section waiting behind a section after Close")
				close(release)
				require.NoError(t, recv(t, s1))
				require.ErrorIs(t, recv(t, s2.done), ErrClosed)
				assert.Empty(t, s2.entered)
				assert.Equal(t, 0, c.Len())
				if state == "taken value" {
					assert.Equal(t, int32(1), obj.closes.Load())
				}
				if g != nil {
					require.ErrorIs(t, recv(t, g).err, ErrClosed)
				}
			})
		})
	}
}

// TestExclusive_CloseWaitsForSectionOnCancelledLoad: Close waits, within its
// timeout, for a section holding the entry of a load it cancelled, as it does
// for a section on an absent id or on a taken value. The fn here honours the
// cancel and then cleans up for half the timeout.
func TestExclusive_CloseWaitsForSectionOnCancelledLoad(t *testing.T) {
	for _, state := range []string{"absent", "active", "cancelled load"} {
		t.Run(state, func(t *testing.T) {
			eachMode(t, func(t *testing.T, mode Option) {
				l := newStepLoader(true)
				c, ex := newTestCache(t, l.load, mode, WithCloseTimeout(time.Second))
				gctx, gcancel := context.WithCancel(ctx)
				defer gcancel()
				switch state {
				case "active":
					require.NoError(t, c.Add("id", newProbe("id")))
				case "cancelled load":
					goGet(c, gctx, "id")
					recv(t, l.calls)
					synctest.Wait()
				}
				entered := make(chan struct{})
				s := async(func() error {
					return ex.Exclusive(ctx, "id", func(fnCtx context.Context) error {
						close(entered)
						<-fnCtx.Done()
						time.Sleep(500 * time.Millisecond)
						return nil
					})
				})
				recv(t, entered)
				start := time.Now()
				closed := async(c.Close)
				synctest.Wait()
				assert.Empty(t, closed, "Close returned while the section's fn still runs")
				require.NoError(t, recv(t, closed))
				assert.Equal(t, 500*time.Millisecond, time.Since(start), "Close returns when fn does")
				require.NoError(t, recv(t, s))
				assert.Equal(t, 0, c.Len())
			})
		})
	}
}

// TestExclusive_CloseWhilePreempting: Close runs while a section waits for
// the load it cancelled, and the load then fails. The section returns
// ErrClosed without running fn and releases the entry, so Close does not
// spend its timeout.
func TestExclusive_CloseWhilePreempting(t *testing.T) {
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(false)
		c, ex := newTestCache(t, l.load, mode)
		g := goGet(c, ctx, "id")
		call := recv(t, l.calls)
		synctest.Wait()
		s := goSection(ex, Exclusive.Exclusive, ctx, "id")
		recv(t, call.ctx.Done())
		start := time.Now()
		closed := async(c.Close)
		requireBlocked(t, closed, "Close while the load runs")
		call.ret(nil, context.Canceled)
		require.ErrorIs(t, recv(t, s.done), ErrClosed)
		assert.Empty(t, s.entered, "fn does not run")
		require.NoError(t, recv(t, closed))
		assert.Zero(t, time.Since(start))
		require.ErrorIs(t, recv(t, g).err, ErrClosed)
		assert.Equal(t, 0, c.Len())
		assert.Equal(t, int32(1), l.count.Load())
	})
}

// TestExclusive_DoneCtx: a section whose ctx is done when it starts returns
// the ctx's error at once, whatever the id's state: it runs no fn, closes no
// value, cancels no load and waits for no other section.
func TestExclusive_DoneCtx(t *testing.T) {
	eachModeKind(t, func(t *testing.T, mode Option, kind sectionKind) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		done, cancel := context.WithCancel(ctx)
		cancel()
		ran := false
		fn := func(context.Context) error { ran = true; return nil }
		require.ErrorIs(t, kind.run(ex, done, "absent", fn), context.Canceled)
		obj := newProbe("active")
		require.NoError(t, c.Add("active", obj))
		require.ErrorIs(t, kind.run(ex, done, "active", fn), context.Canceled)
		assert.Zero(t, obj.closes.Load())
		g := goGet(c, ctx, "loading")
		call := recv(t, l.calls)
		require.ErrorIs(t, kind.run(ex, done, "loading", fn), context.Canceled)
		assert.NoError(t, call.ctx.Err())
		s := goSection(ex, Exclusive.Exclusive, ctx, "held")
		recv(t, s.entered)
		require.ErrorIs(t, kind.run(ex, done, "held", fn), context.Canceled)
		close(s.release)
		require.NoError(t, recv(t, s.done))
		loaded := newProbe("loading")
		call.ret(loaded, nil)
		requireGot(t, g, loaded)
		assert.False(t, ran)
		assert.Equal(t, 2, c.Len())
		require.NoError(t, c.Close())
	})
}

// TestExclusive_LoadFailsAsPreempted: the loadFunc fails on its own with a
// live ctx while a section is about to preempt it, and both queue for the
// cache lock. The waiter gets the load's error without loading again, the
// section runs fn, and the id is left absent. A section that locks first
// preempts the load and takes over its entry; a load that locks first drops
// its entry and the section holds the absent id.
func TestExclusive_LoadFailsAsPreempted(t *testing.T) {
	for _, order := range []string{"section first", "load first"} {
		for _, m := range loadModes {
			t.Run(order+"/"+m.name, func(t *testing.T) {
				testLoadFailsAsPreempted(t, m.opt, order == "section first")
			})
		}
	}
}

func testLoadFailsAsPreempted(t *testing.T, mode Option, sectionFirst bool) {
	errOwn := errors.New("load failed")
	l := newStepLoader(false)
	c, ex := newTestCache(t, l.load, mode)
	g := goGet(c, ctx, "id")
	call := recvWithin(t, l.calls, 5*time.Second)
	c.mu.Lock()
	unlock := sync.OnceFunc(c.mu.Unlock)
	defer unlock()
	loadEntry := c.data["id"]
	var s chan error
	var heldEntry *entry
	startSection := func() {
		s = async(func() error {
			return ex.Exclusive(ctx, "id", func(context.Context) error {
				c.mu.Lock()
				heldEntry = c.data["id"]
				c.mu.Unlock()
				return nil
			})
		})
		requireSleepsOnLock(t, "ocache.(*oCache).hold(")
	}
	failLoad := func() {
		call.ret(nil, errOwn)
		requireSleepsOnLock(t, "ocache.(*oCache).load(")
	}
	// a mutex wakes its sleepers in the order they queued
	if sectionFirst {
		startSection()
		failLoad()
	} else {
		failLoad()
		startSection()
	}
	unlock()
	select {
	case r := <-g:
		require.ErrorIs(t, r.err, errOwn)
	case <-l.calls:
		require.FailNow(t, "the Get loads again after the load's own error")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Get did not return")
	}
	require.NoError(t, recvWithin(t, s, 5*time.Second))
	if sectionFirst {
		assert.Same(t, loadEntry, heldEntry, "the section holds the failed load's entry")
	} else {
		assert.NotSame(t, loadEntry, heldEntry, "the section holds an entry of its own")
	}
	assert.Equal(t, 0, c.Len())
	assert.Equal(t, int32(1), l.count.Load())
	require.NoError(t, c.Close())
}

// requireSleepsOnLock waits until a goroutine sleeps on a mutex inside fn.
func requireSleepsOnLock(t *testing.T, fn string) {
	t.Helper()
	require.Eventually(t, func() bool { return sleepsOnLock(fn) }, 5*time.Second, time.Millisecond,
		"nothing sleeps on a lock in %s", fn)
}

// sleepsOnLock reports whether a goroutine sleeps on a mutex inside fn; a
// goroutine that still spins for the mutex does not count.
func sleepsOnLock(fn string) bool {
	buf := make([]byte, 4<<20)
	n := runtime.Stack(buf, true)
	for g := range strings.SplitSeq(string(buf[:n]), "\n\n") {
		if strings.Contains(g, fn) && strings.Contains(g, "runtime_SemacquireMutex") {
			return true
		}
	}
	return false
}

// TestExclusive_LoadPanicsWhilePreempted: the loadFunc panics after a section
// cancelled it. The load's entry is dropped, the section waiting for it takes
// the absent id with an entry of its own, the Get that waited on the load
// gets the panic, and a later Get loads. It runs outside a bubble so that a
// section that never stops looping fails the test instead of hanging it.
func TestExclusive_LoadPanicsWhilePreempted(t *testing.T) {
	for _, m := range loadModes {
		t.Run(m.name, func(t *testing.T) {
			l := newStepLoader(false)
			c, ex := newTestCache(t, l.load, m.opt, WithLogger(zap.NewNop().Sugar()))
			g := async(func() (r getResult) {
				defer func() {
					if p := recover(); p != nil {
						r.err = fmt.Errorf("Get panicked: %v", p)
					}
				}()
				v, err := c.Get(ctx, "id")
				return getResult{v, err}
			})
			call := recvWithin(t, l.calls, 5*time.Second)
			c.mu.Lock()
			loadEntry := c.data["id"]
			c.mu.Unlock()
			waiting := parkedIn("ocache.(*oCache).awaitPreempted(")
			s := goSection(ex, Exclusive.Exclusive, ctx, "id")
			recvWithin(t, call.ctx.Done(), 5*time.Second)
			require.Eventually(t, func() bool { return parkedIn("ocache.(*oCache).awaitPreempted(") > waiting },
				5*time.Second, time.Millisecond, "the section waits on the load")
			call.panics("boom")
			recvWithin(t, s.entered, 5*time.Second)
			c.mu.Lock()
			heldEntry := c.data["id"]
			c.mu.Unlock()
			assert.NotSame(t, loadEntry, heldEntry, "the panicked load's entry is dropped")
			r := recvWithin(t, g, 5*time.Second)
			if m.opt == nil {
				assert.EqualError(t, r.err, "Get panicked: boom")
			} else {
				assert.ErrorIs(t, r.err, ErrLoadPanic)
			}
			close(s.release)
			require.NoError(t, recvWithin(t, s.done, 5*time.Second))
			assert.Equal(t, 0, c.Len())
			obj := newProbe("id")
			g2 := goGet(c, ctx, "id")
			recvWithin(t, l.calls, 5*time.Second).ret(obj, nil)
			r = recvWithin(t, g2, 5*time.Second)
			require.NoError(t, r.err)
			assert.Same(t, obj, r.obj)
			require.NoError(t, c.Close())
		})
	}
}

// TestExclusive_RepeatedPreemption: a Get with a live ctx whose loads are
// preempted four times in a row. A cache-owned load retries every time; a
// caller-owned one gives up after maxLoadRetries and returns the load's
// cancellation.
func TestExclusive_RepeatedPreemption(t *testing.T) {
	eachMode(t, func(t *testing.T, mode Option) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		g := goGet(c, ctx, "id")
		for range maxLoadRetries + 1 {
			call := recv(t, l.calls)
			synctest.Wait()
			s := goSection(ex, Exclusive.Exclusive, ctx, "id")
			recv(t, call.done)
			recv(t, s.entered)
			close(s.release)
			require.NoError(t, recv(t, s.done))
		}
		if mode == nil {
			require.ErrorIs(t, recv(t, g).err, context.Canceled)
		} else {
			obj := newProbe("id")
			recv(t, l.calls).ret(obj, nil)
			requireGot(t, g, obj)
		}
		require.NoError(t, c.Close())
	})
}

// stressID tracks what runs for one id during the stress test.
type stressID struct {
	loading   atomic.Int32
	live      atomic.Int32
	inSection atomic.Int32
}

// stressObject checks it is closed once and never by two closers at once.
type stressObject struct {
	r      *stressRun
	st     *stressID
	busy   atomic.Bool
	closes atomic.Int32
}

func (o *stressObject) enter() bool {
	if !o.busy.CompareAndSwap(false, true) {
		o.r.fail("two closers on one value at once")
		return false
	}
	if o.closes.Load() != 0 {
		o.r.fail("close call on a closed value")
	}
	return true
}

func (o *stressObject) Close() error {
	if !o.enter() {
		return nil
	}
	defer o.busy.Store(false)
	o.closes.Add(1)
	o.st.live.Add(-1)
	return nil
}

func (o *stressObject) TryClose(time.Duration) (bool, error) {
	if !o.enter() {
		return false, nil
	}
	defer o.busy.Store(false)
	if rand.IntN(2) == 0 {
		return false, nil
	}
	o.closes.Add(1)
	o.st.live.Add(-1)
	return true, nil
}

var (
	stressIDs     = []string{"a", "b", "c", "d"}
	errStressLoad = errors.New("stress load verdict")
)

// stressRun drives random calls on a handful of ids and checks the
// invariants from inside loadFunc, Close and fn.
type stressRun struct {
	t          *testing.T
	ids        map[string]*stressID
	objects    []*stressObject
	mu         sync.Mutex
	loads      atomic.Int32
	last       sync.Map // id -> the value a Get returned last
	failures   atomic.Int32
	liveAborts atomic.Int32
	closing    atomic.Bool
	owned      bool
}

func (r *stressRun) fail(format string, args ...any) {
	if r.failures.Add(1) <= 10 {
		r.t.Errorf(format, args...)
	}
}

func (r *stressRun) load(ctx context.Context, id string) (Object, error) {
	r.loads.Add(1)
	defer r.loads.Add(-1)
	st := r.ids[id]
	st.loading.Add(1)
	defer st.loading.Add(-1)
	if st.inSection.Load() != 0 {
		r.fail("load of %s runs during a section", id)
	}
	delay := time.Duration(rand.IntN(200)) * time.Microsecond
	switch p := rand.IntN(100); {
	case p < 1:
		panic("stress load panic")
	case p < 8:
		return nil, errStressLoad
	case p < 25:
		time.Sleep(delay)
	default:
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	if n := st.live.Add(1); n != 1 {
		r.fail("%d live values of %s", n, id)
	}
	obj := &stressObject{r: r, st: st}
	r.mu.Lock()
	r.objects = append(r.objects, obj)
	r.mu.Unlock()
	return obj, nil
}

func (r *stressRun) fn(id string) func(context.Context) error {
	st := r.ids[id]
	return func(context.Context) error {
		if n := st.inSection.Add(1); n != 1 {
			r.fail("%d sections on %s at once", n, id)
		}
		defer st.inSection.Add(-1)
		if st.loading.Load() != 0 {
			r.fail("section on %s runs during a load", id)
		}
		if st.live.Load() != 0 {
			r.fail("section on %s runs with a live value", id)
		}
		if rand.IntN(4) == 0 {
			time.Sleep(time.Duration(rand.IntN(100)) * time.Microsecond)
		}
		return nil
	}
}

// opCtx is a live, short-lived or already done ctx.
func (r *stressRun) opCtx() (context.Context, context.CancelFunc) {
	switch rand.IntN(3) {
	case 0:
		return context.WithCancel(ctx)
	case 1:
		return context.WithTimeout(ctx, time.Duration(rand.IntN(300))*time.Microsecond)
	}
	c, cancel := context.WithCancel(ctx)
	cancel()
	return c, cancel
}

// checkErr fails on an error a call with opCtx may not return.
func (r *stressRun) checkErr(op string, opCtx context.Context, err error, allowed ...error) {
	if err == nil {
		return
	}
	for _, a := range allowed {
		if errors.Is(err, a) {
			return
		}
	}
	if r.closing.Load() && errors.Is(err, ErrClosed) {
		return
	}
	if opCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// a caller whose ctx ended may get its own error or the aborted load's
		return
	}
	if op == "Get" && !r.owned && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// a caller-owned load aborted more than maxLoadRetries times
		r.liveAborts.Add(1)
		return
	}
	r.fail("%s with a live ctx: %v", op, err)
}

func (r *stressRun) op(c *oCache, ex Exclusive, id string) {
	opCtx, cancel := r.opCtx()
	defer cancel()
	switch n := rand.IntN(14); n {
	case 0, 1, 2, 3:
		v, err := func() (v Object, err error) {
			defer func() {
				if p := recover(); p != nil {
					err = ErrLoadPanic
				}
			}()
			return c.Get(opCtx, id)
		}()
		r.checkErr("Get", opCtx, err, errStressLoad, ErrLoadPanic)
		if err == nil {
			if o, ok := v.(*stressObject); !ok || o.st != r.ids[id] {
				r.fail("Get %s returned %v", id, v)
			}
			r.last.Store(id, v)
		}
	case 4:
		r.checkErr("Exclusive", opCtx, ex.Exclusive(opCtx, id, r.fn(id)))
	case 5:
		r.checkErr("ExclusiveIfAbsent", opCtx, ex.ExclusiveIfAbsent(opCtx, id, r.fn(id)), ErrExists)
	case 6:
		r.checkErr("ExclusiveIfIdle", opCtx, ex.ExclusiveIfIdle(opCtx, id, r.fn(id)), ErrExists)
	case 7:
		_, _ = c.Remove(opCtx, id)
	case 8:
		c.GC()
	case 9:
		_, _ = c.TryRemove(id)
	case 10:
		_, _ = c.Pick(opCtx, id)
	case 11:
		if v, ok := r.last.Load(id); ok {
			_, _ = c.RemoveSame(opCtx, id, v.(Object))
		}
	case 12:
		_ = c.WaitClosing(opCtx, id)
	default:
		c.Peek(id, rand.IntN(2) == 0)
		c.ForEach(func(Object) bool { return true })
	}
}

// awaitOrDump waits for done and fails with every goroutine's stack after limit.
func awaitOrDump(t *testing.T, done <-chan struct{}, limit time.Duration, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(limit):
		buf := make([]byte, 8<<20)
		n := runtime.Stack(buf, true)
		require.FailNowf(t, "hung", "%s:\n%s", what, buf[:n])
	}
}

// TestExclusive_Stress mixes Gets with random cancellation, the three
// sections, Remove, RemoveSame, TryRemove, GC and the reads on a few ids, and
// closes the cache after the workers stop or while they run. Inside loadFunc,
// Close and fn it checks: one live value per id, no load while a section's fn
// runs, one section per id, every value closed once by one closer.
func TestExclusive_Stress(t *testing.T) {
	for _, m := range loadModes {
		for _, closeDuring := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/closeDuring=%v", m.name, closeDuring), func(t *testing.T) {
				runStress(t, m.opt, closeDuring)
			})
		}
	}
}

func runStress(t *testing.T, mode Option, closeDuring bool) {
	parkedBefore := cacheWaiters()
	r := &stressRun{t: t, ids: map[string]*stressID{}, owned: mode != nil}
	for _, id := range stressIDs {
		r.ids[id] = &stressID{}
	}
	c, ex := newTestCache(t, r.load, mode, WithTTL(time.Nanosecond),
		WithCloseTimeout(5*time.Second), WithLogger(zap.NewNop().Sugar()))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				r.op(c, ex, stressIDs[rand.IntN(len(stressIDs))])
			}
		})
	}
	closeCache := func() {
		r.closing.Store(true)
		closed := make(chan struct{})
		go func() {
			assert.NoError(t, c.Close())
			close(closed)
		}()
		awaitOrDump(t, closed, 30*time.Second, "Close")
	}
	time.Sleep(500 * time.Millisecond)
	if closeDuring {
		closeCache()
		time.Sleep(100 * time.Millisecond)
	}
	close(stop)
	workersDone := make(chan struct{})
	go func() { wg.Wait(); close(workersDone) }()
	awaitOrDump(t, workersDone, 30*time.Second, "workers")
	if !closeDuring {
		closeCache()
	}
	require.Eventually(t, func() bool { return r.loads.Load() == 0 && c.Len() == 0 },
		5*time.Second, time.Millisecond, "loads or entries left after Close")
	r.mu.Lock()
	defer r.mu.Unlock()
	var unclosed int
	for _, o := range r.objects {
		if o.closes.Load() != 1 {
			unclosed++
		}
	}
	assert.Zero(t, unclosed, "values not closed exactly once out of %d", len(r.objects))
	for id, st := range r.ids {
		assert.Zero(t, st.live.Load(), "live values of %s", id)
	}
	require.Eventually(t, func() bool { return cacheWaiters() <= parkedBefore },
		5*time.Second, 10*time.Millisecond, "goroutines left waiting in the cache")
	t.Logf("values loaded: %d; live-ctx Gets that gave up on aborted loads: %d", len(r.objects), r.liveAborts.Load())
}
