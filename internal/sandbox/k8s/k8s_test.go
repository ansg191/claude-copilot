package k8s

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	utilexec "k8s.io/client-go/util/exec"
	"sigs.k8s.io/kind/pkg/cluster"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// These tests run against a throwaway kind cluster (Kubernetes in Docker)
// with the agent-sandbox controller installed. TestMain creates it and
// deletes it at the end; it needs Docker on the host and network access to
// pull images. If a run is killed, delete the leftover cluster with
//
//	kind get clusters
//	kind delete cluster --name <name>

// agentSandboxVersion is the agent-sandbox release installed in the test
// cluster. Keep it in step with sigs.k8s.io/agent-sandbox in go.mod.
const agentSandboxVersion = "v1.0.14"

// testImage is small and has sh and sleep.
const testImage = "alpine:3.22"

// kubeconfigPath is the kubeconfig of the test cluster. TestMain sets it.
var kubeconfigPath string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests creates the cluster, runs the tests and deletes the cluster. It
// is separate from TestMain so that its defers run before os.Exit.
func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "k8s-sandbox-test-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)

	// Write the kubeconfig to our own file, not ~/.kube/config.
	kubeconfigPath = filepath.Join(dir, "kubeconfig")
	name := "claude-copilot-test-" + strings.ToLower(rand.Text()[:8])
	kind := cluster.NewProvider()

	log.Printf("creating kind cluster %s", name)
	err = kind.Create(name,
		cluster.CreateWithKubeconfigPath(kubeconfigPath),
		cluster.CreateWithWaitForReady(3*time.Minute),
		cluster.CreateWithDisplayUsage(false),
		cluster.CreateWithDisplaySalutation(false),
	)
	if err != nil {
		log.Fatalf("create kind cluster: %v", err)
	}
	defer func() {
		if err := kind.Delete(name, kubeconfigPath); err != nil {
			log.Printf("delete kind cluster %s: %v", name, err)
		}
	}()

	ctx := context.Background()
	if err := installAgentSandbox(ctx); err != nil {
		log.Printf("install agent-sandbox: %v", err)
		return 1
	}
	return m.Run()
}

// installAgentSandbox installs the agent-sandbox controller and CRD from
// its release manifest, then waits for the controller to be running.
func installAgentSandbox(ctx context.Context) error {
	url := "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/" + agentSandboxVersion + "/sandbox.yaml"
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

// makeProvider returns a provider for testImage in the test cluster.
func makeProvider(t *testing.T) *Provider {
	t.Helper()
	// NewProvider finds the cluster through KUBECONFIG, like kubectl.
	t.Setenv("KUBECONFIG", kubeconfigPath)
	p, err := NewProvider(Config{Image: testImage, Workdir: "/workspace", Namespace: "default"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func makeSandbox(t *testing.T, p *Provider) *k8sSandbox {
	t.Helper()
	sb, err := p.Create(t.Context(), sandbox.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = sb.Destroy(context.Background()) })
	return sb.(*k8sSandbox)
}

func TestRun(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))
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
		{"missing binary", sandbox.StartRequest{Args: []string{"definitely-not-a-real-binary-xyz"}}},
		{"dir escape", sandbox.StartRequest{Args: []string{"true"}, Dir: "../x"}},
		{"absolute dir", sandbox.StartRequest{Args: []string{"true"}, Dir: "/etc"}},
		{"bad env key", sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{"A=B": "c"}}},
		{"env key with space", sandbox.StartRequest{Args: []string{"true"}, Env: map[string]string{"A B": "c"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := sb.Start(t.Context(), tt.req); err == nil {
				t.Fatal("expected error")
			}
		})
	}

	// "missing binary" fails after the env file is written, and must not
	// leave it behind.
	res, err := sandbox.Run(t.Context(), sb, sandbox.ExecRequest{
		Args: []string{"sh", "-c", "ls /tmp/claude-copilot-env-* 2> /dev/null"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) > 0 {
		t.Errorf("env files left after failed starts: %s", res.Stdout)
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
	proc, err := sb.Start(t.Context(), sandbox.StartRequest{Args: []string{"sleep", "60"}})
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
	proc, err := sb.Start(t.Context(), sandbox.StartRequest{Args: []string{"sh", "-c", "exit 3"}})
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

func TestKillScript(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))
	ctx := t.Context()

	t.Run("group is gone", func(t *testing.T) {
		err := sb.runScript(ctx, killScript, []string{"99999"}, nil)
		exitErr, ok := errors.AsType[utilexec.ExitError](err)
		if !ok || exitErr.ExitStatus() != groupGoneCode {
			t.Errorf("err = %v, want exit code %d", err, groupGoneCode)
		}
	})

	t.Run("process does not lead a group", func(t *testing.T) {
		// A background child of a shell is in the shell's group.
		res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{
			Args: []string{"sh", "-c", "sleep 300 > /dev/null 2>&1 & echo $!"},
		})
		if err != nil {
			t.Fatal(err)
		}
		childPID := strings.TrimSpace(string(res.Stdout))

		err = sb.runScript(ctx, killScript, []string{childPID}, nil)
		if err == nil || !strings.Contains(err.Error(), "does not lead a process group") {
			t.Errorf("err = %v, want a failed kill", err)
		}
	})
}

func TestWaitForPIDStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := waitForPID(ctx, make(chan int), make(chan struct{}))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want Canceled", err)
	}
}

func TestLoadConfigNeedsImage(t *testing.T) {
	t.Setenv("SANDBOX_K8S_IMAGE", "")
	if _, err := LoadConfig(); err == nil {
		t.Error("LoadConfig succeeded without SANDBOX_K8S_IMAGE")
	}
}

func TestKillStopsChildren(t *testing.T) {
	sb := makeSandbox(t, makeProvider(t))
	ctx := t.Context()

	// The shell starts sleep in the background, prints its PID, and waits.
	stdout, stdoutWriter := io.Pipe()
	proc, err := sb.Start(ctx, sandbox.StartRequest{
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
	proc, err := sb.Start(t.Context(), sandbox.StartRequest{Args: []string{"cat"}, Stdout: &out})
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
	p := makeProvider(t)
	sb := makeSandbox(t, p)
	ctx := t.Context()

	proc, err := sb.Start(ctx, sandbox.StartRequest{Args: []string{"sleep", "60"}})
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

	if !waitForSandboxGone(ctx, p, sb.name) {
		t.Error("Sandbox still exists 2 minutes after Destroy")
	}
	if _, err := sb.Start(ctx, sandbox.StartRequest{Args: []string{"true"}}); err == nil {
		t.Error("Start after Destroy succeeded")
	}
}

// waitForSandboxGone polls for up to 2 minutes until the Sandbox is
// deleted. With foreground deletion that is after its pod is gone.
func waitForSandboxGone(ctx context.Context, p *Provider, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		_, err := p.sandboxes.AgentsV1beta1().Sandboxes(p.namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
}
