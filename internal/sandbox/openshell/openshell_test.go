package openshell

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// These tests run against an OpenShell gateway in a container on the
// host's Docker, which starts each sandbox as containers next to it. The
// gateway serves TLS and checks OIDC tokens from a mock OIDC issuer in
// another container. Both use host networking: sandboxes reach the gateway
// on the host's loopback, and the issuer must have the same address for
// the gateway and the tests. TestMain starts it all, and removes it and
// any sandbox containers at the end; it needs Docker on the host and
// network access to pull images.
//
// The secrets tests also run an HTTP server in the test process, which
// sandboxes reach at host.docker.internal: Docker Desktop and OrbStack
// provide that name, plain Docker Engine on Linux does not.
//
// If a run is killed, remove the leftovers with
//
//	docker rm -f $(docker ps -aq --filter label=openshell.ai/managed-by=openshell)
//	docker volume rm $(docker volume ls -q --filter label=openshell.ai/managed-by=openshell)

// openshellVersion is the OpenShell release the tests run. Keep it in step
// with github.com/ai-openshell/sdk-go in go.mod.
const openshellVersion = "0.1.12"

const (
	gatewayImage    = "quay.io/ai-openshell/gateway:" + openshellVersion
	supervisorImage = "quay.io/ai-openshell/supervisor:" + openshellVersion
	runtimeImage    = "quay.io/ai-openshell/sandbox:" + openshellVersion
	oidcImage       = "ghcr.io/navikt/mock-oauth2-server:8.0.1"
)

// testImage is small and has sh, sleep and ps. It declares no user, so
// the gateway runs it as UID 1000.
const testImage = "alpine:3.22"

// testTemplate is the workload template the tests create sandboxes from.
const testTemplate = "test-template"

// The provider profiles for the tests' secrets. testProfile declares
// TEST_TOKEN, and TEST_API_KEY for an x-api-key header, with the echo
// server as its endpoint. otherProfile declares
// OTHER_TOKEN, and TEST_TOKEN too, which it never gets because testProfile
// comes first in makeConfig.
const (
	testProfile  = "test-secrets"
	otherProfile = "test-other"
)

// The OIDC client the provider authenticates as. The mock issuer accepts
// any client and secret.
const (
	testClientID     = "claude-copilot"
	testClientSecret = "secret"
)

// TestMain sets these.
var (
	gatewayAddr  string                          // host:port of the gateway's TLS listener
	caFile       string                          // the CA that signed the gateway's certificate
	issuer       string                          // the mock OIDC issuer's URL
	gateway      *testcontainers.DockerContainer // for its logs
	sandboxLabel string                          // the gateway labels its Docker objects with this
	echoPort     int                             // the echo server's port, see startEcho
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the issuer and the gateway, runs the tests and cleans
// up. It is separate from TestMain so that its defers run before os.Exit.
func runTests(m *testing.M) int {
	ctx := context.Background()

	// The gateway writes files here that Docker mounts into sandbox
	// containers, so the path must be the same on the host and in the
	// gateway's container. Under /tmp it is short, and on macOS Docker
	// shares it with its VM.
	dir, err := os.MkdirTemp("/tmp", "openshell-test-")
	if err != nil {
		slog.Error("make temp dir", "err", err)
		return 1
	}
	defer removeDir(ctx, dir)

	ports, err := findFreePorts(3)
	if err != nil {
		slog.Error("find free ports", "err", err)
		return 1
	}

	issuerPort, gatewayPort, healthPort := ports[0], ports[1], ports[2]
	gatewayAddr = fmt.Sprintf("127.0.0.1:%d", gatewayPort)
	caFile = filepath.Join(dir, "tls", "ca.crt")
	issuer = fmt.Sprintf("http://127.0.0.1:%d/default", issuerPort)
	sandboxLabel = "claude-copilot-test-" + strings.ToLower(rand.Text()[:8])

	if err := generateCerts(ctx, dir); err != nil {
		slog.Error("generate gateway certificates", "err", err)
		return 1
	}

	oidcServer, err := startIssuer(ctx, issuerPort)
	if oidcServer != nil {
		defer terminate(oidcServer)
	}

	if err != nil {
		slog.Error("start OIDC issuer", "err", err)
		return 1
	}

	gateway, err = startGateway(ctx, dir, gatewayPort, healthPort)
	if gateway != nil {
		defer terminate(gateway)
	}
	defer removeSandboxContainers(ctx)

	if err != nil {
		slog.Error("start gateway", "err", err)
		return 1
	}

	if err := createTemplate(ctx); err != nil {
		slog.Error("create template", "err", err)
		return 1
	}

	echo, err := startEcho()
	if err != nil {
		slog.Error("start echo server", "err", err)
		return 1
	}
	defer echo.Close()

	if err := importProfiles(ctx); err != nil {
		slog.Error("import profiles", "err", err)
		return 1
	}

	return m.Run()
}

// findFreePorts returns n ports that are free on the host's loopback.
func findFreePorts(n int) ([]int, error) {
	// Hold each listener until all are picked, so the ports differ.
	var listeners []net.Listener

	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()

	var ports []int

	for range n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}

		listeners = append(listeners, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}

	return ports, nil
}

