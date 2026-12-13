// Package openshell is a sandbox provider that runs each sandbox through an
// OpenShell gateway (https://github.com/NVIDIA/OpenShell). The gateway
// creates the sandbox from a workload template, and processes run in it
// over the gateway's exec API.
package openshell

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/oidc"
	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

var (
	_ sandbox.Provider = (*Provider)(nil)
	_ sandbox.Sandbox  = (*openshellSandbox)(nil)
	_ sandbox.Process  = (*process)(nil)
)

// label marks every sandbox this provider creates. To clean up after a
// crash, list them with
//
//	openshell sandbox list --label-selector claude-copilot.sandbox
//
// and delete each one with openshell sandbox delete.
const label = "claude-copilot.sandbox"

// readyTimeout bounds how long Create waits for a sandbox to be ready. A
// new sandbox may first pull its image, which can be slow.
const readyTimeout = 5 * time.Minute

// cleanupTimeout bounds deleting a sandbox when Create fails, since the
// caller's ctx may already be cancelled.
const cleanupTimeout = 30 * time.Second

// Config holds settings for the openshell provider. Set at most one of
// Token and the OIDC settings; with neither, calls carry no credentials,
// which only a gateway that allows unauthenticated users accepts.
type Config struct {
	Gateway   string // SANDBOX_OPENSHELL_GATEWAY, required: host:port or https://host:port for TLS, http://host:port for plaintext
	Template  string // SANDBOX_OPENSHELL_TEMPLATE, required: the workload template to create sandboxes from
	Workspace string // SANDBOX_OPENSHELL_WORKSPACE, default "default"
	CAFile    string // SANDBOX_OPENSHELL_CA_FILE, default the system roots: the CA that signed the gateway's certificate

	Token string // SANDBOX_OPENSHELL_TOKEN: a bearer token, sent as is

	OIDCIssuer       string // SANDBOX_OPENSHELL_OIDC_ISSUER: get tokens from this issuer with the client credentials grant
	OIDCClientID     string // SANDBOX_OPENSHELL_OIDC_CLIENT_ID
	OIDCClientSecret string // SANDBOX_OPENSHELL_OIDC_CLIENT_SECRET
	OIDCAudience     string // SANDBOX_OPENSHELL_OIDC_AUDIENCE, default none
	OIDCScopes       string // SANDBOX_OPENSHELL_OIDC_SCOPES, default none: space-separated
}

// LoadConfig reads the openshell provider config from the environment.
func LoadConfig() (Config, error) {
	cfg := Config{
		Gateway:          os.Getenv("SANDBOX_OPENSHELL_GATEWAY"),
		Template:         os.Getenv("SANDBOX_OPENSHELL_TEMPLATE"),
		Workspace:        os.Getenv("SANDBOX_OPENSHELL_WORKSPACE"),
		CAFile:           os.Getenv("SANDBOX_OPENSHELL_CA_FILE"),
		Token:            os.Getenv("SANDBOX_OPENSHELL_TOKEN"),
		OIDCIssuer:       os.Getenv("SANDBOX_OPENSHELL_OIDC_ISSUER"),
		OIDCClientID:     os.Getenv("SANDBOX_OPENSHELL_OIDC_CLIENT_ID"),
		OIDCClientSecret: os.Getenv("SANDBOX_OPENSHELL_OIDC_CLIENT_SECRET"),
		OIDCAudience:     os.Getenv("SANDBOX_OPENSHELL_OIDC_AUDIENCE"),
		OIDCScopes:       os.Getenv("SANDBOX_OPENSHELL_OIDC_SCOPES"),
	}
	if cfg.Gateway == "" {
		return Config{}, errors.New("SANDBOX_OPENSHELL_GATEWAY is not set")
	}
	if cfg.Template == "" {
		return Config{}, errors.New("SANDBOX_OPENSHELL_TEMPLATE is not set")
	}
	return cfg, nil
}

// Provider creates one sandbox per job from a workload template.
//
// The operator sets the sandbox up: the template holds the image,
// environment and resources, and the policy (network and filesystem
// access) comes from the gateway's global policy or the image. This
// provider sets neither.
type Provider struct {
	client    *v1.Client         // creates and deletes sandboxes
	exec      pb.OpenShellClient // runs processes; see dialExec
	template  string
	workspace string
}

// NewProvider connects to the gateway and returns a Provider using cfg. It
// does not call the gateway yet.
func NewProvider(_ context.Context, cfg Config) (*Provider, error) {
	if cfg.Gateway == "" {
		return nil, errors.New("openshell sandbox: empty gateway")
	}
	if cfg.Template == "" {
		return nil, errors.New("openshell sandbox: empty template")
	}
	workspace := cfg.Workspace
	if workspace == "" {
		workspace = "default"
	}

	auth, err := makeAuth(cfg)
	if err != nil {
		return nil, fmt.Errorf("openshell sandbox: %w", err)
	}
	var tlsConfig *v1.TLSConfig
	if cfg.CAFile != "" {
		tlsConfig = &v1.TLSConfig{CAFile: cfg.CAFile}
	}
	client, err := v1.NewClient(v1.Config{Address: cfg.Gateway, Auth: auth, TLS: tlsConfig})
	if err != nil {
		return nil, fmt.Errorf("openshell sandbox: %w", err)
	}
	conn, err := dialExec(cfg.Gateway, cfg.CAFile, auth)
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("openshell sandbox: %w", err)
	}
	return &Provider{
		client:    client,
		exec:      pb.NewOpenShellClient(conn),
		template:  cfg.Template,
		workspace: workspace,
	}, nil
}

