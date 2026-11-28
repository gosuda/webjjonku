package transport

import (
	"context"
	"log/slog"

	"github.com/rs/zerolog"
)

// zerologSlogHandler forwards go-sdk/mcp's *slog.Logger events into zerolog.
type zerologSlogHandler struct {
	logger zerolog.Logger
}

func newSlogBridge(logger *zerolog.Logger) *slog.Logger {
	if logger == nil {
		return nil
	}
	return slog.New(&zerologSlogHandler{logger: *logger})
}

func (h *zerologSlogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return h.mapLevel(level) >= h.logger.GetLevel()
}

func (h *zerologSlogHandler) Handle(_ context.Context, r slog.Record) error {
	ev := h.logger.WithLevel(h.mapLevel(r.Level))
	if ev == nil {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		ev = ev.Interface(a.Key, a.Value.Any())
		return true
	})
	ev.Msg(r.Message)
	return nil
}

func (h *zerologSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	ctx := h.logger.With()
	for _, a := range attrs {
		ctx = ctx.Interface(a.Key, a.Value.Any())
	}
	return &zerologSlogHandler{logger: ctx.Logger()}
}

func (h *zerologSlogHandler) WithGroup(_ string) slog.Handler {
	return h
}

func (h *zerologSlogHandler) mapLevel(l slog.Level) zerolog.Level {
	switch {
	case l >= slog.LevelError:
		return zerolog.ErrorLevel
	case l >= slog.LevelWarn:
		return zerolog.WarnLevel
	case l >= slog.LevelInfo:
		return zerolog.InfoLevel
	default:
		return zerolog.DebugLevel
	}
}
