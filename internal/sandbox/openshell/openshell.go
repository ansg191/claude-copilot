// Package openshell is a sandbox provider that runs each sandbox through an
// OpenShell gateway (https://github.com/NVIDIA/OpenShell). The gateway
// creates the sandbox from a workload template, and processes run in it
// over the gateway's exec API. The sandbox's secrets are stored on the
// gateway as OpenShell providers, so the real values never enter the
// sandbox (see Provider).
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

	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/sandbox"
)

var (
	_ sandbox.Provider = (*Provider)(nil)
	_ sandbox.Sandbox  = (*openshellSandbox)(nil)
	_ sandbox.Process  = (*process)(nil)
)

// label marks every sandbox and OpenShell provider this provider creates.
// To clean up after a crash, list them with
//
//	openshell sandbox list --label-selector claude-copilot.sandbox
//	openshell provider list --label-selector claude-copilot.sandbox
//
// and delete each sandbox, then each provider, with openshell sandbox delete
// and openshell provider delete.
const label = "claude-copilot.sandbox"

// readyTimeout bounds how long Create waits for a sandbox to be ready. A
// new sandbox may first pull its image, which can be slow.
const readyTimeout = 5 * time.Minute

// cleanupTimeout bounds deleting a sandbox when Create fails, since the
// caller's ctx may already be cancelled.
const cleanupTimeout = 30 * time.Second

// retryDelay is how long to wait before trying again to delete a provider
// that is still attached to a sandbox being deleted.
const retryDelay = 200 * time.Millisecond

// Config holds settings for the openshell provider. Set at most one of
// Token and the OIDC settings; with neither, calls carry no credentials,
// which only a gateway that allows unauthenticated users accepts.
type Config struct {
	Gateway   string // SANDBOX_OPENSHELL_GATEWAY, required: host:port or https://host:port for TLS, http://host:port for plaintext
	Template  string // SANDBOX_OPENSHELL_TEMPLATE, required: the workload template to create sandboxes from
	Workspace string // SANDBOX_OPENSHELL_WORKSPACE, default "default"
	CAFile    string // SANDBOX_OPENSHELL_CA_FILE, default the system roots: the CA that signed the gateway's certificate
	Profiles  string // SANDBOX_OPENSHELL_PROFILES, required: space-separated provider profiles for the secrets, see Provider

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
		Profiles:         os.Getenv("SANDBOX_OPENSHELL_PROFILES"),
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

	if cfg.Profiles == "" {
		return Config{}, errors.New("SANDBOX_OPENSHELL_PROFILES is not set")
	}

	return cfg, nil
}

// Provider creates one sandbox per job from a workload template.
//
// The operator sets the sandbox up: the template holds the image,
// environment and resources, and the policy (network and filesystem
// access) comes from the gateway's global policy or the image. This
// provider sets neither.
//
// The sandbox's secrets go to OpenShell providers made for that sandbox
// alone. Each secret goes to the first profile in Config.Profiles that
// declares its env var, so the operator must import profiles that declare
// every secret. Processes in the sandbox see a placeholder in that env var,
// and the gateway swaps in the real value only in requests to the
// profile's endpoints. A profile without endpoints gets no placeholder at
// all.
type Provider struct {
	client    *v1.Client         // creates and deletes sandboxes and providers
	exec      pb.OpenShellClient // runs processes; see dialExec
	template  string
	workspace string
	profiles  []string // provider profiles for the secrets, first match wins
}

// NewProvider connects to the gateway and returns a Provider using cfg. It
// does not call the gateway yet.
func NewProvider(_ context.Context, cfg *Config) (*Provider, error) {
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
		profiles:  strings.Fields(cfg.Profiles),
	}, nil
}

