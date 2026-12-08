// Package logctx carries log attributes (request_id, order_id, ...) in a context.Context, so
// every line logged with a ...Context call carries them without passing them by hand (plans/10b).
// Only ids go in here, never personal data.
package logctx

import (
	"context"
	"log/slog"
)

type key struct{}

// With returns ctx with the given attributes (key-value pairs, as for slog) added to those it
// already carries. A key given again shadows the earlier value in the output.
func With(ctx context.Context, args ...any) context.Context {
	if len(args) == 0 {
		return ctx
	}
	prev := attrs(ctx)
	add := slog.Group("", args...).Value.Group()
	merged := make([]slog.Attr, 0, len(prev)+len(add))
	for _, a := range prev {
		if !hasKey(add, a.Key) {
			merged = append(merged, a)
		}
	}
	merged = append(merged, add...)
	return context.WithValue(ctx, key{}, merged)
}

// Value returns the attribute's string value in ctx, or "" if it is not set.
func Value(ctx context.Context, k string) string {
	for _, a := range attrs(ctx) {
		if a.Key == k {
			return a.Value.String()
		}
	}
	return ""
}

func attrs(ctx context.Context) []slog.Attr {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(key{}).([]slog.Attr)
	return a
}

func hasKey(attrs []slog.Attr, k string) bool {
	for _, a := range attrs {
		if a.Key == k {
			return true
		}
	}
	return false
}

// Handler adds the context's attributes to every record it handles.
type Handler struct{ inner slog.Handler }

// NewHandler wraps h.
func NewHandler(h slog.Handler) *Handler { return &Handler{inner: h} }

func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	if a := attrs(ctx); len(a) > 0 {
		r = r.Clone()
		r.AddAttrs(a...)
	}
	return h.inner.Handle(ctx, r)
}

func (h *Handler) WithAttrs(a []slog.Attr) slog.Handler {
	return &Handler{inner: h.inner.WithAttrs(a)}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{inner: h.inner.WithGroup(name)}
}
