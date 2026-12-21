package keycache

import (
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// PrometheusCollectors holds cache Prometheus metrics that can be registered once
// and reused across recreated Cache instances.
type PrometheusCollectors struct {
	Hit  prometheus.Counter
	Miss prometheus.Counter
	GC   prometheus.Counter
	Size prometheus.GaugeFunc
}

// MustRegister registers all non-nil collectors with reg when p and reg are non-nil.
func (p *PrometheusCollectors) MustRegister(reg prometheus.Registerer) {
	if p == nil || reg == nil {
		return
	}
	if p.Hit != nil {
		reg.MustRegister(p.Hit)
	}
	if p.Miss != nil {
		reg.MustRegister(p.Miss)
	}
	if p.GC != nil {
		reg.MustRegister(p.GC)
	}
	if p.Size != nil {
		reg.MustRegister(p.Size)
	}
}

// OnHit increments the hit counter.
func (p *PrometheusCollectors) OnHit() {
	if p != nil && p.Hit != nil {
		p.Hit.Inc()
	}
}

// OnMiss increments the miss counter.
func (p *PrometheusCollectors) OnMiss() {
	if p != nil && p.Miss != nil {
		p.Miss.Inc()
	}
}

// OnGC adds evicted to the GC counter when positive.
func (p *PrometheusCollectors) OnGC(evicted int) {
	if p != nil && p.GC != nil && evicted > 0 {
		p.GC.Add(float64(evicted))
	}
}

// Option returns a Cache Option that records events on p.
func (p *PrometheusCollectors) Option() Option {
	if p == nil {
		return nil
	}
	return WithObserver(p)
}

// NewPrometheusCollectors constructs cache Prometheus collectors for namespace and subsystem.
func NewPrometheusCollectors(namespace, subsystem string, sizeFn func() int) *PrometheusCollectors {
	ns := strings.ReplaceAll(namespace, ".", "_")
	sub := strings.ReplaceAll(subsystem, ".", "_")
	if sub == "" {
		sub = "cache"
	}
	return &PrometheusCollectors{
		Hit: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: ns,
			Subsystem: sub,
			Name:      "hit",
		}),
		Miss: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: ns,
			Subsystem: sub,
			Name:      "miss",
		}),
		GC: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: ns,
			Subsystem: sub,
			Name:      "gc",
		}),
		Size: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: ns,
			Subsystem: sub,
			Name:      "size",
		}, func() float64 {
			if sizeFn == nil {
				return 0
			}
			return float64(sizeFn())
		}),
	}
}

// WithPrometheus registers Prometheus collectors for a Cache with reg.
// It is a no-op when reg is nil.
func WithPrometheus(reg prometheus.Registerer, namespace, subsystem string) Option {
	if reg == nil {
		return nil
	}
	return func(cfg *config) {
		cfg.promReg = reg
		cfg.promNS = namespace
		cfg.promSub = subsystem
	}
}
