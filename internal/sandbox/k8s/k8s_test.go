package k8s

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	agentsv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsclient "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/kind/pkg/cluster"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// These tests run against a throwaway kind cluster (Kubernetes in Docker)
// with the agent-sandbox controller and its extensions installed, and a
// SandboxTemplate and SandboxWarmPool like an operator would make. The
// provider runs as a service account with only the RBAC rules the README
// lists. TestMain creates it all and deletes the cluster at the end; it
// needs Docker on the host and network access to pull images. If a run is
// killed, delete the leftover cluster with
//
//	kind get clusters
//	kind delete cluster --name <name>

// agentSandboxVersion is the agent-sandbox release installed in the test
// cluster. Keep it in step with sigs.k8s.io/agent-sandbox in go.mod.
const agentSandboxVersion = "v1.0.14"

// testImage is small and has sh, sleep and nc. The template runs it as a
// non-root user, with sandboxd copied in from sandboxdImage.
const testImage = "alpine:3.22"

// sandboxdImage holds the sandboxd binary at /usr/local/bin/sandboxd.
const sandboxdImage = "registry.k8s.io/agent-sandbox/sandboxd:" + agentSandboxVersion

// testToken is the token the test sandboxd requires.
const testToken = "test-token"

// testNamespace, testTemplate and testWarmPool are where the tests claim
// sandboxes from. testServiceAccount is who the provider runs as.
const (
	testNamespace      = "default"
	testTemplate       = "test-template"
	testWarmPool       = "test-pool"
	testServiceAccount = "claude-copilot"
)

// TestMain sets these. kubeconfigPath is the cluster admin, for the tests'
// own checks; providerKubeconfigPath is testServiceAccount, for the
// provider.
var kubeconfigPath, providerKubeconfigPath string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests creates the cluster, runs the tests and deletes the cluster. It
// is separate from TestMain so that its defers run before os.Exit.
func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "k8s-sandbox-test-")
	if err != nil {
		slog.Error("make temp dir", "err", err)
		return 1
	}
	defer os.RemoveAll(dir)

	// Write the kubeconfig to our own file, not ~/.kube/config.
	kubeconfigPath = filepath.Join(dir, "kubeconfig")
	name := "claude-copilot-test-" + strings.ToLower(rand.Text()[:8])
	kind := cluster.NewProvider()

	slog.Info("creating kind cluster", "name", name)

	err = kind.Create(name,
		cluster.CreateWithKubeconfigPath(kubeconfigPath),
		cluster.CreateWithWaitForReady(3*time.Minute),
		cluster.CreateWithDisplayUsage(false),
		cluster.CreateWithDisplaySalutation(false),
	)
	if err != nil {
		slog.Error("create kind cluster", "err", err)
		return 1
	}
	defer func() {
		if err := kind.Delete(name, kubeconfigPath); err != nil {
			slog.Error("delete kind cluster", "name", name, "err", err)
		}
	}()

	ctx := context.Background()
	if err := installAgentSandbox(ctx); err != nil {
		slog.Error("install agent-sandbox", "err", err)
		return 1
	}

	if err := createWarmPool(ctx); err != nil {
		slog.Error("create warm pool", "err", err)
		return 1
	}

	providerKubeconfigPath = filepath.Join(dir, "provider-kubeconfig")
	if err := createServiceAccount(ctx, providerKubeconfigPath); err != nil {
		slog.Error("create service account", "err", err)
		return 1
	}

	return m.Run()
}

// installAgentSandbox installs the agent-sandbox controller, its extensions
// and their CRDs from the release manifest, then waits for the controller to
// be running.
func installAgentSandbox(ctx context.Context) error {
	url := "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/" + agentSandboxVersion + "/sandbox-with-extensions.yaml"

	manifest, err := downloadFile(ctx, url)
	if err != nil {
		return err
	}

	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return err
	}

	if err := applyManifest(ctx, restConfig, manifest); err != nil {
		return err
	}

	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}

	return waitForDeployment(ctx, kube, "agent-sandbox-system", "agent-sandbox-controller")
}

// downloadFile returns the body of url.
func downloadFile(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, res.Status)
	}

	return io.ReadAll(res.Body)
}

