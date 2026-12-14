// Package runner executes one job: it prepares a sandbox, clones the repo and
// drives one agent session, feeding it the job's messages turn by turn.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ansg191/claude-copilot/internal/agent"
	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/sandbox"
	"github.com/ansg191/claude-copilot/internal/storage"
)

// Options holds credentials and settings. GitLab credentials are not here:
// each job gets its own token from a TokenIssuer.
type Options struct {
	GitLabMCPURL     string
	AnthropicAPIKey  string
	ClaudeOAuthToken string // CLAUDE_CODE_OAUTH_TOKEN, used in place of AnthropicAPIKey
	BotUsername      string

	// ClaudeProxy, if set, keeps the Anthropic credentials out of the
	// sandbox: each job gets its own token for the proxy instead.
	ClaudeProxy ClaudeProxy
	// ClaudeProxyURL is the proxy's URL as the sandbox reaches it.
	ClaudeProxyURL string
}

// TokenIssuer gives each job a GitLab token of the bot, for both git and the
// GitLab MCP server. *gitlabadmin.Client satisfies it.
type TokenIssuer interface {
	// CreateJobToken creates a token that can work in project projectID, and
	// push there only if canPush, and
	// read the other projects both the bot and the user named asker can read.
	CreateJobToken(ctx context.Context, name string, projectID int64, asker string, canPush bool) (gitlabadmin.Token, error)
	RevokeToken(ctx context.Context, id int64) error
}

// ClaudeProxy forwards Claude Code's API requests to Anthropic, swapping
// each job's token for the real credential. *claudeproxy.Proxy satisfies it.
type ClaudeProxy interface {
	// CreateToken creates a token for the running job jobID. It works until
	// the job's lease ends, so it needs no revoking.
	CreateToken(ctx context.Context, jobID int64) (string, error)
	// CredentialEnv is the env var Claude Code reads the token from.
	CredentialEnv() string
}

// Inbox is the part of storage the runner needs. storage.Store satisfies it.
type Inbox interface {
	// NextMessages takes the job's undelivered messages, or moves the job to
	// finishing and returns storage.ErrJobClosed when there are none. See
	// storage.Store.
	NextMessages(ctx context.Context, jobID int64) ([]job.Message, error)
}

// Runner runs jobs.
type Runner struct {
	sandboxes sandbox.Provider
	claude    *agent.ClaudeCode
	inbox     Inbox
	tokens    TokenIssuer
	opts      Options
}

// NewRunner returns a Runner using sandbox provider p, agent c, inbox for the
// job's messages, and tokens for each job's GitLab token.
func NewRunner(p sandbox.Provider, c *agent.ClaudeCode, inbox Inbox, tokens TokenIssuer, opts *Options) *Runner {
	return &Runner{sandboxes: p, claude: c, inbox: inbox, tokens: tokens, opts: *opts}
}

const (
	// repoDir is where the repo is cloned, relative to the sandbox workdir.
	// It must be a subdirectory: the local sandbox sets HOME to the workdir
	// and Claude Code reads user settings from $HOME/.claude, so cloning into
	// the workdir itself would let the repo supply those settings.
	repoDir = "repo"
	// mrHeadRef is the local remote-tracking ref holding an MR's head.
	mrHeadRef = "refs/remotes/origin/merge-request-head"
	// destroyTimeout bounds Destroy, which runs even after ctx is cancelled.
	destroyTimeout = time.Minute
	// revokeTimeout bounds RevokeToken, which runs even after ctx is
	// cancelled.
	revokeTimeout = time.Minute
	// closeTimeout bounds Close of an idle session before it is killed.
	closeTimeout = time.Minute
)

