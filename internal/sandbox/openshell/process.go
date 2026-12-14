package openshell

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"

	dm "github.com/ai-openshell/sdk-go/proto/datamodelv1"
	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// envReader is the shell script every process starts with. Its args are an
// end line, then the command. It reads lines from stdin up to the end
// line, runs them (they export the env, see makeEnvScript), then execs the
// command. read takes one byte at a time from a pipe, so the rest of stdin
// is left for the command.
//
// The env goes over stdin because the gateway logs the start of every
// command it runs, and puts the env it is given at the very start.
const envReader = `end=$1; shift; env=
while IFS= read -r line; do
	if [ "$line" = "$end" ]; then eval "$env"; exec "$@"; fi
	env="$env$line
"
done
exit 125`

// envKey matches env keys that work with the shell's export.
var envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// maxStdinChunk caps the stdin bytes in one message to the gateway, which
// rejects messages over 4 MiB.
const maxStdinChunk = 64 << 10

// Start runs a process in the sandbox through the gateway. Rules for this
// provider:
//
//   - Args[0] is looked up on the PATH inside the sandbox. A command that is
//     not found does not fail Start: the process exits with code 127, like
//     in a shell.
//   - req.Dir must be a relative path inside the sandbox. A Dir that does
//     not exist does not fail Start either: the process exits non-zero.
//   - req.Env keys must be shell variable names, and values must not hold a
//     NUL byte.
//   - A nil Stdout or Stderr throws that output away.
//   - Cancelling ctx kills the process and everything it started.
//   - Start fails after Destroy.
func (s *openshellSandbox) Start(ctx context.Context, req *sandbox.StartRequest) (sandbox.Process, error) {
	if len(req.Args) == 0 {
		return nil, errors.New("start: empty Args")
	}

	if s.destroyed.Load() {
		return nil, errors.New("start: sandbox destroyed")
	}

	if req.Dir != "" && !filepath.IsLocal(req.Dir) {
		return nil, fmt.Errorf("start: dir %q escapes the sandbox", req.Dir)
	}

	for k, v := range req.Env {
		if !envKey.MatchString(k) {
			return nil, fmt.Errorf("start: bad env key %q", k)
		}

		if strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("start: env %s holds a NUL byte", k)
		}
	}

	// A random end line cannot turn up inside an env value by chance.
	end := rand.Text()
	command := append([]string{"sh", "-c", envReader, "sh", end}, req.Args...)
	start := &pb.ExecSandboxRequest{
		WorkspaceScope: &dm.WorkspaceSelector{
			Selection: &dm.WorkspaceSelector_Workspace{Workspace: s.provider.workspace},
		},
		Sandbox: s.name,
		Command: command,
		Workdir: filepath.ToSlash(req.Dir),
		// Run the command with a plain shell, not a login shell that reads
		// the image's profile files first.
		NoLoginShell: true,
	}

	// When the stream ends early, the gateway kills the process and
	// everything it started.
	streamCtx, cancel := context.WithCancel(ctx)

	stream, err := openExec(streamCtx, s.provider.exec, start, makeEnvScript(req.Env, end))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("start %q: %w", req.Args[0], err)
	}

	p := &process{
		ctx:      ctx,
		cancel:   cancel,
		stream:   stream,
		done:     make(chan struct{}),
		exitCode: -1,
	}
	go p.receive(orDiscard(req.Stdout), orDiscard(req.Stderr))

	return p, nil
}

// openExec starts an exec stream and sends the start message and the env
// script. It waits for the gateway's response headers, so an error the
// gateway finds before running anything (no such sandbox, bad
// credentials) fails here rather than in Wait.
func openExec(ctx context.Context, client pb.OpenShellClient, start *pb.ExecSandboxRequest, envScript []byte) (grpc.BidiStreamingClient[pb.ExecSandboxInput, pb.ExecSandboxEvent], error) {
	stream, err := client.ExecSandboxInteractive(ctx)
	if err != nil {
		return nil, err
	}

	err = stream.Send(&pb.ExecSandboxInput{Payload: &pb.ExecSandboxInput_Start{Start: start}})
	if err == nil {
		err = stream.Send(&pb.ExecSandboxInput{Payload: &pb.ExecSandboxInput_Stdin{Stdin: envScript}})
	}
	// Send returns io.EOF when the stream has already ended; its status
	// comes from the receiving side.
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	md, err := stream.Header()
	if err != nil {
		return nil, err
	}

	if md == nil {
		// The stream ended without headers; RecvMsg returns its status.
		return nil, stream.RecvMsg(nil)
	}

	return stream, nil
}