// applyManifest creates or updates every object in a multi-document YAML
// manifest, like `kubectl apply --server-side`.
func applyManifest(ctx context.Context, restConfig *rest.Config, manifest []byte) error {
	dyn, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return err
	}

	disc, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		return err
	}

	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disc))

	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)

	for {
		var obj unstructured.Unstructured

		err := decoder.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("decode manifest: %w", err)
		}

		if obj.Object == nil {
			continue // an empty document
		}

		gvk := obj.GroupVersionKind()

		mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return fmt.Errorf("find resource for %s: %w", gvk, err)
		}

		resource := dyn.Resource(mapping.Resource)

		var client dynamic.ResourceInterface = resource
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			client = resource.Namespace(obj.GetNamespace())
		}

		_, err = client.Apply(ctx, obj.GetName(), &obj, metav1.ApplyOptions{FieldManager: "k8s-sandbox-test", Force: true})
		if err != nil {
			return fmt.Errorf("apply %s %s: %w", gvk.Kind, obj.GetName(), err)
		}
	}
}

// waitForDeployment polls until the deployment has a ready pod.
func waitForDeployment(ctx context.Context, kube kubernetes.Interface, namespace, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	for {
		d, err := kube.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil && d.Status.AvailableReplicas > 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for deployment %s/%s: %w", namespace, name, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// createWarmPool creates the test SandboxTemplate, following the README's
// advice, and a SandboxWarmPool for it. The template sets no
// networkPolicy, so the controller applies its default one.
func createWarmPool(ctx context.Context) error {
	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return err
	}

	client, err := extensionsclient.NewForConfig(restConfig)
	if err != nil {
		return err
	}

	hardened := &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	pod := corev1.PodSpec{
		// Copy sandboxd into the pod, so it can run in testImage.
		InitContainers: []corev1.Container{{
			Name:            "install-sandboxd",
			Image:           sandboxdImage,
			Command:         []string{"cp", "/usr/local/bin/sandboxd", "/sandboxd-bin/sandboxd"},
			SecurityContext: hardened,
			VolumeMounts:    []corev1.VolumeMount{{Name: "sandboxd-bin", MountPath: "/sandboxd-bin"}},
		}},
		Containers: []corev1.Container{{
			Name:  "sandbox",
			Image: testImage,
			Command: []string{"/sandboxd-bin/sandboxd", "--root-dir=/workspace",
				"--auth-token-sha256=" + fmt.Sprintf("%x", sha256.Sum256([]byte(testToken)))},
			SecurityContext: hardened,
			ReadinessProbe: &corev1.Probe{
				HTTPGet: &corev1.HTTPGetAction{Path: "/v1/health", Port: intstr.FromInt32(8080)},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "sandboxd-bin", MountPath: "/sandboxd-bin", ReadOnly: true},
				{Name: "workspace", MountPath: "/workspace"},
			},
		}},
		Volumes: []corev1.Volume{
			{Name: "sandboxd-bin", EmptyDir: &corev1.EmptyDirVolumeSource{}},
			{Name: "workspace", EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
		SecurityContext: &corev1.PodSecurityContext{
			RunAsUser:      new(int64(1000)),
			RunAsNonRoot:   new(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		EnableServiceLinks:            new(false),
		TerminationGracePeriodSeconds: new(int64(0)),
	}
	template := &extensionsv1beta1.SandboxTemplate{
		Name: testTemplate,
		Spec: extensionsv1beta1.SandboxTemplateSpec{
			PodTemplate: agentsv1beta1.PodTemplate{Spec: pod},
		},
	}

	_, err = client.ExtensionsV1beta1().SandboxTemplates(testNamespace).Create(ctx, template, metav1.CreateOptions{})
	if err != nil {
		return err
	}

	pool := &extensionsv1beta1.SandboxWarmPool{
		Name: testWarmPool,
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    new(int32(2)),
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: testTemplate},
		},
	}
	_, err = client.ExtensionsV1beta1().SandboxWarmPools(testNamespace).Create(ctx, pool, metav1.CreateOptions{})

	return err
}

// createServiceAccount creates testServiceAccount with the README's Role,
// and writes a kubeconfig that uses its token to path.
func createServiceAccount(ctx context.Context, path string) error {
	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return err
	}

	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}

	account := &corev1.ServiceAccount{Name: testServiceAccount}
	if _, err := kube.CoreV1().ServiceAccounts(testNamespace).Create(ctx, account, metav1.CreateOptions{}); err != nil {
		return err
	}
	// Keep in step with the RBAC section of the README.
	role := &rbacv1.Role{
		Name: testServiceAccount,
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"extensions.agents.x-k8s.io"}, Resources: []string{"sandboxclaims"}, Verbs: []string{"create", "get", "list", "watch", "delete"}},
			{APIGroups: []string{"agents.x-k8s.io"}, Resources: []string{"sandboxes"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{""}, Resources: []string{"pods/portforward"}, Verbs: []string{"create"}},
		},
	}
	if _, err := kube.RbacV1().Roles(testNamespace).Create(ctx, role, metav1.CreateOptions{}); err != nil {
		return err
	}

	binding := &rbacv1.RoleBinding{
		Name:     testServiceAccount,
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: testServiceAccount, Namespace: testNamespace}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: testServiceAccount},
	}
	if _, err := kube.RbacV1().RoleBindings(testNamespace).Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		return err
	}

	token, err := kube.CoreV1().ServiceAccounts(testNamespace).CreateToken(ctx, testServiceAccount,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: new(int64(2 * 60 * 60))}},
		metav1.CreateOptions{})
	if err != nil {
		return err
	}

	kubeconfig := clientcmdapi.NewConfig()
	kubeconfig.Clusters["kind"] = &clientcmdapi.Cluster{Server: restConfig.Host, CertificateAuthorityData: restConfig.CAData}
	kubeconfig.AuthInfos[testServiceAccount] = &clientcmdapi.AuthInfo{Token: token.Status.Token}
	kubeconfig.Contexts["provider"] = &clientcmdapi.Context{Cluster: "kind", AuthInfo: testServiceAccount, Namespace: testNamespace}
	kubeconfig.CurrentContext = "provider"

	return clientcmd.WriteToFile(*kubeconfig, path)
}

