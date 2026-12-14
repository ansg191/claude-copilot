// Package docker is a sandbox provider that runs each process in its own
// Docker container. The containers of one sandbox share a Docker volume
// mounted at the working directory, so files persist across Start calls.
package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/sandbox"
)

var (
	_ sandbox.Provider = (*Provider)(nil)
	_ sandbox.Sandbox  = (*dockerSandbox)(nil)
	_ sandbox.Process  = (*process)(nil)
)

// label marks every container and volume this provider makes. To clean up
// after a crash:
//
//	docker rm -f $(docker ps -aq --filter label=claude-copilot.sandbox)
//	docker volume rm $(docker volume ls -q --filter label=claude-copilot.sandbox)
const label = "claude-copilot.sandbox"

// cleanupTimeout bounds the Docker calls made when the caller's ctx may
// already be cancelled: killing and removing containers.
const cleanupTimeout = 30 * time.Second

// Config holds settings for the docker provider.
type Config struct {
	Image   string // SANDBOX_DOCKER_IMAGE, default "sbx/claude"
	Workdir string // SANDBOX_DOCKER_WORKDIR, default "/home/agent/workspace"; absolute path in the container
}

// LoadConfig reads the docker provider config from the environment. The
// Docker daemon itself is found with the standard Docker env vars
// (DOCKER_HOST, DOCKER_TLS_VERIFY, DOCKER_CERT_PATH, DOCKER_API_VERSION).
func LoadConfig() (Config, error) {
	cfg := Config{
		Image:   os.Getenv("SANDBOX_DOCKER_IMAGE"),
		Workdir: os.Getenv("SANDBOX_DOCKER_WORKDIR"),
	}
	if cfg.Image == "" {
		cfg.Image = "sbx/claude"
	}

	if cfg.Workdir == "" {
		cfg.Workdir = "/home/agent/workspace"
	}

	return cfg, nil
}

// Provider runs every process in a fresh container from Image. A sandbox is
// a Docker volume mounted at Workdir in each of its containers; nothing else
// persists between processes (env, HOME, files outside Workdir).
//
// The container gets the image's env and user, plus Spec.Secrets and
// StartRequest.Env. host.docker.internal resolves to the Docker host, as
// Docker Desktop and OrbStack already do, so on Linux too the container
// reaches services on the host, such as the Claude proxy. The image's entrypoint and command are replaced by
// StartRequest.Args. Output is not logged by Docker. The provider never
// pulls the image: it must already be on the Docker host.
//
// When the volume is new and Workdir exists in the image, Docker copies that
// directory's contents and owner into the volume, so a non-root image user
// can write to it. Pick a Workdir the image user owns.
type Provider struct {
	cfg Config
	cli *client.Client
}

// NewProvider connects to the Docker daemon named by the Docker env vars and
// returns a Provider using cfg. It does not contact the daemon yet.
func NewProvider(_ context.Context, cfg Config) (*Provider, error) {
	if cfg.Image == "" {
		return nil, errors.New("docker sandbox: empty image")
	}

	if !path.IsAbs(cfg.Workdir) {
		return nil, fmt.Errorf("docker sandbox: workdir %q is not an absolute path", cfg.Workdir)
	}

	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("docker sandbox: connect: %w", err)
	}

	return &Provider{cfg: cfg, cli: cli}, nil
}

// Close closes the connection to the Docker daemon. Sandboxes made by p stop
// working.
func (p *Provider) Close() error {
	return p.cli.Close()
}

// Create makes a new Docker volume for one sandbox.
func (p *Provider) Create(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	res, err := p.cli.VolumeCreate(ctx, client.VolumeCreateOptions{
		Labels: map[string]string{label: ""},
	})
	if err != nil {
		return nil, fmt.Errorf("create sandbox volume: %w", err)
	}

	logging.Get(ctx).Info("docker sandbox: created volume", "volume", res.Volume.Name, "image", p.cfg.Image)

	return &dockerSandbox{
		cli:        p.cli,
		cfg:        p.cfg,
		volume:     res.Volume.Name,
		secrets:    spec.Secrets,
		containers: map[string]struct{}{},
	}, nil
}

// dockerSandbox is a sandbox backed by one Docker volume.
type dockerSandbox struct {
	cli     *client.Client
	cfg     Config
	volume  string
	secrets map[string]string // added to every process's env

	mu         sync.Mutex
	destroyed  bool
	containers map[string]struct{} // containers not yet removed, removed by Destroy
}

