// Package local is a sandbox provider that runs commands on the host.
package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/sandbox"
)

var (
	_ sandbox.Provider = (*Provider)(nil)
	_ sandbox.Sandbox  = (*localSandbox)(nil)
	_ sandbox.Process  = (*process)(nil)
)

// waitDelay bounds how long Wait blocks on Stdout/Stderr copying after the
// process group has been killed, so a descendant that escaped the group (for
// example via setsid) while holding the pipes cannot hang Wait forever.
const waitDelay = 5 * time.Second

// Config holds settings for the local provider.
type Config struct {
	Root string // SANDBOX_LOCAL_ROOT, default os.TempDir()
}

// LoadConfig reads the local provider config from the environment.
func LoadConfig() (Config, error) {
	root := os.Getenv("SANDBOX_LOCAL_ROOT")
	if root == "" {
		root = os.TempDir()
	}

	return Config{Root: root}, nil
}

// Provider runs processes on the host in a fresh temp dir under Root.
// It does not isolate and is for development only. The child env is
// Spec.Secrets and StartRequest.Env plus the host PATH, with HOME set to the
// sandbox dir; HOME is always the sandbox dir, even if StartRequest.Env sets
// it; PATH may be overridden by StartRequest.Env. Each process runs in its
// own process group; Kill, ctx cancellation and Wait (once the process has
// exited) signal the whole group, so subprocesses it spawned never outlive
// it (Unix only).
type Provider struct{ cfg Config }

// NewProvider returns a Provider using cfg.
func NewProvider(_ context.Context, cfg Config) *Provider {
	return &Provider{cfg: cfg}
}

// Create makes a fresh temp dir under Root and returns a sandbox rooted there.
func (p *Provider) Create(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp(p.cfg.Root, "sandbox-")
	if err != nil {
		return nil, fmt.Errorf("create sandbox dir: %w", err)
	}
	// HOME and Dir are derived from this path, so it must not depend on the
	// child's working directory.
	abs, err := filepath.Abs(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("create sandbox dir: %w", err)
	}

	logging.Get(ctx).Info("local sandbox: created dir", "dir", abs)

	return &localSandbox{dir: abs, secrets: spec.Secrets, procs: map[*process]struct{}{}}, nil
}

// localSandbox is a sandbox backed by a directory on the host.
type localSandbox struct {
	dir     string
	secrets map[string]string // added to every process's env

	mu        sync.Mutex
	destroyed bool
	procs     map[*process]struct{} // live processes, killed by Destroy
}

// Start runs a process in the sandbox. Rules for this provider:
//
//   - Args[0] is looked up on the host PATH, not on a PATH in req.Env.
//   - req.Dir must be a relative path inside the sandbox. Absolute paths and
//     ".." escapes are rejected. Symlinks inside the sandbox are not checked.
//   - req.Env keys must not be empty or contain '=' or NUL.
//   - A nil Stdout or Stderr throws that output away.
//   - Cancelling ctx kills the process and every process it started.
//   - Start fails after Destroy.
func (s *localSandbox) Start(ctx context.Context, req *sandbox.StartRequest) (sandbox.Process, error) {
	cmd, err := s.makeCmd(ctx, req)
	if err != nil {
		return nil, err
	}

	p := &process{ctx: ctx, cmd: cmd, release: s.forget}

	// We connect the output with our own pipes, not exec's, so that Wait can
	// kill the process group before waiting for the output (see Wait).
	cmd.Stdout, err = p.pipeOutput(req.Stdout)
	if err != nil {
		p.abort()
		return nil, err
	}

	cmd.Stderr, err = p.pipeOutput(req.Stderr)
	if err != nil {
		p.abort()
		return nil, err
	}

	p.stdin, err = cmd.StdinPipe()
	if err != nil {
		p.abort()
		return nil, fmt.Errorf("start: stdin pipe: %w", err)
	}

	if err := s.startTracked(p); err != nil {
		p.abort()
		return nil, err
	}

	// The child has its own copies of the pipe ends now.
	p.closeChildEnds()

	return p, nil
}

