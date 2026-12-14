package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ansg191/claude-copilot/internal/sandbox"
)

// respondFunc is the fake agent's behavior: for each stdin line it returns
// the stdout lines to emit and whether the process should then exit.
type respondFunc func(line string) (out []string, exit bool)

// fakeSandbox starts fakeProcs and records the last StartRequest.
type fakeSandbox struct {
	respond  respondFunc
	exitCode int    // exit code when the process ends normally
	stderr   string // written to Stderr just before exiting
	hangEOF  bool   // ignore stdin EOF and run until killed

	mu   sync.Mutex
	req  sandbox.StartRequest
	proc *fakeProc
}

func (f *fakeSandbox) Start(ctx context.Context, req sandbox.StartRequest) (sandbox.Process, error) {
	stdinR, stdinW := io.Pipe()
	p := &fakeProc{stdinR: stdinR, stdinW: stdinW, done: make(chan struct{}), killed: make(chan struct{})}
	f.mu.Lock()
	f.req, f.proc = req, p
	f.mu.Unlock()
	go p.runFake(req, f)
	go func() {
		select {
		case <-ctx.Done():
			_ = p.Kill()
		case <-p.done:
		}
	}()
	return p, nil
}

func (f *fakeSandbox) Destroy(context.Context) error { return nil }

var errKilled = errors.New("killed")

// fakeProc emulates the sandbox.Process contract: Wait returns only after
// the process has exited and all of its output has been written.
type fakeProc struct {
	stdinR *io.PipeReader
	stdinW *io.PipeWriter
	done   chan struct{}
	code   int
	killed chan struct{}
	kill   sync.Once
	waits  atomic.Int32 // Wait calls; the Session must make exactly one

	mu    sync.Mutex
	lines []string // raw stdin lines, including the trailing newline
}

func (p *fakeProc) runFake(req sandbox.StartRequest, f *fakeSandbox) {
	defer close(p.done)
	defer func() { _ = p.stdinR.Close() }() // later writes fail, like EPIPE
	br := bufio.NewReader(p.stdinR)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if errors.Is(err, errKilled) {
				p.code = -1
				return
			}
			if f.hangEOF {
				<-p.killed
				p.code = -1
				return
			}
			break // stdin EOF: exit normally
		}
		p.mu.Lock()
		p.lines = append(p.lines, line)
		p.mu.Unlock()
		out, exit := f.respond(line)
		for _, o := range out {
			_, _ = io.WriteString(req.Stdout, o+"\n")
		}
		if exit {
			break
		}
	}
	_, _ = io.WriteString(req.Stderr, f.stderr)
	p.code = f.exitCode
}

func (p *fakeProc) Write(b []byte) (int, error) { return p.stdinW.Write(b) }
func (p *fakeProc) CloseStdin() error           { return p.stdinW.Close() }
func (p *fakeProc) Kill() error {
	p.kill.Do(func() {
		close(p.killed)
		_ = p.stdinW.CloseWithError(errKilled) // the reader sees errKilled
	})
	return nil
}

func (p *fakeProc) Wait() (int, error) {
	if n := p.waits.Add(1); n > 1 {
		panic(fmt.Sprintf("fakeProc.Wait called %d times", n))
	}
	<-p.done
	return p.code, nil
}

func (p *fakeProc) copyStdinLines() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.lines...)
}

func makeResultLineWithOrigin(text, kind string) string {
	return fmt.Sprintf(`{"type":"result","subtype":"success","result":%q,"session_id":"sess-1","total_cost_usd":0.25,"is_error":false,"origin":{"kind":%q}}`, text, kind)
}

func makeResultLine(text string, isError bool) string {
	return fmt.Sprintf(`{"type":"result","subtype":"success","result":%q,"session_id":"sess-1","total_cost_usd":0.25,"is_error":%t}`, text, isError)
}

