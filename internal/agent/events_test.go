package agent

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// makeTestLogger returns a debug-level text logger writing to the returned
// buffer.
func makeTestLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

// checkContains fails t for each of wants that got lacks.
func checkContains(t *testing.T, got string, wants ...string) {
	t.Helper()

	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %s:\n%s", want, got)
		}
	}
}

func TestLogEventInit(t *testing.T) {
	log, buf := makeTestLogger()
	logEvent(log, []byte(`{"type":"system","subtype":"init","session_id":"s1","model":"claude-opus-5-5",`+
		`"claude_code_version":"2.1.339","permissionMode":"dontAsk","tools":["Read","Bash"],`+
		`"mcp_servers":[{"name":"gitlab","status":"failed"},{"name":"other","status":"connected"}]}`+"\n"))
	checkContains(t, buf.String(),
		`level=INFO msg="agent: Claude Code session started" session_id=s1 model=claude-opus-5-5`,
		`tools=2 mcp_servers="[gitlab=failed other=connected]"`,
		`level=WARN msg="agent: MCP server did not connect" server=gitlab status=failed`,
	)

	if strings.Contains(buf.String(), "server=other") {
		t.Errorf("warned about a connected server:\n%s", buf.String())
	}
}

func TestLogEventAssistant(t *testing.T) {
	log, buf := makeTestLogger()
	logEvent(log, []byte(`{"type":"assistant","parent_tool_use_id":"t0","message":{"content":[`+
		`{"type":"text","text":"Looking."},`+
		`{"type":"thinking","thinking":"hmm"},`+
		`{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}`))
	checkContains(t, buf.String(),
		`level=DEBUG msg="agent: Claude says" subagent_of=t0 text=Looking.`,
		`level=DEBUG msg="agent: Claude thinks" subagent_of=t0 text=hmm`,
		`level=INFO msg="agent: tool call" subagent_of=t0 tool=Bash tool_use_id=t1 input="{\"command\":\"ls\"}"`,
	)
}

func TestLogEventToolResults(t *testing.T) {
	log, buf := makeTestLogger()
	logEvent(log, []byte(`{"type":"user","message":{"content":[`+
		`{"type":"tool_result","tool_use_id":"t1","content":"file.go"},`+
		`{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":[{"type":"text","text":"403 Forbidden"}]}]}}`))
	checkContains(t, buf.String(),
		`level=DEBUG msg="agent: tool result" tool_use_id=t1 output=file.go`,
		`level=INFO msg="agent: tool call failed" tool_use_id=t2 output="403 Forbidden"`,
	)
}

func TestLogEventUserTextIsSkipped(t *testing.T) {
	log, buf := makeTestLogger()
	logEvent(log, []byte(`{"type":"user","message":{"content":"plain text"}}`))

	if buf.Len() != 0 {
		t.Errorf("logged a user message with string content:\n%s", buf.String())
	}
}

func TestLogEventResult(t *testing.T) {
	log, buf := makeTestLogger()
	logEvent(log, []byte(`{"type":"result","subtype":"success","session_id":"s1","num_turns":3,`+
		`"duration_ms":1200,"usage":{"input_tokens":10,"output_tokens":20},`+
		`"permission_denials":[{"tool_name":"WebFetch","tool_use_id":"t9","tool_input":{"url":"x"}}]}`))
	checkContains(t, buf.String(),
		`msg="agent: turn details" session_id=s1 subtype=success num_turns=3 duration_ms=1200`,
		`input_tokens=10 output_tokens=20`,
		`level=WARN msg="agent: tool call denied" tool=WebFetch tool_use_id=t9`,
	)
}

func TestLogEventOther(t *testing.T) {
	log, buf := makeTestLogger()
	logEvent(log, []byte(`{"type":"rate_limit_event","subtype":"x"}`))
	logEvent(log, []byte("not json\n"))
	logEvent(log, []byte("\n"))
	checkContains(t, buf.String(),
		`msg="agent: event" type=rate_limit_event subtype=x`,
		`msg="agent: output line is not an event" line="not json"`,
	)

	if n := strings.Count(buf.String(), "\n"); n != 2 {
		t.Errorf("logged %d lines, want 2 (blank lines skipped):\n%s", n, buf.String())
	}
}

func TestLineLogger(t *testing.T) {
	log, buf := makeTestLogger()
	l := &lineLogger{log: log, msg: "stderr"}
	_, _ = l.Write([]byte("first\nsec"))
	_, _ = l.Write([]byte("ond\n\nthi"))
	l.flush()

	got := buf.String()
	checkContains(t, got, "line=first", "line=second", "line=thi")

	if n := strings.Count(got, "msg=stderr"); n != 3 {
		t.Errorf("logged %d lines, want 3:\n%s", n, got)
	}
}
