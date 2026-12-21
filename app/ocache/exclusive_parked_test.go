package ocache

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// endingCtx is a ctx the test ends while a section waits on it: at once with
// cancel, or with arm at the cache's next look at it, which puts the end
// between the section's wake and its next step.
type endingCtx struct {
	context.Context
	cancel context.CancelFunc
	onLook atomic.Pointer[func()]
}

func newEndingCtx() *endingCtx {
	inner, cancel := context.WithCancel(ctx)
	return &endingCtx{Context: inner, cancel: cancel}
}

// arm ends the ctx at the next Done or Err call.
func (c *endingCtx) arm() { c.lookThen(c.cancel) }

// lookThen runs f inside the next Done or Err call, once.
func (c *endingCtx) lookThen(f func()) { c.onLook.Store(&f) }

func (c *endingCtx) look() {
	if f := c.onLook.Swap(nil); f != nil {
		(*f)()
	}
}

func (c *endingCtx) Done() <-chan struct{} {
	c.look()
	return c.Context.Done()
}

func (c *endingCtx) Err() error {
	c.look()
	return c.Context.Err()
}

// ctxEnd is when the ctx of a waiting section ends: while it waits, or as
// the wait ends.
type ctxEnd struct {
	name   string
	parked bool
}

// leave ends ec while section s waits and ends what s waits for with
// release. s returns the ctx's error and runs no fn.
func (end ctxEnd) leave(t *testing.T, s *heldSection, ec *endingCtx, release func()) {
	t.Helper()
	if end.parked {
		ec.cancel()
		require.ErrorIs(t, recv(t, s.done), context.Canceled)
		release()
	} else {
		ec.arm()
		requireBlocked(t, s.done, "section with an armed ctx")
		release()
		require.ErrorIs(t, recv(t, s.done), context.Canceled)
	}
	assert.Empty(t, s.entered, "fn does not run")
}

var ctxEnds = []ctxEnd{{"while parked", true}, {"as it wakes", false}}

// eachEnd runs f in a bubble for every ctx end, load mode and section method
// of kinds.
func eachEnd(t *testing.T, kinds []sectionKind, f func(t *testing.T, end ctxEnd, mode Option, kind sectionKind)) {
	for _, end := range ctxEnds {
		for _, m := range loadModes {
			for _, k := range kinds {
				bubble(t, end.name+"/"+m.name+"/"+k.name, func(t *testing.T) { f(t, end, m.opt, k) })
			}
		}
	}
}

// TestExclusive_CtxEndsBehindSection: a section waiting for another
// section's fn leaves on its ctx; the id is left absent.
func TestExclusive_CtxEndsBehindSection(t *testing.T) {
	eachEnd(t, sectionKinds, func(t *testing.T, end ctxEnd, mode Option, kind sectionKind) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		first := goSection(ex, Exclusive.Exclusive, ctx, "id")
		recv(t, first.entered)
		ec := newEndingCtx()
		s := goSection(ex, kind.run, ec, "id")
		synctest.Wait()
		end.leave(t, s, ec, func() {
			close(first.release)
			require.NoError(t, recv(t, first.done))
		})
		assert.Equal(t, 0, c.Len())
		obj := newProbe("id")
		g := goGet(c, ctx, "id")
		recv(t, l.calls).ret(obj, nil)
		requireGot(t, g, obj)
		require.NoError(t, c.Close())
	})
}

// TestExclusive_CtxEndsBehindDecliningGC: a section waiting for a GC
// TryClose that declines leaves on its ctx; the value stays alive.
func TestExclusive_CtxEndsBehindDecliningGC(t *testing.T) {
	eachEnd(t, sectionKinds, func(t *testing.T, end ctxEnd, mode Option, kind sectionKind) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		obj := gatedProbe("id", false)
		require.NoError(t, c.Add("id", obj))
		c.timeNow = func() time.Time { return time.Now().Add(time.Hour) }
		gc := async(func() struct{} { c.GC(); return struct{}{} })
		assert.Equal(t, "try", recv(t, obj.entered))
		ec := newEndingCtx()
		s := goSection(ex, kind.run, ec, "id")
		synctest.Wait()
		end.leave(t, s, ec, func() {
			close(obj.gate)
			recv(t, gc)
		})
		assert.Zero(t, obj.closes.Load(), "the value stays alive")
		assert.Equal(t, int32(1), obj.tries.Load())
		requireGot(t, goGet(c, ctx, "id"), obj)
		assert.Zero(t, l.count.Load())
		require.NoError(t, c.Close())
		assert.Equal(t, int32(1), obj.closes.Load())
	})
}

