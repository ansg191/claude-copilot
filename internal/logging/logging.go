// Package logging sets up the service's slog logger and carries a logger in
// a context.Context, so that every line logged for a job says which job it
// is for.
//
// Code that has a ctx logs with logging.Get(ctx). Code that learns something
// worth repeating on every later line (a job ID, say) adds it with AddAttrs
// and passes the new ctx down.
package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// New returns a logger that writes to w. level is debug, info, warn or error,
// in any case. format is text (key=value pairs) or json (one object a line).
func New(w io.Writer, level, format string) (*slog.Logger, error) {
	var minLevel slog.Level
	if err := minLevel.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("logging: bad level %q: %w", level, err)
	}

	opts := &slog.HandlerOptions{Level: minLevel}

	switch strings.ToLower(format) {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	}

	return nil, fmt.Errorf("logging: unknown format %q, want text or json", format)
}

// ctxKey is the context key for the logger.
type ctxKey struct{}

// Put returns a copy of ctx that carries logger.
func Put(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, ctxKey{}, logger)
}

// Get returns the logger ctx carries, or slog.Default() if it has none.
func Get(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(ctxKey{}).(*slog.Logger); ok {
		return logger
	}

	return slog.Default()
}

// AddAttrs returns a copy of ctx whose logger adds args to every line. args
// are key-value pairs, as for slog.Logger.With.
func AddAttrs(ctx context.Context, args ...any) context.Context {
	return Put(ctx, Get(ctx).With(args...))
}

// Shorten cuts s to at most limit bytes, so one huge value (a file Claude
// read, say) cannot flood the log. A cut string ends with how much was cut.
func Shorten(s string, limit int) string {
	if len(s) <= limit {
		return s
	}

	cut := strings.ToValidUTF8(s[:limit], "")

	return fmt.Sprintf("%s…(%d more bytes)", cut, len(s)-len(cut))
}
