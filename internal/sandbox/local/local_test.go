package local_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ansg191/claude-copilot/internal/sandbox"
	"github.com/ansg191/claude-copilot/internal/sandbox/local"
)

func createSandbox(t *testing.T) (sb sandbox.Sandbox, dir string) {
	t.Helper()
	root := t.TempDir()

	sb, err := local.NewProvider(t.Context(), local.Config{Root: root}).Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = sb.Destroy(context.WithoutCancel(t.Context())) })

	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one sandbox dir under root, got %v, err %v", entries, err)
	}

	return sb, filepath.Join(root, entries[0].Name())
}

func runCmd(t *testing.T, sb sandbox.Sandbox, req *sandbox.StartRequest) (stdout, stderr string, code int, err error) {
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
			out, errOut, code, err := runCmd(t, sb, &sandbox.StartRequest{Args: tt.args})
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

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"sh", "-c", "echo a; echo b >&2"}})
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
			if _, err := sb.Start(t.Context(), &tt.req); err == nil {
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

	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		dir  string
		want string
	}{
		{"empty is workdir", "", resolved},
		{"dot is workdir", ".", resolved},
		{"subdir", "sub/dir", filepath.Join(resolved, "sub", "dir")},
		{"inner dotdot stays inside", "sub/../sub", filepath.Join(resolved, "sub")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, code, err := runCmd(t, sb, &sandbox.StartRequest{Args: []string{"pwd", "-P"}, Dir: tt.dir})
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

	out, _, code, err := runCmd(t, sb, &sandbox.StartRequest{
		Args: []string{"env"},
		Env:  map[string]string{"FOO": "bar"},
	})
	if err != nil || code != 0 {
		t.Fatalf("code %d err %v", code, err)
	}

	got := map[string]string{}

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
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

func TestEnvPrecedence(t *testing.T) {
	sb, root := createSandbox(t)

	out, _, _, err := runCmd(t, sb, &sandbox.StartRequest{
		Args: []string{"sh", "-c", "echo $HOME $PATH"},
		Env:  map[string]string{"HOME": "/custom", "PATH": "/bin:/usr/bin"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if want := root + " /bin:/usr/bin"; strings.TrimSpace(out) != want {
		t.Errorf("HOME/PATH = %q, want %q (HOME is not overridable, PATH is)", strings.TrimSpace(out), want)
	}
}

func TestSecretsReachEveryProcess(t *testing.T) {
	spec := sandbox.Spec{Secrets: map[string]string{"TOKEN": "secret", "SHARED": "from-secrets"}}

	sb, err := local.NewProvider(t.Context(), local.Config{Root: t.TempDir()}).Create(t.Context(), spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = sb.Destroy(context.WithoutCancel(t.Context())) })

	for range 2 {
		out, _, _, err := runCmd(t, sb, &sandbox.StartRequest{
			Args: []string{"sh", "-c", "echo $TOKEN $SHARED"},
			Env:  map[string]string{"SHARED": "from-env"},
		})
		if err != nil {
			t.Fatal(err)
		}

		if want := "secret from-env"; strings.TrimSpace(out) != want {
			t.Errorf("TOKEN SHARED = %q, want %q (StartRequest.Env wins)", strings.TrimSpace(out), want)
		}
	}
}

func TestStdin(t *testing.T) {
	sb, _ := createSandbox(t)

	var out bytes.Buffer

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"cat"}, Stdout: &out})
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

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"cat"}, Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}

	const writers, perWriter = 8, 50

	line := strings.Repeat("x", 100) + "\n"

	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range perWriter {
				if _, err := proc.Write([]byte(line)); err != nil {
					t.Errorf("Write: %v", err)
					return
				}
			}
		})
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

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"sleep", "30"}})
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

	proc, err := sb.Start(ctx, &sandbox.StartRequest{Args: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}

	cancel()

	code, err := waitWithTimeout(t, proc)
	if !errors.Is(err, context.Canceled) || code != -1 {
		t.Errorf("Wait = (%d, %v), want (-1, context.Canceled)", code, err)
	}
}

func TestGroupKill(t *testing.T) {
	tests := []struct {
		name string
		stop func(cancel context.CancelFunc, proc sandbox.Process)
	}{
		{"ctx cancel", func(cancel context.CancelFunc, _ sandbox.Process) { cancel() }},
		{"kill", func(_ context.CancelFunc, proc sandbox.Process) { _ = proc.Kill() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sb, _ := createSandbox(t)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var out syncBuffer

			proc, err := sb.Start(ctx, &sandbox.StartRequest{
				Args:   []string{"sh", "-c", "sleep 30 & echo $!; wait"},
				Stdout: &out,
			})
			if err != nil {
				t.Fatal(err)
			}

			var pid int

			deadline := time.Now().Add(10 * time.Second)
			for pid == 0 {
				if n, err := strconv.Atoi(strings.TrimSpace(out.String())); err == nil {
					pid = n
				} else if time.Now().After(deadline) {
					t.Fatal("grandchild pid not reported")
				} else {
					time.Sleep(10 * time.Millisecond)
				}
			}

			tt.stop(cancel, proc)
			_, _ = waitWithTimeout(t, proc)
			waitDead(t, pid)
		})
	}
}

