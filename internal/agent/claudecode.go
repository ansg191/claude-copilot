// Package agent runs the coding agent (Claude Code in headless mode) inside a
// sandbox.
package agent

import (
	"context"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// Request configures one agent session. Prompts are not part of it: every
// prompt, including the first, is a Session.Send.
type Request struct {
	Dir                string // relative to the sandbox workdir
	AppendSystemPrompt string
	AllowedTools       []string          // runner.allowedTools
	MCPConfig          string            // inline JSON for --mcp-config
	Env                map[string]string // ANTHROPIC_API_KEY, GITLAB_TOKEN (git push), GITLAB_MCP_TOKEN
}

// Result is one parsed "result" event: the end of one turn.
type Result struct {
	Text      string  // "result"
	SessionID string  // "session_id"
	CostUSD   float64 // "total_cost_usd"
	IsError   bool    // "is_error"
}

// ClaudeCode runs `<command> -p` in a sandbox as a long-lived session with
// these flags:
//
//	--input-format stream-json, --output-format stream-json, --verbose,
//	--model, --max-turns (per user message),
//	--append-system-prompt, --allowedTools, --permission-mode dontAsk,
//	--mcp-config <inline JSON>, --strict-mcp-config, --setting-sources user
//
// These flags together are the Claude-side hardening block. Keep them
// together in one place:
//
//	--strict-mcp-config      ignores the cloned repo's .mcp.json
//	--setting-sources user   ignores the repo's .claude/settings*.json, so
//	                         its hooks and permissions can't widen
//	                         --allowedTools
//	--permission-mode dontAsk denies anything not in --allowedTools
//
// Each user message is one stdin line:
//
//	{"type":"user","message":{"role":"user","content":<text>},"parent_tool_use_id":null}
//
// and yields exactly one "result" event on stdout (fields result,
// session_id, total_cost_usd, is_error); other event types are skipped. The
// process exits after stdin EOF. Verified against Claude Code 2.1.339; see
// the Amendment 1 spike in the plan.
type ClaudeCode struct {
	command  []string
	model    string
	maxTurns int
}

// NewClaudeCode returns a ClaudeCode that invokes command with the given model
// and turn limit.
func NewClaudeCode(command []string, model string, maxTurns int) *ClaudeCode {
	return &ClaudeCode{command: command, model: model, maxTurns: maxTurns}
}

// Start launches the session in sb. No prompt goes in argv. A goroutine
// drains stdout continuously into decoded events until the process exits.
func (c *ClaudeCode) Start(ctx context.Context, sb sandbox.Sandbox, req Request) (*Session, error) {
	panic("TODO: build argv with hardening flags, sb.Start, begin decoding stdout")
}

// Session is a live Claude Code process. It is driven turn by turn: Send
// while idle, then AwaitTurn.
type Session struct {
	proc sandbox.Process
	// later: decoded event channel, last result, exit status
}

// Send writes one stream-json user message, starting a turn. Call it only
// while the session is idle: before the first AwaitTurn or after one
// returns.
func (s *Session) Send(ctx context.Context, text string) error {
	panic("TODO: marshal stream-json user message and write it to the process")
}

// AwaitTurn blocks until the next "result" event and returns it. It returns
// an error if stdout ends or the process exits first.
func (s *Session) AwaitTurn(ctx context.Context) (Result, error) {
	panic("TODO: read decoded events until the next result")
}

// Close closes stdin and waits for the process to exit. The session is idle
// when Close is called, so the exit is prompt.
func (s *Session) Close(ctx context.Context) error {
	panic("TODO: CloseStdin, Wait, report exit error")
}