// bindDir mounts dir at the same path in a container.
func bindDir(dir string) testcontainers.CustomizeRequestOption {
	return testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
		hc.Binds = append(hc.Binds, dir+":"+dir)
	})
}

// hostNetwork runs a container in the host's network namespace.
var hostNetwork = testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
	hc.NetworkMode = "host"
})

// asRoot runs a container as root: the gateway image's default user can
// neither write dir nor use the Docker socket.
var asRoot = testcontainers.WithConfigModifier(func(c *container.Config) {
	c.User = "0"
})

// asHostUser runs a container as the user running the tests, so that on
// Linux the files it writes to dir belong to that user, who can read them.
// (Docker on macOS gives the host user every file in a mount anyway.)
var asHostUser = testcontainers.WithConfigModifier(func(c *container.Config) {
	c.User = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
})

// generateCerts writes the gateway's TLS certificates (valid for
// 127.0.0.1) and the keys it signs sandbox tokens with to dir/tls.
func generateCerts(ctx context.Context, dir string) error {
	ctr, err := testcontainers.Run(ctx, gatewayImage,
		asHostUser,
		bindDir(dir),
		testcontainers.WithEntrypoint("/usr/local/bin/openshell-gateway"),
		testcontainers.WithCmd("generate-certs", "--output-dir", filepath.Join(dir, "tls")),
		testcontainers.WithWaitStrategy(wait.ForExit()),
	)
	if ctr != nil {
		defer terminate(ctr)
	}

	if err != nil {
		return err
	}

	state, err := ctr.State(ctx)
	if err != nil {
		return err
	}

	if state.ExitCode != 0 {
		return fmt.Errorf("generate-certs exited with code %d", state.ExitCode)
	}

	return nil
}

// startIssuer starts the mock OIDC issuer. Its client credentials tokens
// carry the gateway's admin role, so the tests can create the template.
func startIssuer(ctx context.Context, port int) (*testcontainers.DockerContainer, error) {
	config, err := json.Marshal(map[string]any{
		"interactiveLogin": false,
		"tokenCallbacks": []any{map[string]any{
			"issuerId":    "default",
			"tokenExpiry": 3600,
			"requestMappings": []any{map[string]any{
				"requestParam": "grant_type",
				"match":        "client_credentials",
				"claims": map[string]any{
					"sub":   testClientID,
					"aud":   []string{"openshell"},
					"roles": []string{"openshell-admin"},
				},
			}},
		}},
	})
	if err != nil {
		return nil, err
	}

	ctr, err := testcontainers.Run(ctx, oidcImage,
		hostNetwork,
		testcontainers.WithEnv(map[string]string{
			"SERVER_PORT": strconv.Itoa(port),
			"JSON_CONFIG": string(config),
		}),
	)
	if err != nil {
		return ctr, err
	}

	return ctr, waitForHTTP(ctx, issuer+"/.well-known/openid-configuration")
}

// gatewayConfig is the gateway's config file; startGateway fills in the
// placeholders.
const gatewayConfig = `
[openshell]
version = 2

[openshell.gateway]
bind_address        = "127.0.0.1:{{gatewayPort}}"
health_bind_address = "127.0.0.1:{{healthPort}}"
compute_driver      = "docker"
guest_tls_ca        = "{{dir}}/tls/ca.crt"

[openshell.gateway.tls]
cert_path = "{{dir}}/tls/server/tls.crt"
key_path  = "{{dir}}/tls/server/tls.key"

[openshell.gateway.oidc]
issuer                          = "{{issuer}}"
audience                        = "openshell"
roles_claim                     = "roles"
admin_role                      = "openshell-admin"
user_role                       = "openshell-user"
# The issuer is plain HTTP, which the gateway allows only on loopback.
dangerously_allow_insecure_http = true

[openshell.gateway.gateway_jwt]
signing_key_path = "{{dir}}/tls/jwt/signing.pem"
public_key_path  = "{{dir}}/tls/jwt/public.pem"
kid_path         = "{{dir}}/tls/jwt/kid"
gateway_id       = "test"

[openshell.drivers.docker]
default_image         = "{{testImage}}"
sandbox_runtime_image = "{{runtimeImage}}"
supervisor_image      = "{{supervisorImage}}"
image_pull_policy     = "if_not_present"
sandbox_label         = "{{sandboxLabel}}"
app_armor_profile     = "Unconfined"
`