// RunJob does:
//  1. With a Claude proxy, create the job's token for it. Without one, the
//     sandbox gets the real Claude credentials.
//  2. Create the job's GitLab token for j.Author, then defer revoking it.
//     It can work in j's project and only read others: those both the bot
//     and j.Author can read (gitlabadmin.CreateJobToken). It is the only
//     GitLab credential the sandbox ever gets, so the agent cannot change
//     any other project, nor read one j.Author cannot. A job on an MR from a
//     fork (j.FromFork) gets a token that cannot push.
//  3. Create a sandbox with the secrets GITLAB_TOKEN, plus Claude Code's
//     credentials (see makeSecrets), then defer Destroy. Every process in
//     the sandbox gets them as env.
//  4. cloneRepo.
//  5. msgs, closed := inbox.NextMessages. If closed, return done.
//  6. sess := claude.Start with buildSystemPrompt, allowedTools and
//     buildMCPConfig; then sess.Send(buildPrompt(j, msgs)).
//  7. Loop: res := sess.AwaitTurn; msgs, closed := inbox.NextMessages;
//     if closed, sess.Close and return an Outcome built from res; otherwise
//     sess.Send(buildFollowUp(msgs)).
//
// Messages are only sent while the session is idle, so the session is never
// mid-turn when the job closes. ctx carries the job deadline and lease-loss
// cancellation from dispatch; cancelling it kills the session.
//
// The orchestrator makes no GitLab calls. The system prompt tells the agent to
// post an acknowledgement note first, then do the work, then reply
// (README.md:41-42).
//
// Any error (token, sandbox, clone, agent, or NextMessages, including
// storage.ErrLeaseLost) kills the session and is returned. A Close error
// after the last turn is only logged: the turn's outcome stands. The sandbox
// is destroyed and then the GitLab token revoked on every path, with a context
// detached from ctx's cancellation. A failed revoke is only logged: the
// token still expires on its own.
//
// Each step is logged with ctx's logger, with the job's token and the Claude
// credentials hidden (logging.HideSecrets).
func (r *Runner) RunJob(ctx context.Context, j *job.Job) (job.Outcome, error) {
	claudeToken, err := r.createClaudeToken(ctx, j.ID)
	if err != nil {
		return job.Outcome{}, fmt.Errorf("runner: create Claude token: %w", err)
	}

	start := time.Now()

	token, err := r.tokens.CreateJobToken(ctx, "claude-copilot-job-"+strconv.FormatInt(j.ID, 10), j.Target.ProjectID, j.Author, !j.FromFork)
	if err != nil {
		return job.Outcome{}, fmt.Errorf("runner: create token: %w", err)
	}
	// Nothing logged for this job may show its secrets, whatever Claude does.
	ctx = logging.HideSecrets(ctx, token.Value, claudeToken, r.opts.AnthropicAPIKey, r.opts.ClaudeOAuthToken)
	log := logging.Get(ctx)
	log.Info("runner: created job token", "token_id", token.ID, "took", time.Since(start))

	// Deferred first, so it runs last: after the session is killed and the
	// sandbox destroyed, nothing is left that could use the token.
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
		defer cancel()

		if err := r.tokens.RevokeToken(rctx, token.ID); err != nil {
			log.Error("runner: revoke token", "token_id", token.ID, "err", err)
			return
		}

		log.Debug("runner: revoked job token", "token_id", token.ID)
	}()

	start = time.Now()

	sb, err := r.sandboxes.Create(ctx, sandbox.Spec{Secrets: r.makeSecrets(token.Value, claudeToken)})
	if err != nil {
		return job.Outcome{}, fmt.Errorf("runner: create sandbox: %w", err)
	}

	log.Info("runner: created sandbox", "took", time.Since(start))

	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), destroyTimeout)
		defer cancel()

		start := time.Now()

		if err := sb.Destroy(dctx); err != nil {
			log.Error("runner: destroy sandbox", "err", err)
			return
		}

		log.Debug("runner: destroyed sandbox", "took", time.Since(start))
	}()

	start = time.Now()

	if err := cloneRepo(ctx, sb, j, token.Value); err != nil {
		return job.Outcome{}, err
	}

	log.Info("runner: cloned repo", "clone_url", j.CloneURL, "ref", j.Ref, "took", time.Since(start))

	msgs, err := r.inbox.NextMessages(ctx, j.ID)
	if errors.Is(err, storage.ErrJobClosed) {
		log.Info("runner: no messages to answer; job done")
		return job.Outcome{Status: job.StatusDone}, nil
	}

	if err != nil {
		return job.Outcome{}, fmt.Errorf("runner: next messages: %w", err)
	}

	if len(msgs) == 0 {
		return job.Outcome{}, errors.New("runner: next messages: none and not closed")
	}

	// Cancelling sessCtx kills the session; the deferred call does so on
	// every early return. After a clean Close it is a no-op.
	sessCtx, kill := context.WithCancel(ctx)
	defer kill()

	log.Info("runner: starting Claude Code session", "dir", repoDir)

	sess, err := r.claude.Start(sessCtx, sb, &agent.Request{
		Dir:                repoDir,
		AppendSystemPrompt: buildSystemPrompt(r.opts.BotUsername),
		AllowedTools:       allowedTools,
		MCPConfig:          buildMCPConfig(r.opts.GitLabMCPURL),
		Env:                r.makeAgentEnv(j, claudeToken),
	})
	if err != nil {
		return job.Outcome{}, fmt.Errorf("runner: %w", err)
	}

	text := buildPrompt(j, msgs)
	for turn := 1; ; turn++ {
		logMessages(log, turn, msgs)
		log.Debug("runner: sending prompt", "turn", turn, "prompt", logging.Shorten(text, maxLoggedText))

		turnStart := time.Now()

		if err := sess.Send(ctx, text); err != nil {
			return job.Outcome{}, fmt.Errorf("runner: send: %w", preferCause(ctx, err))
		}

		res, err := sess.AwaitTurn(ctx)
		if err != nil {
			return job.Outcome{}, fmt.Errorf("runner: await turn: %w", preferCause(ctx, err))
		}

		logTurn(log, turn, res, time.Since(turnStart))

		msgs, err = r.inbox.NextMessages(ctx, j.ID)
		if errors.Is(err, storage.ErrJobClosed) {
			log.Info("runner: no new messages; closing session", "turns", turn)
			// The last turn already finished (and replied on GitLab), so a
			// Close failure is logged, not allowed to discard its outcome.
			cctx, cancel := context.WithTimeout(ctx, closeTimeout)
			if err := sess.Close(cctx); err != nil {
				log.Error("runner: close session", "err", err)
			}

			cancel()

			return makeOutcome(res, r.opts.AnthropicAPIKey, r.opts.ClaudeOAuthToken, token.Value, claudeToken), nil
		}

		if err != nil {
			return job.Outcome{}, fmt.Errorf("runner: next messages: %w", err)
		}

		if len(msgs) == 0 {
			return job.Outcome{}, errors.New("runner: next messages: none and not closed")
		}

		text = buildFollowUp(msgs)
	}
}

