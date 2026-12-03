// Package logging writes version 1 of the Oakestra structured log schema
// (libraries/oakestra_logging/oakestra_logging/schema/log-event-v1.schema.json), one JSON object
// per line. Alloy only reads the level of the addon services from records in that shape, and
// LOG_LEVEL is shared with the Python services in compose, so both follow the Python package.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"
)

// LevelCritical has no slog counterpart. It is what CRITICAL and FATAL in LOG_LEVEL select.
const LevelCritical = slog.LevelError + 4

// ParseLevel accepts the LOG_LEVEL values of oakestra_logging, in any case.
func ParseLevel(s string) (slog.Level, bool) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "DEBUG":
		return slog.LevelDebug, true
	case "INFO":
		return slog.LevelInfo, true
	case "WARN", "WARNING":
		return slog.LevelWarn, true
	case "ERROR":
		return slog.LevelError, true
	case "FATAL", "CRITICAL":
		return LevelCritical, true
	}
	return slog.LevelInfo, false
}

// Setup builds the process logger from OAKESTRA_SERVICE_NAME and LOG_LEVEL and makes it the
// slog default. Like the Python services, an invalid LOG_LEVEL is reported and falls back to
// info instead of keeping the service from starting.
func Setup(getenv func(string) string, defaultService, loggerName string) *slog.Logger {
	service := strings.TrimSpace(getenv("OAKESTRA_SERVICE_NAME"))
	if service == "" {
		service = defaultService
	}
	raw := getenv("LOG_LEVEL")
	level, ok := ParseLevel(raw)
	if strings.TrimSpace(raw) == "" {
		ok = true
	}
	log := New(os.Stdout, service, loggerName, level)
	slog.SetDefault(log)
	if !ok {
		log.Warn("Invalid LOG_LEVEL, using info", "log_level", raw)
	}
	return log
}

// New returns a logger whose records carry the schema's top-level fields. Attributes added by
// callers end up under "context", as the schema requires.
func New(w io.Writer, service, loggerName string, level slog.Leveler) *slog.Logger {
	h := handler{
		plain:   slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: replace}),
		sourced: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: replace, AddSource: true}),
	}
	return slog.New(h).With("schema_version", 1, "service", service, "logger", loggerName).WithGroup("context")
}

// handler picks between two JSON handlers because the schema allows "source" only at warning
// and above, and requires it there.
type handler struct {
	plain, sourced slog.Handler
}

func (h handler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.plain.Enabled(ctx, l)
}

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		return h.sourced.Handle(ctx, r)
	}
	return h.plain.Handle(ctx, r)
}

func (h handler) WithAttrs(as []slog.Attr) slog.Handler {
	return handler{plain: h.plain.WithAttrs(as), sourced: h.sourced.WithAttrs(as)}
}

func (h handler) WithGroup(name string) slog.Handler {
	return handler{plain: h.plain.WithGroup(name), sourced: h.sourced.WithGroup(name)}
}

func replace(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	switch a.Key {
	case slog.TimeKey:
		return slog.String("timestamp", a.Value.Time().UTC().Format(time.RFC3339Nano))
	case slog.LevelKey:
		l, _ := a.Value.Any().(slog.Level)
		return slog.String("level", levelName(l))
	case slog.MessageKey:
		a.Key = "message"
	case slog.SourceKey:
		src, ok := a.Value.Any().(*slog.Source)
		if !ok || src == nil || src.Line < 1 {
			return slog.Attr{}
		}
		return slog.Group("source", "file", src.File, "function", src.Function, "line", src.Line)
	}
	return a
}

func levelName(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "debug"
	case l < slog.LevelWarn:
		return "info"
	case l < slog.LevelError:
		return "warning"
	case l < LevelCritical:
		return "error"
	}
	return "critical"
}