// TestExclusive_CtxEndsBehindRemove: a section waiting for a Remove whose
// value Close runs leaves on its ctx; the id is left absent.
func TestExclusive_CtxEndsBehindRemove(t *testing.T) {
	eachEnd(t, sectionKinds, func(t *testing.T, end ctxEnd, mode Option, kind sectionKind) {
		l := newStepLoader(true)
		c, ex := newTestCache(t, l.load, mode)
		obj := gatedProbe("id", true)
		require.NoError(t, c.Add("id", obj))
		rm := async(func() removeResult { ok, err := c.Remove(ctx, "id"); return removeResult{ok, err} })
		assert.Equal(t, "close", recv(t, obj.entered))
		ec := newEndingCtx()
		s := goSection(ex, kind.run, ec, "id")
		synctest.Wait()
		end.leave(t, s, ec, func() {
			close(obj.gate)
			assert.Equal(t, removeResult{true, nil}, recv(t, rm))
		})
		assert.Equal(t, 0, c.Len())
		obj2 := newProbe("id")
		g := goGet(c, ctx, "id")
		recv(t, l.calls).ret(obj2, nil)
		requireGot(t, g, obj2)
		assert.Equal(t, int32(1), obj.closes.Load())
		require.NoError(t, c.Close())
	})
}

// TestExclusive_CtxEndsBehindPreemptedLoad: a section waiting for a load
// that another section cancelled and then left leaves on its ctx, whether
// the load fails or returns a value anyway; such a value stays alive.
func TestExclusive_CtxEndsBehindPreemptedLoad(t *testing.T) {
	for _, loadFails := range []bool{true, false} {
		t.Run(fmt.Sprintf("load fails=%v", loadFails), func(t *testing.T) {
			eachEnd(t, sectionKinds[:2], func(t *testing.T, end ctxEnd, mode Option, kind sectionKind) {
				l := newStepLoader(false)
				c, ex := newTestCache(t, l.load, mode)
				g := goGet(c, ctx, "id")
				call := recv(t, l.calls)
				synctest.Wait()
				ownerCtx, ownerLeaves := context.WithCancel(ctx)
				owner := goSection(ex, Exclusive.Exclusive, ownerCtx, "id")
				recv(t, call.ctx.Done())
				synctest.Wait()
				ec := newEndingCtx()
				s := goSection(ex, kind.run, ec, "id")
				synctest.Wait()
				require.Equal(t, 2, parkedIn("ocache.(*oCache).awaitPreempted("), "both sections wait on the load")
				ownerLeaves()
				require.ErrorIs(t, recv(t, owner.done), context.Canceled)
				obj := newProbe("id")
				end.leave(t, s, ec, func() {
					if loadFails {
						call.ret(nil, context.Canceled)
					} else {
						call.ret(obj, nil)
					}
					recv(t, call.done)
				})
				if loadFails {
					// the Get loads again, and the section cancels nothing
					call2 := recv(t, l.calls)
					synctest.Wait()
					assert.NoError(t, call2.ctx.Err())
					obj2 := newProbe("id")
					call2.ret(obj2, nil)
					requireGot(t, g, obj2)
				} else {
					requireGot(t, g, obj)
					assert.Zero(t, obj.closes.Load(), "the value stays alive")
				}
				assert.Empty(t, owner.entered)
				require.NoError(t, c.Close())
			})
		})
	}
}

