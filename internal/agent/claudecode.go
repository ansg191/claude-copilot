// Package agent runs the coding agent (Claude Code in headless mode) inside a
// sandbox.
package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"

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
	// Text is "result". On error_* subtypes, where "result" is null, it is
	// the event's "errors" joined with "; ".
	Text      string
	Subtype   string // "subtype": "success" or "error_*"
	SessionID string // "session_id"
	// CostUSD is "total_cost_usd", which is cumulative for the whole
	// session: use the latest value, do not sum it across turns.
	CostUSD float64
	IsError bool // "is_error"
}

// ClaudeCode runs `<command> -p` in a sandbox as a long-lived session with
// these flags:
//
//	--input-format stream-json, --output-format stream-json, --verbose,
//	--model, --max-turns (per user message),
//	--append-system-prompt, --allowedTools, --permission-mode dontAsk,
//	--mcp-config <inline JSON>, --strict-mcp-config, --setting-sources user
//
// --model is omitted when the model is empty (Claude Code's default model),
// --max-turns when the limit is <= 0 (no limit), and --append-system-prompt,
// --allowedTools and --mcp-config when the Request field is empty.
// --allowedTools takes the rules comma-joined in one argument.
//
// These flags together are the Claude-side hardening block. Keep them
// together in one place (buildArgs):
//
//	--strict-mcp-config      ignores the cloned repo's .mcp.json
//	--setting-sources user   ignores the repo's .claude/settings*.json, so
//	                         its hooks and permissions can't widen
//	                         --allowedTools
//	--permission-mode dontAsk denies anything not in --allowedTools
//
// Hazard: "user" settings are read from $HOME/.claude. If HOME pointed at
// the cloned repo (or anywhere the repo controls), the repo could supply
// those settings and undo the block. Requirement on callers: the runner MUST
// clone the repo into a subdirectory of the sandbox workdir (never the
// workdir or $HOME itself), so that $HOME/.claude is never repo-controlled.
// This package does not check it.
//
// Each user message is one stdin line:
//
//	{"type":"user","message":{"role":"user","content":<text>},"parent_tool_use_id":null,
//	 "client_composed":true,"priority":"later","origin":{"kind":"human"}}
//
// and yields exactly one "result" event on stdout (fields result,
// session_id, total_cost_usd, is_error); other event types, and results for
// turns Claude Code starts by itself (origin.kind "task-notification" or
// "auto-continuation"), are skipped. The process exits after stdin EOF. Verified against Claude Code 2.1.339; see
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

// stderrTailSize caps how much of the process's stderr is kept for errors.
const stderrTailSize = 8 << 10

// buildArgs returns the argv for one session. It never contains a prompt.
func (c *ClaudeCode) buildArgs(req Request) []string {
	args := append([]string(nil), c.command...)
	args = append(args, "-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
	)
	if c.model != "" {
		args = append(args, "--model", c.model)
	}
	if c.maxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(c.maxTurns))
	}
	if req.AppendSystemPrompt != "" {
		args = append(args, "--append-system-prompt", req.AppendSystemPrompt)
	}

	// Hardening block: keep these together.
	if len(req.AllowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(req.AllowedTools, ","))
	}
	args = append(args, "--permission-mode", "dontAsk")
	if req.MCPConfig != "" {
		args = append(args, "--mcp-config", req.MCPConfig)
	}
	args = append(args, "--strict-mcp-config", "--setting-sources", "user")
	return args
}

// Start launches the session in sb. No prompt goes in argv. A goroutine
// drains stdout continuously into decoded events until the process exits;
// it never blocks on the consumer, so unread results cannot stall the
// process. Cancelling ctx kills the process (the sandbox's job) and makes
// AwaitTurn return. Values in req.Env (8 bytes or longer) are redacted from
// the stderr text embedded in errors.
func (c *ClaudeCode) Start(ctx context.Context, sb sandbox.Sandbox, req Request) (*Session, error) {
	pr, pw := io.Pipe()
	s := &Session{
		stderr:   &tailBuffer{max: stderrTailSize},
		notify:   make(chan struct{}, 1),
		exited:   make(chan struct{}),
		startCtx: ctx,
		secrets:  collectSecrets(req.Env),
	}
	proc, err := sb.Start(ctx, sandbox.StartRequest{
		Args:   c.buildArgs(req),
		Dir:    req.Dir,
		Env:    req.Env,
		Stdout: pw,
		Stderr: s.stderr,
	})
	if err != nil {
		return nil, fmt.Errorf("agent: start claude code: %w", err)
	}
	s.proc = proc
	go s.decodeEvents(pr)
	go s.waitProcess(pw)
	return s, nil
}

