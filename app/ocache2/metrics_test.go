package ocache2

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMetrics_AccountingAndGenerationSwap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var current atomic.Pointer[Cache[string, struct{}, *testRes]]
		cols := NewPrometheusCollectors("net.pool", "", func() int {
			if cur := current.Load(); cur != nil {
				return cur.Len()
			}
			return 0
		})
		reg := prometheus.NewRegistry()
		cols.MustRegister(nil)
		var typedNilReg *prometheus.Registry
		cols.MustRegister(typedNilReg)
		PrometheusCollectors{}.MustRegister(reg)
		cols.MustRegister(reg)

		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		var vetoFirst atomic.Bool
		vetoFirst.Store(true)
		r1 := &testRes{
			id: "r1",
			tryCloseFn: func(time.Duration) (bool, error) {
				if vetoFirst.Swap(false) {
					return false, nil
				}
				return true, nil
			},
		}

		c1 := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
			return r1, nil
		}, Options{TTL: 10 * time.Second, GCPeriod: 5 * time.Second, Metrics: &cols})
		current.Store(c1)

		g1 := make(chan error, 1)
		g2 := make(chan error, 1)
		p1 := make(chan resOut, 1)
		go func() { _, e := c1.Get(context.Background(), "k", struct{}{}); g1 <- e }()
		<-started
		assert.Equal(t, 0.0, gaugeVal(cols.Size))
		go func() { _, e := c1.Get(context.Background(), "k", struct{}{}); g2 <- e }()
		go func() {
			v, e := c1.Pick(context.Background(), "k")
			p1 <- resOut{val: v, err: e}
		}()
		synctest.Wait()
		close(release)
		require.NoError(t, <-g1)
		require.NoError(t, <-g2)
		po := <-p1
		require.NoError(t, po.err)
		assert.Same(t, r1, po.val)

		assert.Equal(t, 1.0, counterVal(cols.Miss))
		assert.Equal(t, 2.0, counterVal(cols.Hit))
		assert.Equal(t, 1.0, gaugeVal(cols.Size))

		_, err := c1.Get(context.Background(), "k", struct{}{})
		require.NoError(t, err)
		assert.Equal(t, 3.0, counterVal(cols.Hit))
		_, err = c1.Pick(context.Background(), "k")
		require.NoError(t, err)
		assert.Equal(t, 4.0, counterVal(cols.Hit))
		_, st := c1.Peek("k", false)
		assert.Equal(t, Hit, st)
		assert.Equal(t, 4.0, counterVal(cols.Hit))

		// Vetoed TryRemove does not increment GC.
		removed, err := c1.TryRemove("k")
		require.NoError(t, err)
		assert.False(t, removed)
		assert.Equal(t, 0.0, counterVal(cols.GC))

		// Accepted manual TryRemove on a separate entry does not increment GC.
		manual := &testRes{id: "manual"}
		_, _, err = c1.Section(context.Background(), "manual", TryIfIdle, func(context.Context) (*testRes, error) {
			return manual, nil
		})
		require.NoError(t, err)
		removed, err = c1.TryRemove("manual")
		require.NoError(t, err)
		assert.True(t, removed)
		assert.Equal(t, 0.0, counterVal(cols.GC))

		// Idle GC eviction increments GC once.
		time.Sleep(15 * time.Second)
		synctest.Wait()
		assert.Equal(t, 1.0, counterVal(cols.GC))
		assert.Equal(t, 0.0, gaugeVal(cols.Size))

		// Swap cache generation to a nil-loader cache sharing the same registered collectors.
		c2 := New[string, struct{}, *testRes](nil, Options{Metrics: &cols})
		current.Store(c2)
		require.NoError(t, c1.Close(context.Background()))

		_, _, err = c2.Section(context.Background(), "z", TryIfIdle, func(context.Context) (*testRes, error) {
			return &testRes{id: "z"}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1.0, gaugeVal(cols.Size))
		_, _, err = c2.Section(context.Background(), "z", Exclusive, nil)
		require.NoError(t, err)
		assert.Equal(t, 0.0, gaugeVal(cols.Size))

		_, err = c2.Get(context.Background(), "x", struct{}{})
		require.ErrorIs(t, err, ErrMissing)
		_, err = c2.Get(context.Background(), "y", struct{}{})
		require.ErrorIs(t, err, ErrMissing)
		_, err = c2.Get(context.Background(), "w", struct{}{})
		require.ErrorIs(t, err, ErrMissing)
		_, err = c2.Get(context.Background(), "v", struct{}{})
		require.ErrorIs(t, err, ErrMissing)
		assert.Equal(t, 5.0, counterVal(cols.Miss))

		mfs, err := reg.Gather()
		require.NoError(t, err)
		values := make(map[string]float64, len(mfs))
		for _, mf := range mfs {
			require.Len(t, mf.GetMetric(), 1)
			m := mf.GetMetric()[0]
			switch {
			case m.GetCounter() != nil:
				values[mf.GetName()] = m.GetCounter().GetValue()
			case m.GetGauge() != nil:
				values[mf.GetName()] = m.GetGauge().GetValue()
			}
		}
		assert.Equal(t, map[string]float64{
			"net_pool_cache_hit":  4.0,
			"net_pool_cache_miss": 5.0,
			"net_pool_cache_gc":   1.0,
			"net_pool_cache_size": 0.0,
		}, values)

		require.NoError(t, c2.Close(context.Background()))
	})
}

