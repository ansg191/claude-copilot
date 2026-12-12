package local_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ansg191/claude-copilot/internal/sandbox"
	"github.com/ansg191/claude-copilot/internal/sandbox/local"
)

func createSandbox(t *testing.T) (sandbox.Sandbox, string) {
	t.Helper()
	root := t.TempDir()
	sb, err := local.NewProvider(local.Config{Root: root}).Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = sb.Destroy(context.Background()) })
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one sandbox dir under root, got %v, err %v", entries, err)
	}
	return sb, filepath.Join(root, entries[0].Name())
}

func runCmd(t *testing.T, sb sandbox.Sandbox, req sandbox.StartRequest) (stdout, stderr string, code int, err error) {
	t.Helper()
	var out, errBuf bytes.Buffer
	req.Stdout, req.Stderr = &out, &errBuf
	proc, err := sb.Start(t.Context(), req)
	if err != nil {
		return "", "", 0, err
	}
	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("CloseStdin: %v", err)
	}
	code, err = proc.Wait()
	return out.String(), errBuf.String(), code, err
}

func TestStartOutputAndExit(t *testing.T) {
	sb, _ := createSandbox(t)
	tests := []struct {
		name     string
		args     []string
		wantOut  string
		wantErr  string
		wantCode int
	}{
		{name: "stdout", args: []string{"sh", "-c", "echo hi"}, wantOut: "hi\n"},
		{name: "stderr", args: []string{"sh", "-c", "echo oops >&2"}, wantErr: "oops\n"},
		{name: "nonzero", args: []string{"sh", "-c", "exit 7"}, wantCode: 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, errOut, code, err := runCmd(t, sb, sandbox.StartRequest{Args: tt.args})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out != tt.wantOut || errOut != tt.wantErr || code != tt.wantCode {
				t.Errorf("got (%q, %q, %d), want (%q, %q, %d)", out, errOut, code, tt.wantOut, tt.wantErr, tt.wantCode)
			}
		})
	}
}

