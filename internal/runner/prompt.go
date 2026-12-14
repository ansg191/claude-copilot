package runner

import (
	"embed"
	"fmt"
	"strconv"
	"strings"
	"text/template"

	"github.com/ansg191/claude-copilot/internal/job"
)

// The prompt text lives in prompts/*.tmpl, as text/template files.
//
//go:embed prompts/*.tmpl
var promptFiles embed.FS

// prompts holds every parsed prompt template, by file name.
var prompts = template.Must(
	template.New("").
		Funcs(template.FuncMap{"quote": strconv.Quote}).
		ParseFS(promptFiles, "prompts/*.tmpl"),
)

// buildSystemPrompt tells the bot who it is, what it may be asked to do, how
// to work on GitLab, and the security rules.
func buildSystemPrompt(botUsername string) string {
	return renderPrompt("system.tmpl", struct{ BotUsername string }{botUsername})
}

// firstData is the data for first.tmpl.
type firstData struct {
	Job            *job.Job
	IsMergeRequest bool
	DefaultBranch  string // only for issues
	Messages       []messageData
}

// buildPrompt is the first message of a session: what the job is about, and
// every message so far, oldest first.
func buildPrompt(j *job.Job, msgs []job.Message) string {
	return renderPrompt("first.tmpl", firstData{
		Job:            j,
		IsMergeRequest: j.Target.Kind == job.TargetMergeRequest,
		DefaultBranch:  strings.TrimPrefix(j.Ref, "refs/heads/"),
		Messages:       makeMessageData(msgs),
	})
}

// buildFollowUp is one message holding the messages that arrived while the
// previous turn ran, oldest first.
func buildFollowUp(msgs []job.Message) string {
	return renderPrompt("followup.tmpl", makeMessageData(msgs))
}

// messageData is one message, ready for messages.tmpl.
type messageData struct {
	Number, Total int
	Reason        string // in words, see describeReason
	Author        string
	DiscussionID  string
	NoteID        int64
	On            string // the diff line the thread is on, see describeDiffLine
	Body          string // without a trailing newline
	Fence         string // see makeFence
	// Pipeline is the failed pipeline, or nil if the message is not about
	// one. IsLastFix says it is the last fix the bot makes on its own.
	Pipeline  *job.Pipeline
	IsLastFix bool
}

// makeMessageData prepares msgs for messages.tmpl.
func makeMessageData(msgs []job.Message) []messageData {
	out := make([]messageData, len(msgs))
	for i, m := range msgs {
		out[i] = messageData{
			Number:       i + 1,
			Total:        len(msgs),
			Reason:       describeReason(m.Reason),
			Author:       m.Author,
			DiscussionID: m.DiscussionID,
			NoteID:       m.NoteID,
			On:           describeDiffLine(m.DiffLine),
			Body:         strings.TrimSuffix(m.Body, "\n"),
			Fence:        makeFence(m.Body),
			Pipeline:     m.Pipeline,
			IsLastFix:    m.Pipeline != nil && m.Pipeline.Attempt >= m.Pipeline.MaxAttempts,
		}
	}

	return out
}

// renderPrompt runs one prompt template. The templates are fixed and covered
// by tests, so a failure is a bug in this package and panics.
func renderPrompt(name string, data any) string {
	var b strings.Builder
	if err := prompts.ExecuteTemplate(&b, name, data); err != nil {
		panic(fmt.Sprintf("runner: render prompt %s: %v", name, err))
	}

	return b.String()
}

// describeReason says in words why the bot was addressed. Assignments and
// review requests have no message body, so their text also says what to do.
func describeReason(r job.Reason) string {
	switch r {
	case job.ReasonMention:
		return "you were mentioned in a note"
	case job.ReasonAssigned:
		return "the issue was assigned to you: implement it and open a merge request"
	case job.ReasonReviewRequested:
		return "you were requested as a reviewer: review the merge request (inline comments on the diff, then a summary note)"
	case job.ReasonPipelineFailed:
		return "a pipeline failed on this merge request, which you opened (the author below is its assignee, whom you work for): " +
			"find out why from the failed jobs' logs, and push a fix to the source branch"
	default:
		return strconv.Quote(string(r))
	}
}

// describeDiffLine says in words where on the diff a thread is, or "" if it
// is not on the diff (d is nil). File paths come from the repository, so they
// are quoted.
func describeDiffLine(d *job.DiffLine) string {
	switch {
	case d == nil:
		return ""
	case d.NewPath != nil && d.NewLine != nil:
		return fmt.Sprintf("%s, line %d (new version)", strconv.Quote(*d.NewPath), *d.NewLine)
	case d.OldPath != nil && d.OldLine != nil:
		return fmt.Sprintf("%s, line %d (old version; the merge request removes it)", strconv.Quote(*d.OldPath), *d.OldLine)
	case d.NewPath != nil:
		return fmt.Sprintf("%s (the whole file)", strconv.Quote(*d.NewPath))
	case d.OldPath != nil:
		return fmt.Sprintf("%s (the whole file)", strconv.Quote(*d.OldPath))
	default:
		return ""
	}
}

// makeFence returns a backtick fence one longer than the longest backtick
// run in body, and at least three long.
func makeFence(body string) string {
	longest, run := 0, 0

	for _, c := range body {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}

	return strings.Repeat("`", max(3, longest+1))
}

// allowedTools is the one tool set for every job: file tools, Bash, web
// search and fetch, and the GitLab MCP tools.
//
// This list is not the security boundary. Bash alone can read the env
// (which holds the tokens) and reach the network, so keeping secrets in
// is the sandbox's job (network limits), not this list's.
var allowedTools = []string{
	"Read", "Edit", "Write", "Glob", "Grep",
	"Bash",
	"WebSearch", "WebFetch",
	"mcp__gitlab__*",
}
