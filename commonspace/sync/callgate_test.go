package sync

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCallGate(t *testing.T) {
	bubble(t, "enter and leave count the calls", func(t *testing.T) {
		g := newCallGate()
		_, leave1, err := g.enter(context.Background())
		require.NoError(t, err)
		_, leave2, err := g.enter(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 2, gateCalls(g))
		leave1()
		assert.Equal(t, 1, gateCalls(g))
		leave2()
		assert.Equal(t, 0, gateCalls(g))
	})
	bubble(t, "the call context keeps the caller's values and ends with the caller's context", func(t *testing.T) {
		type key struct{}
		g := newCallGate()
		parent, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "value"))
		callCtx, leave, err := g.enter(parent)
		require.NoError(t, err)
		defer leave()
		otherCtx, leaveOther, err := g.enter(context.Background())
		require.NoError(t, err)
		defer leaveOther()
		assert.Equal(t, "value", callCtx.Value(key{}))

		cancel()
		recv(t, callCtx.Done())
		assert.ErrorIs(t, callCtx.Err(), context.Canceled)
		assert.NoError(t, otherCtx.Err(), "the other call goes on")
		assert.Equal(t, 2, gateCalls(g), "a call ends at leave, not with its context")
	})
	bubble(t, "the call context ends when the gate closes", func(t *testing.T) {
		g := newCallGate()
		callCtx, leave, err := g.enter(context.Background())
		require.NoError(t, err)
		closed := goClose(g, context.Background(), time.Minute)
		recv(t, callCtx.Done())
		assert.ErrorIs(t, callCtx.Err(), context.Canceled)
		requireBlocked(t, closed, "close with a call inside")
		leave()
		assert.True(t, recv(t, closed))
	})
	bubble(t, "close with no call inside returns at once", func(t *testing.T) {
		g := newCallGate()
		_, leave, err := g.enter(context.Background())
		require.NoError(t, err)
		leave()
		start := time.Now()
		assert.True(t, g.close(context.Background(), time.Minute))
		assert.Zero(t, time.Since(start))
	})
	bubble(t, "close waits for a call that honours cancel", func(t *testing.T) {
		g := newCallGate()
		callCtx, leave, err := g.enter(context.Background())
		require.NoError(t, err)
		go func() {
			<-callCtx.Done()
			// the call cleans up before it leaves
			time.Sleep(time.Second)
			leave()
		}()
		start := time.Now()
		assert.True(t, g.close(context.Background(), time.Minute))
		assert.Equal(t, time.Second, time.Since(start))
		assert.Equal(t, 0, gateCalls(g))
	})
	bubble(t, "close gives up after the timeout on a call that ignores cancel", func(t *testing.T) {
		g := newCallGate()
		_, leave, err := g.enter(context.Background())
		require.NoError(t, err)
		start := time.Now()
		assert.False(t, g.close(context.Background(), 3*time.Second))
		assert.Equal(t, 3*time.Second, time.Since(start))
		assert.Equal(t, 1, gateCalls(g), "the call is still inside")

		assert.NotPanics(t, leave)
		assert.Equal(t, 0, gateCalls(g))
		assert.True(t, g.close(context.Background(), time.Minute), "a later close finds the gate empty")
	})
	bubble(t, "close gives up when its context ends first", func(t *testing.T) {
		g := newCallGate()
		_, leave, err := g.enter(context.Background())
		require.NoError(t, err)
		defer leave()
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		assert.False(t, g.close(closeCtx, time.Minute))
		assert.Equal(t, 2*time.Second, time.Since(start))

		// a context that has already ended: at once
		start = time.Now()
		assert.False(t, g.close(closeCtx, time.Minute))
		assert.Zero(t, time.Since(start))
	})
	bubble(t, "enter after close is refused", func(t *testing.T) {
		g := newCallGate()
		require.True(t, g.close(context.Background(), time.Minute))
		callCtx, leave, err := g.enter(context.Background())
		assert.ErrorIs(t, err, ErrClosed)
		assert.Nil(t, callCtx)
		assert.Nil(t, leave)
		assert.Equal(t, 0, gateCalls(g))
	})
	bubble(t, "enter during a close that waits is refused", func(t *testing.T) {
		g := newCallGate()
		_, leave, err := g.enter(context.Background())
		require.NoError(t, err)
		closed := goClose(g, context.Background(), time.Minute)
		requireBlocked(t, closed, "close with a call inside")
		_, _, err = g.enter(context.Background())
		assert.ErrorIs(t, err, ErrClosed)
		leave()
		assert.True(t, recv(t, closed))
	})
	bubble(t, "calls that leave after a close gave up do not panic", func(t *testing.T) {
		g := newCallGate()
		_, leave1, err := g.enter(context.Background())
		require.NoError(t, err)
		_, leave2, err := g.enter(context.Background())
		require.NoError(t, err)
		assert.False(t, g.close(context.Background(), 0))
		assert.NotPanics(t, leave1)
		assert.NotPanics(t, leave2)
		assert.Equal(t, 0, gateCalls(g))
		assert.True(t, g.close(context.Background(), time.Minute))
	})
	bubble(t, "a second close waits with the first", func(t *testing.T) {
		g := newCallGate()
		_, leave, err := g.enter(context.Background())
		require.NoError(t, err)
		first := goClose(g, context.Background(), time.Minute)
		second := goClose(g, context.Background(), time.Minute)
		requireBlocked(t, first, "the first close")
		requireBlocked(t, second, "the second close")
		leave()
		assert.True(t, recv(t, first))
		assert.True(t, recv(t, second))
	})
	bubble(t, "a close after a close that gave up waits for the same call", func(t *testing.T) {
		g := newCallGate()
		_, leave, err := g.enter(context.Background())
		require.NoError(t, err)
		assert.False(t, g.close(context.Background(), time.Second))
		second := goClose(g, context.Background(), time.Minute)
		requireBlocked(t, second, "the second close")
		leave()
		assert.True(t, recv(t, second))
	})
}