// Start runs a process in a new container. Rules for this provider:
//
//   - Args[0] is looked up on the PATH inside the container.
//   - req.Dir must be a relative path inside the sandbox. Absolute paths and
//     ".." escapes are rejected. Docker creates the dir if it is missing.
//   - req.Env keys must not be empty or contain '=' or NUL.
//   - A nil Stdout or Stderr throws that output away.
//   - Cancelling ctx kills the container, and so every process in it.
//   - Start fails after Destroy.
func (s *dockerSandbox) Start(ctx context.Context, req *sandbox.StartRequest) (sandbox.Process, error) {
	if len(req.Args) == 0 {
		return nil, errors.New("start: empty Args")
	}

	dir, err := resolveDir(s.cfg.Workdir, req.Dir)
	if err != nil {
		return nil, err
	}

	env, err := makeEnv(sandbox.AddSecrets(req.Env, s.secrets))
	if err != nil {
		return nil, err
	}

	id, err := s.createContainer(ctx, req.Args, dir, env)
	if err != nil {
		return nil, err
	}

	p, err := s.startProcess(ctx, id, req)
	if err != nil {
		_ = s.removeContainer(id)
		return nil, err
	}

	return p, nil
}

// createContainer creates the container for one process and records it, so
// Destroy can remove it. The lock is held while creating, so Destroy cannot
// miss the new container.
func (s *dockerSandbox) createContainer(ctx context.Context, args []string, dir string, env []string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.destroyed {
		return "", errors.New("start: sandbox destroyed")
	}

	res, err := s.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:      s.cfg.Image,
			Entrypoint: args,
			Env:        env,
			WorkingDir: dir,
			Labels:     map[string]string{label: ""},

			// Keep stdin open until our attach closes it (CloseStdin).
			AttachStdin:  true,
			AttachStdout: true,
			AttachStderr: true,
			OpenStdin:    true,
			StdinOnce:    true,
		},
		HostConfig: &container.HostConfig{
			Mounts: []mount.Mount{{
				Type:   mount.TypeVolume,
				Source: s.volume,
				Target: s.cfg.Workdir,
			}},
			// Output can hold secrets: do not write it to disk.
			LogConfig: container.LogConfig{Type: "none"},
			// Linux Docker does not add this name by itself.
			ExtraHosts: []string{"host.docker.internal:host-gateway"},
		},
	})
	if err != nil {
		return "", fmt.Errorf("start %q: create container: %w", args[0], err)
	}

	s.containers[res.ID] = struct{}{}

	return res.ID, nil
}

// startProcess attaches to container id and starts it. Attaching first means
// no output is lost.
func (s *dockerSandbox) startProcess(ctx context.Context, id string, req *sandbox.StartRequest) (*process, error) {
	attach, err := s.cli.ContainerAttach(ctx, id, client.ContainerAttachOptions{
		Stream: true,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("start %q: attach: %w", req.Args[0], err)
	}

	p := &process{
		ctx:     ctx,
		sandbox: s,
		id:      id,
		attach:  attach.HijackedResponse,
		copied:  make(chan struct{}),
	}
	go p.copyOutput(req.Stdout, req.Stderr)

	if _, err := s.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		p.attach.Close()
		<-p.copied

		return nil, fmt.Errorf("start %q: %w", req.Args[0], err)
	}

	p.stopKillOnCancel = context.AfterFunc(ctx, func() { _ = p.Kill() })

	return p, nil
}

// removeContainer force-removes container id, killing it if it still runs,
// and stops tracking it. A container that is already gone, or already being
// removed, is not an error.
func (s *dockerSandbox) removeContainer(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	_, err := s.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) {
		return fmt.Errorf("remove container %s: %w", id, err)
	}

	s.mu.Lock()
	delete(s.containers, id)
	s.mu.Unlock()

	return nil
}

// Destroy removes every container still left, killing the ones still
// running, then removes the volume. A process killed this way may have Wait
// return an error from Docker. It is safe to call more than once; Start
// fails after the first call.
func (s *dockerSandbox) Destroy(ctx context.Context) error {
	s.mu.Lock()
	s.destroyed = true
	ids := slices.Collect(maps.Keys(s.containers))
	s.mu.Unlock()

	var errs []error
	for _, id := range ids {
		errs = append(errs, s.removeContainer(id))
	}

	_, err := s.cli.VolumeRemove(ctx, s.volume, client.VolumeRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("remove sandbox volume: %w", err))
	}

	logging.Get(ctx).Debug("docker sandbox: removed", "volume", s.volume, "containers", len(ids))

	return errors.Join(errs...)
}

// resolveDir joins rel onto root, rejecting absolute paths and any path that
// escapes root lexically.
func resolveDir(root, rel string) (string, error) {
	if rel == "" {
		return root, nil
	}

	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("start: dir %q escapes the sandbox", rel)
	}

	return path.Join(root, filepath.ToSlash(rel)), nil
}

// makeEnv turns env into KEY=value entries sorted by key. Keys that are
// empty or contain '=' or NUL, and values containing NUL, are rejected.
func makeEnv(env map[string]string) ([]string, error) {
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v := env[k]
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.Contains(v, "\x00") {
			return nil, fmt.Errorf("start: invalid env entry %q", k)
		}

		out = append(out, k+"="+v)
	}

	return out, nil
}

