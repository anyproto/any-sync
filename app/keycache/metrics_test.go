package keycache

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithPrometheus_RegistersAndCounts(t *testing.T) {
	reg := prometheus.NewRegistry()
	now := time.Now()
	c := New(func(ctx context.Context, key string) (*probeObj, error) {
		return newProbe(key), nil
	},
		WithTTL(time.Minute),
		WithGCPeriod(0),
		WithNow(func() time.Time { return now }),
		WithPrometheus(reg, "some.name", "some.system"),
	)
	defer func() { require.NoError(t, c.Close(context.Background())) }()

	_, err := c.Get(context.Background(), "a")
	require.NoError(t, err)
	_, err = c.Get(context.Background(), "a")
	require.NoError(t, err)

	now = now.Add(2 * time.Minute)
	assert.Equal(t, 1, c.EvictExpired())

	families, err := reg.Gather()
	require.NoError(t, err)
	values := map[string]float64{}
	for _, mf := range families {
		m := mf.GetMetric()[0]
		if m.GetGauge() != nil {
			values[mf.GetName()] = m.GetGauge().GetValue()
		} else {
			values[mf.GetName()] = m.GetCounter().GetValue()
		}
	}
	assert.Equal(t, map[string]float64{
		"some_name_some_system_hit":  1,
		"some_name_some_system_miss": 1,
		"some_name_some_system_gc":   1,
		"some_name_some_system_size": 0,
	}, values)

	// Duplicate registration panics; reusable collectors do not.
	require.Panics(t, func() {
		New(func(context.Context, string) (*probeObj, error) { return newProbe(""), nil },
			WithPrometheus(reg, "some.name", "some.system"))
	})
	pc := NewPrometheusCollectors("reuse.ns", "", func() int { return 0 })
	pc.MustRegister(reg)
	require.NotPanics(t, func() {
		c1 := New[string, *probeObj](nil, pc.Option())
		c2 := New[string, *probeObj](nil, pc.Option())
		require.NoError(t, c1.Close(context.Background()))
		require.NoError(t, c2.Close(context.Background()))
	})
	// Nil registry is a safe no-op.
	require.NotPanics(t, func() {
		c3 := New[string, *probeObj](nil, WithPrometheus(nil, "a", "b"))
		require.NoError(t, c3.Close(context.Background()))
	})

	// Nil PrometheusCollectors receiver and nil sizeFn are safe.
	require.NotPanics(t, func() {
		var nilPC *PrometheusCollectors
		nilPC.MustRegister(reg)
		nilPC.OnHit()
		nilPC.OnMiss()
		nilPC.OnGC(1)
		assert.Nil(t, nilPC.Option())

		pcNilSize := NewPrometheusCollectors("nilsize", "", nil)
		reg2 := prometheus.NewRegistry()
		pcNilSize.MustRegister(reg2)
		fams, gErr := reg2.Gather()
		require.NoError(t, gErr)
		assert.NotEmpty(t, fams)
	})
}
