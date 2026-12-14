package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ansg191/claude-copilot/internal/agent"
	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/sandbox"
	"github.com/ansg191/claude-copilot/internal/storage"
)

const (
	testGitLabToken = "glpat-job-secret-123" // the job token fakeTokens hands out
	testTokenID     = 77
	testAPIKey      = "sk-ant-secret-789"
	testOAuthToken  = "sk-ant-oat-secret-012"
)

var testOpts = Options{
	GitLabMCPURL:     "https://gitlab.example.com/api/v4/mcp",
	AnthropicAPIKey:  testAPIKey,
	ClaudeOAuthToken: testOAuthToken,
	BotUsername:      "claude-bot",
}

// fakeTokens hands out the job token testGitLabToken and records what is
// done with it. If sb is set, it also records whether the sandbox was
// already destroyed when the token was revoked.
type fakeTokens struct {
	createErr error
	sb        *fakeSandbox

	mu                    sync.Mutex
	created               []string // "<name> project=<id> asker=<username> push=<canPush>"
	revoked               []int64
	revokeCtxOK           bool // RevokeToken's ctx was not done when called
	destroyedBeforeRevoke bool
}

func (f *fakeTokens) CreateJobToken(_ context.Context, name string, projectID int64, asker string, canPush bool) (gitlabadmin.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.created = append(f.created, fmt.Sprintf("%s project=%d asker=%s push=%t", name, projectID, asker, canPush))
	if f.createErr != nil {
		return gitlabadmin.Token{}, f.createErr
	}

	return gitlabadmin.Token{ID: testTokenID, Value: testGitLabToken}, nil
}

func (f *fakeTokens) RevokeToken(ctx context.Context, id int64) error {
	destroyed := false

	if f.sb != nil {
		f.sb.mu.Lock()
		destroyed = f.sb.destroyed > 0
		f.sb.mu.Unlock()
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.revoked = append(f.revoked, id)
	f.revokeCtxOK = ctx.Err() == nil
	f.destroyedBeforeRevoke = destroyed

	return nil
}

// checkRevoked asserts the job token was revoked exactly once, with a live
// ctx, and (if sb is set) after the sandbox was destroyed.
func (f *fakeTokens) checkRevoked(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()

	if !slices.Equal(f.revoked, []int64{testTokenID}) {
		t.Errorf("revoked tokens = %v, want [%d]", f.revoked, testTokenID)
	}

	if len(f.revoked) > 0 && !f.revokeCtxOK {
		t.Error("RevokeToken called with a done ctx")
	}

	if f.sb != nil && len(f.revoked) > 0 && !f.destroyedBeforeRevoke {
		t.Error("token revoked before the sandbox was destroyed")
	}
}

// claudeAction is what the fake Claude Code does after reading one stdin line.
type claudeAction int

const (
	actReply claudeAction = iota // write the result lines and wait for more input
	actExit                      // write the result lines, then exit (code 0)
	actHang                      // run until killed
)

// claudeScript is the fake Claude Code's behavior for the n-th (0-based)
// stdin line.
type claudeScript func(n int, line string) (out []string, act claudeAction)

// fakeProvider hands out one fakeSandbox.
type fakeProvider struct {
	sb        *fakeSandbox
	createErr error
}

func (p *fakeProvider) Create(_ context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	if p.createErr != nil {
		return nil, p.createErr
	}

	p.sb.secrets = spec.Secrets

	return p.sb, nil
}

// fakeSandbox records every StartRequest. "git" processes exit at once with
// the code from gitExit; "claude" processes run claude.
type fakeSandbox struct {
	gitExit func(args []string) (code int, stderr string)
	claude  claudeScript
	eofExit int // exit code when stdin reaches EOF

	secrets map[string]string // the Spec.Secrets it was created with

	mu           sync.Mutex
	reqs         []sandbox.StartRequest
	claudeProc   *fakeProc
	destroyed    int
	destroyCtxOK bool // Destroy's ctx was not done when called
}

func (f *fakeSandbox) Start(ctx context.Context, req *sandbox.StartRequest) (sandbox.Process, error) {
	// Record a copy that later changes by the caller can't reach.
	rec := *req
	rec.Args = slices.Clone(req.Args)
	rec.Env = maps.Clone(req.Env)

	f.mu.Lock()
	f.reqs = append(f.reqs, rec)
	f.mu.Unlock()

	if req.Args[0] == "git" {
		code, stderr := 0, ""
		if f.gitExit != nil {
			code, stderr = f.gitExit(req.Args[1:])
		}

		if req.Stderr != nil {
			_, _ = io.WriteString(req.Stderr, stderr)
		}

		return &gitProc{code: code}, nil
	}

	stdinR, stdinW := io.Pipe()
	p := &fakeProc{stdinR: stdinR, stdinW: stdinW, done: make(chan struct{}), killed: make(chan struct{}), gotLine: make(chan int, 16)}

	f.mu.Lock()
	f.claudeProc = p

	f.mu.Unlock()
	go p.run(req, f.claude, f.eofExit)
	go func() {
		select {
		case <-ctx.Done():
			_ = p.Kill()
		case <-p.done:
		}
	}()

	return p, nil
}

func (f *fakeSandbox) Destroy(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.destroyed++
	f.destroyCtxOK = ctx.Err() == nil

	return nil
}

func (f *fakeSandbox) copyReqs() []sandbox.StartRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.reqs)
}

