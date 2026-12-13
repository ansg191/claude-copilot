package k8s

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// Starting a process takes two execs into the pod, prepareScript and then
// launchScript. Env values are secrets (tokens, API keys), so they never go
// in a command line, which the Kubernetes API server may log. Instead,
// prepareScript gets them on stdin and writes them to a file that only
// launchScript reads.

// prepareScript writes the env file ($1) from stdin, creates the working
// dir ($2), and checks that the command ($3) exists, so Start can fail
// early when it does not.
const prepareScript = `set -e
umask 077
cat > "$1"
. "$1"
mkdir -p "$2"
cd "$2"
if ! command -v "$3" > /dev/null; then
	echo "$3: command not found" >&2
	exit 127
fi`

// launchScript loads and deletes the env file ($1), moves to the working
// dir ($2), prints its PID on the first line of stdout, then becomes the
// command (the rest of the args). Kubernetes starts each exec as its own
// process group, so that PID is also the group to kill.
const launchScript = `. "$1"
rm -f "$1"
cd "$2" || exit 1
shift 2
echo "$$"
exec "$@"`

// killScript kills the process group $1. It exits with groupGoneCode if the
// group is already gone, and fails if process $1 runs but does not lead a
// group, so that Kill never reports a kill that did not happen. This form of
// kill works in both dash and busybox sh.
const killScript = `if kill -KILL "-$1" 2> /dev/null; then
	exit 0
fi
if kill -0 "$1" 2> /dev/null; then
	echo "process $1 does not lead a process group" >&2
	exit 1
fi
exit 3`

// groupGoneCode is the exit code of killScript when the group is gone.
const groupGoneCode = 3

// Start runs a process in the sandbox's pod. Rules for this provider:
//
//   - Args[0] is looked up on the PATH inside the container.
//   - req.Dir must be a relative path inside the sandbox. Absolute paths and
//     ".." escapes are rejected. The dir is created if it is missing.
//   - req.Env keys must be shell variable names: letters, digits and '_',
//     not starting with a digit. Values must not contain NUL.
//   - A nil Stdout or Stderr throws that output away.
//   - Cancelling ctx kills the process and everything it started.
//   - Start fails after Destroy.
func (s *k8sSandbox) Start(ctx context.Context, req sandbox.StartRequest) (sandbox.Process, error) {
	if len(req.Args) == 0 {
		return nil, errors.New("start: empty Args")
	}
	if s.destroyed.Load() {
		return nil, errors.New("start: sandbox destroyed")
	}

	dir, err := resolveDir(s.provider.cfg.Workdir, req.Dir)
	if err != nil {
		return nil, err
	}
	envFile, err := makeEnvFile(req.Env)
	if err != nil {
		return nil, err
	}

	envPath := "/tmp/claude-copilot-env-" + rand.Text()
	err = s.runScript(ctx, prepareScript, []string{envPath, dir, req.Args[0]}, envFile)
	if err != nil {
		s.removeEnvFile(ctx, envPath)
		return nil, fmt.Errorf("start %q: %w", req.Args[0], err)
	}

	launchArgs := append([]string{envPath, dir}, req.Args...)
	p, err := s.launch(ctx, launchArgs, req.Stdout, req.Stderr)
	if err != nil {
		s.removeEnvFile(ctx, envPath)
		return nil, fmt.Errorf("start %q: %w", req.Args[0], err)
	}
	return p, nil
}

// removeEnvFile deletes the env file, which holds secrets, after a failed
// start. On success launchScript deletes it. It is best effort: if the pod
// cannot be reached, the file goes away with the pod.
func (s *k8sSandbox) removeEnvFile(ctx context.Context, envPath string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	_ = s.runScript(ctx, `rm -f "$1"`, []string{envPath}, nil)
}

// launch runs launchScript with args and waits until it has printed its
// PID, so the returned process can be killed.
func (s *k8sSandbox) launch(ctx context.Context, args []string, stdout, stderr io.Writer) (*process, error) {
	exec, err := s.makeExecutor(makeScriptCommand(launchScript, args))
	if err != nil {
		return nil, err
	}

	stdinReader, stdinWriter := io.Pipe()
	p := &process{
		ctx:     ctx,
		sandbox: s,
		stdin:   stdinWriter,
		done:    make(chan struct{}),
	}
	pidOut := &pidWriter{out: p.recordErrors(stdout), pid: make(chan int, 1)}

	// Not ctx: when it is cancelled, the process is killed and we still
	// wait for its exit code. stopStream is only for giving up below.
	streamCtx, stopStream := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		defer stopStream()
		p.streamErr = exec.StreamWithContext(streamCtx, remotecommand.StreamOptions{
			Stdin:  stdinReader,
			Stdout: pidOut,
			Stderr: p.recordErrors(stderr),
		})
		// Make writes after the exit fail instead of blocking forever.
		_ = stdinWriter.Close()
		close(p.done)
	}()

	pid, err := waitForPID(ctx, pidOut.pid, p.done)
	if err != nil {
		stopStream()
		<-p.done // so p.streamErr is set
		return nil, errors.Join(err, p.streamErr)
	}
	p.pid = pid

	// If ctx is already cancelled, this kills the process at once.
	p.stopKillOnCancel = context.AfterFunc(ctx, func() { _ = p.Kill() })
	return p, nil
}

