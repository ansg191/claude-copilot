package agent

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"

	"github.com/ansg191/claude-copilot/internal/logging"
)

// Limits on how much of one value is logged.
const (
	maxLoggedText  = 4000 // Claude's text, tool output, unknown events
	maxLoggedInput = 1000 // a tool call's input
)

// What each event kind is logged as:
//
//	info:  the session starting (model, tools, MCP servers), each tool call
//	       and each failed tool call
//	warn:  an MCP server that did not connect, a tool call that was denied
//	debug: everything else, including Claude's text and every tool's output

// streamEvent holds the fields we log from one line of Claude Code's
// stream-json output. Each event type fills only some of them.
type streamEvent struct {
	Type            string  `json:"type"`
	Subtype         string  `json:"subtype"`
	SessionID       string  `json:"session_id"`
	ParentToolUseID *string `json:"parent_tool_use_id"` // set for a subagent's events

	// "system" events with subtype "init".
	Model          string      `json:"model"`
	Version        string      `json:"claude_code_version"`
	PermissionMode string      `json:"permissionMode"`
	Tools          []string    `json:"tools"`
	MCPServers     []mcpServer `json:"mcp_servers"`

	// "assistant" and "user" events.
	Message struct {
		Content json.RawMessage `json:"content"` // a string or a list of blocks
	} `json:"message"`

	// "result" events.
	NumTurns          int                `json:"num_turns"`
	DurationMS        int64              `json:"duration_ms"`
	DurationAPIMS     int64              `json:"duration_api_ms"`
	Usage             tokenUsage         `json:"usage"`
	PermissionDenials []permissionDenial `json:"permission_denials"`
}

type mcpServer struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

type tokenUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

type permissionDenial struct {
	ToolName  string          `json:"tool_name"`
	ToolUseID string          `json:"tool_use_id"`
	ToolInput json.RawMessage `json:"tool_input"`
}

// contentBlock is one block of a message: text, thinking, a tool call
// (tool_use) or a tool's output (tool_result).
type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"` // a string or a list of blocks
	IsError   bool            `json:"is_error"`
}

// logEvent logs one line of Claude Code's output.
func logEvent(log *slog.Logger, line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}

	var ev streamEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		log.Debug("agent: output line is not an event", "line", logging.Shorten(string(line), maxLoggedText))
		return
	}

	if ev.ParentToolUseID != nil {
		log = log.With("subagent_of", *ev.ParentToolUseID)
	}

	switch {
	case ev.Type == "system" && ev.Subtype == "init":
		logInit(log, &ev)
	case ev.Type == "assistant":
		logAssistantMessage(log, &ev)
	case ev.Type == "user":
		logToolResults(log, &ev)
	case ev.Type == "result":
		logResultDetails(log, &ev)
	default:
		log.Debug("agent: event", "type", ev.Type, "subtype", ev.Subtype,
			"event", logging.Shorten(string(line), maxLoggedText))
	}
}

// logInit logs the start of the session, and warns about each MCP server
// that did not connect: without the GitLab one, Claude cannot reply.
func logInit(log *slog.Logger, ev *streamEvent) {
	servers := make([]string, len(ev.MCPServers))
	for i, s := range ev.MCPServers {
		servers[i] = s.Name + "=" + s.Status
	}

	log.Info("agent: Claude Code session started",
		"session_id", ev.SessionID, "model", ev.Model, "claude_code_version", ev.Version,
		"permission_mode", ev.PermissionMode, "tools", len(ev.Tools), "mcp_servers", servers)
	log.Debug("agent: tools", "tools", ev.Tools)

	for _, s := range ev.MCPServers {
		if s.Status != "connected" {
			log.Warn("agent: MCP server did not connect", "server", s.Name, "status", s.Status)
		}
	}
}

