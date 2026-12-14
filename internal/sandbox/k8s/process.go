package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	agentsandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// Start runs a process in the sandbox through sandboxd. Rules for this
// provider:
//
//   - Args[0] is looked up on the PATH inside the container. A command that
//     is not found does not fail Start: the process exits with code 127,
//     like in a shell.
//   - req.Dir must be a relative path inside the sandbox, and must exist.
//   - req.Env keys must not be empty or contain '='.
//   - A nil Stdout or Stderr throws that output away.
//   - Cancelling ctx kills the process and everything it started.
//   - Start fails after Destroy.
func (s *k8sSandbox) Start(ctx context.Context, req *sandbox.StartRequest) (sandbox.Process, error) {
	if len(req.Args) == 0 {
		return nil, errors.New("start: empty Args")
	}

	if s.destroyed.Load() {
		return nil, errors.New("start: sandbox destroyed")
	}

	if req.Dir != "" && !filepath.IsLocal(req.Dir) {
		return nil, fmt.Errorf("start: dir %q escapes the sandbox", req.Dir)
	}

	// sandboxd sends the env over gRPC, so secrets never show up in a
	// command line.
	opts := []agentsandbox.CallOption{agentsandbox.WithEnv(sandbox.AddSecrets(req.Env, s.secrets))}
	if req.Dir != "" {
		opts = append(opts, agentsandbox.WithWorkingDir(filepath.ToSlash(req.Dir)))
	}
	// When ctx is cancelled, the stream closes and sandboxd kills the
	// process and everything it started.
	handle, err := s.sb.Commands().Start(ctx, makeShellCommand(req.Args), opts...)
	if err != nil {
		return nil, fmt.Errorf("start %q: %w", req.Args[0], err)
	}

	p := &process{
		ctx:      ctx,
		handle:   handle,
		done:     make(chan struct{}),
		exitCode: -1,
	}
	go p.receive(orDiscard(req.Stdout), orDiscard(req.Stderr))

	return p, nil
}

// makeShellCommand turns args into a shell command that runs them. The SDK
// runs every command with "sh -c", so each arg is quoted, and exec makes
// the command replace the shell.
func makeShellCommand(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = quoteShell(arg)
	}

	return "exec " + strings.Join(quoted, " ")
}

// quoteShell quotes s for sh. Inside single quotes only the single quote
// itself is special: it ends the quotes, adds an escaped quote, and starts
// new quotes.
func quoteShell(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// orDiscard returns w, or io.Discard if w is nil.
func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}

	return w
}

// process is a process running in a sandbox, started through sandboxd.
type process struct {
	ctx    context.Context // Start's ctx
	handle *agentsandbox.ProcessHandle

	stdinClosed atomic.Bool

	// Set by receive before it closes done.
	done      chan struct{}
	exited    bool  // sandboxd reported the exit code
	exitCode  int   // valid if exited
	streamErr error // the stream failed before the exit code came
	outputErr error // first error from the caller's Stdout/Stderr writer

	killMu sync.Mutex
	killed bool // Kill stopped the process

	waitOnce sync.Once
	waitCode int
	waitErr  error
}

// receive copies the process's output to stdout and stderr until sandboxd
// reports its exit, then closes p.done.
func (p *process) receive(stdout, stderr io.Writer) {
	defer close(p.done)
	defer p.handle.Close()

	for {
		event, err := p.handle.Recv()
		if errors.Is(err, io.EOF) {
			return
		}

		if err != nil {
			if !p.exited {
				p.streamErr = err
			}

			return
		}

		switch event.Type {
		case agentsandbox.ProcessEventStdout:
			p.writeOutput(stdout, event.Data)
		case agentsandbox.ProcessEventStderr:
			p.writeOutput(stderr, event.Data)
		case agentsandbox.ProcessEventExit:
			p.exited = true
			p.exitCode = event.ExitCode
		}
	}
}