func (f *fakeSandbox) gitReqs() []sandbox.StartRequest {
	var out []sandbox.StartRequest

	for _, r := range f.copyReqs() {
		if r.Args[0] == "git" {
			out = append(out, r)
		}
	}

	return out
}

func (f *fakeSandbox) claudeReq() (sandbox.StartRequest, bool) {
	for _, r := range f.copyReqs() {
		if r.Args[0] == "claude" {
			return r, true
		}
	}

	return sandbox.StartRequest{}, false
}

// checkDestroyed asserts Destroy ran exactly once with a live ctx.
func (f *fakeSandbox) checkDestroyed(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.destroyed != 1 {
		t.Errorf("Destroy called %d times, want 1", f.destroyed)
	}

	if f.destroyed > 0 && !f.destroyCtxOK {
		t.Error("Destroy called with a done ctx")
	}
}

// gitProc is a git command that has already exited.
type gitProc struct{ code int }

func (p *gitProc) Write(b []byte) (int, error) { return len(b), nil }
func (p *gitProc) CloseStdin() error           { return nil }
func (p *gitProc) Wait() (int, error)          { return p.code, nil }
func (p *gitProc) Kill() error                 { return nil }

var errKilled = errors.New("killed")

// fakeProc is a fake Claude Code honoring the sandbox.Process contract:
// Wait returns only after the process exited and all its output was written.
type fakeProc struct {
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	done    chan struct{}
	code    int
	killed  chan struct{}
	kill    sync.Once
	gotLine chan int // receives n after each stdin line is read

	mu       sync.Mutex
	contents []string // decoded message.content of each stdin line
	wasKill  bool
}

