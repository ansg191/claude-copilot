// Package k8s is a sandbox provider that runs each sandbox as a Kubernetes
// pod, managed by the agent-sandbox controller
// (https://agent-sandbox.sigs.k8s.io/). Processes run in the pod with
// Kubernetes exec, the same way `kubectl exec` does.
package k8s

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	agentsv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	agentsclient "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

var (
	_ sandbox.Provider = (*Provider)(nil)
	_ sandbox.Sandbox  = (*k8sSandbox)(nil)
	_ sandbox.Process  = (*process)(nil)
)

// label marks every Sandbox object this provider makes. To clean up after
// a crash:
//
//	kubectl delete sandboxes -l claude-copilot.sandbox
const label = "claude-copilot.sandbox"

// containerName is the name of the one container in a sandbox pod.
const containerName = "sandbox"

// readyTimeout bounds how long Create waits for the pod to start. It
// covers pulling the image, which can be slow.
const readyTimeout = 5 * time.Minute

// cleanupTimeout bounds the calls made when the caller's ctx may already
// be cancelled: killing processes, and deleting a sandbox that never got
// ready.
const cleanupTimeout = 30 * time.Second

// Config holds settings for the k8s provider.
type Config struct {
	Image     string // SANDBOX_K8S_IMAGE, required; see Provider
	Workdir   string // SANDBOX_K8S_WORKDIR, default "/home/agent/workspace"; absolute path in the container
	Namespace string // SANDBOX_K8S_NAMESPACE, default: the kubeconfig's namespace
}

// LoadConfig reads the k8s provider config from the environment. The
// cluster itself is found the way kubectl finds it: KUBECONFIG, then
// ~/.kube/config, then the service account of the pod claude-copilot runs
// in.
func LoadConfig() (Config, error) {
	cfg := Config{
		Image:     os.Getenv("SANDBOX_K8S_IMAGE"),
		Workdir:   os.Getenv("SANDBOX_K8S_WORKDIR"),
		Namespace: os.Getenv("SANDBOX_K8S_NAMESPACE"),
	}
	if cfg.Image == "" {
		return Config{}, errors.New("SANDBOX_K8S_IMAGE is not set")
	}
	if cfg.Workdir == "" {
		cfg.Workdir = "/home/agent/workspace"
	}
	return cfg, nil
}

// Provider makes one agent-sandbox Sandbox, and so one pod, per sandbox.
// The agent-sandbox controller must be installed in the cluster.
//
// The pod runs Image with "sleep infinity" as its command, so the image
// needs sleep and sh. An empty volume is mounted at Workdir; it lives as
// long as the pod. Each process is started with Kubernetes exec and gets the
// image's env and user, plus StartRequest.Env.
//
// There is no default image. The image gets the job's secrets, and a short
// name like the docker provider's "sbx/claude" would make nodes pull
// docker.io/sbx/claude, which this project does not control. Give a full
// reference with the registry. The image is pulled only if the node does not
// have it yet, so pin a tag or digest rather than "latest".
type Provider struct {
	cfg       Config
	namespace string
	rest      *rest.Config
	kube      kubernetes.Interface
	sandboxes agentsclient.Interface
}

// NewProvider loads the kubeconfig and returns a Provider using cfg. It
// does not contact the cluster yet.
func NewProvider(cfg Config) (*Provider, error) {
	if cfg.Image == "" {
		return nil, errors.New("k8s sandbox: empty image")
	}
	if !path.IsAbs(cfg.Workdir) {
		return nil, fmt.Errorf("k8s sandbox: workdir %q is not an absolute path", cfg.Workdir)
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

	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("k8s sandbox: %w", err)
	}
	sandboxes, err := agentsclient.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("k8s sandbox: %w", err)
	}

	return &Provider{
		cfg:       cfg,
		namespace: namespace,
		rest:      restConfig,
		kube:      kube,
		sandboxes: sandboxes,
	}, nil
}

