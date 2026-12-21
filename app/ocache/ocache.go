package ocache

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/anyproto/any-sync/app/keycache"
	"github.com/anyproto/any-sync/app/logger"
)

var (
	// ErrClosed reports an operation on a closed cache.
	ErrClosed = keycache.ErrClosed
	// ErrExists reports an existing entry on Add or DoLockedIfNotExists.
	ErrExists = keycache.ErrExists
	// ErrNotExists reports a missing key on Pick, Remove, RemoveSame, or TryRemove.
	ErrNotExists = keycache.ErrNotExists
	// ErrNilValue reports a nil or typed-nil Object passed to Add or returned from LoadFunc.
	ErrNilValue = errors.New("nil value")
	// ErrLoadPanic is returned to concurrent waiters when LoadFunc panics.
	ErrLoadPanic = keycache.ErrLoadPanic
)

const (
	defaultTTL     = time.Minute
	defaultGC      = 20 * time.Second
	closeTimeout   = 10 * time.Second
	maxLoadRetries = 3
)

var log = logger.NewNamed("ocache")

// LoadFunc loads an Object by id.
type LoadFunc func(ctx context.Context, id string) (value Object, err error)

// Option configures a legacy ocache instance.
type Option func(*oCache)

// WithLogger sets the logger used by the cache.
var WithLogger = func(l *zap.SugaredLogger) Option {
	return func(cache *oCache) {
		if l != nil {
			cache.log = l
		}
	}
}

// WithTTL sets the idle time-to-live for cached objects. Zero disables TTL eviction.
var WithTTL = func(ttl time.Duration) Option {
	return func(cache *oCache) {
		cache.ttl = ttl
	}
}

// WithGCPeriod sets the background GC interval. Zero disables the background ticker.
var WithGCPeriod = func(gcPeriod time.Duration) Option {
	return func(cache *oCache) {
		cache.gc = gcPeriod
	}
}

// WithCloseTimeout bounds Close waits on busy entries and in-flight loads (default 10s).
// Non-positive values are ignored.
var WithCloseTimeout = func(d time.Duration) Option {
	return func(cache *oCache) {
		if d > 0 {
			cache.closeTimeout = d
		}
	}
}

// Object is a cached resource that supports forced Close and optional idle TryClose.
type Object interface {
	Close() (err error)
	TryClose(objectTTL time.Duration) (res bool, err error)
}

// PeekState is Peek's verdict about an id.
type PeekState int

const (
	// PeekMiss reports that no entry exists for id or the cache is closed.
	PeekMiss PeekState = iota
	// PeekBusy reports that id is currently loading, draining, closing, or held.
	PeekBusy
	// PeekHit reports an active cached value.
	PeekHit
)

// OCache is the legacy string-keyed object cache interface backed by app/keycache.
type OCache interface {
	DoLockedIfNotExists(id string, action func() error) error
	Get(ctx context.Context, id string) (value Object, err error)
	Pick(ctx context.Context, id string) (value Object, err error)
	Add(id string, value Object) (err error)
	Remove(ctx context.Context, id string) (ok bool, err error)
	RemoveSame(ctx context.Context, id string, value Object) (ok bool, err error)
	TryRemove(id string) (ok bool, err error)
	ForEach(f func(v Object) (isContinue bool))
	GC()
	Len() int
	Close() (err error)
}

// Peeker provides non-blocking reads and closing-barrier waits on top of OCache.
type Peeker interface {
	Peek(id string, touch bool) (value Object, state PeekState)
	WaitClosing(ctx context.Context, id string) error
}

const (
	reqStateInit      int32 = 0
	reqStateStarted   int32 = 1
	reqStateAbandoned int32 = 2
)

type legacyLoadReq struct {
	ctx   context.Context
	state atomic.Int32
}

type starterAbortError struct {
	err error
}

func (e *starterAbortError) Error() string {
	return e.err.Error()
}

func (e *starterAbortError) Unwrap() error {
	return e.err
}

type oCache struct {
	kc           *keycache.Cache[string, Object, *legacyLoadReq]
	loadFunc     LoadFunc
	timeNow      func() time.Time
	log          *zap.SugaredLogger
	metrics      *metrics
	promReg      prometheus.Registerer
	promColl     PrometheusCollectors
	ttl          time.Duration
	gc           time.Duration
	closeTimeout time.Duration
	closed       atomic.Bool
}