// makeAuth returns the credentials cfg asks for.
func makeAuth(cfg Config) (v1.AuthProvider, error) {
	useOIDC := cfg.OIDCIssuer != "" || cfg.OIDCClientID != "" || cfg.OIDCClientSecret != ""
	switch {
	case cfg.Token != "" && useOIDC:
		return nil, errors.New("set either a token or OIDC client credentials, not both")
	case cfg.Token != "":
		return v1.StaticToken(cfg.Token), nil
	case useOIDC:
		opts := []oidc.LoginOption{
			oidc.WithIssuer(cfg.OIDCIssuer),
			oidc.WithClientID(cfg.OIDCClientID),
			oidc.WithClientSecret(cfg.OIDCClientSecret),
		}
		if cfg.OIDCAudience != "" {
			opts = append(opts, oidc.WithAudience(cfg.OIDCAudience))
		}
		if cfg.OIDCScopes != "" {
			opts = append(opts, oidc.WithScopes(strings.Fields(cfg.OIDCScopes)...))
		}
		return oidc.NewClientCredentialsAuth(opts...)
	default:
		return v1.NoAuth(), nil
	}
}

// dialExec opens a second connection to the gateway, for running
// processes. The SDK's own exec sessions always ask for a terminal, which
// mixes stderr into stdout and echoes stdin back, so processes are run
// with the gateway's generated client instead. The SDK keeps its
// connection to itself, so this one is set up the same way: plaintext for
// an http:// address, TLS otherwise.
func dialExec(address, caFile string, auth v1.AuthProvider) (*grpc.ClientConn, error) {
	var creds credentials.TransportCredentials
	if plain, ok := strings.CutPrefix(address, "http://"); ok {
		if auth.RequireTransportSecurity() {
			return nil, errors.New("credentials need TLS, but the gateway address is http://")
		}
		address = plain
		creds = insecure.NewCredentials()
	} else {
		address = strings.TrimPrefix(address, "https://")
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, fmt.Errorf("read CA file: %w", err)
			}
			tlsConfig.RootCAs = x509.NewCertPool()
			if !tlsConfig.RootCAs.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("no certificates in CA file %s", caFile)
			}
		}
		creds = credentials.NewTLS(tlsConfig)
	}
	return grpc.NewClient(address,
		grpc.WithTransportCredentials(creds),
		grpc.WithPerRPCCredentials(auth),
		// Like the SDK: notice a dead connection under a long process.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
	)
}

// Create creates a sandbox from the template and waits until it is ready.
// If that fails, the sandbox is deleted.
func (p *Provider) Create(ctx context.Context, _ sandbox.Spec) (sandbox.Sandbox, error) {
	// Name the sandbox here, not on the gateway, so that it can be deleted
	// even if the create call fails after the gateway made it. The gateway
	// allows names of up to 19 characters.
	name := "copilot-" + strings.ToLower(rand.Text()[:11])
	_, err := p.client.CreateSandboxFromTemplate(ctx, p.workspace, name, p.template, nil,
		v1.WithLabels(map[string]string{label: ""}))
	if err == nil {
		readyCtx, cancel := context.WithTimeout(ctx, readyTimeout)
		_, err = p.client.Sandboxes().WaitReady(readyCtx, p.workspace, name)
		cancel()
	}
	if err != nil {
		p.deleteSandbox(name)
		return nil, fmt.Errorf("create sandbox: %w", err)
	}
	return &openshellSandbox{provider: p, name: name}, nil
}

// deleteSandbox deletes the sandbox called name, if it exists, ignoring
// errors. It is for cleaning up after a failed Create.
func (p *Provider) deleteSandbox(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_, _ = p.client.Sandboxes().Delete(ctx, p.workspace, name, v1.DeleteOptions{AllowMissing: true})
}

// openshellSandbox is a sandbox on the gateway.
type openshellSandbox struct {
	provider *Provider
	name     string

	destroyed atomic.Bool // Destroy was called, so Start must fail
}

// Destroy deletes the sandbox, which kills every process still running in
// it; Wait on such a process returns an error. Destroy does not wait for
// the sandbox to be gone. It is safe to call more than once; Start fails
// after the first call.
func (s *openshellSandbox) Destroy(ctx context.Context) error {
	if s.destroyed.Swap(true) {
		return nil
	}
	p := s.provider
	_, err := p.client.Sandboxes().Delete(ctx, p.workspace, s.name, v1.DeleteOptions{AllowMissing: true})
	if err != nil {
		return fmt.Errorf("destroy sandbox: %w", err)
	}
	return nil
}