// makeEnvScript returns the lines envReader reads: one export per env
// var, then the end line.
func makeEnvScript(env map[string]string, end string) []byte {
	var b strings.Builder
	for k, v := range env {
		fmt.Fprintf(&b, "export %s=%s\n", k, quoteShell(v))
	}

	b.WriteString(end)
	b.WriteByte('\n')

	return []byte(b.String())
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

// process is a process running in a sandbox, started through the gateway.
type process struct {
	ctx    context.Context    // Start's ctx
	cancel context.CancelFunc // ends the stream, and with it the process
	stream grpc.BidiStreamingClient[pb.ExecSandboxInput, pb.ExecSandboxEvent]

	// sendMu makes Write and CloseStdin take turns: gRPC does not allow
	// sending on a stream from two goroutines at once.
	sendMu      sync.Mutex
	stdinClosed bool // guarded by sendMu

	// Set by receive before it closes done.
	done      chan struct{}
	exited    bool  // the gateway reported the exit code
	exitCode  int   // valid if exited
	streamErr error // the stream failed before the exit code came
	outputErr error // first error from the caller's Stdout/Stderr writer

	killMu sync.Mutex
	killed bool // Kill stopped the process

	waitOnce sync.Once
	waitCode int
	waitErr  error
}

// receive copies the process's output to stdout and stderr until the
// stream ends, then closes p.done.
func (p *process) receive(stdout, stderr io.Writer) {
	defer close(p.done)
	defer p.cancel() // frees the stream's resources

	for {
		event, err := p.stream.Recv()
		if err != nil {
			if !p.exited {
				p.streamErr = err
			}

			return
		}

		switch payload := event.Payload.(type) {
		case *pb.ExecSandboxEvent_Stdout:
			p.writeOutput(stdout, payload.Stdout.GetData())
		case *pb.ExecSandboxEvent_Stderr:
			p.writeOutput(stderr, payload.Stderr.GetData())
		case *pb.ExecSandboxEvent_Exit:
			p.exited = true
			p.exitCode = int(payload.Exit.GetExitCode())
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
	p.sendMu.Lock()
	defer p.sendMu.Unlock()

	if p.stdinClosed || p.isDone() {
		return 0, fmt.Errorf("write stdin: %w", syscall.EPIPE)
	}

	written := 0
	for written < len(b) {
		chunk := b[written:min(len(b), written+maxStdinChunk)]

		err := p.stream.Send(&pb.ExecSandboxInput{Payload: &pb.ExecSandboxInput_Stdin{Stdin: chunk}})
		if errors.Is(err, io.EOF) || p.isDone() {
			// The stream has ended: the process exited, or was killed.
			err = syscall.EPIPE
		}

		if err != nil {
			return written, fmt.Errorf("write stdin: %w", err)
		}

		written += len(chunk)
	}

	return written, nil
}

// isDone reports whether the stream has ended.
func (p *process) isDone() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// CloseStdin signals EOF to the process. Calling it again, or after the
// process has exited, is a no-op.
func (p *process) CloseStdin() error {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()

	if p.stdinClosed {
		return nil
	}

	p.stdinClosed = true
	if err := p.stream.CloseSend(); err != nil {
		return fmt.Errorf("close stdin: %w", err)
	}

	return nil
}

// Wait blocks until the process exits and Stdout/Stderr are fully written.
// It returns the exit code; a non-zero code is not an error. A process
// that exits on its own reports its real exit code, and err is the first
// error returned by the caller's Stdout/Stderr writer, if any. Otherwise
// the code is -1, and err is ctx.Err() if the start ctx was cancelled, nil
// if Kill stopped the process, or else what broke the stream. Wait may be
// called more than once; later calls return the same result.
//
// After Kill or a cancelled ctx, Wait returns once the stream is closed.
// The gateway then kills the process, a moment later.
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
	case p.exited:
		p.waitCode, p.waitErr = p.exitCode, p.outputErr
	case p.ctx.Err() != nil:
		p.waitCode, p.waitErr = -1, p.ctx.Err()
	case killed:
		p.waitCode, p.waitErr = -1, nil
	default:
		p.waitCode, p.waitErr = -1, fmt.Errorf("process stream: %w", p.streamErr)
	}
}

// Kill stops the process and everything it started, by closing its
// stream: the gateway then sends them SIGKILL. Kill returns without
// waiting for that. Killing a process that has already exited is not an
// error. Kill does not unblock a Stdout or Stderr writer that is stuck
// inside the caller's Write; see sandbox.StartRequest.
func (p *process) Kill() error {
	p.killMu.Lock()
	defer p.killMu.Unlock()

	if p.isDone() {
		return nil
	}

	p.killed = true
	p.cancel()

	return nil
}
