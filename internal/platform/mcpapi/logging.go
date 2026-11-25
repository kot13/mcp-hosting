package mcpapi

import (
	"context"
	"log/slog"
)

// levelFilter drops records below a minimum level. The MCP SDK logs message
// parameters at debug level, which would include upload and confirmation
// tokens; the platform never emits those (ADR-0023 §9), so the SDK gets a
// logger that cannot go below Info regardless of the process log level.
type levelFilter struct {
	inner slog.Handler
	level slog.Level
}

func newLevelFilter(inner slog.Handler, level slog.Level) slog.Handler {
	return &levelFilter{inner: inner, level: level}
}

func (h *levelFilter) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.level && h.inner.Enabled(ctx, level)
}

func (h *levelFilter) Handle(ctx context.Context, record slog.Record) error {
	return h.inner.Handle(ctx, record)
}

func (h *levelFilter) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &levelFilter{inner: h.inner.WithAttrs(attrs), level: h.level}
}

func (h *levelFilter) WithGroup(name string) slog.Handler {
	return &levelFilter{inner: h.inner.WithGroup(name), level: h.level}
}

// SDKLogger returns the redacted logger used by the MCP SDK.
func (s *Service) SDKLogger() *slog.Logger {
	return s.sdkLogger
}