func TestMetrics_RetriesDoNotDoubleCountAndGCShutdownEscalationNotGC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cols := NewPrometheusCollectors("svc", "sub", nil)
		assert.Equal(t, 0.0, gaugeVal(cols.Size))
		var loads atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		gcEntered := make(chan struct{})
		gcRelease := make(chan struct{})
		res := &testRes{
			id: "ok",
			tryCloseFn: func(time.Duration) (bool, error) {
				close(gcEntered)
				<-gcRelease
				return false, nil
			},
		}

		c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
			if loads.Add(1) == 1 {
				close(started)
				<-release
				return nil, ctx.Err()
			}
			return res, nil
		}, Options{TTL: 10 * time.Second, GCPeriod: 5 * time.Second, Metrics: &cols})

		doneGet := make(chan error, 1)
		go func() { _, e := c.Get(context.Background(), "k", struct{}{}); doneGet <- e }()
		<-started

		secDone := make(chan error, 1)
		go func() {
			_, _, sErr := c.Section(context.Background(), "k", Exclusive, nil)
			secDone <- sErr
		}()
		synctest.Wait()
		close(release)
		require.NoError(t, <-secDone)
		require.NoError(t, <-doneGet)
		assert.Equal(t, 1.0, counterVal(cols.Miss))
		assert.Equal(t, 0.0, counterVal(cols.Hit))

		// Let background GC claim "k", seal during TryClose, then veto so GC escalates to Close.
		time.Sleep(15 * time.Second)
		<-gcEntered

		closeDone := make(chan error, 1)
		go func() { closeDone <- c.Close(context.Background()) }()
		synctest.Wait()
		close(gcRelease)
		require.NoError(t, <-closeDone)
		assert.Equal(t, int32(1), res.closed.Load())
		assert.Equal(t, 0.0, counterVal(cols.GC))
	})
}

func TestMetrics_HostileCounterPanicUnregistersWaiter(t *testing.T) {
	t.Run("starter Miss counter panic revokes flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan context.Context, 1)
			release := make(chan struct{})

			miss := &hostileCounter{
				onInc: func() { panic("miss counter boom") },
			}
			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				started <- ctx
				<-release
				return nil, ctx.Err()
			}, Options{Metrics: &PrometheusCollectors{Miss: miss}})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			assert.PanicsWithValue(t, "miss counter boom", func() {
				_, _ = c.Get(context.Background(), "k", struct{}{})
			})

			workCtx := <-started
			require.ErrorIs(t, workCtx.Err(), context.Canceled)
			close(release)
			synctest.Wait()
		})
	})

	t.Run("joiner Hit counter panic decrements waiters without revoking flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan context.Context, 1)
			release := make(chan struct{})
			res := &testRes{id: "shared"}

			hit := &hostileCounter{
				onInc: func() { panic("hit counter boom") },
			}
			c := New(func(ctx context.Context, _ string, _ struct{}) (*testRes, error) {
				started <- ctx
				<-release
				return res, nil
			}, Options{Metrics: &PrometheusCollectors{Hit: hit}})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			starterDone := make(chan resOut, 1)
			go func() {
				v, err := c.Get(context.Background(), "k", struct{}{})
				starterDone <- resOut{val: v, err: err}
			}()
			workCtx := <-started

			assert.PanicsWithValue(t, "hit counter boom", func() {
				_, _ = c.Get(context.Background(), "k", struct{}{})
			})

			c.mu.Lock()
			waiters := c.locks.front("k").shared.waiters
			c.mu.Unlock()
			assert.Equal(t, 1, waiters)
			assert.NoError(t, workCtx.Err())

			close(release)
			out := <-starterDone
			require.NoError(t, out.err)
			assert.Same(t, res, out.val)
		})
	})

	t.Run("GC counter panic is recovered and ticker stays alive", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var gcCalls atomic.Int32
			gc := &hostileCounter{
				onInc: func() {
					gcCalls.Add(1)
					panic("gc counter boom")
				},
			}
			c := New[string, struct{}, *testRes](nil, Options{
				TTL:      10 * time.Second,
				GCPeriod: 5 * time.Second,
				Metrics:  &PrometheusCollectors{GC: gc},
			})
			defer func() { require.NoError(t, c.Close(context.Background())) }()

			a := &testRes{id: "a"}
			_, _, err := c.Section(context.Background(), "a", TryIfIdle, func(context.Context) (*testRes, error) {
				return a, nil
			})
			require.NoError(t, err)
			time.Sleep(15 * time.Second)
			synctest.Wait()
			assert.Equal(t, int32(1), a.tryClosed.Load())
			assert.Equal(t, int32(1), gcCalls.Load())

			b := &testRes{id: "b"}
			_, _, err = c.Section(context.Background(), "b", TryIfIdle, func(context.Context) (*testRes, error) {
				return b, nil
			})
			require.NoError(t, err)
			time.Sleep(15 * time.Second)
			synctest.Wait()
			assert.Equal(t, int32(1), b.tryClosed.Load())
			assert.Equal(t, int32(2), gcCalls.Load())
		})
	})
}
