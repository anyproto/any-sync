package ocache2

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

type testRes struct {
	closeFn    func() error
	tryCloseFn func(time.Duration) (bool, error)
	id         string
	closed     atomic.Int32
	tryClosed  atomic.Int32
	lastTTL    atomic.Int64
}

func (r *testRes) Close() error {
	r.closed.Add(1)
	if r.closeFn != nil {
		return r.closeFn()
	}
	return nil
}

func (r *testRes) TryClose(ttl time.Duration) (bool, error) {
	r.tryClosed.Add(1)
	r.lastTTL.Store(int64(ttl))
	if r.tryCloseFn != nil {
		return r.tryCloseFn(ttl)
	}
	r.closed.Add(1)
	return true, nil
}

type closeOnlyRes struct {
	closed atomic.Int32
}

func (r *closeOnlyRes) Close() error {
	r.closed.Add(1)
	return nil
}

type plainRes struct {
	id string
}

type nonCompVal []byte

func (nonCompVal) Close() error { return nil }

type customDoneCtx struct {
	done chan struct{}
	err  error
	mu   sync.Mutex
}

func (c *customDoneCtx) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *customDoneCtx) Done() <-chan struct{} { return c.done }

func (c *customDoneCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *customDoneCtx) Value(any) any { return nil }

type hostilePanicVal struct {
	onString func() string
}

func (h hostilePanicVal) String() string {
	return h.onString()
}

type hostileCounter struct {
	prometheus.Counter
	onInc func()
}

func (h *hostileCounter) Inc() {
	if h.onInc != nil {
		h.onInc()
	}
}

func (h *hostileCounter) Add(float64) {
	if h.onInc != nil {
		h.onInc()
	}
}

func (h *hostileCounter) Desc() *prometheus.Desc { return nil }

func (h *hostileCounter) Write(*dto.Metric) error { return nil }

func (h *hostileCounter) Describe(chan<- *prometheus.Desc) {}

func (h *hostileCounter) Collect(chan<- prometheus.Metric) {}

type resOut struct {
	val *testRes
	err error
}

type secOut struct {
	val *testRes
	err error
	ran bool
}

type tryOut struct {
	err     error
	removed bool
}

func newCustomDoneCtx() (*customDoneCtx, func(error)) {
	c := &customDoneCtx{done: make(chan struct{})}
	var once sync.Once
	return c, func(err error) {
		once.Do(func() {
			if err == nil {
				err = context.Canceled
			}
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()
			close(c.done)
		})
	}
}

func counterVal(c prometheus.Counter) float64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil || m.Counter == nil {
		return 0
	}
	return m.Counter.GetValue()
}

func gaugeVal(g prometheus.GaugeFunc) float64 {
	var m dto.Metric
	if err := g.Write(&m); err != nil || m.Gauge == nil {
		return 0
	}
	return m.Gauge.GetValue()
}
