package ocache

import (
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// PrometheusCollectors holds cache collectors that can be registered once and reused
// across recreated OCache instances.
type PrometheusCollectors struct {
	Hit, Miss, GC prometheus.Counter
	Size          prometheus.GaugeFunc
}

// MustRegister registers all collectors with reg.
func (c PrometheusCollectors) MustRegister(reg prometheus.Registerer) {
	reg.MustRegister(c.Hit, c.Miss, c.GC, c.Size)
}

// Option returns an Option wiring these collectors to an OCache without registering them.
func (c PrometheusCollectors) Option() Option {
	return WithPrometheusMetrics(c.Hit, c.Miss, c.GC, c.Size)
}

type metrics struct {
	hit  prometheus.Counter
	miss prometheus.Counter
	gc   prometheus.Counter
	size prometheus.GaugeFunc
}

func (m *metrics) OnHit() {
	if m.hit != nil {
		m.hit.Inc()
	}
}

func (m *metrics) OnMiss() {
	if m.miss != nil {
		m.miss.Inc()
	}
}

func (m *metrics) OnGC(evicted int) {
	if m.gc != nil && evicted > 0 {
		m.gc.Add(float64(evicted))
	}
}

// NewPrometheusCollectors builds unregistered Prometheus collectors for a cache.
func NewPrometheusCollectors(namespace, subsystem string, sizeFn func() int) PrometheusCollectors {
	if subsystem == "" {
		subsystem = "cache"
	}
	namespace = strings.ReplaceAll(namespace, ".", "_")
	subsystem = strings.ReplaceAll(subsystem, ".", "_")
	return PrometheusCollectors{
		Hit: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "hit",
			Help:      "cache hit count",
		}),
		Miss: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "miss",
			Help:      "cache miss count",
		}),
		GC: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "gc",
			Help:      "garbage collected count",
		}),
		Size: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "size",
			Help:      "cache size",
		}, func() float64 {
			if sizeFn == nil {
				return 0
			}
			return float64(sizeFn())
		}),
	}
}

// WithPrometheus registers Prometheus collectors for a single OCache instance.
func WithPrometheus(reg *prometheus.Registry, namespace, subsystem string) Option {
	if reg == nil {
		return nil
	}
	return func(cache *oCache) {
		c := NewPrometheusCollectors(namespace, subsystem, cache.Len)
		cache.promReg = reg
		cache.promColl = c
		cache.metrics = &metrics{
			hit:  c.Hit,
			miss: c.Miss,
			gc:   c.GC,
			size: c.Size,
		}
	}
}

// WithPrometheusMetrics attaches pre-built Prometheus collectors to a cache.
func WithPrometheusMetrics(hit, miss, gc prometheus.Counter, size prometheus.GaugeFunc) Option {
	return func(cache *oCache) {
		cache.promReg = nil
		cache.metrics = &metrics{
			hit:  hit,
			miss: miss,
			gc:   gc,
			size: size,
		}
	}
}