// makeCmd checks req and builds the command for it, without starting it.
func (s *localSandbox) makeCmd(ctx context.Context, req *sandbox.StartRequest) (*exec.Cmd, error) {
	if len(req.Args) == 0 {
		return nil, errors.New("start: empty Args")
	}

	dir, err := resolveDir(s.dir, req.Dir)
	if err != nil {
		return nil, err
	}

	env, err := makeEnv(s.dir, sandbox.AddSecrets(req.Env, s.secrets))
	if err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, req.Args[0], req.Args[1:]...)
	cmd.Dir = dir
	cmd.Env = env

	// Run the child in its own process group, and kill the whole group when
	// ctx is cancelled, so processes it starts do not outlive it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process) }

	return cmd, nil
}

// startTracked starts p and records it, so Destroy can kill it. The lock is
// held while starting, so Destroy cannot miss the new process.
func (s *localSandbox) startTracked(p *process) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.destroyed {
		return errors.New("start: sandbox destroyed")
	}

	if err := p.cmd.Start(); err != nil {
		return fmt.Errorf("start %q: %w", p.cmd.Args[0], err)
	}

	s.procs[p] = struct{}{}

	return nil
}

// forget stops tracking p. process.Wait calls it once p has exited.
func (s *localSandbox) forget(p *process) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.procs, p)
}

// Destroy kills the process groups of all processes still running, then
// removes the sandbox dir. It is safe to call more than once; Start fails
// after the first call.
func (s *localSandbox) Destroy(context.Context) error {
	s.mu.Lock()
	s.destroyed = true
	live := slices.Collect(maps.Keys(s.procs))
	s.mu.Unlock()

	for _, p := range live {
		_ = p.Kill()
	}

	return os.RemoveAll(s.dir)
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

	return filepath.Join(root, rel), nil
}

// makeEnv builds the child env: the host PATH as a default that extra may
// override, and HOME=home which extra cannot override. The rest of the host
// env is never passed through. Keys that are empty or contain '=' or NUL, and
// values containing NUL, are rejected. Entries are sorted by key.
func makeEnv(home string, extra map[string]string) ([]string, error) {
	for k, v := range extra {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.Contains(v, "\x00") {
			return nil, fmt.Errorf("start: invalid env entry %q", k)
		}
	}

	env := map[string]string{}
	if path, ok := os.LookupEnv("PATH"); ok {
		env["PATH"] = path
	}

	maps.Copy(env, extra)
	env["HOME"] = home

	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}

	return out, nil
}

// process is a running local process.
type process struct {
	ctx   context.Context
	cmd   *exec.Cmd
	stdin io.WriteCloser

	readers   []*os.File // our ends of the output pipes
	childEnds []*os.File // the child's ends, closed once the child starts
	copiers   sync.WaitGroup
	release   func(*process) // unregisters from the sandbox once reaped

	copyErrOnce sync.Once
	copyErr     error // first error from the caller's Stdout/Stderr writer

	reapMu sync.Mutex
	reaped bool // leader reaped and group swept: never signal the pgid again

	writeMu sync.Mutex // serializes Write so concurrent writes do not interleave

	waitOnce sync.Once
	exitCode int
	waitErr  error
}

// pipeOutput makes a pipe for one output stream of the child and starts
// copying it to dst. It returns the end to give the child. For a nil dst it
// returns nil, which sends the output to /dev/null.
func (p *process) pipeOutput(dst io.Writer) (io.Writer, error) {
	if dst == nil {
		return nil, nil
	}

	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("start: output pipe: %w", err)
	}

	p.readers = append(p.readers, r)
	p.childEnds = append(p.childEnds, w)
	p.copiers.Go(func() { p.copyOutput(dst, r) })

	return w, nil
}

// copyOutput copies the child's output from r to dst until the output ends.
func (p *process) copyOutput(dst io.Writer, r *os.File) {
	_, err := io.Copy(dst, r)

	// Close now, so if dst fails the child gets EPIPE instead of blocking on
	// a full pipe.
	_ = r.Close()

	if err != nil && !errors.Is(err, os.ErrClosed) {
		p.copyErrOnce.Do(func() { p.copyErr = fmt.Errorf("copy output: %w", err) })
	}
}

// closeChildEnds closes our copies of the child's pipe ends.
func (p *process) closeChildEnds() {
	for _, f := range p.childEnds {
		_ = f.Close()
	}
}

// abort cleans up after a process that failed to start.
func (p *process) abort() {
	p.closeChildEnds()

	for _, f := range p.readers {
		_ = f.Close()
	}

	if p.stdin != nil {
		_ = p.stdin.Close()
	}

	p.copiers.Wait()
}

