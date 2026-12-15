package auth

import (
	"context"
	"errors"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/net/peer"
)

// Reasons a write has no grant, as metrics name them.
const (
	reasonMissing = "missing"
	reasonInvalid = "invalid"
	reasonExpired = "expired"
	reasonNoGrant = "no_grant"
)

// Statuses of a checked write that are no reason, as metrics name them.
const (
	statusValid      = "valid"
	statusOldVersion = "old_version"
)

// headersProtoVersion is the first proto version with handshake headers: an older client
// cannot present a receipt.
const headersProtoVersion = 14

// metrics counts what the service decides. It holds no account and no object ids.
// A nil metrics counts nothing.
type metrics struct {
	checked  *prometheus.CounterVec
	denied   *prometheus.CounterVec
	verified *prometheus.CounterVec
}

// newMetrics registers the metrics. accounts reports the size of the grant cache.
func newMetrics(registry *prometheus.Registry, accounts func() float64) (m *metrics, err error) {
	m = &metrics{
		checked: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "auth",
			Name:      "write_checked_total",
			Help:      "Writes of clients, by operation and status: valid, old_version for a client too old to present a receipt, or the reason the write has no grant",
		}, []string{"op", "status"}),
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
	for _, c := range []prometheus.Collector{m.checked, m.denied, m.verified, cached} {
		if err = registry.Register(c); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// countChecked counts a write of a client. A connection too old to present a receipt
// counts as such, whatever the other connections of its account allow. A peer that is
// exempt is no client.
func (m *metrics) countChecked(ctx context.Context, op string, st State) {
	if m == nil || st.Status == authproto.TokenStatus_PeerExempt {
		return
	}
	m.checked.WithLabelValues(op, checkStatus(ctx, st)).Inc()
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

func checkStatus(ctx context.Context, st State) string {
	if version, err := peer.CtxProtoVersion(ctx); err == nil && version < headersProtoVersion {
		return statusOldVersion
	}
	if st.Allowed {
		return statusValid
	}
	return denyReason(st.Status)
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
