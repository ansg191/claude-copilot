// Package sandbox defines the abstraction for isolated working directories
// where the agent and git commands run.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"syscall"
)

// Provider creates sandboxes. Implementations: local (dev, no isolation),
// docker (a container per process), k8s (a pod per sandbox, via
// agent-sandbox), openshell (a sandbox per job, via an OpenShell gateway).
// Provider-wide settings (image, policy, limits, root dir) belong to each
// provider's own Config, not to Spec.
type Provider interface {
	// Create makes a new sandbox for one job.
	Create(ctx context.Context, spec Spec) (Sandbox, error)
}

// Spec holds per-job sandbox settings.
type Spec struct {
	// Secrets are env vars, such as tokens, that every process in the
	// sandbox gets. A provider that can keep the real values out of the
	// sandbox does so (openshell); the others add them to each process's
	// env (see AddSecrets). StartRequest.Env should not set the same keys.
	Secrets map[string]string
}

// AddSecrets returns env with secrets added, for providers that pass
// secrets as plain env. A key in both keeps its value from env.
func AddSecrets(env, secrets map[string]string) map[string]string {
	if len(secrets) == 0 {
		return env
	}

	out := maps.Clone(secrets)
	maps.Copy(out, env)

	return out
}

// Sandbox is an isolated working directory where processes run. The agent
// session is one long-lived process; git commands are short ones (see Run).
//
// Files in the working directory persist across Start calls until Destroy:
// the runner clones the repo with several git commands, then starts the
// agent in that clone. Nothing else needs to persist (processes, env, HOME,
// files outside the working directory). For a container provider, that
// means one container per sandbox with Start as an exec into it, or at
// least a volume per sandbox mounted at the working directory.
type Sandbox interface {
	// Start launches a process inside the sandbox. It runs until it exits,
	// ctx is cancelled, or Process.Kill is called.
	Start(ctx context.Context, req *StartRequest) (Process, error)
	// Destroy releases the sandbox and everything in it.
	Destroy(ctx context.Context) error
}

// StartRequest describes one process to launch in a sandbox.
type StartRequest struct {
	Args   []string          // argv; Args[0] resolved inside the sandbox
	Dir    string            // relative to the sandbox workdir; "" = workdir
	Env    map[string]string // env for this process; providers add only a minimal PATH/HOME, never the host env
	Stdout io.Writer         // nil = discard; must not block forever, see Process
	Stderr io.Writer         // nil = discard; must not block forever, see Process
}

// Process is a process running in a sandbox. Write sends bytes to its stdin
// and CloseStdin signals EOF; the caller owns closing stdin. Wait returns
// after the process exits AND every write to Stdout/Stderr has returned.
// Providers never close those writers: the caller owns closing them (for an
// io.Pipe, close the write end after Wait returns). Stdout/Stderr writers
// must not block indefinitely: Kill and ctx cancellation stop the process
// but cannot interrupt a Write stuck in the caller's code, so a caller that
// stops reading must unblock its writer (for example PipeReader.CloseWithError)
// before relying on Wait. Remote providers map this onto their exec stream.
type Process interface {
	io.Writer
	CloseStdin() error
	Wait() (exitCode int, err error)
	Kill() error
}

// ExecRequest describes one short command for Run.
type ExecRequest struct {
	Args  []string
	Dir   string
	Env   map[string]string
	Stdin []byte
}

// ExecResult is the outcome of Run.
type ExecResult struct {
	Stdout, Stderr []byte
	ExitCode       int
}

// Run runs one short command to completion: Start with buffered
// Stdout/Stderr, Write req.Stdin, CloseStdin, Wait. It is a helper over any
// Sandbox, not part of the provider interface.
//
// A non-zero exit code is not an error: it is returned in ExitCode with a
// nil error. The error is non-nil only when the command could not be run to
// completion: Start failed (zero ExecResult), writing stdin failed, or Wait
// failed (for example ctx was cancelled). In the last two cases the result
// holds whatever output was captured. A child that exits without reading all
// of Stdin (a broken pipe) is not an error.
func Run(ctx context.Context, sb Sandbox, req ExecRequest) (ExecResult, error) {
	var stdout, stderr bytes.Buffer

	proc, err := sb.Start(ctx, &StartRequest{
		Args:   req.Args,
		Dir:    req.Dir,
		Env:    req.Env,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		return ExecResult{}, err
	}

	var writeErr error

	if len(req.Stdin) > 0 {
		if _, err := proc.Write(req.Stdin); err != nil && !errors.Is(err, syscall.EPIPE) {
			writeErr = fmt.Errorf("write stdin: %w", err)
			_ = proc.Kill()
		}
	}

	if err := proc.CloseStdin(); err != nil && writeErr == nil && !errors.Is(err, syscall.EPIPE) {
		writeErr = fmt.Errorf("close stdin: %w", err)
		_ = proc.Kill()
	}

	code, err := proc.Wait()

	res := ExecResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: code}
	if writeErr != nil {
		return res, writeErr
	}

	return res, err
}