func (p *fakeProc) run(req *sandbox.StartRequest, script claudeScript, eofExit int) {
	defer close(p.done)
	defer func() { _ = p.stdinR.Close() }()

	br := bufio.NewReader(p.stdinR)
	for n := 0; ; n++ {
		line, err := br.ReadString('\n')
		if err != nil {
			p.code = eofExit
			if errors.Is(err, errKilled) {
				p.code = -1
			}

			return
		}

		var msg struct {
			Type    string `json:"type"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil || msg.Type != "user" {
			panic(fmt.Sprintf("bad stdin line %q", line))
		}

		p.mu.Lock()
		p.contents = append(p.contents, msg.Message.Content)
		p.mu.Unlock()

		p.gotLine <- n

		out, act := script(n, msg.Message.Content)
		for _, o := range out {
			_, _ = io.WriteString(req.Stdout, o+"\n")
		}

		switch act {
		case actExit:
			return
		case actHang:
			<-p.killed
			p.code = -1

			return
		}
	}
}

func (p *fakeProc) Write(b []byte) (int, error) { return p.stdinW.Write(b) }
func (p *fakeProc) CloseStdin() error           { return p.stdinW.Close() }
func (p *fakeProc) Kill() error {
	p.kill.Do(func() {
		p.mu.Lock()
		p.wasKill = true
		p.mu.Unlock()
		close(p.killed)
		_ = p.stdinW.CloseWithError(errKilled)
	})

	return nil
}
func (p *fakeProc) Wait() (int, error) {
	<-p.done
	return p.code, nil
}

func (p *fakeProc) copyContents() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.contents)
}

func (p *fakeProc) checkKilled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.wasKill
}

// inboxStep is one scripted NextMessages answer. before, if set, runs first.
// closed makes NextMessages return storage.ErrJobClosed.
type inboxStep struct {
	msgs   []job.Message
	closed bool
	err    error
	before func()
}

type fakeInbox struct {
	t     *testing.T
	steps []inboxStep

	mu    sync.Mutex
	calls int
}

func (f *fakeInbox) NextMessages(_ context.Context, _ int64) ([]job.Message, error) {
	f.mu.Lock()
	n := f.calls
	f.calls++
	f.mu.Unlock()

	if n >= len(f.steps) {
		f.t.Errorf("unexpected NextMessages call %d", n+1)
		return nil, errors.New("no more steps")
	}

	s := f.steps[n]
	if s.before != nil {
		s.before()
	}

	if s.closed {
		return nil, storage.ErrJobClosed
	}

	return s.msgs, s.err
}

func (f *fakeInbox) countCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

func makeResultLine(text string, cost float64, isError bool) string {
	return fmt.Sprintf(`{"type":"result","subtype":"success","result":%q,"session_id":"sess-1","total_cost_usd":%v,"is_error":%t}`, text, cost, isError)
}

// replyEach answers line n with result "turn n" costing 0.1*(n+1).
func replyEach(n int, _ string) ([]string, claudeAction) {
	return []string{
		`{"type":"system","subtype":"init","session_id":"sess-1"}`,
		makeResultLine(fmt.Sprintf("turn %d", n), 0.1*float64(n+1), false),
	}, actReply
}

func mention(author, body string) job.Message {
	return job.Message{Reason: job.ReasonMention, Author: author, Body: body, NoteID: 1, DiscussionID: "d-" + author}
}

type harness struct {
	sb     *fakeSandbox
	inbox  *fakeInbox
	tokens *fakeTokens
	runner *Runner
}

func makeHarness(t *testing.T, script claudeScript, steps ...inboxStep) *harness {
	sb := &fakeSandbox{claude: script}
	inbox := &fakeInbox{t: t, steps: steps}
	tokens := &fakeTokens{sb: sb}
	cc := agent.NewClaudeCode([]string{"claude"}, "", 0)

	return &harness{sb: sb, inbox: inbox, tokens: tokens, runner: NewRunner(&fakeProvider{sb: sb}, cc, inbox, tokens, &testOpts)}
}

func (h *harness) runJob(t *testing.T, ctx context.Context, j *job.Job) (job.Outcome, error) {
	t.Helper()

	type ret struct {
		o   job.Outcome
		err error
	}

	ch := make(chan ret, 1)

	go func() {
		o, err := h.runner.RunJob(ctx, j)
		ch <- ret{o, err}
	}()

	select {
	case r := <-ch:
		return r.o, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("RunJob did not return")
		return job.Outcome{}, nil
	}
}

// checkNoSecretsInArgv asserts no process got a secret in its argv.
func checkNoSecretsInArgv(t *testing.T, reqs []sandbox.StartRequest) {
	t.Helper()

	for _, r := range reqs {
		argv := strings.Join(r.Args, " ")
		for _, s := range []string{testGitLabToken, testAPIKey, testOAuthToken} {
			if strings.Contains(argv, s) {
				t.Errorf("secret %q in argv %q", s, argv)
			}
		}
	}
}

func TestRunJobClosedBeforeStart(t *testing.T) {
	h := makeHarness(t, replyEach, inboxStep{closed: true})

	o, err := h.runJob(t, t.Context(), makeIssueJob())
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	if o != (job.Outcome{Status: job.StatusDone}) {
		t.Errorf("outcome = %+v, want done", o)
	}

	if _, ok := h.sb.claudeReq(); ok {
		t.Error("agent started although the job was closed")
	}

	h.sb.checkDestroyed(t)

	gits := h.sb.gitReqs()

	var got [][]string
	for _, r := range gits {
		got = append(got, append([]string{"dir=" + r.Dir}, r.Args...))

		wantEnv := map[string]string{
			"GIT_TERMINAL_PROMPT": "0",
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_ALLOW_PROTOCOL":  "https",
			"GIT_CONFIG_COUNT":    "2",
			"GIT_CONFIG_KEY_0":    "credential.helper",
			"GIT_CONFIG_VALUE_0":  "",
			"GIT_CONFIG_KEY_1":    "credential.https://gitlab.example.com.helper",
			"GIT_CONFIG_VALUE_1":  credentialHelper,
		}
		if !maps.Equal(r.Env, wantEnv) {
			t.Errorf("git %v env = %v, want %v", r.Args, r.Env, wantEnv)
		}
	}

	want := [][]string{
		{"dir=", "git", "check-ref-format", "refs/heads/main"},
		{"dir=", "git", "init", "-q", "repo"},
		{"dir=repo", "git", "remote", "add", "origin", "https://gitlab.example.com/group/project.git"},
		{"dir=repo", "git", "fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main"},
		{"dir=repo", "git", "checkout", "-q", "--track", "-B", "main", "refs/remotes/origin/main", "--"},
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("git invocations:\n got %q\nwant %q", got, want)
	}

	checkNoSecretsInArgv(t, h.sb.copyReqs())
}

func TestRunJobCloneMR(t *testing.T) {
	h := makeHarness(t, replyEach, inboxStep{closed: true})
	if _, err := h.runJob(t, t.Context(), makeMRJob()); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	var got [][]string
	for _, r := range h.sb.gitReqs() {
		got = append(got, r.Args)
	}

	want := [][]string{
		{"git", "check-ref-format", "refs/merge-requests/13/head"},
		{"git", "check-ref-format", "refs/heads/feature/x"},
		{"git", "check-ref-format", "refs/heads/main"},
		{"git", "init", "-q", "repo"},
		{"git", "remote", "add", "origin", "https://gitlab.example.com/group/project.git"},
		{"git", "fetch", "-q", "origin", "+refs/merge-requests/13/head:" + mrHeadRef, "+refs/heads/main:refs/remotes/origin/main"},
		{"git", "checkout", "-q", "--no-track", "-B", "feature/x", mrHeadRef, "--"},
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("git invocations:\n got %q\nwant %q", got, want)
	}
}

// TestRunJobForkMR checks a job on a merge request from a fork: its token
// cannot push, and the checkout is a detached HEAD, not a local branch named
// after the fork's branch that a push to origin would create or overwrite.
func TestRunJobForkMR(t *testing.T) {
	h := makeHarness(t, replyEach, inboxStep{closed: true})
	j := makeMRJob()

	j.FromFork = true
	if _, err := h.runJob(t, t.Context(), j); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	if want := []string{"claude-copilot-job-42 project=7 asker= push=false"}; !slices.Equal(h.tokens.created, want) {
		t.Errorf("created tokens = %q, want %q", h.tokens.created, want)
	}

	reqs := h.sb.gitReqs()

	got := reqs[len(reqs)-1].Args
	if want := []string{"git", "checkout", "-q", "--detach", mrHeadRef, "--"}; !slices.Equal(got, want) {
		t.Errorf("checkout = %q, want %q", got, want)
	}
}

func TestRunJobCloneFailure(t *testing.T) {
	h := makeHarness(t, replyEach)
	h.sb.gitExit = func(args []string) (int, string) {
		if args[0] == "fetch" {
			return 128, "fatal: Authentication failed for password " + testGitLabToken
		}

		return 0, ""
	}

	_, err := h.runJob(t, t.Context(), makeIssueJob())
	if err == nil {
		t.Fatal("RunJob succeeded despite failing fetch")
	}

	if strings.Contains(err.Error(), testGitLabToken) {
		t.Errorf("token leaked in error: %v", err)
	}

	if !strings.Contains(err.Error(), "exit code 128") || !strings.Contains(err.Error(), "Authentication failed") {
		t.Errorf("error lacks exit code or stderr: %v", err)
	}

	if h.inbox.countCalls() != 0 {
		t.Error("NextMessages called after clone failure")
	}

	h.sb.checkDestroyed(t)
}

func TestRunJobRejectsDashArgs(t *testing.T) {
	j := makeMRJob()
	j.SourceBranch = "--upload-pack=evil"

	h := makeHarness(t, replyEach)
	if _, err := h.runJob(t, t.Context(), j); err == nil {
		t.Fatal("RunJob accepted a branch starting with '-'")
	}

	if len(h.sb.copyReqs()) != 0 {
		t.Error("git ran despite invalid argument")
	}

	h.sb.checkDestroyed(t)
}

func TestRunJobCreateError(t *testing.T) {
	cc := agent.NewClaudeCode([]string{"claude"}, "", 0)
	tokens := &fakeTokens{}

	r := NewRunner(&fakeProvider{createErr: errors.New("no space")}, cc, &fakeInbox{t: t}, tokens, &testOpts)
	if _, err := r.RunJob(t.Context(), makeIssueJob()); err == nil || !strings.Contains(err.Error(), "no space") {
		t.Fatalf("RunJob err = %v, want create error", err)
	}

	tokens.checkRevoked(t)
}

// TestRunJobToken checks the job token's life: created for the job's project
// and author before anything runs, given to the sandbox as a secret (never
// as a process's env), and revoked once at the end, after the sandbox is
// gone.
func TestRunJobToken(t *testing.T) {
	h := makeHarness(t, replyEach, inboxStep{msgs: []job.Message{mention("a", "x")}}, inboxStep{closed: true})
	if _, err := h.runJob(t, t.Context(), makeIssueJob()); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	if want := []string{"claude-copilot-job-43 project=7 asker=alice push=true"}; !slices.Equal(h.tokens.created, want) {
		t.Errorf("created tokens = %q, want %q", h.tokens.created, want)
	}

	h.sb.checkDestroyed(t)
	h.tokens.checkRevoked(t)

	if got := h.sb.secrets["GITLAB_TOKEN"]; got != testGitLabToken {
		t.Errorf("secret GITLAB_TOKEN = %q, want the job token", got)
	}

	if _, ok := h.sb.secrets["GITLAB_MCP_TOKEN"]; ok {
		t.Error("secrets have GITLAB_MCP_TOKEN")
	}

	for _, r := range h.sb.copyReqs() {
		for _, k := range []string{"GITLAB_TOKEN", "GITLAB_MCP_TOKEN"} {
			if _, ok := r.Env[k]; ok {
				t.Errorf("%v: env has %s", r.Args, k)
			}
		}
	}
}

func TestRunJobTokenError(t *testing.T) {
	h := makeHarness(t, replyEach)
	h.tokens.createErr = errors.New("gitlab down")

	_, err := h.runJob(t, t.Context(), makeIssueJob())
	if err == nil || !strings.Contains(err.Error(), "create token: gitlab down") {
		t.Fatalf("RunJob err = %v, want the token error", err)
	}

	h.sb.mu.Lock()
	destroyed := h.sb.destroyed
	h.sb.mu.Unlock()

	if destroyed != 0 || len(h.sb.copyReqs()) != 0 {
		t.Error("sandbox used without a token")
	}

	if len(h.tokens.revoked) != 0 {
		t.Errorf("revoked %v, but no token was created", h.tokens.revoked)
	}
}

func TestRunJobOneTurn(t *testing.T) {
	msgs := []job.Message{mention("alice", "@claude-bot please fix")}
	h := makeHarness(t, replyEach, inboxStep{msgs: msgs}, inboxStep{closed: true})

	o, err := h.runJob(t, t.Context(), makeMRJob())
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	want := job.Outcome{Status: job.StatusDone, Summary: "turn 0", SessionID: "sess-1", CostUSD: 0.1}
	if o != want {
		t.Errorf("outcome = %+v, want %+v", o, want)
	}

	h.sb.checkDestroyed(t)

	req, ok := h.sb.claudeReq()
	if !ok {
		t.Fatal("agent not started")
	}

	if req.Dir != repoDir {
		t.Errorf("agent Dir = %q, want %q", req.Dir, repoDir)
	}

	wantSecrets := map[string]string{
		"ANTHROPIC_API_KEY":       testAPIKey,
		"CLAUDE_CODE_OAUTH_TOKEN": testOAuthToken,
		"GITLAB_TOKEN":            testGitLabToken,
	}
	if !maps.Equal(h.sb.secrets, wantSecrets) {
		t.Errorf("secrets = %v, want %v", h.sb.secrets, wantSecrets)
	}

	for k, v := range map[string]string{
		"GIT_CONFIG_VALUE_1": credentialHelper,
		"GIT_CONFIG_COUNT":   "4",
		"GIT_CONFIG_KEY_2":   "user.name",
		"GIT_CONFIG_VALUE_2": "claude-bot",
		"GIT_CONFIG_KEY_3":   "user.email",
		"GIT_CONFIG_VALUE_3": "claude-bot@noreply.gitlab.example.com",
	} {
		if req.Env[k] != v {
			t.Errorf("agent env %s = %q, want %q", k, req.Env[k], v)
		}
	}

	argv := strings.Join(req.Args, "\x00")
	for _, want := range []string{
		buildMCPConfig(testOpts.GitLabMCPURL),
		strings.Join(allowedTools, ","),
		buildSystemPrompt("claude-bot"),
	} {
		if !strings.Contains(argv, want) {
			t.Errorf("agent argv missing %q", want)
		}
	}

	checkNoSecretsInArgv(t, h.sb.copyReqs())

	got := h.sb.claudeProc.copyContents()
	if len(got) != 1 || got[0] != buildPrompt(makeMRJob(), msgs) {
		t.Errorf("stdin messages = %q, want the opening prompt", got)
	}
}

func TestRunJobFollowUps(t *testing.T) {
	first := []job.Message{mention("alice", "start")}
	second := []job.Message{mention("bob", "also x"), mention("carol", "and y")}
	third := []job.Message{mention("dave", "last")}
	h := makeHarness(t, replyEach,
		inboxStep{msgs: first},
		inboxStep{msgs: second},
		inboxStep{msgs: third},
		inboxStep{closed: true},
	)

	o, err := h.runJob(t, t.Context(), makeIssueJob())
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	// CostUSD is cumulative: the last value (0.3), not the sum (0.6).
	if o.Status != job.StatusDone || o.Summary != "turn 2" || o.SessionID != "sess-1" || math.Abs(o.CostUSD-0.3) > 1e-9 {
		t.Errorf("outcome = %+v, want done, turn 2, sess-1, cost 0.3", o)
	}

	got := h.sb.claudeProc.copyContents()

	wantMsgs := []string{buildPrompt(makeIssueJob(), first), buildFollowUp(second), buildFollowUp(third)}
	if !slices.Equal(got, wantMsgs) {
		t.Errorf("stdin messages:\n got %q\nwant %q", got, wantMsgs)
	}

	if h.sb.claudeProc.checkKilled() {
		t.Error("session killed instead of closed")
	}

	h.sb.checkDestroyed(t)
}

func TestRunJobIsErrorResult(t *testing.T) {
	script := func(n int, _ string) ([]string, claudeAction) {
		return []string{makeResultLine("max turns reached", 1.5, true)}, actReply
	}
	h := makeHarness(t, script, inboxStep{msgs: []job.Message{mention("a", "x")}}, inboxStep{closed: true})

	o, err := h.runJob(t, t.Context(), makeIssueJob())
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	want := job.Outcome{Status: job.StatusFailed, Summary: "max turns reached", SessionID: "sess-1", CostUSD: 1.5}
	if o != want {
		t.Errorf("outcome = %+v, want %+v", o, want)
	}

	h.sb.checkDestroyed(t)
}

func TestRunJobAwaitTurnError(t *testing.T) {
	script := func(int, string) ([]string, claudeAction) { return nil, actExit }
	h := makeHarness(t, script, inboxStep{msgs: []job.Message{mention("a", "x")}})

	_, err := h.runJob(t, t.Context(), makeIssueJob())
	if err == nil || !strings.Contains(err.Error(), "await turn") {
		t.Fatalf("RunJob err = %v, want await turn error", err)
	}

	if h.inbox.countCalls() != 1 {
		t.Errorf("NextMessages calls = %d, want 1", h.inbox.countCalls())
	}

	h.sb.checkDestroyed(t)
}

var errLeaseLost = errors.New("storage: job lease lost")

func TestRunJobLeaseLost(t *testing.T) {
	h := makeHarness(t, replyEach,
		inboxStep{msgs: []job.Message{mention("a", "x")}},
		inboxStep{err: errLeaseLost},
	)

	_, err := h.runJob(t, t.Context(), makeIssueJob())
	if !errors.Is(err, errLeaseLost) {
		t.Fatalf("RunJob err = %v, want lease lost", err)
	}

	select {
	case <-h.sb.claudeProc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("session still running after lease loss")
	}

	if !h.sb.claudeProc.checkKilled() {
		t.Error("session not killed after lease loss")
	}

	h.sb.checkDestroyed(t)
}

func TestRunJobLeaseLostAtStart(t *testing.T) {
	h := makeHarness(t, replyEach, inboxStep{err: errLeaseLost})
	if _, err := h.runJob(t, t.Context(), makeIssueJob()); !errors.Is(err, errLeaseLost) {
		t.Fatalf("RunJob err = %v, want lease lost", err)
	}

	if _, ok := h.sb.claudeReq(); ok {
		t.Error("agent started after lease loss")
	}

	h.sb.checkDestroyed(t)
}

func TestRunJobCancelMidTurn(t *testing.T) {
	ctx, cancelCause := context.WithCancelCause(t.Context())
	defer cancelCause(nil)

	cancel := func() { cancelCause(errLeaseLost) }
	script := func(int, string) ([]string, claudeAction) { return nil, actHang }

	h := makeHarness(t, script, inboxStep{msgs: []job.Message{mention("a", "x")}})
	go func() {
		for h.sb.claudeProcOrNil() == nil {
			time.Sleep(time.Millisecond)
		}

		<-h.sb.claudeProcOrNil().gotLine
		cancel()
	}()

	_, err := h.runJob(t, ctx, makeIssueJob())
	// The cause is reported deterministically, however the session fails.
	if !errors.Is(err, errLeaseLost) {
		t.Fatalf("RunJob err = %v, want the cancel cause", err)
	}

	select {
	case <-h.sb.claudeProc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("session still running after cancel")
	}

	h.sb.checkDestroyed(t)
}

func (f *fakeSandbox) claudeProcOrNil() *fakeProc {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.claudeProc
}

func TestMakeGitEnvScope(t *testing.T) {
	for cloneURL, wantKey := range map[string]string{
		"https://gitlab.example.com/g/p.git":      "credential.https://gitlab.example.com.helper",
		"http://gitlab.local:8080/g/p.git":        "credential.http://gitlab.local:8080.helper",
		"file:///srv/repo.git":                    "",
		"ssh://git@gitlab.example.com/g/p.git":    "",
		"git@gitlab.example.com:g/p.git":          "",
		"https:///no-host":                        "",
		"https://user@gitlab.example.com/g/p.git": "credential.https://gitlab.example.com.helper",
	} {
		env := makeGitEnv(map[string]string{"A": "b"}, cloneURL, "")
		if env["GIT_CONFIG_KEY_0"] != "credential.helper" || env["GIT_CONFIG_VALUE_0"] != "" {
			t.Errorf("%s: helpers not cleared first: %v", cloneURL, env)
		}

		if env["GIT_CONFIG_KEY_1"] != wantKey {
			t.Errorf("%s: key = %q, want %q", cloneURL, env["GIT_CONFIG_KEY_1"], wantKey)
		}

		wantCount := "2"
		if wantKey == "" {
			wantCount = "1" // no helper outside http(s): the token goes nowhere
		}

		if env["GIT_CONFIG_COUNT"] != wantCount {
			t.Errorf("%s: GIT_CONFIG_COUNT = %q, want %s", cloneURL, env["GIT_CONFIG_COUNT"], wantCount)
		}

		if env["A"] != "b" {
			t.Errorf("%s: input env not kept", cloneURL)
		}
	}

	in := map[string]string{"A": "b"}
	makeGitEnv(in, "", "bot")

	if len(in) != 1 {
		t.Error("makeGitEnv modified its input")
	}
}

func TestMakeGitEnvIdentity(t *testing.T) {
	env := makeGitEnv(nil, "http://gitlab.local:8080/g/p.git", "bot")

	want := map[string]string{
		"GIT_CONFIG_COUNT":   "4",
		"GIT_CONFIG_KEY_2":   "user.name",
		"GIT_CONFIG_VALUE_2": "bot",
		"GIT_CONFIG_KEY_3":   "user.email",
		"GIT_CONFIG_VALUE_3": "bot@noreply.gitlab.local",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}

	if env := makeGitEnv(nil, "http://gitlab.local/g/p.git", ""); env["GIT_CONFIG_COUNT"] != "2" || env["GIT_CONFIG_KEY_2"] != "" {
		t.Errorf("identity set without a bot username: %v", env)
	}
}

func TestRunJobCloseErrorKeepsOutcome(t *testing.T) {
	h := makeHarness(t, replyEach, inboxStep{msgs: []job.Message{mention("a", "x")}}, inboxStep{closed: true})
	h.sb.eofExit = 3

	o, err := h.runJob(t, t.Context(), makeIssueJob())
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	if o.Status != job.StatusDone || o.Summary != "turn 0" || o.SessionID != "sess-1" {
		t.Errorf("outcome = %+v, want the last turn's", o)
	}

	h.sb.checkDestroyed(t)
}

func TestRunJobEmptyNotClosed(t *testing.T) {
	for name, steps := range map[string][]inboxStep{
		"opening":   {{}},
		"follow-up": {{msgs: []job.Message{mention("a", "x")}}, {}},
	} {
		t.Run(name, func(t *testing.T) {
			h := makeHarness(t, replyEach, steps...)
			if _, err := h.runJob(t, t.Context(), makeIssueJob()); err == nil || !strings.Contains(err.Error(), "none and not closed") {
				t.Fatalf("RunJob err = %v, want empty-messages error", err)
			}

			if p := h.sb.claudeProcOrNil(); p != nil && len(p.copyContents()) > 1 {
				t.Errorf("sent %d messages, want at most 1", len(p.copyContents()))
			}

			h.sb.checkDestroyed(t)
		})
	}
}

func TestRunJobInvalidRef(t *testing.T) {
	h := makeHarness(t, replyEach)
	h.sb.gitExit = func(args []string) (int, string) {
		if args[0] == "check-ref-format" && strings.Contains(args[1], "..") {
			return 1, ""
		}

		return 0, ""
	}
	j := makeMRJob()
	j.TargetBranch = "a..b"

	_, err := h.runJob(t, t.Context(), j)
	if err == nil || !strings.Contains(err.Error(), "invalid ref") {
		t.Fatalf("RunJob err = %v, want invalid ref", err)
	}

	for _, r := range h.sb.gitReqs() {
		if r.Args[1] != "check-ref-format" {
			t.Errorf("git %v ran after an invalid ref", r.Args[1:])
		}
	}

	h.sb.checkDestroyed(t)
}

func TestMakeGitEnvProtocol(t *testing.T) {
	for cloneURL, want := range map[string]string{
		"https://gitlab.example.com/g/p.git":   "https",
		"http://gitlab.local/g/p.git":          "https:http",
		"ssh://git@gitlab.example.com/g/p.git": "https:ssh",
		"git@gitlab.example.com:g/p.git":       "https:ssh",
		"file:///srv/repo.git":                 "https:file",
		"/srv/repo.git":                        "https:file",
		"ext::sh -c true":                      "https",
		"fd::17":                               "https",
		"git+ssh://host/p.git":                 "https",
	} {
		env := makeGitEnv(nil, cloneURL, "bot")
		if env["GIT_ALLOW_PROTOCOL"] != want {
			t.Errorf("%s: GIT_ALLOW_PROTOCOL = %q, want %q", cloneURL, env["GIT_ALLOW_PROTOCOL"], want)
		}

		if env["GIT_CONFIG_NOSYSTEM"] != "1" {
			t.Errorf("%s: GIT_CONFIG_NOSYSTEM not set", cloneURL)
		}
	}
}

func TestMakeOutcomeRedacts(t *testing.T) {
	res := agent.Result{Text: "token " + testGitLabToken + " and sk-ant-secret-789xyz, short abc", SessionID: "s"}
	o := makeOutcome(res, testGitLabToken, "sk-ant-secret-789", "sk-ant-secret-789xyz", "abc", "")

	want := "token [REDACTED] and [REDACTED], short abc"
	if o.Summary != want {
		t.Errorf("Summary = %q, want %q", o.Summary, want)
	}
}

func TestRunJobRedactsSummary(t *testing.T) {
	script := func(int, string) ([]string, claudeAction) {
		return []string{makeResultLine("leaked "+testAPIKey+" "+testOAuthToken+" "+testGitLabToken, 1, false)}, actReply
	}
	h := makeHarness(t, script, inboxStep{msgs: []job.Message{mention("a", "x")}}, inboxStep{closed: true})

	o, err := h.runJob(t, t.Context(), makeIssueJob())
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	if want := "leaked [REDACTED] [REDACTED] [REDACTED]"; o.Summary != want {
		t.Errorf("Summary = %q, want %q", o.Summary, want)
	}
}

func TestRunJobOmitsUnsetClaudeAuth(t *testing.T) {
	h := makeHarness(t, replyEach, inboxStep{msgs: []job.Message{mention("a", "x")}}, inboxStep{closed: true})
	opts := testOpts
	opts.AnthropicAPIKey = ""

	h.runner = NewRunner(&fakeProvider{sb: h.sb}, agent.NewClaudeCode([]string{"claude"}, "", 0), h.inbox, h.tokens, &opts)
	if _, err := h.runJob(t, t.Context(), makeIssueJob()); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	if v, ok := h.sb.secrets["ANTHROPIC_API_KEY"]; ok {
		t.Errorf("secrets have ANTHROPIC_API_KEY = %q, want it unset", v)
	}

	if got := h.sb.secrets["CLAUDE_CODE_OAUTH_TOKEN"]; got != testOAuthToken {
		t.Errorf("secret CLAUDE_CODE_OAUTH_TOKEN = %q, want %q", got, testOAuthToken)
	}
}

// fakeClaudeProxy hands out the token testProxyToken, or fails with
// createErr, and records which jobs it made tokens for.
type fakeClaudeProxy struct {
	createErr error

	mu      sync.Mutex
	created []int64
}

const testProxyToken = "sk-ant-api03-proxy-token-345"

func (f *fakeClaudeProxy) CreateToken(_ context.Context, jobID int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.created = append(f.created, jobID)
	if f.createErr != nil {
		return "", f.createErr
	}

	return testProxyToken, nil
}

func (f *fakeClaudeProxy) CredentialEnv() string { return "ANTHROPIC_API_KEY" }

func TestRunJobUsesClaudeProxy(t *testing.T) {
	script := func(int, string) ([]string, claudeAction) {
		return []string{makeResultLine("leaked "+testProxyToken, 1, false)}, actReply
	}
	h := makeHarness(t, script, inboxStep{msgs: []job.Message{mention("a", "x")}}, inboxStep{closed: true})
	proxy := &fakeClaudeProxy{}
	opts := testOpts
	opts.ClaudeProxy = proxy
	opts.ClaudeProxyURL = "http://proxy.example:8081"
	h.runner = NewRunner(&fakeProvider{sb: h.sb}, agent.NewClaudeCode([]string{"claude"}, "", 0), h.inbox, h.tokens, &opts)

	j := makeIssueJob()

	o, err := h.runJob(t, t.Context(), j)
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	proxy.mu.Lock()
	if !slices.Equal(proxy.created, []int64{j.ID}) {
		t.Errorf("created tokens for jobs %v, want [%d]", proxy.created, j.ID)
	}
	proxy.mu.Unlock()

	// The sandbox gets the proxy's token, never the real credentials.
	wantSecrets := map[string]string{"GITLAB_TOKEN": testGitLabToken, "ANTHROPIC_API_KEY": testProxyToken}
	if !maps.Equal(h.sb.secrets, wantSecrets) {
		t.Errorf("secrets = %v, want %v", h.sb.secrets, wantSecrets)
	}

	req, ok := h.sb.claudeReq()
	if !ok {
		t.Fatal("agent not started")
	}

	if got := req.Env["ANTHROPIC_BASE_URL"]; got != opts.ClaudeProxyURL {
		t.Errorf("agent env ANTHROPIC_BASE_URL = %q, want %q", got, opts.ClaudeProxyURL)
	}

	if got := req.Env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"]; got != "1" {
		t.Errorf("agent env CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC = %q, want 1", got)
	}

	if o.Summary != "leaked [REDACTED]" {
		t.Errorf("Summary = %q, want the proxy token redacted", o.Summary)
	}

	h.sb.checkDestroyed(t)
}

func TestRunJobFailsWithoutClaudeToken(t *testing.T) {
	h := makeHarness(t, replyEach)
	opts := testOpts
	opts.ClaudeProxy = &fakeClaudeProxy{createErr: storage.ErrLeaseLost}
	opts.ClaudeProxyURL = "http://proxy.example:8081"
	h.runner = NewRunner(&fakeProvider{sb: h.sb}, agent.NewClaudeCode([]string{"claude"}, "", 0), h.inbox, h.tokens, &opts)

	_, err := h.runJob(t, t.Context(), makeIssueJob())
	if !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("RunJob err = %v, want ErrLeaseLost", err)
	}

	if len(h.tokens.created) != 0 || h.sb.secrets != nil {
		t.Errorf("made a GitLab token (%v) or sandbox (%v) without a Claude token", h.tokens.created, h.sb.secrets)
	}
}

func TestRunJobWithoutClaudeProxySetsNoBaseURL(t *testing.T) {
	h := makeHarness(t, replyEach, inboxStep{msgs: []job.Message{mention("a", "x")}}, inboxStep{closed: true})
	if _, err := h.runJob(t, t.Context(), makeIssueJob()); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	req, _ := h.sb.claudeReq()
	if v, ok := req.Env["ANTHROPIC_BASE_URL"]; ok {
		t.Errorf("agent env ANTHROPIC_BASE_URL = %q, want it unset", v)
	}
}

func TestRunJobRejectsCloneScheme(t *testing.T) {
	for _, cloneURL := range []string{"ext::sh -c true", "fd::17", "git+ssh://host/p.git", "git://host/p.git", "foo://host/p.git", "ext::sh -c touch% /tmp/pwned"} {
		h := makeHarness(t, replyEach)
		j := makeIssueJob()
		j.CloneURL = cloneURL

		_, err := h.runJob(t, t.Context(), j)
		if err == nil || !strings.Contains(err.Error(), "unsupported clone URL scheme") {
			t.Errorf("%s: RunJob err = %v, want unsupported scheme", cloneURL, err)
		}

		if n := len(h.sb.copyReqs()); n != 0 {
			t.Errorf("%s: %d processes started", cloneURL, n)
		}

		h.sb.checkDestroyed(t)
	}
}

// lockedBuffer is a bytes.Buffer that is safe to write from several
// goroutines, for capturing logs.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// TestRunJobLogsNoSecrets checks that secrets Claude prints, in a tool call,
// a tool's output or its reply, are hidden from the job's debug logs.
func TestRunJobLogsNoSecrets(t *testing.T) {
	secrets := testGitLabToken + " " + testAPIKey + " " + testOAuthToken
	script := func(n int, _ string) ([]string, claudeAction) {
		return []string{
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"echo ` + secrets + `"}}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"` + secrets + `"}]}}`,
			makeResultLine("done: "+secrets, 0.1, false),
		}, actReply
	}
	h := makeHarness(t, script, inboxStep{msgs: []job.Message{mention("alice", "hi")}}, inboxStep{closed: true})

	var logs lockedBuffer

	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctx := logging.Put(t.Context(), logger)
	if _, err := h.runJob(t, ctx, makeMRJob()); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	got := logs.String()
	for _, s := range []string{testGitLabToken, testAPIKey, testOAuthToken} {
		if strings.Contains(got, s) {
			t.Errorf("secret %q in logs:\n%s", s, got)
		}
	}

	for _, want := range []string{
		`msg="agent: tool call" tool=Bash`,
		`msg="agent: tool result"`,
		`msg="runner: turn finished" turn=1`,
		`[REDACTED] [REDACTED] [REDACTED]`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("logs lack %s:\n%s", want, got)
		}
	}
}