// startGateway writes the gateway's config to dir and starts it.
func startGateway(ctx context.Context, dir string, port, healthPort int) (*testcontainers.DockerContainer, error) {
	config := strings.NewReplacer(
		"{{gatewayPort}}", strconv.Itoa(port),
		"{{healthPort}}", strconv.Itoa(healthPort),
		"{{dir}}", dir,
		"{{issuer}}", issuer,
		"{{testImage}}", testImage,
		"{{runtimeImage}}", runtimeImage,
		"{{supervisorImage}}", supervisorImage,
		"{{sandboxLabel}}", sandboxLabel,
	).Replace(gatewayConfig)

	configPath := filepath.Join(dir, "gateway.toml")
	if err := os.WriteFile(configPath, []byte(config), 0o644); err != nil {
		return nil, err
	}

	ctr, err := testcontainers.Run(ctx, gatewayImage,
		asRoot,
		hostNetwork,
		bindDir(dir),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			hc.Binds = append(hc.Binds, "/var/run/docker.sock:/var/run/docker.sock")
		}),
		// The image's default args set the listen address, and args win
		// over the config file.
		testcontainers.WithEntrypoint("/usr/local/bin/openshell-gateway"),
		testcontainers.WithEnv(map[string]string{
			"OPENSHELL_GATEWAY_CONFIG": configPath,
			"OPENSHELL_DB_URL":         "sqlite:" + filepath.Join(dir, "gateway.db") + "?mode=rwc",
			// The gateway puts the supervisor binary here, for Docker to
			// mount into sandboxes.
			"XDG_DATA_HOME": dir,
			// The gateway puts a Unix socket here, so it must be a short
			// path, and not one shared with macOS.
			"XDG_STATE_HOME": "/run/openshell",
			"HOME":           dir,
		}),
	)
	if err != nil {
		return ctr, err
	}

	return ctr, waitForHTTP(ctx, fmt.Sprintf("http://127.0.0.1:%d/readyz", healthPort))
}

// waitForHTTP polls endpoint for up to a minute until it answers 200.
func waitForHTTP(ctx context.Context, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}

		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not answer 200: %w", endpoint, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// createTemplate creates testTemplate, like an operator would.
func createTemplate(ctx context.Context) error {
	p, err := NewProvider(ctx, makeConfig())
	if err != nil {
		return err
	}

	_, err = p.client.SandboxTemplates().Create(ctx, "default", &v1.SandboxWorkloadTemplate{
		Name: testTemplate,
		Spec: v1.SandboxWorkloadTemplateSpec{
			Workload: &v1.SandboxWorkloadConfig{Image: testImage},
		},
	})

	return err
}

// startEcho starts an HTTP server on all of the host's addresses that
// answers every request with the value of the header its query names
// (?header=Authorization), and sets echoPort.
func startEcho() (net.Listener, error) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, err
	}

	echoPort = ln.Addr().(*net.TCPAddr).Port
	go func() {
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.Header.Get(r.URL.Query().Get("header")))
		}))
	}()

	return ln, nil
}

