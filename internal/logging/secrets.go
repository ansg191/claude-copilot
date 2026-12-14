package logging

import (
	"context"
	"log/slog"
	"slices"
	"strings"
)

// minSecretLen is the shortest value HideSecrets hides. Shorter values would
// hide ordinary words.
const minSecretLen = 8

// redacted replaces each secret in the log.
const redacted = "[REDACTED]"

// HideSecrets returns a copy of ctx whose logger replaces each of secrets
// with "[REDACTED]" in every line it logs. Values shorter than 8 bytes are
// not hidden.
//
// The runner uses it for each job's tokens, so that nothing Claude prints or
// does can put them in the log.
func HideSecrets(ctx context.Context, secrets ...string) context.Context {
	var kept []string

	for _, s := range secrets {
		if len(s) >= minSecretLen {
			kept = append(kept, s)
		}
	}

	if len(kept) == 0 {
		return ctx
	}
	// Longest first, so a secret that contains another is hidden whole.
	slices.SortFunc(kept, func(a, b string) int { return len(b) - len(a) })

	handler := &hidingHandler{next: Get(ctx).Handler(), secrets: kept}

	return Put(ctx, slog.New(handler))
}

// hidingHandler hides secrets in each record's message and attributes, then
// passes the record on to next.
type hidingHandler struct {
	next    slog.Handler
	secrets []string // longest first
}

func (h *hidingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

//nolint:gocritic // hugeParam: slog.Handler fixes this signature.
func (h *hidingHandler) Handle(ctx context.Context, r slog.Record) error {
	clean := slog.NewRecord(r.Time, r.Level, h.hideString(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(h.hideAttr(a))
		return true
	})

	return h.next.Handle(ctx, clean)
}

func (h *hidingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = h.hideAttr(a)
	}

	return &hidingHandler{next: h.next.WithAttrs(clean), secrets: h.secrets}
}

func (h *hidingHandler) WithGroup(name string) slog.Handler {
	return &hidingHandler{next: h.next.WithGroup(name), secrets: h.secrets}
}

// hideAttr returns a with the secrets hidden in its value.
func (h *hidingHandler) hideAttr(a slog.Attr) slog.Attr {
	value := a.Value.Resolve()
	switch value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, h.hideString(value.String()))

	case slog.KindGroup:
		group := value.Group()

		clean := make([]slog.Attr, len(group))
		for i, member := range group {
			clean[i] = h.hideAttr(member)
		}

		return slog.Attr{Key: a.Key, Value: slog.GroupValue(clean...)}

	case slog.KindAny:
		// Errors and other values are logged as text, so check that text.
		text := value.String()
		if hidden := h.hideString(text); hidden != text {
			return slog.String(a.Key, hidden)
		}

		return slog.Attr{Key: a.Key, Value: value}

	default:
		// Numbers, bools, times and durations cannot hold a secret.
		return slog.Attr{Key: a.Key, Value: value}
	}
}

// hideString replaces each secret in s with "[REDACTED]".
func (h *hidingHandler) hideString(s string) string {
	for _, secret := range h.secrets {
		s = strings.ReplaceAll(s, secret, redacted)
	}

	return s
}
