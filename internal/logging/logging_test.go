package logging

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestNewFormats(t *testing.T) {
	var buf bytes.Buffer
	logger, err := New(&buf, "info", "json")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	logger.Info("hello", "job", 7)
	if got := buf.String(); !strings.Contains(got, `"msg":"hello"`) || !strings.Contains(got, `"job":7`) {
		t.Errorf("json output = %q", got)
	}

	buf.Reset()
	logger, err = New(&buf, "info", "TEXT")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	logger.Info("hello", "job", 7)
	if got := buf.String(); !strings.Contains(got, "msg=hello job=7") {
		t.Errorf("text output = %q", got)
	}
}

func TestNewLevel(t *testing.T) {
	var buf bytes.Buffer
	logger, err := New(&buf, "WARN", "text")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	logger.Info("quiet")
	logger.Warn("loud")
	if got := buf.String(); strings.Contains(got, "quiet") || !strings.Contains(got, "loud") {
		t.Errorf("output = %q, want only the warning", got)
	}
}

func TestNewRejectsBadSettings(t *testing.T) {
	if _, err := New(&bytes.Buffer{}, "loud", "text"); err == nil {
		t.Error("New with level loud: no error")
	}
	if _, err := New(&bytes.Buffer{}, "info", "xml"); err == nil {
		t.Error("New with format xml: no error")
	}
}

// makeTestContext returns a ctx whose logger writes text lines to the
// returned buffer.
func makeTestContext() (context.Context, *bytes.Buffer) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return Put(context.Background(), logger), &buf
}

func TestGetWithoutLoggerReturnsDefault(t *testing.T) {
	if Get(context.Background()) != slog.Default() {
		t.Error("Get(empty ctx) is not slog.Default()")
	}
}

func TestAddAttrs(t *testing.T) {
	ctx, buf := makeTestContext()
	ctx = AddAttrs(ctx, "job", 42)
	Get(ctx).Info("claimed")
	if got := buf.String(); !strings.Contains(got, "msg=claimed job=42") {
		t.Errorf("output = %q, want job=42", got)
	}
}

func TestHideSecrets(t *testing.T) {
	const token = "glpat-secret-value"
	ctx, buf := makeTestContext()
	ctx = AddAttrs(ctx, "early", "before "+token) // added before HideSecrets: not hidden
	ctx = HideSecrets(ctx, token, "short")
	log := Get(ctx).With("with", "has "+token)

	log.Info("message has "+token,
		"string", token,
		"error", errors.New("auth failed for "+token),
		slog.Group("group", "nested", token),
		"list", []string{token},
		"number", 5,
		"short", "short",
	)

	got := buf.String()
	if strings.Count(got, token) != 1 || !strings.Contains(got, `early="before `+token) {
		t.Errorf("token leaked or early attr changed:\n%s", got)
	}
	for _, want := range []string{
		`msg="message has [REDACTED]"`,
		`with="has [REDACTED]"`,
		`string=[REDACTED]`,
		`error="auth failed for [REDACTED]"`,
		`group.nested=[REDACTED]`,
		`list=[[REDACTED]]`,
		`number=5`,
		`short=short`, // shorter than minSecretLen
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %s:\n%s", want, got)
		}
	}
}

func TestHideSecretsLongestFirst(t *testing.T) {
	ctx, buf := makeTestContext()
	ctx = HideSecrets(ctx, "abcdefgh", "abcdefgh-longer")
	Get(ctx).Info("x", "v", "abcdefgh-longer")
	if got := buf.String(); !strings.Contains(got, "v=[REDACTED]\n") {
		t.Errorf("output = %q, want the longer secret hidden whole", got)
	}
}

func TestHideSecretsNoneKept(t *testing.T) {
	ctx := context.Background()
	if HideSecrets(ctx, "", "short") != ctx {
		t.Error("HideSecrets with no long secrets changed ctx")
	}
}

func TestShorten(t *testing.T) {
	if got := Shorten("hello", 5); got != "hello" {
		t.Errorf("Shorten(hello, 5) = %q", got)
	}
	if got := Shorten("hello world", 5); got != "hello…(6 more bytes)" {
		t.Errorf("Shorten(hello world, 5) = %q", got)
	}
	// "é" is two bytes; a cut through it drops the half.
	if got := Shorten("aé", 2); got != "a…(2 more bytes)" {
		t.Errorf("Shorten(aé, 2) = %q", got)
	}
}