// importProfiles imports testProfile into the workspace and otherProfile
// globally, like an operator would. The gateway puts a secret's
// placeholder in the sandbox only if its profile has endpoints.
func importProfiles(ctx context.Context) error {
	p, err := NewProvider(ctx, makeConfig())
	if err != nil {
		return err
	}

	test := v1.ProviderProfile{
		ID:          testProfile,
		DisplayName: "Test secrets",
		Category:    v1.ProfileCategoryOther,
		Credentials: []v1.ProfileCredential{
			{Name: "token", EnvVars: []string{"TEST_TOKEN"}},
			// Like Claude Code's API key. A header other than
			// Authorization must be declared.
			{Name: "api_key", EnvVars: []string{"TEST_API_KEY"}, AuthStyle: "header", HeaderName: "x-api-key"},
		},
		Endpoints: []v1.NetworkEndpoint{{
			Host:        "host.docker.internal",
			Port:        uint32(echoPort),
			Protocol:    "rest",
			Access:      v1.NetworkAccessPresetFull,
			Enforcement: v1.NetworkEnforcementModeEnforce,
		}},
		// Only these programs may connect to the endpoints. alpine's wget
		// is busybox.
		Binaries: []v1.NetworkBinary{{Path: "/usr/bin/wget"}, {Path: "/bin/busybox"}},
	}

	other := v1.ProviderProfile{
		ID:          otherProfile,
		DisplayName: "Other test secrets",
		Category:    v1.ProfileCategoryOther,
		Credentials: []v1.ProfileCredential{{Name: "token", EnvVars: []string{"OTHER_TOKEN", "TEST_TOKEN"}}},
		Endpoints: []v1.NetworkEndpoint{{
			Host:        "example.com",
			Port:        443,
			Protocol:    "rest",
			Access:      v1.NetworkAccessPresetFull,
			Enforcement: v1.NetworkEnforcementModeEnforce,
		}},
	}
	imports := []struct {
		workspace string
		profile   v1.ProviderProfile
	}{{p.workspace, test}, {"", other}}

	for i := range imports {
		imp := &imports[i]

		res, err := p.client.Providers().Profiles().Import(ctx, imp.workspace, []v1.ProfileImportItem{{Profile: imp.profile, Source: "test"}})
		if err != nil {
			return err
		}

		if !res.Imported {
			return fmt.Errorf("profile %s not imported: %+v", imp.profile.ID, res.Diagnostics)
		}
	}

	return nil
}

// terminate stops and removes ctr, logging any error.
func terminate(ctr testcontainers.Container) {
	if err := testcontainers.TerminateContainer(ctr); err != nil {
		slog.Error("remove container", "err", err)
	}
}

// removeSandboxContainers removes the containers and volumes of sandboxes
// that are left over, for example when a test failed before Destroy.
func removeSandboxContainers(ctx context.Context) {
	cli, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		slog.Error("remove sandbox containers", "err", err)
		return
	}
	defer cli.Close()

	filter := make(client.Filters).Add("label", "openshell.ai/sandbox-namespace="+sandboxLabel)

	containers, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filter})
	if err != nil {
		slog.Error("list sandbox containers", "err", err)
	} else {
		for i := range containers.Items {
			id := containers.Items[i].ID
			if _, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
				slog.Error("remove sandbox container", "id", id, "err", err)
			}
		}
	}

	volumes, err := cli.VolumeList(ctx, client.VolumeListOptions{Filters: filter})
	if err != nil {
		slog.Error("list sandbox volumes", "err", err)
		return
	}

	for _, v := range volumes.Items {
		if _, err := cli.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{Force: true}); err != nil {
			slog.Error("remove sandbox volume", "volume", v.Name, "err", err)
		}
	}
}

// removeDir removes dir. The gateway wrote some of its files as root, so a
// container deletes what is inside first.
func removeDir(ctx context.Context, dir string) {
	ctr, err := testcontainers.Run(ctx, testImage,
		bindDir(dir),
		testcontainers.WithCmd("find", dir, "-mindepth", "1", "-delete"),
		testcontainers.WithWaitStrategy(wait.ForExit()),
	)
	if ctr != nil {
		terminate(ctr)
	}

	if err != nil {
		slog.Error("empty dir", "dir", dir, "err", err)
	}

	if err := os.RemoveAll(dir); err != nil {
		slog.Error("remove dir", "dir", dir, "err", err)
	}
}

// makeConfig returns a provider config for the test gateway, with OIDC
// client credentials.
func makeConfig() *Config {
	return &Config{
		Gateway:          gatewayAddr,
		Template:         testTemplate,
		CAFile:           caFile,
		Profiles:         testProfile + " " + otherProfile,
		OIDCIssuer:       issuer,
		OIDCClientID:     testClientID,
		OIDCClientSecret: testClientSecret,
	}
}

func makeProvider(t *testing.T, cfg *Config) *Provider {
	t.Helper()

	p, err := NewProvider(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func makeSandbox(t *testing.T, p *Provider) *openshellSandbox {
	t.Helper()
	return makeSandboxWithSecrets(t, p, nil)
}

func makeSandboxWithSecrets(t *testing.T, p *Provider, secrets map[string]string) *openshellSandbox {
	t.Helper()

	sb, err := p.Create(t.Context(), sandbox.Spec{Secrets: secrets})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = sb.Destroy(context.WithoutCancel(t.Context())) })

	return sb.(*openshellSandbox)
}