func (c *oCache) runLegacyLoad(cacheCtx context.Context, id string, req *legacyLoadReq) (val Object, err error) {
	starterCtx := context.Background()
	if req != nil {
		if !req.state.CompareAndSwap(reqStateInit, reqStateStarted) {
			abortErr := context.Canceled
			if req.ctx != nil && req.ctx.Err() != nil {
				abortErr = req.ctx.Err()
			}
			return nil, &starterAbortError{err: abortErr}
		}
		if req.ctx != nil {
			starterCtx = req.ctx
		}
	}
	mergedCtx, cancel := context.WithCancel(starterCtx)
	defer cancel()
	stop := context.AfterFunc(cacheCtx, cancel)
	defer stop()
	if cacheCtx.Err() != nil {
		cancel()
	}

	val, err = c.loadFunc(mergedCtx, id)
	abortedByStarter := starterCtx.Err() != nil && cacheCtx.Err() == nil
	if err == nil && isNilObject(val) {
		return nil, fmt.Errorf("loaded %w, id: %s", ErrNilValue, id)
	}
	if err != nil && abortedByStarter {
		return nil, &starterAbortError{err: err}
	}
	return val, err
}

func (c *oCache) Get(ctx context.Context, id string) (value Object, err error) {
	if v, st := c.kc.Peek(id, true); st == keycache.PeekHit {
		if c.metrics != nil {
			c.metrics.OnHit()
		}
		return v, nil
	}
	if ctx.Err() != nil {
		return c.getWithCanceledCtx(ctx, id)
	}
	for retries := 0; ; retries++ {
		if retries > 0 {
			if cErr := ctx.Err(); cErr != nil {
				return nil, cErr
			}
		}
		req := &legacyLoadReq{ctx: ctx}
		waitCtx, cancelWait := context.WithCancel(context.Background())
		stop := context.AfterFunc(ctx, func() {
			if req.state.CompareAndSwap(reqStateInit, reqStateAbandoned) {
				cancelWait()
			}
		})
		val, gErr := c.kc.GetWith(waitCtx, id, req)
		stop()
		abandoned := req.state.Load() == reqStateAbandoned
		cancelWait()
		if gErr == nil {
			return val, nil
		}
		var lpe *keycache.LoadPanicError
		if errors.As(gErr, &lpe) {
			if req.state.Load() == reqStateStarted {
				panic(lpe.Value)
			}
			return nil, ErrLoadPanic
		}
		var sae *starterAbortError
		if errors.As(gErr, &sae) {
			if ctx.Err() == nil && retries < maxLoadRetries {
				continue
			}
			return nil, sae.err
		}
		if abandoned && errors.Is(gErr, context.Canceled) && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, gErr
	}
}

func (c *oCache) getWithCanceledCtx(ctx context.Context, id string) (value Object, err error) {
	if v, st := c.kc.Peek(id, true); st == keycache.PeekHit {
		if c.metrics != nil {
			c.metrics.OnHit()
		}
		return v, nil
	} else if st == keycache.PeekBusy {
		return nil, ctx.Err()
	}

	var (
		loaded  Object
		loadErr error
		ran     bool
	)
	secErr := c.kc.Section(context.Background(), id, keycache.ModeTryIfIdle, func(secCtx context.Context) error {
		ran = true
		if c.loadFunc == nil {
			loadErr = ErrNotExists
			return nil
		}
		if c.metrics != nil {
			c.metrics.OnMiss()
		}
		mergedCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(secCtx, cancel)
		defer stop()
		if secCtx.Err() != nil {
			cancel()
		}
		val, err := c.loadFunc(mergedCtx, id)
		if err == nil && isNilObject(val) {
			loadErr = fmt.Errorf("loaded %w, id: %s", ErrNilValue, id)
			return nil
		}
		loaded = val
		loadErr = err
		return nil
	})
	if !ran {
		if errors.Is(secErr, ErrExists) {
			if v, st := c.kc.Peek(id, true); st == keycache.PeekHit {
				if c.metrics != nil {
					c.metrics.OnHit()
				}
				return v, nil
			}
			return nil, ctx.Err()
		}
		return nil, secErr
	}
	if loadErr != nil {
		return nil, loadErr
	}
	if err := c.kc.PutIfAbsent(id, loaded); err != nil {
		_ = loaded.Close()
		if errors.Is(err, ErrExists) {
			if v, st := c.kc.Peek(id, true); st == keycache.PeekHit {
				return v, nil
			}
			return nil, ctx.Err()
		}
		return nil, err
	}
	return loaded, nil
}