// makeProvider returns a provider that claims from the test warm pool, as
// testServiceAccount.
func makeProvider(t *testing.T) *Provider {
	t.Helper()
	// NewProvider finds the cluster through KUBECONFIG, like kubectl, and
	// the namespace through the kubeconfig's context.
	t.Setenv("KUBECONFIG", providerKubeconfigPath)

	p, err := NewProvider(t.Context(), &Config{WarmPool: testWarmPool, SandboxdToken: testToken})
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// makeAdminClient returns a client for the test cluster as its admin, for
// checks the provider's service account may not make.
func makeAdminClient(t *testing.T) kubernetes.Interface {
	t.Helper()

	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}

	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		t.Fatal(err)
	}

	return kube
}

func makeSandbox(t *testing.T, p *Provider) *k8sSandbox {
	t.Helper()

	sb, err := p.Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = sb.Destroy(context.WithoutCancel(t.Context())) })

	return sb.(*k8sSandbox)
}

// Every process gets the sandbox's secrets as env; StartRequest.Env wins.
func TestSecrets(t *testing.T) {
	spec := sandbox.Spec{Secrets: map[string]string{"TOKEN": "secret", "SHARED": "from-secrets"}}

	sb, err := makeProvider(t).Create(t.Context(), spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = sb.Destroy(context.WithoutCancel(t.Context())) })

	for range 2 {
		res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{
			Args: []string{"sh", "-c", "echo $TOKEN $SHARED"},
			Env:  map[string]string{"SHARED": "from-env"},
		})
		if err != nil {
			t.Fatal(err)
		}

		if want := "secret from-env\n"; string(res.Stdout) != want {
			t.Errorf("TOKEN SHARED = %q, want %q", res.Stdout, want)
		}
	}
}

func TestRun(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))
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
		{name: "nonzero exit is not an error", req: sandbox.ExecRequest{Args: []string{"sh", "-c", "echo x; exit 3"}}, wantStdout: "x\n", wantCode: 3},
		{name: "env", req: sandbox.ExecRequest{Args: []string{"sh", "-c", "echo $A"}, Env: map[string]string{"A": "b"}}, wantStdout: "b\n"},
		{name: "env with quotes", req: sandbox.ExecRequest{Args: []string{"sh", "-c", `printf %s "$A"`}, Env: map[string]string{"A": "it's \"$x\"\nok"}}, wantStdout: "it's \"$x\"\nok"},
		{name: "workdir", req: sandbox.ExecRequest{Args: []string{"pwd"}}, wantStdout: "/workspace\n"},
		{name: "subdir", req: sandbox.ExecRequest{Args: []string{"pwd"}, Dir: "a/b"}, wantStdout: "/workspace/a/b\n"},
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
	sb := makeSandbox(t, makeProvider(t))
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
	p := makeProvider(t)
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