func TestWaitReapsBackgroundChildren(t *testing.T) {
	sb, _ := createSandbox(t)

	var out syncBuffer

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{
		Args:   []string{"sh", "-c", "sleep 30 & echo $!"},
		Stdout: &out,
	})
	if err != nil {
		t.Fatal(err)
	}

	_ = proc.CloseStdin()
	start := time.Now()

	code, err := waitWithTimeout(t, proc)
	if code != 0 || err != nil {
		t.Errorf("Wait = (%d, %v), want (0, nil)", code, err)
	}

	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Wait took %v; should not wait for the background child", d)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("pid %q: %v", out.String(), err)
	}

	waitDead(t, pid)
}

func TestCancelAfterExit(t *testing.T) {
	sb, _ := createSandbox(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	proc, err := sb.Start(ctx, &sandbox.StartRequest{Args: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}

	_ = proc.CloseStdin()

	time.Sleep(200 * time.Millisecond) // let it exit on its own
	cancel()

	if code, err := proc.Wait(); code != 0 || err != nil {
		t.Errorf("Wait = (%d, %v), want (0, nil)", code, err)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// waitDead fails the test unless pid is gone within a deadline. A zombie
// (state Z) counts as dead: an init that does not reap orphans leaves them.
func waitDead(t *testing.T, pid int) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if stat := strings.TrimSpace(string(out)); stat == "" || strings.HasPrefix(stat, "Z") {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("process %d still alive", pid)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func TestDestroyKillsLiveProcesses(t *testing.T) {
	sb, _ := createSandbox(t)

	var out syncBuffer

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{
		Args:   []string{"sh", "-c", "sleep 30 & echo $!; wait"},
		Stdout: &out,
	})
	if err != nil {
		t.Fatal(err)
	}

	var pid int
	for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(10 * time.Millisecond) {
		pid, _ = strconv.Atoi(strings.TrimSpace(out.String()))

		if time.Now().After(deadline) {
			t.Fatal("pid not reported")
		}
	}

	if err := sb.Destroy(t.Context()); err != nil {
		t.Fatal(err)
	}

	if code, err := waitWithTimeout(t, proc); code != -1 || err != nil {
		t.Errorf("Wait = (%d, %v), want (-1, nil)", code, err)
	}

	waitDead(t, pid)

	if _, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"true"}}); err == nil {
		t.Error("Start after Destroy should fail")
	}
}

func TestRelativeRoot(t *testing.T) {
	t.Chdir(t.TempDir())

	if err := os.Mkdir("sbx", 0o755); err != nil {
		t.Fatal(err)
	}

	sb, err := local.NewProvider(t.Context(), local.Config{Root: "sbx"}).Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = sb.Destroy(t.Context()) }()

	out, _, _, err := runCmd(t, sb, &sandbox.StartRequest{Args: []string{"sh", "-c", "echo $HOME"}})
	if err != nil {
		t.Fatal(err)
	}

	if home := strings.TrimSpace(out); !filepath.IsAbs(home) {
		t.Errorf("HOME = %q, want absolute", home)
	}
}

func TestInvalidEnv(t *testing.T) {
	sb, _ := createSandbox(t)
	for _, key := range []string{"", "A=B", "A\x00B"} {
		_, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{key: "v"}})
		if err == nil {
			t.Errorf("key %q: expected error", key)
		}
	}

	if _, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{"A": "x\x00"}}); err == nil {
		t.Error("NUL value: expected error")
	}
}

type failingWriter struct{ n int }

func (w *failingWriter) Write(b []byte) (int, error) {
	w.n++
	if w.n > 1 {
		return 0, errors.New("writer closed")
	}

	return len(b), nil
}

func TestFailingOutputWriter(t *testing.T) {
	sb, _ := createSandbox(t)

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"yes"}, Stdout: &failingWriter{}})
	if err != nil {
		t.Fatal(err)
	}

	_ = proc.CloseStdin()
	// No Kill: the child must get EPIPE once the copier gives up.
	_, err = waitWithTimeout(t, proc)
	if err == nil || !strings.Contains(err.Error(), "writer closed") {
		t.Errorf("Wait err = %v, want writer error", err)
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
	p := local.NewProvider(t.Context(), local.Config{Root: root})

	a, err := p.Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatal(err)
	}

	b, err := p.Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = a.Destroy(t.Context()) }()
	defer func() { _ = b.Destroy(t.Context()) }()

	entries, _ := os.ReadDir(root)
	if len(entries) != 2 {
		t.Errorf("got %d dirs under root, want 2", len(entries))
	}
}

func TestCreateBadRoot(t *testing.T) {
	p := local.NewProvider(t.Context(), local.Config{Root: filepath.Join(t.TempDir(), "missing")})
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
		{"default", "", os.TempDir()}, //nolint:usetesting // the real default, not a test dir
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
