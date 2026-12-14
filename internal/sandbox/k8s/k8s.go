// Package k8s is a sandbox provider that runs each sandbox as a Kubernetes
// pod, managed by the agent-sandbox controller
// (https://agent-sandbox.sigs.k8s.io/). Processes run in the pod through
// sandboxd, agent-sandbox's runtime daemon, using its Go SDK.
package k8s

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/tools/clientcmd"
	agentsandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"

	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/sandbox"
)

var (
	_ sandbox.Provider = (*Provider)(nil)
	_ sandbox.Sandbox  = (*k8sSandbox)(nil)
	_ sandbox.Process  = (*process)(nil)
)

// label marks every SandboxClaim this provider makes. To clean up after a
// crash:
//
//	kubectl delete sandboxclaims -l claude-copilot.sandbox
const label = "claude-copilot.sandbox"

// readyTimeout bounds how long Create waits for a sandbox. A claim served
// from the warm pool is ready at once; one that has to start a new pod may
// first pull the image, which can be slow.
const readyTimeout = 5 * time.Minute

// cleanupTimeout bounds the calls made when the caller's ctx may already
// be cancelled: killing processes, and deleting a sandbox.
const cleanupTimeout = 30 * time.Second

// Config holds settings for the k8s provider.
type Config struct {
	WarmPool        string // SANDBOX_K8S_WARM_POOL, required: the SandboxWarmPool to claim sandboxes from
	Namespace       string // SANDBOX_K8S_NAMESPACE, default: the kubeconfig's namespace
	Connectivity    string // SANDBOX_K8S_CONNECTIVITY, default "port-forward": how to reach sandboxd, see agentsandbox.Connectivity
	RouterNamespace string // SANDBOX_K8S_ROUTER_NAMESPACE, default Namespace: where the sandbox-router runs, for "router-port-forward"
	SandboxdToken   string // SANDBOX_K8S_SANDBOXD_TOKEN, default none: the token sandboxd was started with
}

// LoadConfig reads the k8s provider config from the environment. The
// cluster itself is found the way kubectl finds it: KUBECONFIG, then
// ~/.kube/config, then the service account of the pod claude-copilot runs
// in.
func LoadConfig() (Config, error) {
	cfg := Config{
		WarmPool:        os.Getenv("SANDBOX_K8S_WARM_POOL"),
		Namespace:       os.Getenv("SANDBOX_K8S_NAMESPACE"),
		Connectivity:    os.Getenv("SANDBOX_K8S_CONNECTIVITY"),
		RouterNamespace: os.Getenv("SANDBOX_K8S_ROUTER_NAMESPACE"),
		SandboxdToken:   os.Getenv("SANDBOX_K8S_SANDBOXD_TOKEN"),
	}
	if cfg.WarmPool == "" {
		return Config{}, errors.New("SANDBOX_K8S_WARM_POOL is not set")
	}

	return cfg, nil
}

// Provider claims one sandbox per job from a SandboxWarmPool. The
// agent-sandbox controller and its extensions must be installed in the
// cluster.
//
// The operator sets the sandbox up in the pool's SandboxTemplate: image,
// user, security context, runtime class, resources and network policy.
// sandboxd must be the pod's main process, either because the image is
// built on the sandboxd image or because an init container copies the
// sandboxd binary in. Processes run in sandboxd's container, under its
// --root-dir, with sandboxd's env plus Spec.Secrets and StartRequest.Env.
type Provider struct {
	opts agentsandbox.Options // for each sandbox
}

// NewProvider loads the kubeconfig and returns a Provider using cfg. It
// does not contact the cluster yet.
func NewProvider(ctx context.Context, cfg *Config) (*Provider, error) {
	if cfg.WarmPool == "" {
		return nil, errors.New("k8s sandbox: empty warm pool")
	}

	kubeconfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{},
	)

	restConfig, err := kubeconfig.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("k8s sandbox: load kubeconfig: %w", err)
	}

	namespace := cfg.Namespace
	if namespace == "" {
		namespace, _, err = kubeconfig.Namespace()
		if err != nil {
			return nil, fmt.Errorf("k8s sandbox: find namespace: %w", err)
		}
	}

	log := logr.FromSlogHandler(logging.Get(ctx).Handler())

	k8s, err := agentsandbox.NewK8sHelper(restConfig, log)
	if err != nil {
		return nil, fmt.Errorf("k8s sandbox: %w", err)
	}

	opts := agentsandbox.Options{
		WarmPoolName:        cfg.WarmPool,
		Namespace:           namespace,
		Runtime:             agentsandbox.RuntimeSandboxd,
		Connectivity:        agentsandbox.Connectivity(cfg.Connectivity),
		RouterNamespace:     cfg.RouterNamespace,
		SandboxdAuthToken:   cfg.SandboxdToken,
		Labels:              map[string]string{label: ""},
		SandboxReadyTimeout: readyTimeout,
		CleanupTimeout:      cleanupTimeout,
		Logger:              log,
		K8sHelper:           k8s,
	}
	// New checks the options without contacting the cluster, so a bad
	// setting fails here rather than at the first job.
	if _, err := agentsandbox.New(ctx, opts); err != nil {
		return nil, fmt.Errorf("k8s sandbox: %w", err)
	}

	return &Provider{opts: opts}, nil
}

// Create claims a sandbox from the warm pool and connects to its sandboxd.
// If that fails, the claim is deleted.
func (p *Provider) Create(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := agentsandbox.New(ctx, p.opts)
	if err != nil {
		return nil, fmt.Errorf("create sandbox: %w", err)
	}

	if err := sb.Open(ctx); err != nil {
		return nil, fmt.Errorf("create sandbox: %w", err)
	}

	logging.Get(ctx).Info("k8s sandbox: claimed a sandbox from the warm pool",
		"claim", sb.ClaimName(), "sandbox", sb.SandboxName(), "pod", sb.PodName())

	return &k8sSandbox{sb: sb, secrets: spec.Secrets}, nil
}

// k8sSandbox is a sandbox backed by one SandboxClaim.
type k8sSandbox struct {
	sb      *agentsandbox.Sandbox
	secrets map[string]string // added to every process's env

	destroyed atomic.Bool // Destroy was called, so Start must fail
}

// Destroy deletes the SandboxClaim. The controller then deletes its Sandbox
// and pod, which kills every process still running in it; Wait on such a
// process returns an error. Destroy does not wait for the pod to be gone.
// It is safe to call more than once; Start fails after the first call.
func (s *k8sSandbox) Destroy(ctx context.Context) error {
	if s.destroyed.Swap(true) {
		return nil
	}

	if err := s.sb.Close(ctx); err != nil {
		return fmt.Errorf("destroy sandbox: %w", err)
	}

	logging.Get(ctx).Debug("k8s sandbox: deleted claim", "claim", s.sb.ClaimName())

	return nil
}