// waitForPID returns the PID from pids. It fails if the exec ends (done is
// closed) or ctx is cancelled before the PID arrives.
func waitForPID(ctx context.Context, pids <-chan int, done <-chan struct{}) (int, error) {
	select {
	case pid := <-pids:
		return pid, nil
	case <-done:
		// The PID is sent before done is closed, so check once more: a
		// short command may print its PID and exit at once.
		return takePID(pids, errors.New("process ended before it started"))
	case <-ctx.Done():
		// Take a PID that has arrived, so the process can still be
		// killed rather than left running.
		return takePID(pids, ctx.Err())
	}
}

// takePID returns the PID waiting in pids, or err if there is none.
func takePID(pids <-chan int, err error) (int, error) {
	select {
	case pid := <-pids:
		return pid, nil
	default:
		return 0, err
	}
}

// runScript runs a shell script in the pod to completion, with stdin as
// its stdin. A non-zero exit is an error holding the script's stderr.
func (s *k8sSandbox) runScript(ctx context.Context, script string, args []string, stdin []byte) error {
	exec, err := s.makeExecutor(makeScriptCommand(script, args))
	if err != nil {
		return err
	}

	var stderr bytes.Buffer
	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  bytes.NewReader(stdin),
		Stdout: io.Discard,
		Stderr: &stderr,
	})
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// makeScriptCommand returns the command that runs script with sh, with
// args as $1, $2, ...
func makeScriptCommand(script string, args []string) []string {
	return append([]string{"sh", "-c", script, "sh"}, args...)
}

// makeExecutor returns an executor that runs command in the sandbox's pod
// with stdin, stdout and stderr attached.
//
// It uses SPDY, and WebSockets only when SPDY cannot connect (for example
// through a proxy that does not support it). kubectl prefers WebSockets,
// but with them the API server often drops the connection without an exit
// code when a process exits while stdin is still being sent (24 of 37 runs
// of the "child ignores stdin" test, against 0 of 100 with SPDY).
func (s *k8sSandbox) makeExecutor(command []string) (remotecommand.Executor, error) {
	p := s.provider
	req := p.kube.CoreV1().RESTClient().Post().
		Namespace(p.namespace).
		Resource("pods").
		Name(s.name).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: containerName,
			Command:   command,
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)

	websocket, err := remotecommand.NewWebSocketExecutor(p.rest, "GET", req.URL().String())
	if err != nil {
		return nil, fmt.Errorf("exec: %w", err)
	}
	spdy, err := remotecommand.NewSPDYExecutor(p.rest, "POST", req.URL())
	if err != nil {
		return nil, fmt.Errorf("exec: %w", err)
	}
	return remotecommand.NewFallbackExecutor(spdy, websocket, httpstream.IsUpgradeFailure)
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

// shellName matches the names sh accepts for variables.
var shellName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// makeEnvFile turns env into a shell script of export lines, sorted by
// key, for launchScript to load.
func makeEnvFile(env map[string]string) ([]byte, error) {
	var b bytes.Buffer
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v := env[k]
		if !shellName.MatchString(k) || strings.Contains(v, "\x00") {
			return nil, fmt.Errorf("start: invalid env entry %q", k)
		}
		fmt.Fprintf(&b, "export %s=%s\n", k, quoteShell(v))
	}
	return b.Bytes(), nil
}

