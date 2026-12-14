package docker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/dind"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// These tests run against a Docker daemon inside a Docker-in-Docker
// container, not the host's daemon, so nothing they create is left on the
// host. TestMain starts that container (it needs Docker on the host, and
// privileged containers).

// testImage is small, has sh, and runs as root, so the volume root is
// writable without the image owning the workdir.
const testImage = "alpine:latest"

// dockerHost is the address of the Docker daemon inside the dind container,
// for example "tcp://127.0.0.1:55001". TestMain sets it.
var dockerHost string

func TestMain(m *testing.M) {
	ctx := context.Background()

	ctr, err := dind.Run(ctx, "docker:29-dind")
	if err != nil {
		slog.Error("start dind container", "err", err)
		os.Exit(1)
	}
	// The Docker client can dial "tcp://", but not the "http://" that
	// ctr.Host returns.
	dockerHost, err = ctr.PortEndpoint(ctx, "2375/tcp", "tcp")
	if err != nil {
		slog.Error("get dind address", "err", err)
		os.Exit(1)
	}

	if err := pullImage(ctx, testImage); err != nil {
		slog.Error("pull image into dind", "image", testImage, "err", err)
		os.Exit(1)
	}

	code := m.Run()

	if err := testcontainers.TerminateContainer(ctr); err != nil {
		slog.Error("stop dind container", "err", err)
	}

	os.Exit(code)
}

// pullImage pulls image into the dind daemon. The daemon starts with no
// images.
func pullImage(ctx context.Context, image string) error {
	cli, err := client.New(client.WithHost(dockerHost))
	if err != nil {
		return err
	}
	defer cli.Close()

	pull, err := cli.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		return err
	}

	return pull.Wait(ctx)
}

// makeProvider returns a provider for testImage that talks to the dind
// daemon.
func makeProvider(t *testing.T) *Provider {
	t.Helper()
	// NewProvider finds the daemon through DOCKER_HOST. t.Setenv restores it
	// after the test, so testcontainers still reaches the host daemon in
	// TestMain.
	t.Setenv("DOCKER_HOST", dockerHost)

	p, err := NewProvider(t.Context(), Config{Image: testImage, Workdir: "/workspace"})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = p.Close() })

	return p
}

func makeSandbox(t *testing.T, p *Provider) *dockerSandbox {
	t.Helper()

	sb, err := p.Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = sb.Destroy(context.WithoutCancel(t.Context())) })

	return sb.(*dockerSandbox)
}

// Every process gets the sandbox's secrets as env; StartRequest.Env wins.
func TestSecrets(t *testing.T) {
	spec := sandbox.Spec{Secrets: map[string]string{"TOKEN": "secret", "SHARED": "from-secrets"}}

	sb, err := makeProvider(t).Create(t.Context(), spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = sb.Destroy(context.WithoutCancel(t.Context())) })

	for range 2 {
		res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{
			Args: []string{"sh", "-c", "echo $TOKEN $SHARED"},
			Env:  map[string]string{"SHARED": "from-env"},
		})
		if err != nil {
			t.Fatal(err)
		}

		if want := "secret from-env\n"; string(res.Stdout) != want {
			t.Errorf("TOKEN SHARED = %q, want %q", res.Stdout, want)
		}
	}
}

// The dind daemon runs on Linux, which does not add host.docker.internal
// on its own.
func TestHostDockerInternal(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

	res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{
		Args: []string{"grep", "-c", "host.docker.internal", "/etc/hosts"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if res.ExitCode != 0 {
		t.Errorf("host.docker.internal not in /etc/hosts (exit %d)", res.ExitCode)
	}
}

func TestRun(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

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
		{name: "workdir", req: sandbox.ExecRequest{Args: []string{"pwd"}}, wantStdout: "/workspace\n"},
		{name: "subdir", req: sandbox.ExecRequest{Args: []string{"pwd"}, Dir: "a/b"}, wantStdout: "/workspace/a/b\n"},
		{name: "child ignores stdin", req: sandbox.ExecRequest{Args: []string{"true"}, Stdin: make([]byte, 1<<20)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := sandbox.Run(t.Context(), sb, tt.req)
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

func TestFilesPersistAcrossStarts(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))
	ctx := t.Context()

	res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"sh", "-c", "echo kept > f"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("write: %v, %+v", err, res)
	}

	res, err = sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"cat", "f"}})
	if err != nil || string(res.Stdout) != "kept\n" {
		t.Fatalf("read: %v, %q", err, res.Stdout)
	}
}

