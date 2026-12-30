package logger

import (
	"context"
	"slices"

	"go.uber.org/zap"
)

type ctxKey uint

const (
	ctxKeyFields ctxKey = iota
)

func WithCtx(ctx context.Context, l *zap.Logger) *zap.Logger {
	return l.With(CtxGetFields(ctx)...)
}

// CtxWithFields returns a ctx that carries the fields of ctx and the given ones.
// A given field replaces the inherited one with the same non-empty key.
func CtxWithFields(ctx context.Context, fields ...zap.Field) context.Context {
	if len(fields) == 0 {
		return ctx
	}
	inherited := CtxGetFields(ctx)
	merged := make([]zap.Field, 0, len(inherited)+len(fields))
	for _, f := range inherited {
		if f.Key == "" || !slices.ContainsFunc(fields, func(n zap.Field) bool { return n.Key == f.Key }) {
			merged = append(merged, f)
		}
	}
	return context.WithValue(ctx, ctxKeyFields, append(merged, fields...))
}

// CtxWithoutFields returns a ctx that carries no fields.
func CtxWithoutFields(ctx context.Context) context.Context {
	if len(CtxGetFields(ctx)) == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyFields, []zap.Field(nil))
}

// CtxGetFields returns the fields ctx carries. The slice is shared by every user
// of ctx, so it has no spare capacity: an append to it allocates.
func CtxGetFields(ctx context.Context) (fields []zap.Field) {
	if v := ctx.Value(ctxKeyFields); v != nil {
		return slices.Clip(v.([]zap.Field))
	}
	return
}

type CtxLogger struct {
	*zap.Logger
	name string
}

func (cl CtxLogger) DebugCtx(ctx context.Context, msg string, fields ...zap.Field) {
	cl.Logger.Debug(msg, append(CtxGetFields(ctx), fields...)...)
}

func (cl CtxLogger) InfoCtx(ctx context.Context, msg string, fields ...zap.Field) {
	cl.Logger.Info(msg, append(CtxGetFields(ctx), fields...)...)
}

func (cl CtxLogger) WarnCtx(ctx context.Context, msg string, fields ...zap.Field) {
	cl.Logger.Warn(msg, append(CtxGetFields(ctx), fields...)...)
}

func (cl CtxLogger) ErrorCtx(ctx context.Context, msg string, fields ...zap.Field) {
	cl.Logger.Error(msg, append(CtxGetFields(ctx), fields...)...)
}

func (cl CtxLogger) With(fields ...zap.Field) CtxLogger {
	return CtxLogger{cl.Logger.With(fields...), cl.name}
}

func (cl CtxLogger) Sugar() *zap.SugaredLogger {
	return NewNamedSugared(cl.name)
}