func TestRun(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))
	if _, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{Args: []string{"mkdir", "-p", "a/b"}}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		req        sandbox.ExecRequest
		wantStdout string
		wantStderr string
		wantCode   int
	}{
		{name: "stdout", req: sandbox.ExecRequest{Args: []string{"echo", "hi"}}, wantStdout: "hi\n"},
		{name: "stderr", req: sandbox.ExecRequest{Args: []string{"sh", "-c", "echo bad >&2"}}, wantStderr: "bad\n"},
		{name: "stdin", req: sandbox.ExecRequest{Args: []string{"cat"}, Stdin: []byte("in")}, wantStdout: "in"},
		{name: "stdin with env", req: sandbox.ExecRequest{Args: []string{"cat"}, Stdin: []byte("in\nmore"), Env: map[string]string{"A": "b"}}, wantStdout: "in\nmore"},
		{name: "nonzero exit is not an error", req: sandbox.ExecRequest{Args: []string{"sh", "-c", "echo x; exit 3"}}, wantStdout: "x\n", wantCode: 3},
		{name: "env", req: sandbox.ExecRequest{Args: []string{"sh", "-c", "echo $A"}, Env: map[string]string{"A": "b"}}, wantStdout: "b\n"},
		{name: "env with quotes", req: sandbox.ExecRequest{Args: []string{"sh", "-c", `printf %s "$A"`}, Env: map[string]string{"A": "it's \"$x\"\nok"}}, wantStdout: "it's \"$x\"\nok"},
		{name: "env with blank lines", req: sandbox.ExecRequest{Args: []string{"sh", "-c", `printf %s "$A"`}, Env: map[string]string{"A": "\n\n  x \\\n"}}, wantStdout: "\n\n  x \\\n"},
		{name: "args with quotes", req: sandbox.ExecRequest{Args: []string{"printf", "%s|%s", "it's", "$HOME"}}, wantStdout: "it's|$HOME"},
		{name: "workdir", req: sandbox.ExecRequest{Args: []string{"pwd"}}, wantStdout: "/sandbox\n"},
		{name: "subdir", req: sandbox.ExecRequest{Args: []string{"pwd"}, Dir: "a/b"}, wantStdout: "/sandbox/a/b\n"},
		{name: "child ignores stdin", req: sandbox.ExecRequest{Args: []string{"true"}, Stdin: make([]byte, 1<<20)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := sandbox.Run(t.Context(), sb, tt.req)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			if string(res.Stdout) != tt.wantStdout || string(res.Stderr) != tt.wantStderr || res.ExitCode != tt.wantCode {
				t.Errorf("got (%q, %q, %d), want (%q, %q, %d)",
					res.Stdout, res.Stderr, res.ExitCode, tt.wantStdout, tt.wantStderr, tt.wantCode)
			}
		})
	}
}

func TestFilesPersistAcrossStarts(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))
	ctx := t.Context()

	res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"sh", "-c", "echo kept > f"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("write: %v, %+v", err, res)
	}

	res, err = sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"cat", "f"}})
	if err != nil || string(res.Stdout) != "kept\n" {
		t.Fatalf("read: %v, %q", err, res.Stdout)
	}
}

func TestSandboxesAreSeparate(t *testing.T) {
	p := makeProvider(t, makeConfig())
	a, b := makeSandbox(t, p), makeSandbox(t, p)

	if _, err := sandbox.Run(t.Context(), a, sandbox.ExecRequest{Args: []string{"touch", "f"}}); err != nil {
		t.Fatal(err)
	}

	res, err := sandbox.Run(t.Context(), b, sandbox.ExecRequest{Args: []string{"test", "-e", "f"}})
	if err != nil {
		t.Fatal(err)
	}

	if res.ExitCode == 0 {
		t.Error("file written in one sandbox is visible in another")
	}
}

func TestStartError(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))

	tests := []struct {
		name string
		req  sandbox.StartRequest
	}{
		{"empty args", sandbox.StartRequest{}},
		{"dir escape", sandbox.StartRequest{Args: []string{"true"}, Dir: "../x"}},
		{"absolute dir", sandbox.StartRequest{Args: []string{"true"}, Dir: "/etc"}},
		{"bad env key", sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{"A=B": "c"}}},
		{"env key not a shell name", sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{"A-B": "c"}}},
		{"NUL in env", sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{"A": "b\x00c"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := sb.Start(t.Context(), &tt.req); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

// The gateway checks that the sandbox exists before it runs anything, and
// Start waits for that answer.
func TestStartOnMissingSandboxFails(t *testing.T) {
	sb := &openshellSandbox{provider: makeProvider(t, makeConfig()), name: "copilot-missing"}

	_, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"true"}})
	if err == nil {
		t.Error("Start succeeded in a sandbox that does not exist")
	}
}

