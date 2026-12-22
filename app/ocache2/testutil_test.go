package ocache2

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap/zapcore"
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
	err   error
	onErr func()
	done  chan struct{}
	mu    sync.Mutex
}

func (c *customDoneCtx) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *customDoneCtx) Done() <-chan struct{} { return c.done }

func (c *customDoneCtx) Err() error {
	c.mu.Lock()
	err := c.err
	hook := c.onErr
	c.mu.Unlock()
	if err != nil && hook != nil {
		hook()
	}
	return err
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

type statefulStringer struct {
	n *int
}

func (s statefulStringer) String() string {
	*s.n++
	return "stateful"
}

type closeOnlyErrRes struct {
	err error
}

func (r *closeOnlyErrRes) Close() error { return r.err }

type nilPanicTryRes struct {
	consumed atomic.Bool
	closed   atomic.Int32
}

func (r *nilPanicTryRes) TryClose(time.Duration) (bool, error) {
	r.consumed.Store(true)
	panic(nil)
}

func (r *nilPanicTryRes) Close() error {
	r.closed.Add(1)
	return nil
}

type panickyValueCtx struct {
	context.Context
	armed atomic.Bool
}

func (p *panickyValueCtx) Done() <-chan struct{} { return p.Context.Done() }

func (p *panickyValueCtx) Value(k any) any {
	if p.armed.Load() {
		panic("custom ctx Value boom")
	}
	return p.Context.Value(k)
}

type nestedPanicStringer struct{}

func (nestedPanicStringer) String() string {
	panic(hostilePanicVal{onString: func() string { panic("nested stringer boom") }})
}

type callbackErr struct {
	onIs     func(error) bool
	onError  func() string
	onUnwrap func() []error
}

func (e *callbackErr) Error() string {
	if e.onError != nil {
		return e.onError()
	}
	return "callback error"
}

func (e *callbackErr) Is(target error) bool {
	if e.onIs != nil {
		return e.onIs(target)
	}
	return false
}

func (e *callbackErr) Unwrap() []error {
	if e.onUnwrap != nil {
		return e.onUnwrap()
	}
	return nil
}

type customTypedErr struct {
	code int
}

func (e *customTypedErr) Error() string { return fmt.Sprintf("code-%d", e.code) }

type hookZapCore struct {
	onWrite func(zapcore.Entry, []zapcore.Field) error
}

func (h *hookZapCore) Enabled(zapcore.Level) bool { return true }

func (h *hookZapCore) With([]zapcore.Field) zapcore.Core { return h }

func (h *hookZapCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return ce.AddCore(ent, h)
}

func (h *hookZapCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	if h.onWrite != nil {
		return h.onWrite(ent, fields)
	}
	return nil
}

func (h *hookZapCore) Sync() error { return nil }

type customStringKey string

type syncBuffer struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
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
	if err := c.Write(&m); err != nil {
		panic(err)
	}
	if m.Counter == nil {
		panic("nil counter metric")
	}
	return m.Counter.GetValue()
}

func gaugeVal(g prometheus.GaugeFunc) float64 {
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		panic(err)
	}
	if m.Gauge == nil {
		panic("nil gauge metric")
	}
	return m.Gauge.GetValue()
}
