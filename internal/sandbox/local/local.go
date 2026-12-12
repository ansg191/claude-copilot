// Package local is a sandbox provider that runs commands on the host.
package local

import (
	"context"
	"os"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

var _ sandbox.Provider = (*Provider)(nil)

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
// StartRequest.Env plus the host PATH, with HOME set to the sandbox dir.
type Provider struct{ cfg Config }

// NewProvider returns a Provider using cfg.
func NewProvider(cfg Config) *Provider {
	return &Provider{cfg: cfg}
}

// Create makes a fresh temp dir under Root and returns a sandbox rooted there.
func (p *Provider) Create(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	panic("TODO: create temp dir under Root and return a local sandbox (Start via exec.Cmd with StdinPipe)")
}