func TestMissingDirFails(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))

	res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{Args: []string{"true"}, Dir: "no-such-dir"})
	if err != nil {
		t.Fatal(err)
	}

	if res.ExitCode == 0 {
		t.Error("a command in a missing dir exited 0")
	}
}

func TestMissingCommandExits127(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))

	res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{Args: []string{"definitely-not-a-real-binary-xyz"}})
	if err != nil {
		t.Fatal(err)
	}

	if res.ExitCode != 127 {
		t.Errorf("ExitCode = %d, want 127; stderr %q", res.ExitCode, res.Stderr)
	}
}

func TestWriteAfterExitIsEPIPE(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := proc.Wait(); err != nil {
		t.Fatal(err)
	}

	if _, err := proc.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Errorf("Write = %v, want EPIPE", err)
	}

	if err := proc.CloseStdin(); err != nil {
		t.Errorf("CloseStdin = %v, want nil", err)
	}
}

func TestContextCancel(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	start := time.Now()

	res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"sleep", "60"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}

	if res.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", res.ExitCode)
	}

	if time.Since(start) > 30*time.Second {
		t.Error("Run did not return promptly after cancel")
	}
}

func TestKill(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}

	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	code, err := proc.Wait()
	if code != -1 || err != nil {
		t.Errorf("Wait = (%d, %v), want (-1, nil)", code, err)
	}

	if err := proc.Kill(); err != nil {
		t.Errorf("Kill after exit: %v", err)
	}
}

func TestKillAfterExitKeepsExitCode(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"sh", "-c", "exit 3"}})
	if err != nil {
		t.Fatal(err)
	}

	<-proc.(*process).done // exited, but Wait not called yet

	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	code, err := proc.Wait()
	if code != 3 || err != nil {
		t.Errorf("Wait = (%d, %v), want (3, nil)", code, err)
	}
}

func TestKillStopsChildren(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))
	ctx := t.Context()

	// The shell starts sleep in the background, prints its PID, and waits.
	// Both ignore the signals a hangup would send.
	stdout, stdoutWriter := io.Pipe()

	proc, err := sb.Start(ctx, &sandbox.StartRequest{
		Args:   []string{"sh", "-c", `trap "" HUP INT TERM; sleep 300 & echo $!; wait`},
		Stdout: stdoutWriter,
	})
	if err != nil {
		t.Fatal(err)
	}

	line, err := readLine(stdout)
	if err != nil {
		t.Fatal(err)
	}

	childPID, err := strconv.Atoi(line)
	if err != nil {
		t.Fatalf("bad child PID %q", line)
	}

	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	go io.Copy(io.Discard, stdout) // let Wait finish writing

	_, _ = proc.Wait()
	_ = stdoutWriter.Close()

	// The gateway kills the processes shortly after the stream closes.
	deadline := time.Now().Add(10 * time.Second)

	for {
		res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"kill", "-0", strconv.Itoa(childPID)}})
		if err != nil {
			t.Fatal(err)
		}

		if res.ExitCode != 0 {
			return
		}

		if time.Now().After(deadline) {
			t.Fatal("the child process still runs 10 seconds after Kill")
		}

		time.Sleep(200 * time.Millisecond)
	}
}

// readLine reads one line from r, one byte at a time so nothing after the
// line is consumed.
func readLine(r io.Reader) (string, error) {
	var line []byte

	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if err != nil {
			return "", err
		}

		if n == 0 {
			continue
		}

		if b[0] == '\n' {
			return string(line), nil
		}

		line = append(line, b[0])
	}
}

func TestStreamingStdin(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t, makeConfig()))

	var out bytes.Buffer

	proc, err := sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"cat"}, Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range []string{"a", "b", "c"} {
		if _, err := proc.Write([]byte(s)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("CloseStdin: %v", err)
	}

	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("second CloseStdin: %v", err)
	}

	code, err := proc.Wait()
	if code != 0 || err != nil || out.String() != "abc" {
		t.Errorf("got (%d, %v, %q), want (0, nil, \"abc\")", code, err, out.String())
	}
}