// logAssistantMessage logs what Claude says, thinks and calls.
func logAssistantMessage(log *slog.Logger, ev *streamEvent) {
	blocks := decodeContent(ev.Message.Content)
	for i := range blocks {
		block := &blocks[i]
		switch block.Type {
		case "text":
			log.Debug("agent: Claude says", "text", logging.Shorten(block.Text, maxLoggedText))
		case "thinking":
			log.Debug("agent: Claude thinks", "text", logging.Shorten(block.Thinking, maxLoggedText))
		case "tool_use":
			log.Info("agent: tool call", "tool", block.Name, "tool_use_id", block.ID,
				"input", logging.Shorten(string(block.Input), maxLoggedInput))
		}
	}
}

// logToolResults logs each tool's output. A failed call is logged at info,
// since it is often why a job goes wrong (a GitLab call refused, say).
func logToolResults(log *slog.Logger, ev *streamEvent) {
	blocks := decodeContent(ev.Message.Content)
	for i := range blocks {
		block := &blocks[i]
		if block.Type != "tool_result" {
			continue
		}

		output := logging.Shorten(readToolOutput(block.Content), maxLoggedText)
		if block.IsError {
			log.Info("agent: tool call failed", "tool_use_id", block.ToolUseID, "output", output)
			continue
		}

		log.Debug("agent: tool result", "tool_use_id", block.ToolUseID, "output", output)
	}
}

// logResultDetails logs the numbers in a "result" event, and warns about
// each tool call that --allowedTools denied.
func logResultDetails(log *slog.Logger, ev *streamEvent) {
	log.Debug("agent: turn details",
		"session_id", ev.SessionID, "subtype", ev.Subtype, "num_turns", ev.NumTurns,
		"duration_ms", ev.DurationMS, "duration_api_ms", ev.DurationAPIMS,
		"input_tokens", ev.Usage.InputTokens, "output_tokens", ev.Usage.OutputTokens,
		"cache_read_tokens", ev.Usage.CacheReadInputTokens,
		"cache_creation_tokens", ev.Usage.CacheCreationInputTokens)

	for _, d := range ev.PermissionDenials {
		log.Warn("agent: tool call denied", "tool", d.ToolName, "tool_use_id", d.ToolUseID,
			"input", logging.Shorten(string(d.ToolInput), maxLoggedInput))
	}
}

// decodeContent returns a message's content blocks. Content that is a plain
// string, or does not decode, has no blocks.
func decodeContent(raw json.RawMessage) []contentBlock {
	var blocks []contentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}

	return blocks
}

// readToolOutput returns a tool's output as text. It is either a JSON
// string or a list of blocks; for a list, the text blocks are joined.
func readToolOutput(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}

	var parts []string

	blocks := decodeContent(raw)
	for i := range blocks {
		block := &blocks[i]
		if block.Type == "text" {
			parts = append(parts, block.Text)
		}
	}

	if len(parts) == 0 {
		return string(raw) // something else, such as an image: log it as is
	}

	return strings.Join(parts, "\n")
}

// lineLogger is an io.Writer that logs each line written to it, at debug.
// It is for Claude Code's stderr.
type lineLogger struct {
	log *slog.Logger
	msg string

	mu      sync.Mutex
	partial []byte // the start of a line whose end has not been written yet
}

func (l *lineLogger) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.partial = append(l.partial, p...)
	for {
		end := bytes.IndexByte(l.partial, '\n')
		if end < 0 {
			break
		}

		l.logLine(l.partial[:end])
		l.partial = l.partial[end+1:]
	}
	// A line with no end in sight is logged in pieces.
	if len(l.partial) > maxLoggedText {
		l.logLine(l.partial)
		l.partial = nil
	}

	return len(p), nil
}

// flush logs what is left of the last line, if it did not end in a newline.
func (l *lineLogger) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.logLine(l.partial)
	l.partial = nil
}

// logLine logs one line, unless it is blank.
func (l *lineLogger) logLine(line []byte) {
	text := strings.TrimSpace(string(line))
	if text != "" {
		l.log.Debug(l.msg, "line", logging.Shorten(text, maxLoggedText))
	}
}