// TestExclusive_CtxEndsWhilePreempting: the section that cancelled a load
// leaves on its ctx while it waits for the load, and takes nothing.
func TestExclusive_CtxEndsWhilePreempting(t *testing.T) {
	t.Run("load returns a value", func(t *testing.T) {
		// the value the loadFunc returns despite the cancel stays alive
		eachEnd(t, sectionKinds[:2], func(t *testing.T, end ctxEnd, mode Option, kind sectionKind) {
			l := newStepLoader(false)
			c, ex := newTestCache(t, l.load, mode)
			g := goGet(c, ctx, "id")
			call := recv(t, l.calls)
			synctest.Wait()
			ec := newEndingCtx()
			s := goSection(ex, kind.run, ec, "id")
			recv(t, call.ctx.Done())
			synctest.Wait()
			obj := newProbe("id")
			end.leave(t, s, ec, func() {
				call.ret(obj, nil)
				recv(t, call.done)
			})
			requireGot(t, g, obj)
			v, state := c.Peek("id", false)
			assert.Equal(t, PeekHit, state)
			assert.Same(t, obj, v)
			assert.Zero(t, obj.closes.Load(), "the value stays alive")
			assert.Equal(t, int32(1), l.count.Load())
			require.NoError(t, c.Close())
		})
	})
	t.Run("load fails after the ctx ended", func(t *testing.T) {
		// the failed load hands its entry to the section between the end of
		// the section's ctx and the section's look at it: the section gives
		// the entry up, and the waiting Get loads afresh
		eachMode(t, func(t *testing.T, mode Option) {
			l := newStepLoader(false)
			c, ex := newTestCache(t, l.load, mode)
			g := goGet(c, ctx, "id")
			call := recv(t, l.calls)
			synctest.Wait()
			ec := newEndingCtx()
			s := goSection(ex, Exclusive.Exclusive, ec, "id")
			recv(t, call.ctx.Done())
			synctest.Wait()
			handedOver := make(chan struct{})
			ec.lookThen(func() { <-handedOver })
			ec.cancel()
			synctest.Wait()
			call.ret(nil, context.Canceled)
			recv(t, call.done)
			synctest.Wait()
			st, ok := entryStateOf(c, "id")
			require.True(t, ok)
			require.Equal(t, entryStateClosing, st, "the failed load's entry is the section's")
			close(handedOver)
			require.ErrorIs(t, recv(t, s.done), context.Canceled)
			assert.Empty(t, s.entered, "fn does not run")
			obj := newProbe("id")
			recv(t, l.calls).ret(obj, nil)
			requireGot(t, g, obj)
			assert.Equal(t, int32(2), l.count.Load())
			require.NoError(t, c.Close())
		})
	})
}

// TestExclusive_CtxEndsBehindCacheLock: a section on an absent id whose ctx
// ends while it waits for the cache lock, held by DoLockedIfNotExists,
// returns the ctx's error, runs no fn and leaves the id absent. It runs
// outside a bubble: a goroutine waiting on a mutex is not durably blocked.
func TestExclusive_CtxEndsBehindCacheLock(t *testing.T) {
	for _, m := range loadModes {
		for _, k := range sectionKinds {
			t.Run(m.name+"/"+k.name, func(t *testing.T) {
				c, ex := newTestCache(t, newStepLoader(true).load, m.opt)
				locked, unlock := make(chan struct{}), make(chan struct{})
				doLocked := async(func() error {
					return c.DoLockedIfNotExists("other", func() error {
						close(locked)
						<-unlock
						return nil
					})
				})
				recvWithin(t, locked, 5*time.Second)
				sctx, cancel := context.WithCancel(ctx)
				defer cancel()
				var ran atomic.Bool
				s := async(func() error {
					return k.run(ex, sctx, "id", func(context.Context) error { ran.Store(true); return nil })
				})
				requireSleepsOnLock(t, "ocache.(*oCache).hold(")
				cancel()
				close(unlock)
				require.NoError(t, recvWithin(t, doLocked, 5*time.Second))
				require.ErrorIs(t, recvWithin(t, s, 5*time.Second), context.Canceled)
				assert.False(t, ran.Load(), "fn does not run")
				assert.Equal(t, 0, c.Len())
				_, err := c.Pick(ctx, "id")
				assert.ErrorIs(t, err, ErrNotExists)
				require.NoError(t, c.Close())
			})
		}
	}
}