// makeAuth returns the credentials cfg asks for.
func makeAuth(cfg *Config) (v1.AuthProvider, error) {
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

// Create stores spec.Secrets in new providers, creates a sandbox from the
// template with them attached, and waits until it is ready. If any step
// fails, everything it made is deleted.
func (p *Provider) Create(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	// Name things here, not on the gateway, so that they can be deleted
	// even if a create call fails after the gateway made them. The gateway
	// allows sandbox names of up to 19 characters.
	name := "copilot-" + strings.ToLower(rand.Text()[:11])

	providers, err := p.createProviders(ctx, name, spec.Secrets)
	if err == nil {
		err = p.createSandbox(ctx, name, providers)
	}

	if err != nil {
		p.cleanUp(name, providers)
		return nil, fmt.Errorf("create sandbox: %w", err)
	}

	logging.Get(ctx).Info("openshell sandbox: created", "sandbox", name, "providers", providers,
		"workspace", p.workspace, "template", p.template)

	return &openshellSandbox{provider: p, name: name, providers: providers}, nil
}

// createProviders stores secrets as providers for the sandbox called name:
// one per profile that gets any secrets, called name-1, name-2 and so on.
// It returns the names of the providers, even when it fails part way.
func (p *Provider) createProviders(ctx context.Context, name string, secrets map[string]string) ([]string, error) {
	groups, err := p.groupSecrets(ctx, secrets)
	if err != nil {
		return nil, err
	}

	var names []string

	for _, profile := range p.profiles {
		group := groups[profile]
		if len(group) == 0 {
			continue
		}

		providerName := fmt.Sprintf("%s-%d", name, len(names)+1)
		names = append(names, providerName)

		_, err := p.client.Providers().Create(ctx, p.workspace, &v1.Provider{
			Name:   providerName,
			Type:   profile,
			Labels: map[string]string{label: ""},
			Spec: v1.ProviderSpec{
				// The gateway looks for the profile in this workspace,
				// then globally.
				ProfileWorkspace: p.workspace,
				// Keyed by env var, as the profile declares them.
				Credentials: group,
			},
		})
		if err != nil {
			return names, fmt.Errorf("create provider for profile %s: %w", profile, err)
		}
	}

	return names, nil
}

// groupSecrets sorts secrets by profile: each goes to the first profile in
// p.profiles that declares its env var. The result maps a profile to its
// secrets.
func (p *Provider) groupSecrets(ctx context.Context, secrets map[string]string) (map[string]map[string]string, error) {
	groups := map[string]map[string]string{}
	if len(secrets) == 0 {
		return groups, nil
	}

	owners, err := p.findOwners(ctx)
	if err != nil {
		return nil, err
	}

	for envVar, value := range secrets {
		owner, ok := owners[envVar]
		if !ok {
			return nil, fmt.Errorf("no profile in %q declares the env var %s", p.profiles, envVar)
		}

		if groups[owner] == nil {
			groups[owner] = map[string]string{}
		}

		groups[owner][envVar] = value
	}

	return groups, nil
}

// findOwners maps each env var that p.profiles declare to the first
// profile that declares it.
func (p *Provider) findOwners(ctx context.Context) (map[string]string, error) {
	owners := map[string]string{}

	for _, id := range p.profiles {
		profile, err := p.client.Providers().Profiles().Get(ctx, p.workspace, id)
		if err != nil {
			return nil, fmt.Errorf("get profile %s: %w", id, err)
		}

		for i := range profile.Credentials {
			for _, envVar := range profile.Credentials[i].EnvVars {
				if _, taken := owners[envVar]; !taken {
					owners[envVar] = id
				}
			}
		}
	}

	return owners, nil
}

// createSandbox creates the sandbox called name from the template, with
// providers attached, and waits until it is ready.
func (p *Provider) createSandbox(ctx context.Context, name string, providers []string) error {
	_, err := p.client.CreateSandboxFromTemplate(ctx, p.workspace, name, p.template,
		&v1.SandboxSpec{Providers: providers},
		v1.WithLabels(map[string]string{label: ""}))
	if err != nil {
		return err
	}

	readyCtx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	_, err = p.client.Sandboxes().WaitReady(readyCtx, p.workspace, name)

	return err
}

// cleanUp deletes the sandbox called name and its providers, if they
// exist, ignoring errors. It is for cleaning up after a failed Create.
func (p *Provider) cleanUp(name string, providers []string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	_, _ = p.client.Sandboxes().Delete(ctx, p.workspace, name, v1.DeleteOptions{AllowMissing: true})
	for _, provider := range providers {
		_ = p.deleteProvider(ctx, provider)
	}
}

// deleteProvider deletes the provider called name, if it exists. The
// gateway refuses while the provider is attached to a sandbox, and it stays
// attached for a moment after the sandbox's deletion starts, so
// deleteProvider tries again until ctx is done.
func (p *Provider) deleteProvider(ctx context.Context, name string) error {
	for {
		_, err := p.client.Providers().Delete(ctx, p.workspace, name, v1.DeleteOptions{AllowMissing: true})
		if !v1.IsConflict(err) {
			return err
		}

		select {
		case <-ctx.Done():
			return err
		case <-time.After(retryDelay):
		}
	}
}

// openshellSandbox is a sandbox on the gateway.
type openshellSandbox struct {
	provider  *Provider
	name      string
	providers []string // the OpenShell providers holding its secrets

	destroyed atomic.Bool // Destroy was called, so Start must fail
}

// Destroy deletes the sandbox, which kills every process still running in
// it; Wait on such a process returns an error. Then it deletes the
// sandbox's providers, which waits until the gateway has detached them, but
// not until the sandbox is gone. It is safe to call more than once; Start
// fails after the first call.
func (s *openshellSandbox) Destroy(ctx context.Context) error {
	if s.destroyed.Swap(true) {
		return nil
	}

	p := s.provider

	_, err := p.client.Sandboxes().Delete(ctx, p.workspace, s.name, v1.DeleteOptions{AllowMissing: true})
	if err != nil {
		return fmt.Errorf("destroy sandbox: %w", err)
	}

	var errs []error

	for _, provider := range s.providers {
		if err := p.deleteProvider(ctx, provider); err != nil {
			errs = append(errs, fmt.Errorf("delete provider %s: %w", provider, err))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("destroy sandbox: %w", err)
	}

	logging.Get(ctx).Debug("openshell sandbox: deleted", "sandbox", s.name, "providers", s.providers)

	return nil
}