// maxLoggedText caps how much of a prompt, message or reply is logged.
const maxLoggedText = 4000

// logMessages logs the messages a turn answers: their IDs and reasons at
// info, and where each came from at debug. Their text is in the prompt,
// which RunJob logs at debug.
func logMessages(log *slog.Logger, turn int, msgs []job.Message) {
	ids := make([]int64, len(msgs))

	reasons := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
		reasons[i] = string(m.Reason)
	}

	log.Info("runner: delivering messages", "turn", turn, "count", len(msgs), "message_ids", ids, "reasons", reasons)

	for _, m := range msgs {
		log.Debug("runner: message",
			"turn", turn, "message_id", m.ID, "reason", m.Reason, "author", m.Author,
			"note_id", m.NoteID, "discussion_id", m.DiscussionID, "on_diff", m.DiffLine != nil)
	}
}

// logTurn logs how a turn ended: as info if it succeeded, as a warning with
// Claude's text if it failed.
func logTurn(log *slog.Logger, turn int, res agent.Result, took time.Duration) {
	log = log.With("turn", turn, "took", took, "subtype", res.Subtype,
		"session_id", res.SessionID, "cost_usd", res.CostUSD)
	if res.IsError {
		log.Warn("runner: turn failed", "result", logging.Shorten(res.Text, maxLoggedText))
		return
	}

	log.Info("runner: turn finished")
	log.Debug("runner: turn result", "result", logging.Shorten(res.Text, maxLoggedText))
}

// createClaudeToken returns a new token for the Claude proxy, or "" if
// there is no proxy.
func (r *Runner) createClaudeToken(ctx context.Context, jobID int64) (string, error) {
	if r.opts.ClaudeProxy == nil {
		return "", nil
	}

	return r.opts.ClaudeProxy.CreateToken(ctx, jobID)
}

