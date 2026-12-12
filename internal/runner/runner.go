// Package runner executes one job: it prepares a sandbox, clones the repo and
// drives one agent session, feeding it the job's messages turn by turn.
package runner

import (
	"context"

	"github.com/ansg191/claude-copilot/internal/agent"
	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// Options holds credentials and settings. The runner builds the env for each
// phase from them, per job, so narrower credentials can be added later without
// changing any signatures.
type Options struct {
	GitLabToken     string // git clone/push
	GitLabMCPURL    string
	GitLabMCPToken  string // fine-grained PAT for the MCP server
	AnthropicAPIKey string
	BotUsername     string
}

// Inbox is the part of storage the runner needs. It is defined here, at the
// consumer, so runner does not import storage; storage.Store satisfies it.
type Inbox interface {
	// NextMessages takes the job's undelivered messages, or moves the job to
	// finishing and reports closed when there are none. See storage.Store.
	NextMessages(ctx context.Context, jobID int64) (msgs []job.Message, closed bool, err error)
}

// Runner runs jobs.
type Runner struct {
	sandboxes sandbox.Provider
	claude    *agent.ClaudeCode
	inbox     Inbox
	opts      Options
}

// NewRunner returns a Runner using sandbox provider p, agent c, and inbox for
// the job's messages.
func NewRunner(p sandbox.Provider, c *agent.ClaudeCode, inbox Inbox, opts Options) *Runner {
	return &Runner{sandboxes: p, claude: c, inbox: inbox, opts: opts}
}

// RunJob does:
//  1. Create a sandbox, then defer Destroy.
//  2. cloneRepo, with env containing only GITLAB_TOKEN.
//  3. msgs, closed := inbox.NextMessages. If closed, return done.
//  4. sess := claude.Start with buildSystemPrompt, allowedTools,
//     buildMCPConfig and env {ANTHROPIC_API_KEY, GITLAB_TOKEN,
//     GITLAB_MCP_TOKEN}; then sess.Send(buildPrompt(j, msgs)).
//  5. Loop: res := sess.AwaitTurn; msgs, closed := inbox.NextMessages;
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
func (r *Runner) RunJob(ctx context.Context, j job.Job) (job.Outcome, error) {
	panic("TODO: create sandbox, clone, drive session turn by turn, build outcome")
}

// cloneRepo clones j.CloneURL, then fetches and checks out j.Ref. For MRs it
// also fetches j.TargetBranch, the diff base. It configures a git credential
// helper (username oauth2, password read from $GITLAB_TOKEN at call time;
// nothing written to .git/config), so the agent can push (to j.SourceBranch
// for MRs).
func cloneRepo(ctx context.Context, sb sandbox.Sandbox, j job.Job, env map[string]string) error {
	panic("TODO: git clone, fetch, checkout with credential helper")
}

// buildMCPConfig returns the --mcp-config JSON with exactly one server under
// the key "gitlab":
//
//	{"mcpServers":{"gitlab":{"type":"http","url":<mcpURL>,
//	  "headers":{"Authorization":"Bearer ${GITLAB_MCP_TOKEN}"}}}}
//
// The key must match the mcp__gitlab__* entries in allowedTools.
func buildMCPConfig(mcpURL string) string {
	panic("TODO: marshal MCP config JSON")
}