// Write sends p to the process's stdin. It is safe for concurrent use; each
// call's bytes are written contiguously.
func (p *process) Write(b []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	return p.stdin.Write(b)
}

// CloseStdin signals EOF to the process. Calling it again is a no-op.
func (p *process) CloseStdin() error {
	err := p.stdin.Close()
	if errors.Is(err, os.ErrClosed) {
		return nil
	}

	return err
}

// Wait blocks until the process exits and Stdout/Stderr are fully written.
// As soon as the process exits, Wait kills its process group, so lingering
// background children neither keep the output open nor outlive the process.
// It returns the exit code; a non-zero code is not an error. If the process
// was terminated by a signal (for example by Kill) the code is -1 and err is
// nil, unless the process was killed because the start ctx was cancelled, in
// which case err is ctx.Err(). A process that exits on its own before ctx is
// cancelled reports its real exit code and a nil error.
// If nothing else is reported, err is the first error returned by the
// caller's Stdout/Stderr writer, or exec.ErrWaitDelay if output was cut off
// because a descendant outside the process group held the pipes open.
// Wait may be called more than once; later calls return the same result.
func (p *process) Wait() (int, error) {
	p.waitOnce.Do(func() {
		err := p.cmd.Wait()
		p.exitCode = p.cmd.ProcessState.ExitCode()
		// The leader is already reaped here, so if no straggler remains its
		// pgid is briefly free and could in theory have been reused; closing
		// that window needs pidfd/waitid(WNOWAIT), beyond the standard library.
		p.reapMu.Lock()
		_ = killGroup(p.cmd.Process) // reap stragglers; ESRCH means none
		p.reaped = true
		p.reapMu.Unlock()
		p.release(p)

		joinErr := p.joinCopiers()

		p.waitErr = p.describeExit(err)
		if p.waitErr == nil {
			p.waitErr = joinErr
		}

		if p.waitErr == nil {
			p.waitErr = p.copyErr
		}
	})

	return p.exitCode, p.waitErr
}

// describeExit turns the error from cmd.Wait into the error Wait reports
// for how the process ended, or nil. See Wait.
func (p *process) describeExit(err error) error {
	var exitErr *exec.ExitError

	switch {
	case p.cmd.ProcessState != nil && p.cmd.ProcessState.Exited():
		// Real exit: the code says it all. exec reports ctx.Err() here
		// if ctx was cancelled after the process had already finished.
		if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, p.ctx.Err()) {
			return err
		}

		return nil
	case p.ctx.Err() != nil:
		return p.ctx.Err() // killed because ctx was cancelled
	case err != nil && !errors.As(err, &exitErr):
		return err
	}

	return nil
}

// joinCopiers waits for the output copiers, closing the pipes if a
// descendant outside the process group keeps them open past waitDelay.
func (p *process) joinCopiers() error {
	done := make(chan struct{})

	go func() {
		p.copiers.Wait()
		close(done)
	}()

	var err error

	select {
	case <-done:
	case <-time.After(waitDelay):
		err = exec.ErrWaitDelay // output may be truncated

		for _, f := range p.readers {
			_ = f.Close()
		}

		<-done
	}

	for _, f := range p.readers {
		_ = f.Close()
	}

	return err
}

// Kill terminates the process and its whole process group. Killing an
// already-exited process is not an error. Kill does not unblock a Stdout or
// Stderr writer that is stuck inside the caller's Write; see
// sandbox.StartRequest.
func (p *process) Kill() error {
	p.reapMu.Lock()
	defer p.reapMu.Unlock()

	if p.reaped {
		return nil
	}

	err := killGroup(p.cmd.Process)
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}

	return err
}

// killGroup sends SIGKILL to the process group led by proc.
func killGroup(proc *os.Process) error {
	err := syscall.Kill(-proc.Pid, syscall.SIGKILL)
	// ESRCH: no such group. EPERM on macOS: reported for a group whose only
	// member is an unreaped zombie. Both mean the process is already gone. On
	// other systems EPERM is a real permission failure and is returned.
	if errors.Is(err, syscall.ESRCH) || (runtime.GOOS == "darwin" && errors.Is(err, syscall.EPERM)) {
		return os.ErrProcessDone
	}

	return err
}