// makeAgentEnv returns the env for Claude Code: git's settings, and the
// Claude proxy's URL if the job has a token for it.
func (r *Runner) makeAgentEnv(j *job.Job, claudeToken string) map[string]string {
	env := makeGitEnv(nil, j.CloneURL, r.opts.BotUsername)
	if claudeToken != "" {
		env["ANTHROPIC_BASE_URL"] = r.opts.ClaudeProxyURL
		// Otherwise Claude Code also calls api.anthropic.com directly, for
		// things a job does not need, and fails there with the job token.
		env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
	}

	return env
}

// makeSecrets returns the secrets for a job's sandbox: the job's GitLab
// token, for git and the GitLab MCP server, and Claude Code's credentials.
//
// With a Claude proxy, Claude Code's only credential is the job's
// claudeToken. Without one, it gets the real credentials and authenticates
// with whichever is set. An empty one is left out rather than passed as "".
func (r *Runner) makeSecrets(gitlabToken, claudeToken string) map[string]string {
	secrets := map[string]string{"GITLAB_TOKEN": gitlabToken}
	if claudeToken != "" {
		secrets[r.opts.ClaudeProxy.CredentialEnv()] = claudeToken
		return secrets
	}

	if r.opts.AnthropicAPIKey != "" {
		secrets["ANTHROPIC_API_KEY"] = r.opts.AnthropicAPIKey
	}

	if r.opts.ClaudeOAuthToken != "" {
		secrets["CLAUDE_CODE_OAUTH_TOKEN"] = r.opts.ClaudeOAuthToken
	}

	return secrets
}

// preferCause puts ctx's cancellation cause first if ctx is done, else
// returns err. A cancelled session can fail in Send or AwaitTurn in several
// ways depending on timing; leading with the cause makes the error
// deterministic, and err is still wrapped (for example a crash just before
// the cancellation), so errors.Is matches either.
func preferCause(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return fmt.Errorf("%w: %w", cause, err)
	}

	return err
}

// minSecretLen is the shortest secret value redacted from summaries. Shorter
// values would redact ordinary words.
const minSecretLen = 8

// makeOutcome builds the Outcome from the last turn's result. CostUSD is
// cumulative for the session, so the last value is the total. Every secret
// of at least minSecretLen bytes is redacted from the Summary, which is
// stored in the database.
func makeOutcome(res agent.Result, secrets ...string) job.Outcome {
	status := job.StatusDone
	if res.IsError {
		status = job.StatusFailed
	}

	secrets = slices.DeleteFunc(slices.Clone(secrets), func(s string) bool { return len(s) < minSecretLen })
	// Longest first, so a secret containing another is replaced whole.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })

	summary := res.Text
	for _, s := range secrets {
		summary = strings.ReplaceAll(summary, s, "[REDACTED]")
	}

	return job.Outcome{
		Status:    status,
		Summary:   summary,
		SessionID: res.SessionID,
		CostUSD:   res.CostUSD,
	}
}