func TestStartNilWritersDiscard(t *testing.T) {
	sb, _ := createSandbox(t)
	proc, err := sb.Start(t.Context(), sandbox.StartRequest{Args: []string{"sh", "-c", "echo a; echo b >&2"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = proc.CloseStdin()
	if code, err := proc.Wait(); err != nil || code != 0 {
		t.Errorf("Wait = (%d, %v), want (0, nil)", code, err)
	}
}

func TestStartErrors(t *testing.T) {
	sb, _ := createSandbox(t)
	tests := []struct {
		name string
		req  sandbox.StartRequest
	}{
		{"empty args", sandbox.StartRequest{}},
		{"missing binary", sandbox.StartRequest{Args: []string{"definitely-not-a-real-binary-xyz"}}},
		{"missing dir", sandbox.StartRequest{Args: []string{"true"}, Dir: "nope"}},
		{"dotdot escape", sandbox.StartRequest{Args: []string{"true"}, Dir: "../x"}},
		{"nested escape", sandbox.StartRequest{Args: []string{"true"}, Dir: "a/../../x"}},
		{"bare dotdot", sandbox.StartRequest{Args: []string{"true"}, Dir: ".."}},
		{"absolute", sandbox.StartRequest{Args: []string{"true"}, Dir: "/tmp"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := sb.Start(t.Context(), tt.req); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestDir(t *testing.T) {
	sb, root := createSandbox(t)
	if err := os.MkdirAll(filepath.Join(root, "sub", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		dir  string
		want string
	}{
		{"empty is workdir", "", real},
		{"dot is workdir", ".", real},
		{"subdir", "sub/dir", filepath.Join(real, "sub", "dir")},
		{"inner dotdot stays inside", "sub/../sub", filepath.Join(real, "sub")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, code, err := runCmd(t, sb, sandbox.StartRequest{Args: []string{"pwd", "-P"}, Dir: tt.dir})
			if err != nil || code != 0 {
				t.Fatalf("code %d err %v", code, err)
			}
			if got := strings.TrimSpace(out); got != tt.want {
				t.Errorf("pwd = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEnvIsolation(t *testing.T) {
	t.Setenv("SANDBOX_TEST_LEAK", "secret")
	sb, root := createSandbox(t)
	out, _, code, err := runCmd(t, sb, sandbox.StartRequest{
		Args: []string{"env"},
		Env:  map[string]string{"FOO": "bar"},
	})
	if err != nil || code != 0 {
		t.Fatalf("code %d err %v", code, err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			got[k] = v
		}
	}
	if _, leaked := got["SANDBOX_TEST_LEAK"]; leaked {
		t.Error("host env var leaked into sandbox")
	}
	if got["FOO"] != "bar" {
		t.Errorf("FOO = %q, want bar", got["FOO"])
	}
	if got["HOME"] != root {
		t.Errorf("HOME = %q, want %q", got["HOME"], root)
	}
	if got["PATH"] != os.Getenv("PATH") {
		t.Errorf("PATH = %q, want host PATH", got["PATH"])
	}
}

func TestEnvOverridesDefaults(t *testing.T) {
	sb, _ := createSandbox(t)
	out, _, _, err := runCmd(t, sb, sandbox.StartRequest{
		Args: []string{"sh", "-c", "echo $HOME"},
		Env:  map[string]string{"HOME": "/custom"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "/custom" {
		t.Errorf("HOME = %q, want /custom", out)
	}
}

func TestStdin(t *testing.T) {
	sb, _ := createSandbox(t)
	var out bytes.Buffer
	proc, err := sb.Start(t.Context(), sandbox.StartRequest{Args: []string{"cat"}, Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proc.Write([]byte("hello ")); err != nil {
		t.Fatal(err)
	}
	if _, err := proc.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	if err := proc.CloseStdin(); err != nil {
		t.Fatal(err)
	}
	if err := proc.CloseStdin(); err != nil {
		t.Errorf("second CloseStdin: %v", err)
	}
	if code, err := proc.Wait(); err != nil || code != 0 {
		t.Fatalf("Wait = (%d, %v)", code, err)
	}
	if out.String() != "hello world" {
		t.Errorf("stdout = %q", out.String())
	}
	if _, err := proc.Write([]byte("x")); err == nil {
		t.Error("Write after CloseStdin should fail")
	}
}

func TestConcurrentWrite(t *testing.T) {
	sb, _ := createSandbox(t)
	var out bytes.Buffer
	proc, err := sb.Start(t.Context(), sandbox.StartRequest{Args: []string{"cat"}, Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	const writers, perWriter = 8, 50
	line := strings.Repeat("x", 100) + "\n"
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWriter {
				if _, err := proc.Write([]byte(line)); err != nil {
					t.Errorf("Write: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	_ = proc.CloseStdin()
	if _, err := proc.Wait(); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), strings.Repeat(line, writers*perWriter); got != want {
		t.Errorf("output corrupted: got %d bytes, want %d", len(got), len(want))
	}
}

func waitWithTimeout(t *testing.T, proc sandbox.Process) (int, error) {
	t.Helper()
	type result struct {
		code int
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		code, err := proc.Wait()
		ch <- result{code, err}
	}()
	select {
	case r := <-ch:
		return r.code, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("Wait did not return; process not terminated")
		return 0, nil
	}
}

func TestKill(t *testing.T) {
	sb, _ := createSandbox(t)
	proc, err := sb.Start(t.Context(), sandbox.StartRequest{Args: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	code, err := waitWithTimeout(t, proc)
	if err != nil || code != -1 {
		t.Errorf("Wait = (%d, %v), want (-1, nil)", code, err)
	}
	if err := proc.Kill(); err != nil {
		t.Errorf("Kill after exit: %v", err)
	}
	if c2, e2 := proc.Wait(); c2 != code || e2 != err {
		t.Errorf("second Wait = (%d, %v), want same as first", c2, e2)
	}
}

func TestContextCancel(t *testing.T) {
	sb, _ := createSandbox(t)
	ctx, cancel := context.WithCancel(t.Context())
	proc, err := sb.Start(ctx, sandbox.StartRequest{Args: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	code, err := waitWithTimeout(t, proc)
	if !errors.Is(err, context.Canceled) || code != -1 {
		t.Errorf("Wait = (%d, %v), want (-1, context.Canceled)", code, err)
	}
}

func TestDestroy(t *testing.T) {
	sb, dir := createSandbox(t)
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := range 2 { // second call checks idempotence
		if err := sb.Destroy(t.Context()); err != nil {
			t.Fatalf("Destroy #%d: %v", i+1, err)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("dir still exists: %v", err)
	}
}

func TestCreateFreshDirs(t *testing.T) {
	root := t.TempDir()
	p := local.NewProvider(local.Config{Root: root})
	a, err := p.Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Destroy(t.Context())
	defer b.Destroy(t.Context())
	entries, _ := os.ReadDir(root)
	if len(entries) != 2 {
		t.Errorf("got %d dirs under root, want 2", len(entries))
	}
}

func TestCreateBadRoot(t *testing.T) {
	p := local.NewProvider(local.Config{Root: filepath.Join(t.TempDir(), "missing")})
	if _, err := p.Create(t.Context(), sandbox.Spec{}); err == nil {
		t.Error("expected error for nonexistent root")
	}
}

func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want string
	}{
		{"default", "", os.TempDir()},
		{"override", "/some/root", "/some/root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SANDBOX_LOCAL_ROOT", tt.env)
			cfg, err := local.LoadConfig()
			if err != nil || cfg.Root != tt.want {
				t.Errorf("LoadConfig = (%+v, %v), want root %q", cfg, err, tt.want)
			}
		})
	}
}