func TestNoServiceAccountToken(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

	res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{
		Args: []string{"test", "-e", "/var/run/secrets/kubernetes.io/serviceaccount/token"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if res.ExitCode == 0 {
		t.Error("the sandbox has a Kubernetes service account token")
	}
}

func TestStartError(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

	tests := []struct {
		name string
		req  sandbox.StartRequest
	}{
		{"empty args", sandbox.StartRequest{}},
		{"missing dir", sandbox.StartRequest{Args: []string{"true"}, Dir: "no-such-dir"}},
		{"dir escape", sandbox.StartRequest{Args: []string{"true"}, Dir: "../x"}},
		{"absolute dir", sandbox.StartRequest{Args: []string{"true"}, Dir: "/etc"}},
		{"bad env key", sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{"A=B": "c"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := sb.Start(t.Context(), &tt.req); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestMissingCommandExits127(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

	res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{Args: []string{"definitely-not-a-real-binary-xyz"}})
	if err != nil {
		t.Fatal(err)
	}

	if res.ExitCode != 127 {
		t.Errorf("ExitCode = %d, want 127; stderr %q", res.ExitCode, res.Stderr)
	}
}

func TestWriteAfterExitIsEPIPE(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))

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
	sb := makeSandbox(t, makeProvider(t))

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
	sb := makeSandbox(t, makeProvider(t))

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
	sb := makeSandbox(t, makeProvider(t))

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

func TestWrongTokenIsRejected(t *testing.T) {
	t.Setenv("KUBECONFIG", providerKubeconfigPath)

	p, err := NewProvider(t.Context(), &Config{WarmPool: testWarmPool, SandboxdToken: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	// Create does not call sandboxd yet; Start is the first call.
	sb := makeSandbox(t, p)

	_, err = sb.Start(t.Context(), &sandbox.StartRequest{Args: []string{"true"}})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("Start = %v, want Unauthenticated", err)
	}
}

func TestLoadConfigNeedsWarmPool(t *testing.T) {
	t.Setenv("SANDBOX_K8S_WARM_POOL", "")

	if _, err := LoadConfig(); err == nil {
		t.Error("LoadConfig succeeded without SANDBOX_K8S_WARM_POOL")
	}
}

// The template sets no networkPolicy, so the controller's default applies:
// the public internet only. Even the Kubernetes API server is out of reach.
func TestNetworkPolicyBlocksClusterTraffic(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))
	ctx := t.Context()

	// A public address works, so a failure below is the policy, not nc.
	if !canConnect(t, sb, "1.1.1.1") {
		t.Fatal("the sandbox cannot reach 1.1.1.1:443")
	}

	svc, err := makeAdminClient(t).CoreV1().Services("default").Get(ctx, "kubernetes", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if canConnect(t, sb, svc.Spec.ClusterIP) {
		t.Errorf("the sandbox reached the Kubernetes API server at %s", svc.Spec.ClusterIP)
	}
}

// canConnect reports whether a TCP connection from sb to ip:443 works
// within 3 seconds.
func canConnect(t *testing.T, sb *k8sSandbox, ip string) bool {
	t.Helper()

	res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{
		Args: []string{"nc", "-z", "-w", "3", ip, "443"},
	})
	if err != nil {
		t.Fatal(err)
	}

	return res.ExitCode == 0
}

func TestKillStopsChildren(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))
	ctx := t.Context()

	// The shell starts sleep in the background, prints its PID, and waits.
	stdout, stdoutWriter := io.Pipe()

	proc, err := sb.Start(ctx, &sandbox.StartRequest{
		Args:   []string{"sh", "-c", "sleep 300 & echo $!; wait"},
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

	res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{Args: []string{"kill", "-0", strconv.Itoa(childPID)}})
	if err != nil {
		t.Fatal(err)
	}

	if res.ExitCode == 0 {
		t.Error("the child process still runs after Kill")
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
	sb := makeSandbox(t, makeProvider(t))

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

func TestDestroy(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))
	ctx := t.Context()
	claim, pod := sb.sb.ClaimName(), sb.sb.PodName()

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

	if !waitForGone(t, claim, pod) {
		t.Error("claim or pod still exists 2 minutes after Destroy")
	}

	if _, err := sb.Start(ctx, &sandbox.StartRequest{Args: []string{"true"}}); err == nil {
		t.Error("Start after Destroy succeeded")
	}
}

// waitForGone polls for up to 2 minutes until the claim and the pod are
// both deleted.
func waitForGone(t *testing.T, claim, pod string) bool {
	t.Helper()

	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}

	claims, err := extensionsclient.NewForConfig(restConfig)
	if err != nil {
		t.Fatal(err)
	}

	kube := makeAdminClient(t)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	for {
		_, claimErr := claims.ExtensionsV1beta1().SandboxClaims(testNamespace).Get(ctx, claim, metav1.GetOptions{})

		_, podErr := kube.CoreV1().Pods(testNamespace).Get(ctx, pod, metav1.GetOptions{})
		if apierrors.IsNotFound(claimErr) && apierrors.IsNotFound(podErr) {
			return true
		}

		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
}