// Create makes a Sandbox object and waits until its pod is running.
func (p *Provider) Create(ctx context.Context, _ sandbox.Spec) (sandbox.Sandbox, error) {
	sandboxes := p.sandboxes.AgentsV1beta1().Sandboxes(p.namespace)

	created, err := sandboxes.Create(ctx, p.makeSandboxObject(), metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("create sandbox: %w", err)
	}

	// The controller names the pod after the Sandbox.
	sb := &k8sSandbox{provider: p, name: created.Name}

	if err := p.waitReady(ctx, created.Name); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		_ = sb.Destroy(cleanupCtx)
		return nil, err
	}
	return sb, nil
}

// makeSandboxObject returns the Sandbox object for a new sandbox.
func (p *Provider) makeSandboxObject() *agentsv1beta1.Sandbox {
	const volumeName = "workspace"

	pod := corev1.PodSpec{
		Containers: []corev1.Container{{
			Name:            containerName,
			Image:           p.cfg.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			// Keep the pod running. Processes are started with exec.
			Command:    []string{"sleep", "infinity"},
			WorkingDir: p.cfg.Workdir,
			VolumeMounts: []corev1.VolumeMount{{
				Name:      volumeName,
				MountPath: p.cfg.Workdir,
			}},
		}},
		Volumes: []corev1.Volume{{
			Name:     volumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		}},
		// The agent must not get a token for the Kubernetes API, nor learn
		// the cluster's services from env vars.
		AutomountServiceAccountToken: new(false),
		EnableServiceLinks:           new(false),
		// Makes the pod's pause process PID 1, so it reaps processes left
		// without a parent, such as those Kill stops. sleep would not.
		ShareProcessNamespace: new(true),
		// sleep ignores SIGTERM, and nothing in the pod needs time to shut
		// down, so delete the pod at once.
		TerminationGracePeriodSeconds: new(int64(0)),
	}

	return &agentsv1beta1.Sandbox{
		GenerateName: "claude-copilot-",
		Labels:       map[string]string{label: ""},
		Spec: agentsv1beta1.SandboxSpec{
			PodTemplate: agentsv1beta1.PodTemplate{Spec: pod},
		},
	}
}

// waitReady polls the Sandbox until the controller marks it Ready, for at
// most readyTimeout.
func (p *Provider) waitReady(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	sandboxes := p.sandboxes.AgentsV1beta1().Sandboxes(p.namespace)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	lastStatus := "no status yet"
	for {
		sb, err := sandboxes.Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			ready := meta.FindStatusCondition(sb.Status.Conditions, string(agentsv1beta1.SandboxConditionReady))
			if ready != nil && ready.Status == metav1.ConditionTrue {
				return nil
			}
			if ready != nil {
				lastStatus = ready.Reason + ": " + ready.Message
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for sandbox %s to be ready (%s): %w", name, lastStatus, ctx.Err())
		case <-ticker.C:
		}
	}
}

// k8sSandbox is a sandbox backed by one agent-sandbox Sandbox and its pod.
type k8sSandbox struct {
	provider *Provider
	name     string // name of the Sandbox object and of its pod

	destroyed atomic.Bool // Destroy was called, so Start must fail
}

// Destroy deletes the Sandbox. The controller then deletes its pod, which
// kills every process still running in it; Wait on such a process may
// return an error. Destroy does not wait for the pod to be gone. It is safe
// to call more than once; Start fails after the first call.
func (s *k8sSandbox) Destroy(ctx context.Context) error {
	s.destroyed.Store(true)

	// Foreground: the Sandbox is only gone once its pod is.
	propagation := metav1.DeletePropagationForeground
	err := s.provider.sandboxes.AgentsV1beta1().Sandboxes(s.provider.namespace).
		Delete(ctx, s.name, metav1.DeleteOptions{PropagationPolicy: &propagation})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete sandbox %s: %w", s.name, err)
	}
	return nil
}