// makeEchoResponder answers every user line with noise, then one result whose text
// is the line's position (1-based).
func makeEchoResponder() respondFunc {
	n := 0
	return func(string) ([]string, bool) {
		n++
		return []string{
			`{"type":"system","subtype":"init","session_id":"sess-1"}`,
			`not json at all`,
			``,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"working"}]}}`,
			`{"type":"result"`, // truncated JSON
			makeResultLine(fmt.Sprintf("turn %d", n), n == 2),
		}, false
	}
}

func startSession(t *testing.T, ctx context.Context, fs *fakeSandbox, req Request) *Session {
	t.Helper()
	cc := NewClaudeCode([]string{"claude"}, "opus", 5)
	s, err := cc.Start(ctx, fs, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return s
}

func awaitTurn(t *testing.T, s *Session) (Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.AwaitTurn(ctx)
}

func TestBuildArgs(t *testing.T) {
	tests := []struct {
		name     string
		command  []string
		model    string
		maxTurns int
		req      Request
		want     []string
	}{
		{
			name:     "all set",
			command:  []string{"npx", "claude"},
			model:    "opus",
			maxTurns: 30,
			req: Request{
				AppendSystemPrompt: "be careful",
				AllowedTools:       []string{"Read", "Bash(git diff *)", "mcp__gitlab__*"},
				MCPConfig:          `{"mcpServers":{}}`,
			},
			want: []string{
				"npx", "claude", "-p",
				"--input-format", "stream-json",
				"--output-format", "stream-json",
				"--verbose",
				"--model", "opus",
				"--max-turns", "30",
				"--append-system-prompt", "be careful",
				"--allowedTools", "Read,Bash(git diff *),mcp__gitlab__*",
				"--permission-mode", "dontAsk",
				"--mcp-config", `{"mcpServers":{}}`,
				"--strict-mcp-config",
				"--setting-sources", "user",
			},
		},
		{
			name:    "optional flags omitted",
			command: []string{"claude"},
			want: []string{
				"claude", "-p",
				"--input-format", "stream-json",
				"--output-format", "stream-json",
				"--verbose",
				"--permission-mode", "dontAsk",
				"--strict-mcp-config",
				"--setting-sources", "user",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := NewClaudeCode(tt.command, tt.model, tt.maxTurns)
			got := cc.buildArgs(tt.req)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("buildArgs =\n%q\nwant\n%q", got, tt.want)
			}
			// buildArgs must not alias the configured command.
			got[0] = "mutated"
			if cc.command[0] == "mutated" {
				t.Error("buildArgs aliases c.command")
			}
		})
	}
}

func TestStartPassesRequestAndNoPrompt(t *testing.T) {
	fs := &fakeSandbox{respond: makeEchoResponder()}
	req := Request{Dir: "repo", Env: map[string]string{"ANTHROPIC_API_KEY": "k"}}
	s := startSession(t, context.Background(), fs, req)
	const prompt = "SECRET PROMPT TEXT"
	if err := s.Send(context.Background(), prompt); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if _, err := awaitTurn(t, s); err != nil {
		t.Fatalf("AwaitTurn: %v", err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.req.Dir != "repo" {
		t.Errorf("Dir = %q, want repo", fs.req.Dir)
	}
	if !reflect.DeepEqual(fs.req.Env, req.Env) {
		t.Errorf("Env = %v, want %v", fs.req.Env, req.Env)
	}
	for _, a := range fs.req.Args {
		if strings.Contains(a, prompt) {
			t.Errorf("argv contains prompt: %q", fs.req.Args)
		}
	}
}

func TestSendWritesExactLine(t *testing.T) {
	fs := &fakeSandbox{respond: makeEchoResponder()}
	s := startSession(t, context.Background(), fs, Request{})
	text := "fix \"this\"\nplease ü"
	if err := s.Send(context.Background(), text); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if _, err := awaitTurn(t, s); err != nil {
		t.Fatalf("AwaitTurn: %v", err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := `{"type":"user","message":{"role":"user","content":"fix \"this\"\nplease ü"},"parent_tool_use_id":null,"client_composed":true,"priority":"later","origin":{"kind":"human"}}` + "\n"
	got := fs.proc.copyStdinLines()
	if len(got) != 1 || got[0] != want {
		t.Errorf("stdin lines = %q, want [%q]", got, want)
	}
}

func TestSendCancelledContext(t *testing.T) {
	fs := &fakeSandbox{respond: makeEchoResponder()}
	s := startSession(t, context.Background(), fs, Request{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Send(ctx, "x"); !errors.Is(err, context.Canceled) {
		t.Errorf("Send err = %v, want context.Canceled", err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := fs.proc.copyStdinLines(); len(got) != 0 {
		t.Errorf("stdin got %q, want nothing", got)
	}
}

func TestMultiTurn(t *testing.T) {
	fs := &fakeSandbox{respond: makeEchoResponder()}
	s := startSession(t, context.Background(), fs, Request{})
	for i := 1; i <= 3; i++ {
		if err := s.Send(context.Background(), fmt.Sprintf("msg %d", i)); err != nil {
			t.Fatalf("Send %d: %v", i, err)
		}
		got, err := awaitTurn(t, s)
		if err != nil {
			t.Fatalf("AwaitTurn %d: %v", i, err)
		}
		want := Result{Text: fmt.Sprintf("turn %d", i), Subtype: "success", SessionID: "sess-1", CostUSD: 0.25, IsError: i == 2}
		if got != want {
			t.Errorf("turn %d = %+v, want %+v", i, got, want)
		}
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestLargeLine(t *testing.T) {
	big := strings.Repeat("x", 2<<20)
	fs := &fakeSandbox{respond: func(string) ([]string, bool) {
		return []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + big + `"}]}}`,
			makeResultLine(big, false),
		}, false
	}}
	s := startSession(t, context.Background(), fs, Request{})
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got, err := awaitTurn(t, s)
	if err != nil {
		t.Fatalf("AwaitTurn: %v", err)
	}
	if got.Text != big {
		t.Errorf("result text length = %d, want %d", len(got.Text), len(big))
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestOutputLimitsKillSession checks that output which would make us hold
// too much memory, a line over maxEventSize or results nobody asked for,
// kills the process and fails AwaitTurn, even when a good result follows.
func TestOutputLimitsKillSession(t *testing.T) {
	tests := []struct {
		name    string
		out     []string
		wantErr string
	}{
		{
			name:    "line too long",
			out:     []string{`{"type":"assistant","x":"` + strings.Repeat("x", maxEventSize) + `"}`, makeResultLine("done", false)},
			wantErr: "over 16777216 bytes",
		},
		{
			name:    "too many results",
			out:     slices.Repeat([]string{makeResultLine("done", false)}, maxQueuedResults+1),
			wantErr: "results nobody asked for",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := &fakeSandbox{respond: func(string) ([]string, bool) { return tt.out, false }}
			s := startSession(t, context.Background(), fs, Request{})
			if err := s.Send(context.Background(), "go"); err != nil {
				t.Fatalf("Send: %v", err)
			}
			// Let the decoder see all the output before taking any result.
			select {
			case <-fs.proc.killed:
			case <-time.After(5 * time.Second):
				t.Fatal("process was not killed")
			}
			if _, err := awaitTurn(t, s); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("AwaitTurn err = %v, want it to contain %q", err, tt.wantErr)
			}
			if err := s.Close(context.Background()); err == nil {
				t.Error("Close: want error from the killed process, got nil")
			}
		})
	}
}