// quoteShell quotes s for sh. Inside single quotes only the single quote
// itself is special: it ends the quotes, adds an escaped quote, and starts
// new quotes.
func quoteShell(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// pidWriter takes the first line of the process's stdout, the PID that
// launchScript prints, and sends it on pid. Everything after it goes to out.
type pidWriter struct {
	out    io.Writer
	pid    chan int // gets one value, buffered
	line   []byte   // the first line so far
	gotPID bool
}

func (w *pidWriter) Write(b []byte) (int, error) {
	if w.gotPID {
		return w.out.Write(b)
	}

	end := bytes.IndexByte(b, '\n')
	if end < 0 {
		w.line = append(w.line, b...)
		return len(b), nil
	}

	w.line = append(w.line, b[:end]...)
	w.gotPID = true
	pid, err := strconv.Atoi(string(w.line))
	if err != nil || pid <= 1 {
		return 0, fmt.Errorf("bad PID line %q", w.line)
	}
	w.pid <- pid

	rest := b[end+1:]
	if len(rest) == 0 {
		return len(b), nil
	}
	n, err := w.out.Write(rest)
	return end + 1 + n, err
}

// process is a process running in a sandbox's pod.
type process struct {
	ctx     context.Context // Start's ctx
	sandbox *k8sSandbox
	pid     int // also its process group ID
	stdin   *io.PipeWriter

	stopKillOnCancel func() bool

	done      chan struct{} // closed when the exec stream ends
	streamErr error         // from the exec stream; set before done is closed

	outputMu  sync.Mutex
	outputErr error // first error from the caller's Stdout/Stderr writer

	killMu sync.Mutex
	killed bool // Kill stopped the process

	waitOnce sync.Once
	exitCode int
	waitErr  error
}

// recordErrors returns w, or io.Discard if w is nil, wrapped so that its
// first error is kept for Wait.
func (p *process) recordErrors(w io.Writer) io.Writer {
	if w == nil {
		w = io.Discard
	}
	return &recordingWriter{out: w, p: p}
}

// recordingWriter passes writes to out and keeps the first error in p.
type recordingWriter struct {
	out io.Writer
	p   *process
}

func (w *recordingWriter) Write(b []byte) (int, error) {
	n, err := w.out.Write(b)
	if err != nil {
		w.p.outputMu.Lock()
		if w.p.outputErr == nil {
			w.p.outputErr = fmt.Errorf("copy output: %w", err)
		}
		w.p.outputMu.Unlock()
	}
	return n, err
}

// Write sends b to the process's stdin. It is safe for concurrent use; each
// call's bytes are written contiguously. Once the process has exited, or
// stdin is closed, writes fail with an error matching syscall.EPIPE, like a
// closed pipe.
func (p *process) Write(b []byte) (int, error) {
	n, err := p.stdin.Write(b)
	if errors.Is(err, io.ErrClosedPipe) {
		err = fmt.Errorf("write stdin: %w", syscall.EPIPE)
	}
	return n, err
}

// CloseStdin signals EOF to the process. Calling it again is a no-op.
func (p *process) CloseStdin() error {
	return p.stdin.Close()
}

// Wait blocks until the process exits and Stdout/Stderr are fully written.
// It returns the exit code; a non-zero code is not an error. If the process
// was stopped by Kill the code is -1 and err is nil, unless it was killed
// because the start ctx was cancelled, in which case err is ctx.Err(). A
// process that exits on its own before ctx is cancelled reports its real
// exit code and a nil error. If nothing else is reported, err is the first
// error returned by the caller's Stdout/Stderr writer.
// Wait may be called more than once; later calls return the same result.
func (p *process) Wait() (int, error) {
	p.waitOnce.Do(p.wait)
	return p.exitCode, p.waitErr
}

// wait does the work of Wait, once.
func (p *process) wait() {
	<-p.done

	p.killMu.Lock()
	killed := p.killed
	p.killMu.Unlock()

	p.stopKillOnCancel()

	code, err := readExitCode(p.streamErr)
	switch {
	case err != nil:
		p.exitCode, p.waitErr = -1, err
	case killed && p.ctx.Err() != nil:
		p.exitCode, p.waitErr = -1, p.ctx.Err()
	case killed:
		p.exitCode, p.waitErr = -1, nil
	default:
		p.outputMu.Lock()
		p.exitCode, p.waitErr = code, p.outputErr
		p.outputMu.Unlock()
	}
}

// readExitCode turns the error from an exec stream into an exit code. A
// command that exits non-zero shows up as an ExitError; any other error
// means the stream itself failed.
func readExitCode(streamErr error) (int, error) {
	if streamErr == nil {
		return 0, nil
	}
	if exitErr, ok := errors.AsType[utilexec.ExitError](streamErr); ok {
		return exitErr.ExitStatus(), nil
	}
	return -1, fmt.Errorf("exec: %w", streamErr)
}

// Kill sends SIGKILL to the process and everything it started. Killing a
// process that has already exited is not an error. Kill does not unblock a
// Stdout or Stderr writer that is stuck inside the caller's Write; see
// sandbox.StartRequest.
func (p *process) Kill() error {
	p.killMu.Lock()
	defer p.killMu.Unlock()

	// Once the exec has ended, the process has exited, and its PID may
	// already belong to another process.
	select {
	case <-p.done:
		return nil
	default:
	}

	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	err := p.sandbox.runScript(ctx, killScript, []string{strconv.Itoa(p.pid)}, nil)
	if exitErr, ok := errors.AsType[utilexec.ExitError](err); ok && exitErr.ExitStatus() == groupGoneCode {
		return nil // it exited on its own just now
	}
	if err != nil {
		return fmt.Errorf("kill: %w", err)
	}

	p.killed = true
	return nil
}