// TestCallGate_Concurrent runs enter, leave and close from many goroutines at
// once; it is meant for -race.
func TestCallGate_Concurrent(t *testing.T) {
	const (
		rounds  = 50
		callers = 64
	)
	for range rounds {
		g := newCallGate()
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range callers {
			wg.Go(func() {
				<-start
				for j := 0; ; j++ {
					callCtx, leave, err := g.enter(context.Background())
					if err != nil {
						assert.ErrorIs(t, err, ErrClosed)
						return
					}
					// half of the calls stay until the gate cancels them
					if (i+j)%2 == 0 {
						<-callCtx.Done()
					}
					leave()
				}
			})
		}
		// closes that give up at once and closes that wait for every call
		timeouts := []time.Duration{0, time.Microsecond, time.Minute, time.Minute}
		results := make([]chan bool, len(timeouts))
		for k, timeout := range timeouts {
			results[k] = make(chan bool, 1)
			go func() {
				<-start
				results[k] <- g.close(context.Background(), timeout)
			}()
		}
		close(start)
		for k, res := range results {
			select {
			case emptied := <-res:
				if timeouts[k] == time.Minute {
					assert.True(t, emptied, "a close with time to wait sees the gate empty")
				}
			case <-time.After(30 * time.Second):
				require.FailNow(t, "close never returned")
			}
		}
		wg.Wait()
		assert.Equal(t, 0, gateCalls(g))
		_, _, err := g.enter(context.Background())
		assert.ErrorIs(t, err, ErrClosed)
		assert.True(t, g.close(context.Background(), time.Minute))
	}
}

// bubble runs f as subtest name inside a synctest bubble.
func bubble(t *testing.T, name string, f func(t *testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, f) })
}

// gateCalls returns the number of calls inside g.
func gateCalls(g *callGate) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.cancels)
}

// goClose runs g.close in a goroutine and returns its result.
func goClose(g *callGate, ctx context.Context, timeout time.Duration) <-chan bool {
	res := make(chan bool, 1)
	go func() { res <- g.close(ctx, timeout) }()
	return res
}

// recv returns the next value of ch; in a bubble it fails once every
// goroutine is blocked.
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

// requireBlocked fails when ch is ready once every goroutine of the bubble is
// blocked.
func requireBlocked[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	synctest.Wait()
	select {
	case <-ch:
		require.Failf(t, "not blocked", "%s returned", what)
	default:
	}
}
