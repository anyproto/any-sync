package ocache2

import (
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// PrometheusCollectors holds cache collectors that can be registered once and
// reused across recreated Cache instances.
type PrometheusCollectors struct {
	Hit  prometheus.Counter
	Miss prometheus.Counter
	GC   prometheus.Counter
	Size prometheus.GaugeFunc
}

// MustRegister registers all non-nil collectors with reg. A nil or typed-nil
// reg is a no-op.
func (c PrometheusCollectors) MustRegister(reg prometheus.Registerer) {
	if isNilValue(reg) {
		return
	}
	cs := make([]prometheus.Collector, 0, 4)
	if c.Hit != nil {
		cs = append(cs, c.Hit)
	}
	if c.Miss != nil {
		cs = append(cs, c.Miss)
	}
	if c.GC != nil {
		cs = append(cs, c.GC)
	}
	if c.Size != nil {
		cs = append(cs, c.Size)
	}
	if len(cs) > 0 {
		reg.MustRegister(cs...)
	}
}

// NewPrometheusCollectors builds unregistered Prometheus collectors for a cache.
func NewPrometheusCollectors(namespace, subsystem string, size func() int) PrometheusCollectors {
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
			if size == nil {
				return 0
			}
			return float64(size())
		}),
	}
}