// writeOutput writes b to w and keeps the first error for Wait. Output
// after an error is still offered to w, which most likely fails again.
func (p *process) writeOutput(w io.Writer, b []byte) {
	_, err := w.Write(b)
	if err != nil && p.outputErr == nil {
		p.outputErr = fmt.Errorf("copy output: %w", err)
	}
}

// Write sends b to the process's stdin. It is safe for concurrent use; each
// call's bytes are written contiguously. Once the process has exited, or
// stdin is closed, writes fail with an error matching syscall.EPIPE, like a
// closed pipe.
func (p *process) Write(b []byte) (int, error) {
	if p.stdinClosed.Load() {
		return 0, fmt.Errorf("write stdin: %w", syscall.EPIPE)
	}

	if err := p.handle.WriteStdin(p.ctx, b); err != nil {
		if isGone(err) || isBrokenPipe(err) {
			err = syscall.EPIPE
		}

		return 0, fmt.Errorf("write stdin: %w", err)
	}

	return len(b), nil
}

// CloseStdin signals EOF to the process. Calling it again, or after the
// process has exited, is a no-op.
func (p *process) CloseStdin() error {
	if p.stdinClosed.Swap(true) {
		return nil
	}

	err := p.handle.CloseStdin(p.ctx)
	if err != nil && !isGone(err) && !isStdinAlreadyClosed(err) {
		return fmt.Errorf("close stdin: %w", err)
	}

	return nil
}

// isGone reports whether err says the process has already exited.
func isGone(err error) bool {
	return status.Code(err) == codes.NotFound
}

// isStdinAlreadyClosed reports whether err says sandboxd had already closed
// the process's stdin, which it does as soon as the process exits.
func isStdinAlreadyClosed(err error) bool {
	return status.Code(err) == codes.Internal && strings.Contains(err.Error(), "file already closed")
}

// isBrokenPipe reports whether err says the process closed its stdin.
// sandboxd only passes on the text of the write error.
func isBrokenPipe(err error) bool {
	return status.Code(err) == codes.Internal && strings.Contains(err.Error(), "broken pipe")
}

// Wait blocks until the process exits and Stdout/Stderr are fully written.
// It returns the exit code; a non-zero code is not an error. If the start
// ctx was cancelled before the process exited, the code is -1 and err is
// ctx.Err(). If the process was stopped by Kill, the code is -1 and err is
// nil. A process that exits on its own reports its real exit code, and err
// is the first error returned by the caller's Stdout/Stderr writer, if any.
// Wait may be called more than once; later calls return the same result.
func (p *process) Wait() (int, error) {
	p.waitOnce.Do(p.wait)
	return p.waitCode, p.waitErr
}

// wait does the work of Wait, once.
func (p *process) wait() {
	<-p.done

	p.killMu.Lock()
	killed := p.killed
	p.killMu.Unlock()

	switch {
	case !p.exited && p.ctx.Err() != nil:
		p.waitCode, p.waitErr = -1, p.ctx.Err()
	case killed:
		p.waitCode, p.waitErr = -1, nil
	case !p.exited:
		p.waitCode, p.waitErr = -1, fmt.Errorf("process stream: %w", p.streamErr)
	default:
		p.waitCode, p.waitErr = p.exitCode, p.outputErr
	}
}

// Kill sends SIGKILL to the process and everything it started. Killing a
// process that has already exited is not an error. Kill does not unblock a
// Stdout or Stderr writer that is stuck inside the caller's Write; see
// sandbox.StartRequest.
func (p *process) Kill() error {
	p.killMu.Lock()
	defer p.killMu.Unlock()

	select {
	case <-p.done:
		return nil
	default:
	}

	if p.ctx.Err() != nil {
		return nil // sandboxd kills it when the stream closes
	}

	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	err := p.handle.SendSignal(ctx, agentsandbox.SignalSIGKILL)
	if isGone(err) {
		return nil // it exited on its own just now
	}

	if err != nil {
		return fmt.Errorf("kill: %w", err)
	}

	p.killed = true

	return nil
}