// The gateway logs the start of each command it runs, env first. Env
// values must not be in it.
func TestEnvIsNotLogged(t *testing.T) {
	p := makeProvider(t, makeConfig())
	sb := makeSandbox(t, p)
	ctx := t.Context()

	secret := "secret-" + rand.Text()

	res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{
		Args: []string{"sh", "-c", `test "$TOKEN" = ` + secret},
		Env:  map[string]string{"TOKEN": secret},
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Run: %v, %+v", err, res)
	}

	// The control passes its env to the gateway the plain way. It shows
	// that the gateway would log the env, and that the check below finds
	// it.
	control := "control-" + rand.Text()

	_, err = p.client.Exec().Run(ctx, p.workspace, sb.name, []string{"true"},
		v1.ExecOptions{Env: map[string]string{"TOKEN": control}, NoLoginShell: true})
	if err != nil {
		t.Fatal(err)
	}

	logs, err := gateway.Logs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()

	text, err := io.ReadAll(logs)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(text, []byte(control)) {
		t.Fatal("the control env value is not in the gateway's logs, so this test checks nothing")
	}

	if bytes.Contains(text, []byte(secret)) {
		t.Error("the env value is in the gateway's logs")
	}
}

func TestDestroy(t *testing.T) {
	p := makeProvider(t, makeConfig())
	sb := makeSandbox(t, p)
	ctx := t.Context()

	proc, err := sb.Start(ctx, &sandbox.StartRequest{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}

	if err := sb.Destroy(ctx); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if err := sb.Destroy(ctx); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}

	_, _ = proc.Wait()

	if !waitForGone(t, p, sb.name) {
		t.Error("sandbox still exists 2 minutes after Destroy")
	}

	if _, err := sb.Start(ctx, &sandbox.StartRequest{Args: []string{"true"}}); err == nil {
		t.Error("Start after Destroy succeeded")
	}
}

// waitForGone polls for up to 2 minutes until the sandbox called name is
// deleted.
func waitForGone(t *testing.T, p *Provider, name string) bool {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	for {
		_, err := p.client.Sandboxes().Get(ctx, p.workspace, name)
		if v1.IsNotFound(err) {
			return true
		}

		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
}

// The sandbox sees a placeholder for a secret, and the gateway swaps in
// the real value on requests to the profile's endpoint: in a Bearer
// header, in a Basic one (as git sends it), and in x-api-key (as Claude
// Code sends an API key).
func TestSecrets(t *testing.T) {
	secret, apiKey := "secret-"+rand.Text(), "key-"+rand.Text()
	sb := makeSandboxWithSecrets(t, makeProvider(t, makeConfig()), map[string]string{"TEST_TOKEN": secret, "TEST_API_KEY": apiKey})
	ctx := t.Context()

	res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"printenv", "TEST_TOKEN"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("printenv: %v, %+v", err, res)
	}

	if got := strings.TrimSpace(string(res.Stdout)); got == "" || strings.Contains(got, secret) {
		t.Errorf("TEST_TOKEN = %q in the sandbox, want a placeholder", got)
	}

	echo := fmt.Sprintf("host.docker.internal:%d", echoPort)

	tests := []struct {
		name   string
		script string
		want   string // the header the echo server got
	}{
		{
			name:   "bearer",
			script: `wget -qO- --header "Authorization: Bearer $TEST_TOKEN" http://` + echo + `/?header=Authorization`,
			want:   "Bearer " + secret,
		},
		{
			name:   "basic",
			script: `wget -qO- "http://oauth2:$TEST_TOKEN@` + echo + `/?header=Authorization"`,
			want:   "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+secret)),
		},
		{
			name:   "x-api-key",
			script: `wget -qO- --header "x-api-key: $TEST_API_KEY" http://` + echo + `/?header=X-Api-Key`,
			want:   apiKey,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"sh", "-c", tt.script}})
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("wget: %v, exit code %d, stderr %q", err, res.ExitCode, res.Stderr)
			}

			if string(res.Stdout) != tt.want {
				t.Errorf("echo server got %q, want %q", res.Stdout, tt.want)
			}
		})
	}
}

// Each secret goes to the first profile that declares it, in a provider
// of its own, and Destroy deletes the providers.
func TestSecretsSplitByProfile(t *testing.T) {
	p := makeProvider(t, makeConfig())
	sb := makeSandboxWithSecrets(t, p, map[string]string{"TEST_TOKEN": "a", "OTHER_TOKEN": "b"})
	ctx := t.Context()

	attached, err := p.client.Sandboxes().ListAllProviders(ctx, p.workspace, sb.name)
	if err != nil {
		t.Fatal(err)
	}

	var types []string
	for _, provider := range attached {
		types = append(types, provider.Type)
	}

	slices.Sort(types)
	// If TEST_TOKEN went to otherProfile, there would be only one.
	if want := []string{otherProfile, testProfile}; !slices.Equal(types, want) {
		t.Errorf("attached provider types = %q, want %q", types, want)
	}
	// They can be found by label, to clean up after a crash.
	labelled, err := p.client.Providers().ListAll(ctx, p.workspace, v1.ListOptions{LabelSelector: label})
	if err != nil {
		t.Fatal(err)
	}

	if len(labelled) != 2 {
		t.Errorf("found %d providers by label, want 2", len(labelled))
	}

	if err := sb.Destroy(ctx); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	for _, name := range sb.providers {
		if _, err := p.client.Providers().Get(ctx, p.workspace, name); !v1.IsNotFound(err) {
			t.Errorf("provider %s after Destroy: err = %v, want NotFound", name, err)
		}
	}
}

