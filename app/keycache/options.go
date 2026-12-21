// Package keycache provides a generic, single-mutex, key-indexed resource cache
// with cache-owned loads, lease pinning, and per-key exclusive sections.
package keycache

import (
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/anyproto/any-sync/app/logger"
)

var (
	// ErrClosed reports an operation on a closed cache.
	ErrClosed = errors.New("keycache: closed")
	// ErrExists reports an existing entry blocking PutIfAbsent or a conditional Section.
	ErrExists = errors.New("keycache: exists")
	// ErrNotExists reports a missing key on Pick, PickUnpinned, Evict, EvictIf,
	// TryEvict, nil Lease.Evict, or nil-loader Acquire/Get.
	ErrNotExists = errors.New("keycache: not exists")
	// ErrLoadPanic wraps a panic recovered from a load function.
	ErrLoadPanic = errors.New("keycache: load panicked")
)

var defaultLog = logger.NewNamed("keycache")

const defaultGCPeriod = 20 * time.Second

// LoadPanicError holds the recovered panic value and stack trace from a load function.
type LoadPanicError struct {
	Value any
	Stack []byte
}

// Error returns a formatted description of the recovered load panic.
func (e *LoadPanicError) Error() string {
	return fmt.Sprintf("%s: %v", ErrLoadPanic, e.Value)
}

// Unwrap returns ErrLoadPanic so errors.Is(err, ErrLoadPanic) matches.
func (e *LoadPanicError) Unwrap() error {
	return ErrLoadPanic
}

// TryCloser is an optional interface implemented by cached values that decide
// whether an idle TTL sweep or TryEvict may close them.
type TryCloser interface {
	TryClose(ttl time.Duration) (closed bool, err error)
}

// PeekState reports the non-blocking state of a key in the cache.
type PeekState uint8

const (
	// PeekMiss reports that the key has no entry or the cache is closed.
	PeekMiss PeekState = iota
	// PeekBusy reports that the key is loading, draining, closing, or held by a section.
	PeekBusy
	// PeekHit reports that the key has an active cached value.
	PeekHit
)

// SectionOnActive controls how Section handles an already active value.
type SectionOnActive uint8

const (
	// SectionCloseActive drains leases and closes an active value before running fn.
	SectionCloseActive SectionOnActive = iota
	// SectionAbortIfActive returns ErrExists without modifying an active value.
	SectionAbortIfActive
)

// SectionOnLoading controls how Section handles an in-flight load.
type SectionOnLoading uint8

const (
	// SectionCancelLoad cancels an in-flight load and waits for it to finish.
	SectionCancelLoad SectionOnLoading = iota
	// SectionAbortIfLoading returns ErrExists immediately without cancelling the load.
	SectionAbortIfLoading
)

// SectionOnBusy controls how Section handles a draining, closing, or held entry.
type SectionOnBusy uint8

const (
	// SectionWait waits for the in-flight close or section to finish.
	SectionWait SectionOnBusy = iota
	// SectionFail returns ErrExists immediately without waiting.
	SectionFail
)

// SectionMode configures how Section reacts to each non-absent slot state.
type SectionMode struct {
	OnActive  SectionOnActive
	OnLoading SectionOnLoading
	OnBusy    SectionOnBusy
}

var (
	// ModeExclusive cancels any load, drains and closes any active value, and waits on busy slots.
	ModeExclusive = SectionMode{
		OnActive:  SectionCloseActive,
		OnLoading: SectionCancelLoad,
		OnBusy:    SectionWait,
	}
	// ModeIfAbsent cancels any load, waits on busy slots, and returns ErrExists if active.
	ModeIfAbsent = SectionMode{
		OnActive:  SectionAbortIfActive,
		OnLoading: SectionCancelLoad,
		OnBusy:    SectionWait,
	}
	// ModeIfIdle waits on closing or held slots, and returns ErrExists for active or loading slots without cancelling.
	ModeIfIdle = SectionMode{
		OnActive:  SectionAbortIfActive,
		OnLoading: SectionAbortIfLoading,
		OnBusy:    SectionWait,
	}
	// ModeTryIfIdle never blocks; it enters only when the key is absent and returns ErrExists otherwise.
	ModeTryIfIdle = SectionMode{
		OnActive:  SectionAbortIfActive,
		OnLoading: SectionAbortIfLoading,
		OnBusy:    SectionFail,
	}
)

// Observer receives cache hit, miss, and GC eviction notifications.
type Observer interface {
	OnHit()
	OnMiss()
	OnGC(evicted int)
}

type config struct {
	log      *zap.SugaredLogger
	observer Observer
	promReg  prometheus.Registerer
	now      func() time.Time
	promNS   string
	promSub  string
	ttl      time.Duration
	gcPeriod time.Duration
	gcSet    bool
}

// Option configures a Cache at construction time.
type Option func(*config)

// WithTTL sets the idle time-to-live for cached values. Zero or negative disables TTL eviction.
func WithTTL(ttl time.Duration) Option {
	return func(cfg *config) {
		if ttl < 0 {
			ttl = 0
		}
		cfg.ttl = ttl
	}
}

// WithGCPeriod sets how often background TTL eviction runs. Zero or negative disables the background ticker.
func WithGCPeriod(period time.Duration) Option {
	return func(cfg *config) {
		if period < 0 {
			period = 0
		}
		cfg.gcPeriod = period
		cfg.gcSet = true
	}
}

// WithLogger sets the logger used for background close and load-panic diagnostics.
func WithLogger(l *zap.SugaredLogger) Option {
	return func(cfg *config) {
		if l != nil {
			cfg.log = l
		}
	}
}

// WithObserver attaches a metrics observer to the cache.
func WithObserver(obs Observer) Option {
	return func(cfg *config) {
		cfg.observer = obs
		cfg.promReg = nil
	}
}

// WithNow overrides the clock function used for TTL tracking.
func WithNow(now func() time.Time) Option {
	return func(cfg *config) {
		if now != nil {
			cfg.now = now
		}
	}
}