// Session is a live Claude Code process. It is driven turn by turn: Send
// while idle, then AwaitTurn. The caller must Close it or cancel Start's
// ctx; otherwise the process and its goroutines live on.
type Session struct {
	proc     sandbox.Process
	stderr   *tailBuffer
	startCtx context.Context // Start's ctx; its cancellation ends the session
	secrets  []string        // redacted from stderr in errors, longest first

	mu     sync.Mutex
	queue  []Result // decoded results not yet returned by AwaitTurn
	ended  bool     // stdout reached EOF
	notify chan struct{}

	exited   chan struct{} // closed after Wait returns
	exitCode int
	waitErr  error
}

// waitProcess calls Wait exactly once, records the exit status, then closes
// stdout so decodeEvents sees EOF. Wait returns only after Stdout is fully
// written, so no output is lost.
func (s *Session) waitProcess(pw *io.PipeWriter) {
	code, err := s.proc.Wait()
	s.exitCode, s.waitErr = code, err
	close(s.exited)
	pw.Close()
}

// decodeEvents reads newline-delimited JSON events from r and queues the
// "result" ones. Other event types and unparseable lines are skipped. Lines
// have no size limit.
func (s *Session) decodeEvents(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if res, ok := parseResult(line); ok {
			s.mu.Lock()
			s.queue = append(s.queue, res)
			s.mu.Unlock()
			s.signal()
		}
		if err != nil {
			// The pipe only ends with EOF from waitProcess.
			s.mu.Lock()
			s.ended = true
			s.mu.Unlock()
			s.signal()
			return
		}
	}
}

