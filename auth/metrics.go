package auth

import (
	"errors"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/anyproto/any-sync/auth/authproto"
)

// Reasons a write has no grant, as metrics name them.
const (
	reasonMissing = "missing"
	reasonInvalid = "invalid"
	reasonExpired = "expired"
	reasonNoGrant = "no_grant"
)

// metrics counts what the service decides. It holds no account and no object ids.
// A nil metrics counts nothing.
type metrics struct {
	denied   *prometheus.CounterVec
	verified *prometheus.CounterVec
}

// newMetrics registers the metrics. accounts reports the size of the grant cache.
func newMetrics(registry *prometheus.Registry, accounts func() float64) (m *metrics, err error) {
	m = &metrics{
		denied: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "auth",
			Name:      "write_denied_total",
			Help:      "Writes without a grant, by operation and reason; with enforced=false they went through",
		}, []string{"op", "reason", "enforced"}),
		verified: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "auth",
			Name:      "receipt_verified_total",
			Help:      "Receipts checked, by result",
		}, []string{"result"}),
	}
	cached := prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: "auth",
		Name:      "accounts",
		Help:      "Accounts with cached grants",
	}, accounts)
	for _, c := range []prometheus.Collector{m.denied, m.verified, cached} {
		if err = registry.Register(c); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *metrics) countDenied(op string, status authproto.TokenStatus, enforced bool) {
	if m == nil {
		return
	}
	m.denied.WithLabelValues(op, denyReason(status), strconv.FormatBool(enforced)).Inc()
}

func (m *metrics) countVerified(err error) {
	if m == nil {
		return
	}
	m.verified.WithLabelValues(verifyResult(err)).Inc()
}

func denyReason(status authproto.TokenStatus) string {
	switch status {
	case authproto.TokenStatus_TokenMissing:
		return reasonMissing
	case authproto.TokenStatus_TokenInvalid:
		return reasonInvalid
	case authproto.TokenStatus_TokenExpired:
		return reasonExpired
	}
	return reasonNoGrant
}

func verifyResult(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrReceiptSignature):
		return "signature"
	case errors.Is(err, ErrReceiptNetwork):
		return "network"
	case errors.Is(err, ErrReceiptVersion):
		return "version"
	case errors.Is(err, ErrReceiptPeriod):
		return "period"
	}
	return "malformed"
}
