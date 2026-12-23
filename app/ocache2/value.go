package ocache2

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"
)

// TryCloser is an optional interface implemented by cached values that can
// veto idle or try-based eviction. Returning closed=true consumes the value
// even when err != nil; returning closed=false leaves the value usable even
// when err != nil. Forced disposal invokes only io.Closer (Close() error).
// Value TryClose and Close methods must not wait on their own key, and calling
// runtime.Goexit inside them is unsupported.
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

func (e *panicError) GoString() string {
	return e.Error()
}

// cleanupErr wraps a value's cleanup error in the shutdown aggregate so it
// never matches ErrIncomplete while delegating other errors.Is and errors.As queries.
type cleanupErr struct {
	err error
}

func (e *cleanupErr) Error() string {
	return e.err.Error()
}

func (e *cleanupErr) Is(target error) bool {
	return target != ErrIncomplete && errors.Is(e.err, target)
}

func (e *cleanupErr) As(target any) bool {
	return errors.As(e.err, target)
}

type tryCloseResult struct {
	err      error
	closed   bool
	panicked bool
}

func newPanicError(sentinel error, value any) *panicError {
	return &panicError{sentinel: sentinel, value: value}
}

func formatPanicValue(v any) (out string) {
	defer func() {
		if recover() != nil {
			out = "<panic formatting panic value>"
		}
	}()
	return fmt.Sprint(v)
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