func (c *oCache) Pick(ctx context.Context, id string) (value Object, err error) {
	val, err := c.kc.PickUnpinned(ctx, id)
	if err != nil {
		var lpe *keycache.LoadPanicError
		if errors.As(err, &lpe) {
			return nil, ErrLoadPanic
		}
		var sae *starterAbortError
		if errors.As(err, &sae) {
			return nil, sae.err
		}
		return nil, err
	}
	return val, nil
}

func (c *oCache) Peek(id string, touch bool) (value Object, state PeekState) {
	v, st := c.kc.Peek(id, touch)
	return v, PeekState(st)
}

func (c *oCache) WaitClosing(ctx context.Context, id string) error {
	return c.kc.WaitClosing(ctx, id)
}

func (c *oCache) Add(id string, value Object) error {
	if isNilObject(value) {
		return ErrNilValue
	}
	return c.kc.PutIfAbsent(id, value)
}

func (c *oCache) Remove(ctx context.Context, id string) (bool, error) {
	return c.kc.Evict(ctx, id)
}

func (c *oCache) RemoveSame(ctx context.Context, id string, value Object) (bool, error) {
	return c.kc.EvictIf(ctx, id, func(cur Object) bool {
		return sameObject(cur, value)
	})
}

func (c *oCache) TryRemove(id string) (bool, error) {
	return c.kc.TryEvict(id)
}

func (c *oCache) DoLockedIfNotExists(id string, action func() error) error {
	return c.kc.Section(context.Background(), id, keycache.ModeTryIfIdle, func(context.Context) error {
		return action()
	})
}

func (c *oCache) ForEach(f func(v Object) (isContinue bool)) {
	if f == nil {
		return
	}
	c.kc.ForEach(func(_ string, v Object) bool {
		return f(v)
	})
}

func (c *oCache) GC() {
	if c.closed.Load() {
		return
	}
	evicted := c.kc.EvictIdle(c.ttl)
	if !c.closed.Load() {
		c.log.Infof("GC: removed %d; cache size: %d", evicted, c.Len())
	}
}

func (c *oCache) Len() int {
	if c.kc == nil {
		return 0
	}
	return c.kc.Len()
}

func (c *oCache) Close() error {
	c.closed.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), c.closeTimeout)
	defer cancel()
	return c.kc.Close(ctx)
}

// New creates a legacy OCache backed by app/keycache.
func New(loadFunc LoadFunc, opts ...Option) OCache {
	c := &oCache{
		loadFunc:     loadFunc,
		timeNow:      time.Now,
		ttl:          defaultTTL,
		gc:           defaultGC,
		log:          log.Sugar(),
		closeTimeout: closeTimeout,
	}
	for _, o := range opts {
		if o != nil {
			o(c)
		}
	}
	kcOpts := []keycache.Option{
		keycache.WithTTL(c.ttl),
		keycache.WithGCPeriod(c.gc),
		keycache.WithLogger(c.log),
		keycache.WithNow(func() time.Time { return c.timeNow() }),
	}
	if c.metrics != nil {
		kcOpts = append(kcOpts, keycache.WithObserver(c.metrics))
	}
	var loader func(ctx context.Context, id string, req *legacyLoadReq) (Object, error)
	if loadFunc != nil {
		loader = c.runLegacyLoad
	}
	c.kc = keycache.NewWithArg(loader, kcOpts...)
	if c.promReg != nil {
		registered := false
		defer func() {
			if !registered {
				_ = c.Close()
			}
		}()
		c.promColl.MustRegister(c.promReg)
		registered = true
	}
	return c
}

// isNilObject reports whether value is nil or a typed-nil interface value.
func isNilObject(value Object) bool {
	if value == nil {
		return true
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	}
	return false
}

// sameObject reports whether stored and given are the exact same comparable instance.
func sameObject(stored, given Object) bool {
	if stored == nil || given == nil {
		return false
	}
	sv, gv := reflect.ValueOf(stored), reflect.ValueOf(given)
	if sv.Type() != gv.Type() || !sv.Comparable() || !gv.Comparable() {
		return false
	}
	return stored == given
}
