package logger

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestCtxWithFields(t *testing.T) {
	t.Run("nested ctx keeps the parent fields", func(t *testing.T) {
		parent := CtxWithFields(context.Background(), zap.String("a", "1"))
		child := CtxWithFields(parent, zap.String("b", "2"))

		assert.Equal(t, []zap.Field{zap.String("a", "1"), zap.String("b", "2")}, CtxGetFields(child))
		assert.Equal(t, []zap.Field{zap.String("a", "1")}, CtxGetFields(parent))
	})
	t.Run("a field replaces the inherited one with its key", func(t *testing.T) {
		parent := CtxWithFields(context.Background(), zap.String("rootOp", "op"), zap.String("peerId", "a"))
		child := CtxWithFields(parent, zap.String("peerId", "b"))

		assert.Equal(t, []zap.Field{zap.String("rootOp", "op"), zap.String("peerId", "b")}, CtxGetFields(child))
		assert.Equal(t, []zap.Field{zap.String("rootOp", "op"), zap.String("peerId", "a")}, CtxGetFields(parent))
	})
	t.Run("fields without a key are all kept", func(t *testing.T) {
		first, second := zap.Inline(zapcore.ObjectMarshalerFunc(nil)), zap.Inline(zapcore.ObjectMarshalerFunc(nil))
		ctx := CtxWithFields(CtxWithFields(context.Background(), first), second)

		assert.Len(t, CtxGetFields(ctx), 2)
	})
	t.Run("the ctx does not keep the caller's slice", func(t *testing.T) {
		fields := []zap.Field{zap.String("a", "1")}
		ctx := CtxWithFields(context.Background(), fields...)
		fields[0] = zap.String("a", "changed")

		assert.Equal(t, []zap.Field{zap.String("a", "1")}, CtxGetFields(ctx))
	})
	t.Run("no fields", func(t *testing.T) {
		assert.Nil(t, CtxGetFields(context.Background()))
		assert.Nil(t, CtxGetFields(CtxWithFields(context.Background())))
	})
	t.Run("CtxWithoutFields drops the inherited fields", func(t *testing.T) {
		parent := CtxWithFields(context.Background(), zap.String("a", "1"))

		assert.Empty(t, CtxGetFields(CtxWithoutFields(parent)))
		assert.Len(t, CtxGetFields(parent), 1)
	})
}

// Goroutines that log with one ctx must not append into the same backing array.
func TestCtxLogger_SharedCtx(t *testing.T) {
	const (
		goroutines = 8
		messages   = 100
	)
	core, logs := observer.New(zapcore.DebugLevel)
	l := CtxLogger{Logger: zap.New(core)}
	spare := append(make([]zap.Field, 0, 4), zap.String("shared", "ctx"))
	ctx := context.WithValue(context.Background(), ctxKeyFields, spare)

	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for range messages {
				l.DebugCtx(ctx, "msg", zap.Int("g", g))
			}
		})
	}
	wg.Wait()

	perGoroutine := make(map[int64]int)
	for _, entry := range logs.All() {
		require.Len(t, entry.Context, 2)
		assert.Equal(t, "shared", entry.Context[0].Key)
		perGoroutine[entry.Context[1].Integer]++
	}
	require.Len(t, perGoroutine, goroutines)
	for g, n := range perGoroutine {
		assert.Equal(t, messages, n, "goroutine %d", g)
	}
}
