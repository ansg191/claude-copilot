package sandbox_test

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/ansg191/claude-copilot/internal/sandbox"
	"github.com/ansg191/claude-copilot/internal/sandbox/local"
)

func newSandbox(t *testing.T) sandbox.Sandbox {
	t.Helper()

	sb, err := local.NewProvider(t.Context(), local.Config{Root: t.TempDir()}).Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = sb.Destroy(context.WithoutCancel(t.Context())) })

	return sb
}

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		req        sandbox.ExecRequest
		wantStdout string
		wantStderr string
		wantCode   int
	}{
		{name: "stdout", req: sandbox.ExecRequest{Args: []string{"echo", "hi"}}, wantStdout: "hi\n"},
		{name: "stderr", req: sandbox.ExecRequest{Args: []string{"sh", "-c", "echo bad >&2"}}, wantStderr: "bad\n"},
		{name: "stdin", req: sandbox.ExecRequest{Args: []string{"cat"}, Stdin: []byte("in")}, wantStdout: "in"},
		{name: "nonzero exit is not an error", req: sandbox.ExecRequest{Args: []string{"sh", "-c", "echo x; exit 3"}}, wantStdout: "x\n", wantCode: 3},
		{name: "env", req: sandbox.ExecRequest{Args: []string{"sh", "-c", "echo $A"}, Env: map[string]string{"A": "b"}}, wantStdout: "b\n"},
		{name: "child ignores stdin", req: sandbox.ExecRequest{Args: []string{"true"}, Stdin: make([]byte, 1<<20)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := sandbox.Run(t.Context(), newSandbox(t), tt.req)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			if string(res.Stdout) != tt.wantStdout || string(res.Stderr) != tt.wantStderr || res.ExitCode != tt.wantCode {
				t.Errorf("got (%q, %q, %d), want (%q, %q, %d)",
					res.Stdout, res.Stderr, res.ExitCode, tt.wantStdout, tt.wantStderr, tt.wantCode)
			}
		})
	}
}

func TestRunStartError(t *testing.T) {
	tests := []struct {
		name string
		req  sandbox.ExecRequest
	}{
		{"missing binary", sandbox.ExecRequest{Args: []string{"definitely-not-a-real-binary-xyz"}}},
		{"dir escape", sandbox.ExecRequest{Args: []string{"true"}, Dir: "../x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := sandbox.Run(t.Context(), newSandbox(t), tt.req)
			if err == nil {
				t.Fatal("expected error")
			}

			if res.Stdout != nil || res.Stderr != nil || res.ExitCode != 0 {
				t.Errorf("expected zero result, got %+v", res)
			}
		})
	}
}

func TestRunContextCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()

	res, err := sandbox.Run(ctx, newSandbox(t), sandbox.ExecRequest{Args: []string{"sleep", "30"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}

	if res.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", res.ExitCode)
	}

	if time.Since(start) > 10*time.Second {
		t.Error("Run did not return promptly after cancel")
	}
}

func TestAddSecrets(t *testing.T) {
	env := map[string]string{"A": "env", "B": "env"}
	secrets := map[string]string{"B": "secret", "C": "secret"}
	got := sandbox.AddSecrets(env, secrets)

	want := map[string]string{"A": "env", "B": "env", "C": "secret"}
	if !maps.Equal(got, want) {
		t.Errorf("AddSecrets = %v, want %v", got, want)
	}

	if len(env) != 2 || len(secrets) != 2 {
		t.Error("AddSecrets changed its arguments")
	}

	if got := sandbox.AddSecrets(nil, nil); got != nil {
		t.Errorf("AddSecrets(nil, nil) = %v, want nil", got)
	}
}