// parseResult reads one line of Claude Code's output. It returns the Result
// and true if the line ends a turn we are waiting for. For any other line it
// returns false.
func parseResult(line []byte) (Result, bool) {
	// First read only the event's type and origin.
	var head struct {
		Type   string          `json:"type"`
		Origin json.RawMessage `json:"origin"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		return Result{}, false // not JSON
	}
	if head.Type != "result" {
		return Result{}, false // some other event
	}
	if isSelfStartedTurn(head.Origin) {
		return Result{}, false
	}
	return decodeResult(line), true
}

// isSelfStartedTurn reports whether a result belongs to a turn that Claude
// Code started by itself, without a message from us (for example, when a
// background task finishes). Nobody is waiting for those results.
//
// We only check for the kinds we know about. If we skipped every kind except
// "human", a new kind from a future Claude Code version would be skipped too,
// and AwaitTurn would wait forever.
func isSelfStartedTurn(origin json.RawMessage) bool {
	var o struct {
		Kind string `json:"kind"`
	}
	// If origin is missing or broken, Kind stays "" and the result is kept.
	_ = json.Unmarshal(origin, &o)
	return o.Kind == "task-notification" || o.Kind == "auto-continuation"
}

// decodeResult reads the fields of a "result" event. If they do not decode,
// it returns an error Result instead, so the turn still ends.
func decodeResult(line []byte) Result {
	var ev struct {
		Subtype      string   `json:"subtype"`
		Result       string   `json:"result"`
		Errors       []string `json:"errors"`
		SessionID    string   `json:"session_id"`
		TotalCostUSD float64  `json:"total_cost_usd"`
		IsError      bool     `json:"is_error"`
	}
	if err := json.Unmarshal(line, &ev); err != nil {
		return Result{Text: "agent: decode result event: " + err.Error(), IsError: true}
	}

	// Failed turns have no "result" text, so use their "errors" instead.
	text := ev.Result
	if text == "" {
		text = strings.Join(ev.Errors, "; ")
	}
	return Result{
		Text:      text,
		Subtype:   ev.Subtype,
		SessionID: ev.SessionID,
		CostUSD:   ev.TotalCostUSD,
		IsError:   ev.IsError,
	}
}

// signal wakes a waiting AwaitTurn without blocking.
func (s *Session) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// Send writes one stream-json user message, starting a turn. Call it only
// while the session is idle: before the first AwaitTurn or after one
// returns. ctx is checked before writing; the write itself is not
// interruptible.
//
// Send rejects text whose first non-whitespace character is '/', which
// Claude Code would run as a slash command. This is defense in depth: the
// runner's prompt builders always start with framing text, so untrusted
// content never comes first. Every message also sets client_composed, which
// tells Claude Code (2.1.248+) to deliver the text as written: no slash
// commands and no @path expansion. It sets priority "later", so a message
// that arrives while Claude is in a turn it started by itself (see
// parseResult) is held and answered in its own turn, whose result we
// return, instead of being absorbed into a turn whose result is skipped.
// It sets origin {"kind":"human"} so its turn's result is not mistaken for
// a synthetic one.
func (s *Session) Send(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.HasPrefix(strings.TrimSpace(text), "/") {
		return errors.New("agent: refusing to send text starting with '/' (would run a slash command)")
	}
	line, err := json.Marshal(userMessage{
		Type:           "user",
		Message:        userContent{Role: "user", Content: text},
		ClientComposed: true,
		Priority:       "later",
		Origin:         messageOrigin{Kind: "human"},
	})
	if err != nil {
		return fmt.Errorf("agent: marshal user message: %w", err)
	}
	line = append(line, '\n')
	if _, err := s.proc.Write(line); err != nil {
		return fmt.Errorf("agent: write user message: %w", err)
	}
	return nil
}

type userMessage struct {
	Type            string        `json:"type"`
	Message         userContent   `json:"message"`
	ParentToolUseID *string       `json:"parent_tool_use_id"`
	ClientComposed  bool          `json:"client_composed"`
	Priority        string        `json:"priority"`
	Origin          messageOrigin `json:"origin"`
}

type messageOrigin struct {
	Kind string `json:"kind"`
}

type userContent struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// AwaitTurn blocks until the next "result" event and returns it. It returns
// an error if stdout ends or the process exits first (with the exit status
// and stderr tail), or if ctx or Start's ctx is done.
func (s *Session) AwaitTurn(ctx context.Context) (Result, error) {
	for {
		s.mu.Lock()
		if len(s.queue) > 0 {
			res := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			return res, nil
		}
		ended := s.ended
		s.mu.Unlock()
		if ended {
			// A kill from cancelling Start's ctx also ends stdout; report
			// the cancellation, not its side effect.
			if s.startCtx.Err() != nil {
				return Result{}, fmt.Errorf("agent: session cancelled: %w", context.Cause(s.startCtx))
			}
			// ended implies exited: stdout closes only after Wait.
			return Result{}, fmt.Errorf("agent: stdout ended before result: %w", s.describeExit())
		}
		select {
		case <-s.notify:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-s.startCtx.Done():
			return Result{}, fmt.Errorf("agent: session cancelled: %w", context.Cause(s.startCtx))
		}
	}
}

// Close closes stdin and waits for the process to exit. The session is idle
// when Close is called, so the exit is prompt. It returns an error if the
// process exits non-zero. If ctx is done first, the process is killed.
func (s *Session) Close(ctx context.Context) error {
	stdinErr := s.proc.CloseStdin()
	// Check exited first: select picks randomly among ready cases, and a
	// process that already exited must not be reported as ctx.Err().
	select {
	case <-s.exited:
	default:
		select {
		case <-s.exited:
		case <-ctx.Done():
			_ = s.proc.Kill()
			return ctx.Err()
		}
	}
	if s.waitErr != nil || s.exitCode != 0 {
		return fmt.Errorf("agent: claude code exited: %w", s.describeExit())
	}
	if stdinErr != nil {
		return fmt.Errorf("agent: close stdin: %w", stdinErr)
	}
	return nil
}

// describeExit formats the exit status and the redacted stderr tail. Call
// only after s.exited is closed.
func (s *Session) describeExit() error {
	msg := "exit code " + strconv.Itoa(s.exitCode)
	if tail := redactSecrets(s.stderr.String(), s.secrets); tail != "" {
		msg += "; stderr: " + strconv.Quote(tail)
	}
	if s.waitErr != nil {
		return fmt.Errorf("%s: %w", msg, s.waitErr)
	}
	return errors.New(msg)
}

// minSecretLen is the shortest Env value treated as a secret. Shorter values
// (flags, "1", "true") would redact ordinary words.
const minSecretLen = 8

// collectSecrets returns the Env values to redact, longest first so a
// secret that contains another is replaced whole.
func collectSecrets(env map[string]string) []string {
	var secrets []string
	for _, v := range env {
		if len(v) >= minSecretLen {
			secrets = append(secrets, v)
		}
	}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	return secrets
}

// redactSecrets replaces every secret in s with "[REDACTED]". A secret cut
// off at the start of the stderr tail is not caught.
func redactSecrets(s string, secrets []string) string {
	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	return s
}

// tailBuffer is an io.Writer that keeps only the last max bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > t.max {
		p = p[len(p)-t.max:]
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return n, nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