func TestReadLine(t *testing.T) {
	const max = 10
	long := strings.Repeat("y", 100) // longer than max and than the reader's buffer
	in := "short\n" + strings.Repeat("a", max-1) + "\n" + long + "\nnext\nend"
	br := bufio.NewReaderSize(strings.NewReader(in), 16)
	type read struct {
		line    string
		tooLong bool
	}
	var got []read
	for {
		line, tooLong, err := readLine(br, max)
		got = append(got, read{string(line), tooLong})
		if err != nil {
			break
		}
	}
	want := []read{
		{"short\n", false},
		{strings.Repeat("a", max-1) + "\n", false}, // exactly max with its newline
		{"", true},
		{"next\n", false},
		{"end", false},
	}
	if !slices.Equal(got, want) {
		t.Errorf("reads = %+v, want %+v", got, want)
	}
}

func TestStreamEndsBeforeResult(t *testing.T) {
	fs := &fakeSandbox{
		respond: func(string) ([]string, bool) {
			return []string{`{"type":"assistant"}`}, true
		},
		exitCode: 3,
		stderr:   "boom: invalid api key",
	}
	s := startSession(t, context.Background(), fs, Request{})
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	_, err := awaitTurn(t, s)
	if err == nil {
		t.Fatal("AwaitTurn: want error, got nil")
	}
	for _, want := range []string{"stdout ended", "exit code 3", "boom: invalid api key"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("AwaitTurn err = %q, want it to contain %q", err, want)
		}
	}

	// Close after the early exit reuses the recorded status: Wait runs once.
	err = s.Close(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exit code 3") {
		t.Errorf("Close err = %v, want it to contain %q", err, "exit code 3")
	}
	if n := fs.proc.waits.Load(); n != 1 {
		t.Errorf("Wait called %d times, want 1", n)
	}
}