// cloneRepo clones j.CloneURL, then fetches and checks out j.Ref. For MRs it
// also fetches j.TargetBranch, the diff base. It configures a git credential
// helper (username oauth2, password read from $GITLAB_TOKEN at call time;
// nothing written to .git/config), so the agent can push (to j.SourceBranch
// for MRs, unless j.FromFork). GITLAB_TOKEN comes from the sandbox's secrets; token is its
// value, only to redact it from git's errors.
//
// The repo goes into repoDir, never the sandbox workdir itself. The helper
// is passed as GIT_CONFIG_* env vars (see makeGitEnv), which the agent gets
// too. For MRs the checkout is a local branch named j.SourceBranch (with no
// upstream) at the MR head, or a detached HEAD if SourceBranch is empty or
// the MR is from a fork (whose branch is not origin's); for issues it is the
// default branch tracking origin.
func cloneRepo(ctx context.Context, sb sandbox.Sandbox, j *job.Job, token string) error {
	if j.CloneURL == "" || j.Ref == "" {
		return errors.New("runner: clone: job has no clone URL or ref")
	}

	for _, v := range []string{j.CloneURL, j.Ref, j.SourceBranch, j.TargetBranch} {
		if strings.HasPrefix(v, "-") {
			return fmt.Errorf("runner: clone: refusing git argument %q", v)
		}
	}

	if _, err := parseCloneProtocol(j.CloneURL); err != nil {
		return fmt.Errorf("runner: clone: %w", err)
	}

	env := makeGitEnv(nil, j.CloneURL, "")
	log := logging.Get(ctx)
	git := func(dir string, args ...string) error {
		start := time.Now()
		res, err := sandbox.Run(ctx, sb, sandbox.ExecRequest{
			Args: append([]string{"git"}, args...),
			Dir:  dir,
			Env:  env,
		})
		log.Debug("runner: git", "args", args, "dir", dir, "exit_code", res.ExitCode, "err", err, "took", time.Since(start))

		if err == nil && res.ExitCode == 0 {
			return nil
		}

		stderr := strings.TrimSpace(string(res.Stderr))
		if token != "" {
			stderr = strings.ReplaceAll(stderr, token, "[REDACTED]")
		}

		if err != nil {
			return fmt.Errorf("runner: git %s: %w (stderr: %q)", args[0], err, stderr)
		}

		return fmt.Errorf("runner: git %s: exit code %d (stderr: %q)", args[0], res.ExitCode, stderr)
	}

	// Validate every ref before use, as full refs so "@{-1}"-style branch
	// shorthands are rejected too.
	branch := strings.TrimPrefix(j.Ref, "refs/heads/")

	refs := []string{"refs/heads/" + branch}
	if j.Target.Kind == job.TargetMergeRequest {
		refs = []string{j.Ref}
		for _, b := range []string{j.SourceBranch, j.TargetBranch} {
			if b != "" {
				refs = append(refs, "refs/heads/"+b)
			}
		}
	}

	for _, ref := range refs {
		if err := git("", "check-ref-format", ref); err != nil {
			return fmt.Errorf("runner: clone: invalid ref %q: %w", ref, err)
		}
	}

	if err := git("", "init", "-q", repoDir); err != nil {
		return err
	}

	if err := git(repoDir, "remote", "add", "origin", j.CloneURL); err != nil {
		return err
	}

	if j.Target.Kind == job.TargetMergeRequest {
		refspecs := []string{"+" + j.Ref + ":" + mrHeadRef}
		if j.TargetBranch != "" {
			refspecs = append(refspecs, "+refs/heads/"+j.TargetBranch+":refs/remotes/origin/"+j.TargetBranch)
		}

		if err := git(repoDir, append([]string{"fetch", "-q", "origin"}, refspecs...)...); err != nil {
			return err
		}

		if j.SourceBranch == "" || j.FromFork {
			return git(repoDir, "checkout", "-q", "--detach", mrHeadRef, "--")
		}

		return git(repoDir, "checkout", "-q", "--no-track", "-B", j.SourceBranch, mrHeadRef, "--")
	}

	remote := "refs/remotes/origin/" + branch
	if err := git(repoDir, "fetch", "-q", "origin", "+refs/heads/"+branch+":"+remote); err != nil {
		return err
	}

	return git(repoDir, "checkout", "-q", "--track", "-B", branch, remote, "--")
}

// credentialHelper answers git's "get" requests with username oauth2 and the
// password from $GITLAB_TOKEN, read when git calls it. It ignores "store"
// and "erase", so nothing is ever saved.
const credentialHelper = `!f() { test "$1" = get || exit 0; echo username=oauth2; echo "password=$GITLAB_TOKEN"; }; f`

// parseCloneProtocol returns the git transport cloneURL uses, from an
// allowlist: https, http, ssh (also scp-style "git@host:path", which does
// not parse as a URL) and file (also bare paths). Any other scheme, such as
// ext (which runs commands) or fd, is an error: the scheme goes into
// GIT_ALLOW_PROTOCOL and must never widen it beyond these.
func parseCloneProtocol(cloneURL string) (string, error) {
	u, err := url.Parse(cloneURL)
	if err != nil {
		return "ssh", nil
	}

	switch u.Scheme {
	case "https", "http", "ssh", "file":
		return u.Scheme, nil
	case "":
		return "file", nil
	}

	return "", fmt.Errorf("unsupported clone URL scheme %q", u.Scheme)
}

