package ocache2

import (
	"fmt"
	"io"
	"reflect"
	"time"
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
}

func (e *panicError) Error() string {
	if e.value == nil {
		return e.sentinel.Error()
	}
	return fmt.Sprintf("%s: %s", e.sentinel.Error(), formatPanicValue(e.value))
}

func (e *panicError) Unwrap() error {
	return e.sentinel
}

type tryCloseResult struct {
	err      error
	closed   bool
	panicked bool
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
	defer func() {
		if r := recover(); r != nil {
			err = &panicError{sentinel: ErrCallbackPanic, value: r}
		}
	}()
	return closer.Close()
}

func callTryClose(tc TryCloser, ttl time.Duration) (res tryCloseResult) {
	defer func() {
		if r := recover(); r != nil {
			res = tryCloseResult{
				err:      &panicError{sentinel: ErrCallbackPanic, value: r},
				closed:   true,
				panicked: true,
			}
		}
	}()
	closed, err := tc.TryClose(ttl)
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