func TestAwaitTurnContextCancel(t *testing.T) {
	hang := func(string) ([]string, bool) { return nil, false }

	t.Run("await ctx", func(t *testing.T) {
		fs := &fakeSandbox{respond: hang}
		s := startSession(t, context.Background(), fs, Request{})
		if err := s.Send(context.Background(), "go"); err != nil {
			t.Fatalf("Send: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := s.AwaitTurn(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("AwaitTurn err = %v, want DeadlineExceeded", err)
		}
		if err := s.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("start ctx", func(t *testing.T) {
		fs := &fakeSandbox{respond: hang}
		ctx, cancel := context.WithCancel(context.Background())
		s := startSession(t, ctx, fs, Request{})
		if err := s.Send(context.Background(), "go"); err != nil {
			t.Fatalf("Send: %v", err)
		}
		cancel() // only after Send returned, so the kill can't race the write
		if _, err := awaitTurn(t, s); !errors.Is(err, context.Canceled) {
			t.Errorf("AwaitTurn err = %v, want context.Canceled", err)
		}
		// Once the kill lands, Close reports the abnormal exit.
		<-fs.proc.done
		if err := s.Close(context.Background()); err == nil {
			t.Error("Close after kill: want error, got nil")
		}
	})
}

func TestCloseExitStatus(t *testing.T) {
	tests := []struct {
		name     string
		exitCode int
		wantErr  string
	}{
		{name: "zero", exitCode: 0},
		{name: "nonzero", exitCode: 2, wantErr: "exit code 2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := &fakeSandbox{respond: makeEchoResponder(), exitCode: tt.exitCode, stderr: "bye"}
			s := startSession(t, context.Background(), fs, Request{})
			if err := s.Send(context.Background(), "hi"); err != nil {
				t.Fatalf("Send: %v", err)
			}
			if _, err := awaitTurn(t, s); err != nil {
				t.Fatalf("AwaitTurn: %v", err)
			}
			err := s.Close(context.Background())
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Close: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "bye") {
				t.Errorf("Close err = %v, want it to contain %q and stderr", err, tt.wantErr)
			}
		})
	}
}

func TestTailBuffer(t *testing.T) {
	tb := &tailBuffer{max: 5}
	_, _ = io.WriteString(tb, "abc")
	_, _ = io.WriteString(tb, "defgh")
	if got := tb.String(); got != "defgh" {
		t.Errorf("tail = %q, want defgh", got)
	}
}

func TestTaskNotificationResultSkipped(t *testing.T) {
	fs := &fakeSandbox{respond: func(string) ([]string, bool) {
		return []string{
			makeResultLineWithOrigin("", "task-notification"),
			`{"type":"result","result":"bg done","origin":{"kind":"task-notification","subkind":"external-event"}}`,
			makeResultLineWithOrigin("answer", "human"),
		}, false
	}}
	s := startSession(t, context.Background(), fs, Request{})
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got, err := awaitTurn(t, s)
	if err != nil {
		t.Fatalf("AwaitTurn: %v", err)
	}
	if got.Text != "answer" {
		t.Errorf("result text = %q, want answer", got.Text)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestParseResult(t *testing.T) {
	tests := []struct {
		name   string
		line   string
		want   Result
		wantOK bool
		errSub string // when set, want an IsError result whose Text contains it
	}{
		{name: "no origin", line: makeResultLine("a", false), want: Result{Text: "a", Subtype: "success", SessionID: "sess-1", CostUSD: 0.25}, wantOK: true},
		{name: "human origin", line: makeResultLineWithOrigin("b", "human"), want: Result{Text: "b", Subtype: "success", SessionID: "sess-1", CostUSD: 0.25}, wantOK: true},
		{name: "unknown origin kept", line: makeResultLineWithOrigin("c", "something-new"), want: Result{Text: "c", Subtype: "success", SessionID: "sess-1", CostUSD: 0.25}, wantOK: true},
		{name: "task notification skipped", line: makeResultLineWithOrigin("d", "task-notification")},
		{name: "auto-continuation skipped", line: makeResultLineWithOrigin("d", "auto-continuation")},
		{name: "malformed task notification skipped", line: `{"type":"result","result":42,"origin":{"kind":"task-notification","runId":7}}`},
		{name: "other type", line: `{"type":"assistant","result":"x"}`},
		{name: "garbage", line: `not json`},
		{name: "truncated", line: `{"type":"result"`},
		{name: "blank", line: "  \n"},
		{
			name:   "error subtype uses errors",
			line:   `{"type":"result","subtype":"error_max_turns","result":null,"errors":["max turns reached","stopped"],"is_error":true,"total_cost_usd":1.5}`,
			want:   Result{Text: "max turns reached; stopped", Subtype: "error_max_turns", CostUSD: 1.5, IsError: true},
			wantOK: true,
		},
		{name: "mistyped cost", line: `{"type":"result","result":"e","total_cost_usd":"0.25"}`, wantOK: true, errSub: "total_cost_usd"},
		{name: "mistyped result", line: `{"type":"result","result":42}`, wantOK: true, errSub: "decode result event"},
		{name: "mistyped origin kept", line: `{"type":"result","result":"f","origin":"human"}`, want: Result{Text: "f"}, wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseResult([]byte(tt.line))
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (result %+v)", ok, tt.wantOK, got)
			}
			if tt.errSub != "" {
				if !got.IsError || !strings.Contains(got.Text, tt.errSub) {
					t.Errorf("result = %+v, want IsError with text containing %q", got, tt.errSub)
				}
				return
			}
			if got != tt.want {
				t.Errorf("result = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestMistypedResultEndsTurn(t *testing.T) {
	fs := &fakeSandbox{respond: func(string) ([]string, bool) {
		return []string{`{"type":"result","result":"x","is_error":"no"}`}, false
	}}
	s := startSession(t, context.Background(), fs, Request{})
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got, err := awaitTurn(t, s)
	if err != nil {
		t.Fatalf("AwaitTurn: %v", err)
	}
	if !got.IsError || !strings.Contains(got.Text, "decode result event") {
		t.Errorf("result = %+v, want IsError decode failure", got)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestSendStripsLeadingSlashes(t *testing.T) {
	tests := []struct {
		text string
		want string
	}{
		{text: "/clear", want: "clear"},
		{text: "  \n\t/exit now", want: "exit now"},
		{text: "//open this", want: "open this"},
		{text: "Event: note\n/clear", want: "Event: note\n/clear"},
		{text: "path a/b", want: "path a/b"},
	}
	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			fs := &fakeSandbox{respond: makeEchoResponder()}
			s := startSession(t, context.Background(), fs, Request{})
			if err := s.Send(context.Background(), tt.text); err != nil {
				t.Fatalf("Send: %v", err)
			}
			if _, err := awaitTurn(t, s); err != nil {
				t.Fatalf("AwaitTurn: %v", err)
			}
			if err := s.Close(context.Background()); err != nil {
				t.Fatalf("Close: %v", err)
			}

			lines := fs.proc.copyStdinLines()
			if len(lines) != 1 {
				t.Fatalf("got %d stdin lines, want 1", len(lines))
			}
			var msg userMessage
			if err := json.Unmarshal([]byte(lines[0]), &msg); err != nil {
				t.Fatalf("decode stdin line: %v", err)
			}
			if msg.Message.Content != tt.want {
				t.Errorf("sent %q, want %q", msg.Message.Content, tt.want)
			}
		})
	}
}

func TestCloseTimeoutKillsAndWaitsOnce(t *testing.T) {
	fs := &fakeSandbox{respond: makeEchoResponder(), hangEOF: true}
	s := startSession(t, context.Background(), fs, Request{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want DeadlineExceeded", err)
	}
	select {
	case <-fs.proc.killed:
	default:
		t.Error("Close on timeout did not kill the process")
	}
	// The waiter goroutine still reaps the killed process, and AwaitTurn
	// reports the end of stream without a second Wait.
	if _, err := awaitTurn(t, s); err == nil || !strings.Contains(err.Error(), "exit code -1") {
		t.Errorf("AwaitTurn err = %v, want stream end with exit code -1", err)
	}
	if n := fs.proc.waits.Load(); n != 1 {
		t.Errorf("Wait called %d times, want 1", n)
	}
}

func TestTailBufferHugeWrite(t *testing.T) {
	tb := &tailBuffer{max: 4}
	n, err := tb.Write([]byte(strings.Repeat("a", 1<<20) + "wxyz"))
	if err != nil || n != 1<<20+4 {
		t.Fatalf("Write = %d, %v; want %d, nil", n, err, 1<<20+4)
	}
	if got := tb.String(); got != "wxyz" {
		t.Errorf("tail = %q, want wxyz", got)
	}
	if c := cap(tb.buf); c > 64 {
		t.Errorf("cap(buf) = %d, want small (the huge write must not be kept)", c)
	}
}

func TestSendAfterExit(t *testing.T) {
	fs := &fakeSandbox{respond: func(string) ([]string, bool) { return nil, true }}
	s := startSession(t, context.Background(), fs, Request{})
	if err := s.Send(context.Background(), "first"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	<-fs.proc.done
	if err := s.Send(context.Background(), "second"); err == nil {
		t.Error("Send after exit: want error, got nil")
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestResultBeforeEndOfStream(t *testing.T) {
	fs := &fakeSandbox{
		respond:  func(string) ([]string, bool) { return []string{makeResultLine("last", false)}, true },
		exitCode: 1,
	}
	s := startSession(t, context.Background(), fs, Request{})
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	<-fs.proc.done // stream has ended before the first AwaitTurn
	got, err := awaitTurn(t, s)
	if err != nil || got.Text != "last" {
		t.Fatalf("first AwaitTurn = %+v, %v; want the queued result", got, err)
	}
	if _, err := awaitTurn(t, s); err == nil || !strings.Contains(err.Error(), "stdout ended") {
		t.Errorf("second AwaitTurn err = %v, want stream end", err)
	}
}

func TestCloseAfterExitIgnoresDoneCtx(t *testing.T) {
	for i := 0; i < 50; i++ {
		fs := &fakeSandbox{respond: func(string) ([]string, bool) { return nil, true }}
		s := startSession(t, context.Background(), fs, Request{})
		if err := s.Send(context.Background(), "go"); err != nil {
			t.Fatalf("Send: %v", err)
		}
		if _, err := awaitTurn(t, s); err == nil {
			t.Fatal("AwaitTurn: want stream end")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.Close(ctx); err != nil {
			t.Fatalf("iteration %d: Close on an exited process with a done ctx = %v, want nil", i, err)
		}
		select {
		case <-fs.proc.killed:
			t.Fatalf("iteration %d: Close killed an exited process", i)
		default:
		}
	}
}

func TestStderrSecretsRedacted(t *testing.T) {
	const apiKey = "sk-ant-0123456789"
	const token = "glpat-abcdefgh"
	fs := &fakeSandbox{
		respond:  func(string) ([]string, bool) { return nil, true },
		exitCode: 1,
		stderr:   "auth failed for " + apiKey + " and " + token + " mode=on",
	}
	req := Request{Env: map[string]string{
		"ANTHROPIC_API_KEY": apiKey,
		"GITLAB_TOKEN":      token,
		"SHORT":             "on", // under minSecretLen: left alone
		"EMPTY":             "",
	}}
	s := startSession(t, context.Background(), fs, req)
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	_, err := awaitTurn(t, s)
	if err == nil {
		t.Fatal("AwaitTurn: want error")
	}
	closeErr := s.Close(context.Background())
	for _, e := range []error{err, closeErr} {
		msg := e.Error()
		if strings.Contains(msg, apiKey) || strings.Contains(msg, token) {
			t.Errorf("error leaks a secret: %q", msg)
		}
		if strings.Count(msg, "[REDACTED]") != 2 || !strings.Contains(msg, "mode=on") {
			t.Errorf("error = %q, want two redactions and short values kept", msg)
		}
	}
}