// makeGitEnv returns a copy of env plus the git settings shared by the clone
// and the agent: no terminal prompts, no system gitconfig
// (GIT_CONFIG_NOSYSTEM), transports limited by GIT_ALLOW_PROTOCOL to https
// and the clone URL's own (scp-style URLs count as ssh, paths as file), and
// credentialHelper configured through GIT_CONFIG_COUNT/KEY/VALUE, so neither
// the token nor the helper is written to any file or argv. An empty helper
// entry first clears any inherited helpers. The helper is added only for
// http(s) clone URLs with a host, and scoped to the clone URL's scheme and
// host, so git offers the token only to the job's GitLab, never to another
// host (for example one a prompt-injected agent clones from). It is offered
// for every project there, since the token may read other projects too.
// Other URLs (ssh, scp-style, file) never use a helper, so they get only the
// clearing entry.
//
// The scoping only keeps git from using the token elsewhere by itself. The
// agent can still read $GITLAB_TOKEN, so the real limit is the token itself
// (see RunJob). The openshell sandbox is the exception: there
// $GITLAB_TOKEN holds a placeholder, and the gateway swaps in the real token
// only on requests to endpoints the operator allows.
//
// Consequences: the agent's git can only use https and the clone URL's
// transport, so for an https job git:// or ssh submodules and dependencies,
// and local-path clones, fail. GIT_CONFIG_NOSYSTEM makes git ignore the
// sandbox image's /etc/gitconfig, so image-level settings such as a private
// CA (http.sslCAInfo) or a proxy must come via env (GIT_SSL_CAINFO,
// HTTPS_PROXY, ...) or the global config under $HOME instead.
//
// Caveat: for a plain http:// clone URL (self-managed GitLab without TLS) the
// helper is still added, so git sends the token in cleartext.
//
// If botUsername is non-empty (the agent's env), it also sets the commit
// identity user.name=<botUsername> and
// user.email=<botUsername>@noreply.<clone URL host> ("localhost" if the URL
// has no host). The address is a placeholder until a config var overrides it.
func makeGitEnv(env map[string]string, cloneURL, botUsername string) map[string]string {
	cfg := [][2]string{{"credential.helper", ""}}
	host := "localhost"

	protocol, err := parseCloneProtocol(cloneURL)
	if err != nil {
		protocol = "https" // allow nothing extra; cloneRepo rejects such URLs
	}

	if u, err := url.Parse(cloneURL); err == nil {
		if (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
			cfg = append(cfg, [2]string{"credential." + u.Scheme + "://" + u.Host + ".helper", credentialHelper})
		}

		if u.Hostname() != "" {
			host = u.Hostname()
		}
	}

	if botUsername != "" {
		cfg = append(cfg,
			[2]string{"user.name", botUsername},
			[2]string{"user.email", botUsername + "@noreply." + host},
		)
	}

	out := make(map[string]string, len(env)+2+2*len(cfg))
	maps.Copy(out, env)
	out["GIT_TERMINAL_PROMPT"] = "0"
	out["GIT_CONFIG_NOSYSTEM"] = "1"

	out["GIT_ALLOW_PROTOCOL"] = "https"
	if protocol != "https" {
		out["GIT_ALLOW_PROTOCOL"] = "https:" + protocol
	}

	out["GIT_CONFIG_COUNT"] = strconv.Itoa(len(cfg))
	for i, kv := range cfg {
		out["GIT_CONFIG_KEY_"+strconv.Itoa(i)] = kv[0]
		out["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = kv[1]
	}

	return out
}

// buildMCPConfig returns the --mcp-config JSON with exactly one server under
// the key "gitlab":
//
//	{"mcpServers":{"gitlab":{"type":"http","url":<mcpURL>,
//	  "headers":{"Authorization":"Bearer ${GITLAB_TOKEN}"}}}}
//
// The key must match the mcp__gitlab__* entries in allowedTools. Claude Code
// expands ${GITLAB_TOKEN} from its env (verified for inline --mcp-config
// with Claude Code 2.1.339), so the token never appears in argv. It is the
// job's token, the same one git uses.
func buildMCPConfig(mcpURL string) string {
	type server struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}

	cfg := struct {
		MCPServers map[string]server `json:"mcpServers"`
	}{map[string]server{
		"gitlab": {
			Type:    "http",
			URL:     mcpURL,
			Headers: map[string]string{"Authorization": "Bearer ${GITLAB_TOKEN}"},
		},
	}}

	b, err := json.Marshal(cfg)
	if err != nil {
		panic("runner: marshal MCP config: " + err.Error()) // cannot happen: only strings
	}

	return string(b)
}
