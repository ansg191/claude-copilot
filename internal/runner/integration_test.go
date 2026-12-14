package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ansg191/claude-copilot/internal/agent"
	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/sandbox/local"
)

// fakeClaudeScript answers each stdin line with one result event whose text
// reports what the agent would see: its directory, branch and HEAD, whether
// HOME differs from the checkout, whether the diff base origin/main was
// fetched, whether the token leaked into .git/config, what a credential
// request for an https host returns (nothing: file:// gets no helper), the
// author of a commit made with no explicit identity, and whether a push
// works.
const fakeClaudeScript = `#!/bin/sh
while IFS= read -r line; do
  info="dir=$(basename "$PWD") branch=$(git rev-parse --abbrev-ref HEAD) head=$(git rev-parse HEAD)"
  [ "$HOME" != "$PWD" ] && info="$info home=ok"
  git rev-parse -q --verify refs/remotes/origin/main >/dev/null && info="$info base=ok"
  grep -q "$GITLAB_TOKEN" .git/config && info="$info LEAK"
  cred=$(printf 'protocol=https\nhost=gitlab.example.com\n\n' | git credential fill 2>/dev/null | tr '\n' ' ')
  info="$info cred=[$cred]"
  echo pushed > pushed.txt && git add pushed.txt &&
    git commit -qm push && info="$info author=$(git log -1 --format=%an/%ae)" &&
    git push -q origin "HEAD:refs/heads/pushed-$(git rev-parse --abbrev-ref HEAD)" 2>/dev/null && info="$info push=ok"
  printf '{"type":"result","subtype":"success","result":"%s","session_id":"s","total_cost_usd":0.5,"is_error":false}\n' "$info"
done
`

// runHostGit runs git on the host with an isolated HOME and no system config.
func runHostGit(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.Command("git", args...)
	cmd.Dir = dir

	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}

	return strings.TrimSpace(string(out))
}

// makeOrigin creates a bare repo with branch main, branch feature and the
// MR ref refs/merge-requests/7/head (= feature). It returns the bare repo
// dir and feature's commit.
func makeOrigin(t *testing.T) (bare, feature string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "origin.git")
	work := filepath.Join(root, "work")
	runHostGit(t, root, "init", "-q", "--bare", "-b", "main", bare)
	runHostGit(t, root, "init", "-q", "-b", "main", work)

	if err := os.WriteFile(filepath.Join(work, "README"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runHostGit(t, work, "add", "README")
	runHostGit(t, work, "commit", "-qm", "init")
	runHostGit(t, work, "push", "-q", bare, "main")
	runHostGit(t, work, "commit", "-q", "--allow-empty", "-m", "feature")
	feature = runHostGit(t, work, "rev-parse", "HEAD")
	runHostGit(t, work, "push", "-q", bare, "HEAD:refs/heads/feature", "HEAD:refs/merge-requests/7/head")

	return bare, feature
}

func TestRunJobLocalSandbox(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not installed")
	}

	bare, feature := makeOrigin(t)

	script := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(script, []byte(fakeClaudeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		j          job.Job
		wantBranch string
		wantHead   string
	}{
		{
			name:       "issue",
			j:          job.Job{ID: 1, Target: job.Target{Kind: job.TargetIssue, IID: 1}, CloneURL: "file://" + bare, Ref: "main"},
			wantBranch: "main",
		},
		{
			name: "mr",
			j: job.Job{ID: 2, Target: job.Target{Kind: job.TargetMergeRequest, IID: 7}, CloneURL: "file://" + bare,
				Ref: "refs/merge-requests/7/head", SourceBranch: "feature", TargetBranch: "main"},
			wantBranch: "feature",
			wantHead:   feature,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sandboxRoot := t.TempDir()
			inbox := &fakeInbox{t: t, steps: []inboxStep{{msgs: []job.Message{mention("alice", "go")}}, {closed: true}}}
			r := NewRunner(local.NewProvider(t.Context(), local.Config{Root: sandboxRoot}), agent.NewClaudeCode([]string{script}, "", 0), inbox, &fakeTokens{}, &testOpts)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			o, err := r.RunJob(ctx, &tc.j)
			if err != nil {
				t.Fatalf("RunJob: %v", err)
			}

			if o.Status != job.StatusDone {
				t.Fatalf("outcome = %+v", o)
			}

			checkFakeClaudeSummary(t, o.Summary, tc.wantBranch, tc.wantHead)
			runHostGit(t, bare, "rev-parse", "--verify", "refs/heads/pushed-"+tc.wantBranch)
			checkEmptyDir(t, sandboxRoot)
		})
	}
}

