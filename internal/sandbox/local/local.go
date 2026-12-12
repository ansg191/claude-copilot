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
// StartRequest.Env plus the host PATH, with HOME set to the sandbox dir;
// HOME is always the sandbox dir, even if StartRequest.Env sets it; PATH may
// be overridden by StartRequest.Env. Each process runs in its own process
// group; Kill, ctx cancellation and Wait (once the process has exited) signal
// the whole group, so subprocesses it spawned never outlive it (Unix only).
type Provider struct{ cfg Config }

// NewProvider returns a Provider using cfg.
func NewProvider(cfg Config) *Provider {
	return &Provider{cfg: cfg}
}

// Create makes a fresh temp dir under Root and returns a sandbox rooted there.
func (p *Provider) Create(ctx context.Context, _ sandbox.Spec) (sandbox.Sandbox, error) {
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
	return &localSandbox{dir: abs, procs: map[*process]struct{}{}}, nil
}

// localSandbox is a sandbox backed by a directory on the host.
type localSandbox struct {
	dir string

	mu        sync.Mutex
	destroyed bool
	procs     map[*process]struct{} // live processes, killed by Destroy
}

// Start launches req.Args[0] with the sandbox dir (or req.Dir inside it) as
// working directory. Args[0] is resolved against the host PATH; a PATH in
// req.Env does not affect that lookup. Start fails after Destroy, and for
// env keys that are empty or contain '=' or NUL. Dir must be
// a local relative path: absolute paths and ".." escapes are rejected.
// Symlinks inside the sandbox are not checked. A nil Stdout/Stderr discards
// that stream. ctx cancellation kills the process and its process group.
func (s *localSandbox) Start(ctx context.Context, req sandbox.StartRequest) (sandbox.Process, error) {
	if len(req.Args) == 0 {
		return nil, errors.New("start: empty Args")
	}
	dir, err := resolveDir(s.dir, req.Dir)
	if err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, req.Args[0], req.Args[1:]...)
	cmd.Dir = dir
	env, err := makeEnv(s.dir, req.Env)
	if err != nil {
		return nil, err
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process) }

	// Output goes through our own pipes and copy goroutines (rather than
	// exec's) so Wait can kill the process group before joining the copiers.
	// A nil writer leaves the stream at /dev/null.
	p := &process{ctx: ctx, cmd: cmd, release: func(p *process) {
		s.mu.Lock()
		delete(s.procs, p)
		s.mu.Unlock()
	}}
	var childEnds []*os.File
	closeAll := func() {
		for _, f := range childEnds {
			_ = f.Close()
		}
		for _, f := range p.readers {
			_ = f.Close()
		}
	}
	for _, o := range []struct {
		dst io.Writer
		set *io.Writer
	}{{req.Stdout, &cmd.Stdout}, {req.Stderr, &cmd.Stderr}} {
		if o.dst == nil {
			continue
		}
		pr, pw, err := os.Pipe()
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("start: output pipe: %w", err)
		}
		*o.set = pw
		childEnds = append(childEnds, pw)
		p.readers = append(p.readers, pr)
		p.copiers.Go(func() {
			_, err := io.Copy(o.dst, pr)
			// Close now so a failing writer gives the child EPIPE instead of
			// leaving it blocked on a full pipe.
			_ = pr.Close()
			if err != nil && !errors.Is(err, os.ErrClosed) {
				p.copyErrOnce.Do(func() { p.copyErr = fmt.Errorf("copy output: %w", err) })
			}
		})
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("start: stdin pipe: %w", err)
	}
	p.stdin = stdin
	s.mu.Lock() // held across Start so Destroy cannot miss the new process
	if s.destroyed {
		s.mu.Unlock()
		closeAll()
		p.copiers.Wait()
		return nil, errors.New("start: sandbox destroyed")
	}
	err = cmd.Start()
	if err == nil {
		s.procs[p] = struct{}{}
	}
	s.mu.Unlock()
	for _, f := range childEnds { // the child holds its own copies now
		_ = f.Close()
	}
	if err != nil {
		for _, f := range p.readers {
			_ = f.Close()
		}
		p.copiers.Wait()
		return nil, fmt.Errorf("start %q: %w", req.Args[0], err)
	}
	return p, nil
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

	readers []*os.File // read ends of the output pipes
	copiers sync.WaitGroup
	release func(*process) // unregisters from the sandbox once reaped

	copyErrOnce sync.Once
	copyErr     error // first error from the caller's Stdout/Stderr writer

	reapMu sync.Mutex
	reaped bool // leader reaped and group swept: never signal the pgid again

	writeMu sync.Mutex // serializes Write so concurrent writes do not interleave

	waitOnce sync.Once
	exitCode int
	waitErr  error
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
		defer func() {
			if p.waitErr == nil {
				if joinErr != nil {
					p.waitErr = joinErr
				} else {
					p.waitErr = p.copyErr
				}
			}
		}()
		var exitErr *exec.ExitError
		switch {
		case p.cmd.ProcessState != nil && p.cmd.ProcessState.Exited():
			// Real exit: the code says it all. exec reports ctx.Err() here
			// if ctx was cancelled after the process had already finished.
			if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, p.ctx.Err()) {
				p.waitErr = err
			}
		case p.ctx.Err() != nil:
			p.waitErr = p.ctx.Err() // killed because ctx was cancelled
		case err != nil && !errors.As(err, &exitErr):
			p.waitErr = err
		}
	})
	return p.exitCode, p.waitErr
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