// process is a process running in its own container.
type process struct {
	ctx     context.Context // Start's ctx
	sandbox *dockerSandbox
	id      string // container ID
	attach  client.HijackedResponse

	stopKillOnCancel func() bool

	copied  chan struct{} // closed when copyOutput returns
	copyErr error         // first error from the caller's Stdout/Stderr writer

	writeMu sync.Mutex // serializes Write so concurrent writes do not interleave

	closeStdinOnce sync.Once
	closeStdinErr  error

	killMu sync.Mutex
	killed bool // Kill stopped the container
	exited bool // Wait saw the container stop: never kill it again

	waitOnce sync.Once
	exitCode int
	waitErr  error
}

// copyOutput splits the attach stream into the caller's Stdout and Stderr
// until the container's output ends.
func (p *process) copyOutput(stdout, stderr io.Writer) {
	defer close(p.copied)

	_, err := stdcopy.StdCopy(writerOrDiscard(stdout), writerOrDiscard(stderr), p.attach.Reader)
	if err == nil || errors.Is(err, net.ErrClosed) {
		return
	}

	p.copyErr = fmt.Errorf("copy output: %w", err)
	// Stop reading, so the container is not left writing into a full
	// connection. Docker drops the output instead.
	p.attach.Close()
}

// writerOrDiscard returns w, or io.Discard if w is nil.
func writerOrDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}

	return w
}

// Write sends b to the process's stdin. It is safe for concurrent use; each
// call's bytes are written contiguously. Once the process has exited,
// writes fail with an error matching syscall.EPIPE, like a closed pipe.
func (p *process) Write(b []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	n, err := p.attach.Conn.Write(b)
	if err != nil && isBrokenConn(err) {
		err = fmt.Errorf("write stdin: %w", syscall.EPIPE)
	}

	return n, err
}

// CloseStdin signals EOF to the process. Calling it again is a no-op.
func (p *process) CloseStdin() error {
	p.closeStdinOnce.Do(func() {
		err := p.attach.CloseWrite()
		if err != nil && !isBrokenConn(err) {
			p.closeStdinErr = err
		}
	})

	return p.closeStdinErr
}

// isBrokenConn reports whether err means the attach connection is gone,
// which happens once the container has exited.
func isBrokenConn(err error) bool {
	return errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET)
}

// Wait blocks until the container exits and Stdout/Stderr are fully
// written, then removes the container. It returns the exit code; a non-zero
// code is not an error. If the container was stopped by Kill the code is -1
// and err is nil, unless it was killed because the start ctx was cancelled,
// in which case err is ctx.Err(). A process that exits on its own before ctx
// is cancelled reports its real exit code and a nil error. If nothing else
// is reported, err is the first error returned by the caller's
// Stdout/Stderr writer.
// Wait may be called more than once; later calls return the same result.
func (p *process) Wait() (int, error) {
	p.waitOnce.Do(p.wait)
	return p.exitCode, p.waitErr
}

// wait does the work of Wait, once.
func (p *process) wait() {
	code, err := p.waitExit()

	p.killMu.Lock()
	p.exited = true
	killed := p.killed
	p.killMu.Unlock()

	p.stopKillOnCancel()
	<-p.copied // Docker ends the stream once the container stops
	p.attach.Close()
	removeErr := p.sandbox.removeContainer(p.id)

	switch {
	case err != nil:
		p.exitCode, p.waitErr = -1, err
	case killed && p.ctx.Err() != nil:
		p.exitCode, p.waitErr = -1, p.ctx.Err()
	case killed:
		p.exitCode, p.waitErr = -1, nil
	default:
		p.exitCode, p.waitErr = code, errors.Join(p.copyErr, removeErr)
	}
}

// waitExit blocks until the container stops and returns its exit code. It
// does not use Start's ctx: when that is cancelled, the container is killed
// and we still wait for it to stop.
func (p *process) waitExit() (int, error) {
	ctx := context.WithoutCancel(p.ctx)

	res := p.sandbox.cli.ContainerWait(ctx, p.id, client.ContainerWaitOptions{
		Condition: container.WaitConditionNotRunning,
	})
	select {
	case r := <-res.Result:
		if r.Error != nil {
			return -1, fmt.Errorf("wait: %s", r.Error.Message)
		}

		return int(r.StatusCode), nil
	case err := <-res.Error:
		return -1, fmt.Errorf("wait: %w", err)
	}
}

// Kill stops the container with SIGKILL, and so every process in it. Killing
// a process that has already exited is not an error. Kill does not unblock
// a Stdout or Stderr writer that is stuck inside the caller's Write; see
// sandbox.StartRequest.
func (p *process) Kill() error {
	p.killMu.Lock()
	defer p.killMu.Unlock()

	if p.exited {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	_, err := p.sandbox.cli.ContainerKill(ctx, p.id, client.ContainerKillOptions{})
	// NotFound: already removed. Conflict: not running, so already exited.
	if cerrdefs.IsNotFound(err) || cerrdefs.IsConflict(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("kill: %w", err)
	}

	p.killed = true

	return nil
}
