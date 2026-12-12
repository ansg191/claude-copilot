// Package sandbox defines the abstraction for isolated working directories
// where the agent and git commands run.
package sandbox

import (
	"context"
	"io"
)

// Provider creates sandboxes. Implementations: local (dev, no isolation);
// later openshell, docker, ... Provider-wide settings (image, policy, limits,
// root dir) belong to each provider's own Config, not to Spec.
type Provider interface {
	// Create makes a new sandbox for one job.
	Create(ctx context.Context, spec Spec) (Sandbox, error)
}

// Spec holds per-job sandbox settings. It is empty for now and is where
// job-scoped knobs go later (for example per-job network allow-lists).
type Spec struct{}

// Sandbox is an isolated working directory where processes run. The agent
// session is one long-lived process; git commands are short ones (see Run).
type Sandbox interface {
	// Start launches a process inside the sandbox. It runs until it exits,
	// ctx is cancelled, or Process.Kill is called.
	Start(ctx context.Context, req StartRequest) (Process, error)
	// Destroy releases the sandbox and everything in it.
	Destroy(ctx context.Context) error
}

// StartRequest describes one process to launch in a sandbox.
type StartRequest struct {
	Args   []string          // argv; Args[0] resolved inside the sandbox
	Dir    string            // relative to the sandbox workdir; "" = workdir
	Env    map[string]string // env for this process; providers add only a minimal PATH/HOME, never the host env
	Stdout io.Writer         // nil = discard
	Stderr io.Writer         // nil = discard
}

// Process is a process running in a sandbox. Write sends bytes to its stdin
// and CloseStdin signals EOF; the caller owns closing stdin. Wait returns
// after the process exits AND Stdout/Stderr have been fully written, so a
// reader of Stdout sees EOF no later than Wait returns. Remote providers map
// this onto their exec stream.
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
func Run(ctx context.Context, sb Sandbox, req ExecRequest) (ExecResult, error) {
	panic("TODO: start, feed stdin, close stdin, wait, return buffered output")
}
