package ocache2

import (
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"
)

const (
	maxScrubDepth = 64
	maxScrubNodes = 65536
)

// TryCloser is an optional interface implemented by cached values that can
// veto idle or try-based eviction. Returning closed=true consumes the value
// even when err != nil; returning closed=false leaves the value usable even
// when err != nil. Calling runtime.Goexit inside TryClose or Close is
// unsupported.
type TryCloser interface {
	TryClose(ttl time.Duration) (closed bool, err error)
}

type panicError struct {
	value    any
	sentinel error
	msg      string
	once     sync.Once
}

func (e *panicError) Error() string {
	e.once.Do(func() {
		if e.value == nil {
			e.msg = e.sentinel.Error()
			return
		}
		e.msg = fmt.Sprintf("%s: %s", e.sentinel.Error(), formatPanicValue(e.value))
		e.value = nil
	})
	return e.msg
}

func (e *panicError) Unwrap() error {
	return e.sentinel
}

type scrubbedError struct {
	msg  string
	errs []error
}

func (e *scrubbedError) Error() string {
	return e.msg
}

func (e *scrubbedError) Unwrap() []error {
	return e.errs
}

type tryCloseResult struct {
	err      error
	closed   bool
	panicked bool
}

func newPanicError(sentinel error, value any) *panicError {
	return &panicError{sentinel: sentinel, value: value}
}

func scrubIncomplete(err error) (out error) {
	if err == nil {
		return nil
	}
	completed := false
	defer func() {
		if r := recover(); r != nil || !completed {
			out = newPanicError(ErrCallbackPanic, r)
		}
	}()
	budget := maxScrubNodes
	out, _ = scrubIncompleteNode(err, 0, &budget)
	completed = true
	return out
}

func scrubIncompleteNode(err error, depth int, budget *int) (error, bool) {
	if err == nil {
		return nil, false
	}
	if depth >= maxScrubDepth || *budget <= 0 {
		return &scrubbedError{msg: err.Error()}, true
	}
	*budget--

	direct := isDirectlyIncomplete(err)
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		child, changed := scrubIncompleteNode(u.Unwrap(), depth+1, budget)
		if !direct && !changed {
			return err, false
		}
		if child == nil {
			return &scrubbedError{msg: err.Error()}, true
		}
		return &scrubbedError{msg: err.Error(), errs: []error{child}}, true
	case interface{ Unwrap() []error }:
		children := u.Unwrap()
		var (
			kept    []error
			changed bool
		)
		for i, child := range children {
			sc, cChanged := scrubIncompleteNode(child, depth+1, budget)
			if cChanged {
				if !changed {
					changed = true
					kept = make([]error, 0, len(children))
					for _, prev := range children[:i] {
						if prev != nil {
							kept = append(kept, prev)
						}
					}
				}
				if sc != nil {
					kept = append(kept, sc)
				}
			} else if changed && sc != nil {
				kept = append(kept, sc)
			}
		}
		if !direct && !changed {
			return err, false
		}
		if !changed {
			for _, child := range children {
				if child != nil {
					kept = append(kept, child)
				}
			}
		}
		return &scrubbedError{msg: err.Error(), errs: kept}, true
	default:
		if !direct {
			return err, false
		}
		return &scrubbedError{msg: err.Error()}, true
	}
}

func isDirectlyIncomplete(err error) bool {
	if err == ErrIncomplete {
		return true
	}
	x, ok := err.(interface{ Is(error) bool })
	return ok && x.Is(ErrIncomplete)
}

func formatPanicValue(v any) (out string) {
	completed := false
	defer func() {
		if recover() != nil || !completed {
			out = "<panic formatting panic value>"
		}
	}()
	out = fmt.Sprint(v)
	completed = true
	return out
}

func closeValue[V any](v V) (err error) {
	closer, ok := any(v).(io.Closer)
	if !ok {
		return nil
	}
	completed := false
	defer func() {
		if r := recover(); r != nil || !completed {
			err = newPanicError(ErrCallbackPanic, r)
		}
	}()
	err = closer.Close()
	completed = true
	return err
}

func callTryClose(tc TryCloser, ttl time.Duration) (res tryCloseResult) {
	completed := false
	defer func() {
		if r := recover(); r != nil || !completed {
			res = tryCloseResult{
				err:      newPanicError(ErrCallbackPanic, r),
				closed:   true,
				panicked: true,
			}
		}
	}()
	closed, err := tc.TryClose(ttl)
	completed = true
	return tryCloseResult{err: err, closed: closed}
}

func isInterfaceType[V any]() bool {
	return reflect.TypeFor[V]().Kind() == reflect.Interface
}

func isNilable(k reflect.Kind) bool {
	switch k {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return true
	default:
		return false
	}
}

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return isNilable(rv.Kind()) && rv.IsZero()
}

func validateLoaded[V any](v V) error {
	if isNilValue(v) {
		return ErrNilValue
	}
	return nil
}

func classifySectionValue[V any](v V, vIsIface bool) (publish bool, err error) {
	if vIsIface {
		if any(v) == nil {
			return false, nil
		}
		rv := reflect.ValueOf(v)
		if isNilable(rv.Kind()) && rv.IsZero() {
			return false, ErrNilValue
		}
		return true, nil
	}
	if reflect.ValueOf(v).IsZero() {
		return false, nil
	}
	return true, nil
}

func samePointer[V any](a, b V) bool {
	ia, ib := any(a), any(b)
	if ia == nil || ib == nil {
		return false
	}
	ra, rb := reflect.ValueOf(ia), reflect.ValueOf(ib)
	if ra.Kind() != reflect.Pointer || rb.Kind() != reflect.Pointer {
		return false
	}
	if ra.IsNil() || rb.IsNil() {
		return false
	}
	return ra.Type() == rb.Type() && ra.UnsafePointer() == rb.UnsafePointer()
}