func TestUndeclaredSecretFails(t *testing.T) {
	p := makeProvider(t, makeConfig())

	_, err := p.Create(t.Context(), sandbox.Spec{Secrets: map[string]string{"UNDECLARED": "x"}})
	if err == nil || !strings.Contains(err.Error(), "UNDECLARED") {
		t.Errorf("Create = %v, want an error naming UNDECLARED", err)
	}
}

// When the sandbox cannot be created, the providers made for it are
// deleted.
func TestFailedCreateDeletesProviders(t *testing.T) {
	cfg := makeConfig()
	cfg.Template = "no-such-template"

	p := makeProvider(t, cfg)
	if _, err := p.Create(t.Context(), sandbox.Spec{Secrets: map[string]string{"TEST_TOKEN": "x"}}); err == nil {
		t.Fatal("Create succeeded with a missing template")
	}

	// The tests run one at a time, and every other test's providers are
	// gone by the end of it.
	left, err := p.client.Providers().ListAll(t.Context(), p.workspace, v1.ListOptions{LabelSelector: label})
	if err != nil {
		t.Fatal(err)
	}

	for _, provider := range left {
		t.Errorf("provider %s left after a failed Create", provider.Name)
	}
}

func TestStaticToken(t *testing.T) {
	cfg := makeConfig()
	cfg.OIDCIssuer, cfg.OIDCClientID, cfg.OIDCClientSecret = "", "", ""
	cfg.Token = fetchToken(t)
	sb := makeSandbox(t, makeProvider(t, cfg))

	res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{Args: []string{"echo", "hi"}})
	if err != nil || string(res.Stdout) != "hi\n" {
		t.Errorf("Run: %v, %q", err, res.Stdout)
	}
}

// fetchToken gets an access token from the mock issuer.
func fetchToken(t *testing.T) string {
	t.Helper()

	resp, err := http.PostForm(issuer+"/token", url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {testClientID},
		"client_secret": {testClientSecret},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}

	if body.AccessToken == "" {
		t.Fatalf("no access token; status %s", resp.Status)
	}

	return body.AccessToken
}

func TestWrongTokenIsRejected(t *testing.T) {
	cfg := makeConfig()
	cfg.OIDCIssuer, cfg.OIDCClientID, cfg.OIDCClientSecret = "", "", ""
	cfg.Token = "wrong"
	p := makeProvider(t, cfg)

	_, err := p.Create(t.Context(), sandbox.Spec{})
	if err == nil || !strings.Contains(err.Error(), "Unauthenticated") {
		t.Errorf("Create = %v, want Unauthenticated", err)
	}
}

func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name     string
		gateway  string
		template string
		profiles string
		wantErr  bool
	}{
		{"all set", "127.0.0.1:8080", "t", "p", false},
		{"no gateway", "", "t", "p", true},
		{"no template", "127.0.0.1:8080", "", "p", true},
		{"no profiles", "127.0.0.1:8080", "t", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SANDBOX_OPENSHELL_GATEWAY", tt.gateway)
			t.Setenv("SANDBOX_OPENSHELL_TEMPLATE", tt.template)
			t.Setenv("SANDBOX_OPENSHELL_PROFILES", tt.profiles)

			if _, err := LoadConfig(); (err != nil) != tt.wantErr {
				t.Errorf("LoadConfig error = %v, want error %v", err, tt.wantErr)
			}
		})
	}
}

func TestNewProviderConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{"token and OIDC", Config{Gateway: "127.0.0.1:8080", Template: "t", Token: "x", OIDCIssuer: issuer}},
		{"OIDC without a secret", Config{Gateway: "127.0.0.1:8080", Template: "t", OIDCIssuer: issuer, OIDCClientID: "c"}},
		{"token over plaintext", Config{Gateway: "http://127.0.0.1:8080", Template: "t", Token: "x"}},
		{"missing CA file", Config{Gateway: "127.0.0.1:8080", Template: "t", CAFile: "/no/such/ca.crt"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewProvider(t.Context(), &tt.cfg); err == nil {
				t.Error("NewProvider succeeded")
			}
		})
	}
}