func TestSandboxesAreSeparate(t *testing.T) {
	p := makeProvider(t)
	a, b := makeSandbox(t, p), makeSandbox(t, p)

	if _, err := sandbox.Run(t.Context(), a, sandbox.ExecRequest{Args: []string{"touch", "f"}}); err != nil {
		t.Fatal(err)
	}

	res, err := sandbox.Run(t.Context(), b, sandbox.ExecRequest{Args: []string{"test", "-e", "f"}})
	if err != nil {
		t.Fatal(err)
	}

	if res.ExitCode == 0 {
		t.Error("file written in one sandbox is visible in another")
	}
}

func TestStartError(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

	tests := []struct {
		name string
		req  sandbox.StartRequest
	}{
		{"empty args", sandbox.StartRequest{}},
		{"missing binary", sandbox.StartRequest{Args: []string{"definitely-not-a-real-binary-xyz"}}},
		{"dir escape", sandbox.StartRequest{Args: []string{"true"}, Dir: "../x"}},
		{"absolute dir", sandbox.StartRequest{Args: []string{"true"}, Dir: "/etc"}},
		{"bad env key", sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{"A=B": "c"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := sb.Start(t.Context(), &tt.req); err == nil {
				t.Fatal("expected error")
			}
		})
	}

	// A failed Start leaves no container behind.
	sb.mu.Lock()
	left := len(sb.containers)
	sb.mu.Unlock()

	if left != 0 {
		t.Errorf("%d containers left after failed starts", left)
	}
}

func TestContextCancel(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	start := time.Now()

	res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"sleep", "60"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}

	if res.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", res.ExitCode)
	}

	if time.Since(start) > 30*time.Second {
		t.Error("Run did not return promptly after cancel")
	}
}

func TestKill(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}

	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	code, err := proc.Wait()
	if code != -1 || err != nil {
		t.Errorf("Wait = (%d, %v), want (-1, nil)", code, err)
	}

	if err := proc.Kill(); err != nil {
		t.Errorf("Kill after exit: %v", err)
	}
}

func TestStreamingStdin(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

	var out bytes.Buffer

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"cat"}, Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range []string{"a", "b", "c"} {
		if _, err := proc.Write([]byte(s)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("CloseStdin: %v", err)
	}

	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("second CloseStdin: %v", err)
	}

	code, err := proc.Wait()
	if code != 0 || err != nil || out.String() != "abc" {
		t.Errorf("got (%d, %v, %q), want (0, nil, \"abc\")", code, err, out.String())
	}
}

func TestDestroy(t *testing.T) {
	p := makeProvider(t)
	sb := makeSandbox(t, p)
	ctx := t.Context()

	proc, err := sb.Start(ctx, &sandbox.StartRequest{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}

	id := proc.(*process).id

	if err := sb.Destroy(ctx); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if err := sb.Destroy(ctx); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}

	_, _ = proc.Wait()

	if _, err := p.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{}); !cerrdefs.IsNotFound(err) {
		t.Errorf("container still exists after Destroy: %v", err)
	}

	if _, err := p.cli.VolumeInspect(ctx, sb.volume, client.VolumeInspectOptions{}); !cerrdefs.IsNotFound(err) {
		t.Errorf("volume still exists after Destroy: %v", err)
	}

	if _, err := sb.Start(ctx, &sandbox.StartRequest{Args: []string{"true"}}); err == nil {
		t.Error("Start after Destroy succeeded")
	}
}