// checkFakeClaudeSummary checks what fakeClaudeScript reported about the
// clone it ran in: on wantBranch (at wantHead, if set), set up for git, and
// with no token in .git/config.
func checkFakeClaudeSummary(t *testing.T, summary, wantBranch, wantHead string) {
	t.Helper()

	for _, want := range []string{
		"dir=repo ",
		"branch=" + wantBranch + " ",
		"home=ok",
		"base=ok",
		"cred=[]", // a file:// URL gets no credential helper
		"push=ok",
		"author=claude-bot/claude-bot@noreply.localhost ",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q missing %q", summary, want)
		}
	}

	if wantHead != "" && !strings.Contains(summary, "head="+wantHead) {
		t.Errorf("summary %q not at MR head %s", summary, wantHead)
	}

	if strings.Contains(summary, "LEAK") {
		t.Error("token written to .git/config")
	}
}

// checkEmptyDir checks that dir holds nothing: every sandbox in it was
// destroyed.
func checkEmptyDir(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 0 {
		t.Errorf("sandbox not destroyed: %v", entries)
	}
}

// TestCredentialHelperScope runs the real git credential machinery with the
// env from makeGitEnv: the token goes to any repository on the clone URL's
// host, never to another host, and helpers from system or global config are
// cleared.
func TestCredentialHelperScope(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	env := makeGitEnv(map[string]string{"GITLAB_TOKEN": testGitLabToken}, "https://gitlab.example.com/g/p.git", "")

	fill := func(host, path string) (string, error) {
		cmd := exec.Command("git", "credential", "fill")
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\npath=" + path + "\n\n")

		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}

		out, err := cmd.Output()

		return string(out), err
	}
	for _, path := range []string{"g/p.git", "g/other.git", "other/project.git"} {
		out, err := fill("gitlab.example.com", path)
		if err != nil || !strings.Contains(out, "username=oauth2\n") || !strings.Contains(out, "password="+testGitLabToken+"\n") {
			t.Errorf("fill for gitlab.example.com/%s = %q, %v; want oauth2 and the token", path, out, err)
		}
	}

	for _, other := range [][2]string{
		{"evil.example.com", "g/p.git"},
		{"gitlab.example.com.evil.com", "g/p.git"},
		{"gitlab.example.com:8443", "g/p.git"},
	} {
		out, err := fill(other[0], other[1])
		if err == nil || strings.Contains(out, testGitLabToken) {
			t.Errorf("fill for %s/%s = %q, %v; want failure without the token", other[0], other[1], out, err)
		}
	}
}

// TestRunJobRejectsBadRefs runs real git check-ref-format in the local
// sandbox: malformed branch names fail before anything is fetched.
func TestRunJobRejectsBadRefs(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	for _, name := range []string{"a..b", "x:y", "has space", "star*", "@{-1}", "a~1", "q?", "end.lock", "ctl\x01"} {
		t.Run(name, func(t *testing.T) {
			inbox := &fakeInbox{t: t}
			r := NewRunner(local.NewProvider(t.Context(), local.Config{Root: t.TempDir()}), agent.NewClaudeCode([]string{"claude"}, "", 0), inbox, &fakeTokens{}, &testOpts)
			j := &job.Job{Target: job.Target{Kind: job.TargetMergeRequest, IID: 1}, CloneURL: "file:///nonexistent",
				Ref: "refs/merge-requests/1/head", SourceBranch: name, TargetBranch: "main"}

			_, err := r.RunJob(t.Context(), j)
			if err == nil || !strings.Contains(err.Error(), "invalid ref") {
				t.Fatalf("RunJob err = %v, want invalid ref", err)
			}
		})
	}
}

// TestAllowProtocol runs real git with makeGitEnv's env: a job cloned over
// https cannot reach a file:// remote, while a file:// job can.
func TestAllowProtocol(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	bare, _ := makeOrigin(t)

	lsRemote := func(cloneURL string) ([]byte, error) {
		cmd := exec.Command("git", "ls-remote", "file://"+bare)

		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
		for k, v := range makeGitEnv(nil, cloneURL, "") {
			cmd.Env = append(cmd.Env, k+"="+v)
		}

		return cmd.CombinedOutput()
	}
	if out, err := lsRemote("https://gitlab.example.com/g/p.git"); err == nil || !strings.Contains(string(out), "not allowed") {
		t.Errorf("file:// remote reachable from an https job: %v\n%s", err, out)
	}

	if out, err := lsRemote("file://" + bare); err != nil {
		t.Errorf("file:// remote unreachable from a file:// job: %v\n%s", err, out)
	}
}

// TestExtProtocolBlocked runs real git with makeGitEnv's env for an https
// job and for a rejected ext:: URL: neither lets an ext:: remote execute.
func TestExtProtocolBlocked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	dir := t.TempDir()
	marker := filepath.Join(dir, "pwned")

	extURL := "ext::sh -c touch% " + marker
	for _, cloneURL := range []string{"https://gitlab.example.com/g/p.git", extURL} {
		cmd := exec.Command("git", "ls-remote", extURL)

		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
		for k, v := range makeGitEnv(nil, cloneURL, "") {
			cmd.Env = append(cmd.Env, k+"="+v)
		}

		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "not allowed") {
			t.Errorf("%s: ext remote not refused: %v\n%s", cloneURL, err, out)
		}

		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s: ext remote executed", cloneURL)
		}
	}
}
