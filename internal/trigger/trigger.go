// Package trigger decides whether a GitLab event addresses the bot.
package trigger

import (
	"fmt"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/job"
)

// DetectJob reports whether event addresses the bot and, if so, the job
// (target facts) and the message (this request) to submit. Storage decides
// whether the message starts a new job or joins the target's active one.
//
// event is a value returned by client-go's gitlab.ParseWebhook
// (gitlab.com/gitlab-org/api/client-go). Contract (documented, not
// implemented):
//   - *gitlab.IssueCommentEvent / *gitlab.MergeCommentEvent mentioning
//     "@"+botUsername yield ReasonMention (Body = the full note text,
//     trimmed; NoteID = ObjectAttributes.ID, DiscussionID =
//     ObjectAttributes.DiscussionID; on MRs, DiffLine =
//     ObjectAttributes.Position, nil when the note is not on the diff). Only new
//     notes count: Action must be
//     "create" or empty (older GitLab omits it). Edits (Action "update")
//     and system notes yield ok=false. Mentions inside inline code, fenced
//     code blocks and ">" quote lines don't count.
//   - *gitlab.IssueEvent where botUsername is in Changes.Assignees.Current
//     but not Previous yields ReasonAssigned. On Action "open" there are no
//     changes, so the issue's Assignees are checked instead.
//   - *gitlab.MergeEvent where botUsername is in Changes.Reviewers.Current
//     but not Previous yields ReasonReviewRequested. On Action "open" the
//     MR's Reviewers are checked instead. The MR must be in state "opened".
//   - An empty botUsername never matches.
//   - Any other type, or an event authored by botUsername (no self-loops),
//     yields ok=false.
//   - Ref is the project's default branch on issues and
//     refs/merge-requests/<iid>/head on MRs; SourceBranch and TargetBranch
//     come from the MR attributes. FromFork is set when the MR's source
//     project is not its target project, or either is missing (see isFork).
//   - CloneURL is left empty. The webhook handler asks GitLab for it, because
//     git hands the job's token to the clone URL's host.
//   - Every match produces the same generic job and one message. The agent
//     decides whether to answer, change code, open an MR, or review
//     (README.md:30-39).
//   - Whether the author may trigger the bot is not decided here: the
//     webhook handler asks GitLab (webhook.GitLabAPI).
//   - TODO (deferred): carry the confidential flag of issues and notes
//     (needs a schema change).
//
// Pipeline events never address the bot directly: see DetectFailedPipeline
// and DetectPipelineJob.
func DetectJob(event any, botUsername string) (job.Job, job.Message, bool) {
	if botUsername == "" {
		return job.Job{}, job.Message{}, false
	}

	switch e := event.(type) {
	case *gitlab.IssueCommentEvent:
		return detectIssueMention(e, botUsername)
	case *gitlab.MergeCommentEvent:
		return detectMergeRequestMention(e, botUsername)
	case *gitlab.IssueEvent:
		return detectIssueAssignment(e, botUsername)
	case *gitlab.MergeEvent:
		return detectReviewRequest(e, botUsername)
	}

	return job.Job{}, job.Message{}, false
}

// FailedPipeline is a pipeline that failed on a branch or a merge request.
// Whether the bot should fix it depends on the merge request, which the
// event does not fully describe: see DetectPipelineJob.
type FailedPipeline struct {
	ProjectID   int64
	ProjectPath string
	PipelineID  int64
	SHA         string // the commit the pipeline ran on
	Ref         string // branch pipelines: the branch
	// MergeRequestIID is the merge request of a merge request pipeline, or 0
	// for a branch pipeline. A branch pipeline's merge requests are those
	// whose source branch is Ref.
	MergeRequestIID int64
}

// DetectFailedPipeline reports whether event is a *gitlab.PipelineEvent
// with status "failed", on a branch or a merge request (not a tag), and if
// so returns what DetectPipelineJob needs from it. The event's user is not
// checked: on the bot's own merge requests, it is usually the bot, whose
// push started the pipeline.
func DetectFailedPipeline(event any) (FailedPipeline, bool) {
	e, ok := event.(*gitlab.PipelineEvent)
	if !ok {
		return FailedPipeline{}, false
	}

	oa := e.ObjectAttributes
	if oa.Status != "failed" || oa.Tag || e.Project.ID == 0 || oa.ID == 0 {
		return FailedPipeline{}, false
	}

	p := FailedPipeline{
		ProjectID:       e.Project.ID,
		ProjectPath:     e.Project.PathWithNamespace,
		PipelineID:      oa.ID,
		SHA:             oa.SHA,
		Ref:             oa.Ref,
		MergeRequestIID: e.MergeRequest.IID,
	}
	if p.MergeRequestIID == 0 && p.Ref == "" {
		return FailedPipeline{}, false
	}

	return p, true
}

// DetectPipelineJob reports whether the bot should fix pipeline p, which
// ran for merge request mr, and if so returns the job and the message to
// submit. All of these must hold:
//   - mr is open and in p's project, and the bot opened it;
//   - mr is not from a fork (the bot never pushes to forks, see isFork);
//   - p ran on mr's current head: on its head commit, or p is mr's head
//     pipeline (a merged results pipeline runs on a merge commit instead).
//     A failure on an older commit is out of date.
//   - for a branch pipeline, mr's source branch is p's branch;
//   - mr has an assignee other than the bot. The job serves the first one:
//     each job serves one user, and the bot has no user of its own to serve.
//     Whether they may trigger the bot is checked by the webhook handler, as
//     for every other author.
//
// The message's Pipeline has only its ID set: the attempt number comes from
// storage.
func DetectPipelineJob(p FailedPipeline, mr *gitlab.MergeRequest, botUsername string) (job.Job, job.Message, bool) {
	if botUsername == "" || mr == nil || mr.State != "opened" || mr.Author == nil || !isBot(mr.Author.Username, botUsername) {
		return job.Job{}, job.Message{}, false
	}

	if mr.TargetProjectID != p.ProjectID || isFork(mr.SourceProjectID, mr.TargetProjectID) || !isOnHead(p, mr) {
		return job.Job{}, job.Message{}, false
	}

	if p.MergeRequestIID == 0 && mr.SourceBranch != p.Ref {
		return job.Job{}, job.Message{}, false
	}

	asker := findAssignee(mr.Assignees, botUsername)
	if asker == "" {
		return job.Job{}, job.Message{}, false
	}

	return buildMergeRequestJob(p.ProjectID, mr.IID, p.ProjectPath, mr.SourceBranch, mr.TargetBranch),
		job.Message{Reason: job.ReasonPipelineFailed, Author: asker, Pipeline: &job.Pipeline{ID: p.PipelineID}},
		true
}

// isOnHead reports whether pipeline p ran on merge request mr's current
// head: on its head commit, or as its head pipeline.
func isOnHead(p FailedPipeline, mr *gitlab.MergeRequest) bool {
	if p.SHA != "" && p.SHA == mr.SHA {
		return true
	}

	return mr.HeadPipeline != nil && mr.HeadPipeline.ID == p.PipelineID
}

// findAssignee returns the username of the first of assignees who is not
// the bot, or "" if there is none.
func findAssignee(assignees []*gitlab.BasicUser, botUsername string) string {
	for _, a := range assignees {
		if a != nil && a.Username != "" && !isBot(a.Username, botUsername) {
			return a.Username
		}
	}

	return ""
}

// detectIssueMention is DetectJob for a note on an issue.
func detectIssueMention(e *gitlab.IssueCommentEvent, botUsername string) (job.Job, job.Message, bool) {
	if e.User == nil || isBot(e.User.Username, botUsername) || e.ObjectAttributes.System || !isNewNote(e.ObjectAttributes.Action) {
		return job.Job{}, job.Message{}, false
	}

	if !matchMention(e.ObjectAttributes.Note, botUsername) {
		return job.Job{}, job.Message{}, false
	}

	body := strings.TrimSpace(e.ObjectAttributes.Note)

	return buildIssueJob(e.ProjectID, e.Issue.IID, e.Project.PathWithNamespace, e.Project.DefaultBranch),
		buildMentionMessage(e.User.Username, body, e.ObjectAttributes.ID, e.ObjectAttributes.DiscussionID),
		true
}

// detectMergeRequestMention is DetectJob for a note on an MR.
func detectMergeRequestMention(e *gitlab.MergeCommentEvent, botUsername string) (job.Job, job.Message, bool) {
	if e.User == nil || isBot(e.User.Username, botUsername) || e.ObjectAttributes.System || !isNewNote(e.ObjectAttributes.Action) {
		return job.Job{}, job.Message{}, false
	}

	if !matchMention(e.ObjectAttributes.Note, botUsername) {
		return job.Job{}, job.Message{}, false
	}

	body := strings.TrimSpace(e.ObjectAttributes.Note)
	mr := e.MergeRequest
	msg := buildMentionMessage(e.User.Username, body, e.ObjectAttributes.ID, e.ObjectAttributes.DiscussionID)
	msg.DiffLine = makeDiffLine(e.ObjectAttributes.Position)
	j := buildMergeRequestJob(e.ProjectID, mr.IID, e.Project.PathWithNamespace, mr.SourceBranch, mr.TargetBranch)
	j.FromFork = isFork(mr.SourceProjectID, mr.TargetProjectID)

	return j, msg, true
}

// detectIssueAssignment is DetectJob for an issue event.
func detectIssueAssignment(e *gitlab.IssueEvent, botUsername string) (job.Job, job.Message, bool) {
	if e.User == nil || isBot(e.User.Username, botUsername) {
		return job.Job{}, job.Message{}, false
	}

	if !isNewlyAssigned(e, botUsername) {
		return job.Job{}, job.Message{}, false
	}

	return buildIssueJob(e.Project.ID, e.ObjectAttributes.IID, e.Project.PathWithNamespace, e.Project.DefaultBranch),
		job.Message{Reason: job.ReasonAssigned, Author: e.User.Username},
		true
}

// isNewlyAssigned reports whether the issue event assigns the bot. An
// opened issue has no changes, so its assignees are checked instead.
func isNewlyAssigned(e *gitlab.IssueEvent, botUsername string) bool {
	if e.ObjectAttributes.Action == "open" {
		return e.Assignees != nil && containsUserValue(*e.Assignees, botUsername)
	}

	ch := e.Changes.Assignees

	return containsUser(ch.Current, botUsername) && !containsUser(ch.Previous, botUsername)
}

// detectReviewRequest is DetectJob for an MR event.
func detectReviewRequest(e *gitlab.MergeEvent, botUsername string) (job.Job, job.Message, bool) {
	if e.User == nil || isBot(e.User.Username, botUsername) {
		return job.Job{}, job.Message{}, false
	}

	oa := e.ObjectAttributes
	if oa.State != "opened" || !isNewReviewer(e, botUsername) {
		return job.Job{}, job.Message{}, false
	}

	j := buildMergeRequestJob(e.Project.ID, oa.IID, e.Project.PathWithNamespace, oa.SourceBranch, oa.TargetBranch)
	j.FromFork = isFork(oa.SourceProjectID, oa.TargetProjectID)

	return j,
		job.Message{Reason: job.ReasonReviewRequested, Author: e.User.Username},
		true
}

// isNewReviewer reports whether the MR event asks the bot for a review. An
// opened MR has no changes, so its reviewers are checked instead.
func isNewReviewer(e *gitlab.MergeEvent, botUsername string) bool {
	if e.ObjectAttributes.Action == "open" {
		return containsReviewer(e.Reviewers, botUsername)
	}

	ch := e.Changes.Reviewers

	return containsReviewer(ch.Current, botUsername) && !containsReviewer(ch.Previous, botUsername)
}

// isNewNote reports whether a note event is a creation. GitLab sends a fresh
// delivery ID for every edit, so edits must be ignored here; dedup can't
// catch them. Older GitLab versions omit the action, which means create.
func isNewNote(action gitlab.CommentEventAction) bool {
	return action == "" || action == gitlab.CommentEventActionCreate
}

// isFork reports whether an MR comes from another project than the one it
// targets. A missing (zero) ID counts as a fork, so a job never gets to push
// unless GitLab said the branch is in the target project.
func isFork(sourceProjectID, targetProjectID int64) bool {
	return sourceProjectID == 0 || sourceProjectID != targetProjectID
}

// isBot reports whether username is the bot. GitLab usernames are
// case-insensitive.
func isBot(username, botUsername string) bool {
	return strings.EqualFold(username, botUsername)
}

func containsUser(users []*gitlab.EventUser, botUsername string) bool {
	for _, u := range users {
		if u != nil && isBot(u.Username, botUsername) {
			return true
		}
	}

	return false
}

// containsReviewer is containsUser for MergeEvent reviewers, which have their
// own type.
func containsReviewer(reviewers []*gitlab.EventReviewer, botUsername string) bool {
	for _, r := range reviewers {
		if r != nil && isBot(r.Username, botUsername) {
			return true
		}
	}

	return false
}

// containsUserValue is containsUser for IssueEvent.Assignees, which holds
// values.
func containsUserValue(users []gitlab.EventUser, botUsername string) bool {
	for i := range users {
		if isBot(users[i].Username, botUsername) {
			return true
		}
	}

	return false
}

func buildIssueJob(projectID, iid int64, path, defaultBranch string) job.Job {
	return job.Job{
		Target:      job.Target{ProjectID: projectID, Kind: job.TargetIssue, IID: iid},
		ProjectPath: path,
		Ref:         defaultBranch,
	}
}

func buildMergeRequestJob(projectID, iid int64, path, sourceBranch, targetBranch string) job.Job {
	return job.Job{
		Target:       job.Target{ProjectID: projectID, Kind: job.TargetMergeRequest, IID: iid},
		ProjectPath:  path,
		Ref:          fmt.Sprintf("refs/merge-requests/%d/head", iid),
		SourceBranch: sourceBranch,
		TargetBranch: targetBranch,
	}
}

func buildMentionMessage(author, body string, noteID int64, discussionID string) job.Message {
	return job.Message{
		Reason:       job.ReasonMention,
		Author:       author,
		Body:         body,
		NoteID:       noteID,
		DiscussionID: discussionID,
	}
}

// makeDiffLine copies where on the diff a note is. Notes that are not on the
// diff have no position, and get nil.
func makeDiffLine(p *gitlab.NotePosition) *job.DiffLine {
	if p == nil || (p.OldPath == "" && p.NewPath == "") {
		return nil
	}

	// client-go turns a missing side (JSON null) into "" or 0.
	d := &job.DiffLine{}
	if p.OldPath != "" {
		d.OldPath = new(p.OldPath)
	}

	if p.OldLine != 0 {
		d.OldLine = new(p.OldLine)
	}

	if p.NewPath != "" {
		d.NewPath = new(p.NewPath)
	}

	if p.NewLine != 0 {
		d.NewLine = new(p.NewLine)
	}

	return d
}

// isUsernameChar reports whether c can appear in a GitLab username.
func isUsernameChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '_' || c == '-' || c == '.'
}

// matchMention reports whether note mentions the bot, as "@"+botUsername.
//
// Rules, with botUsername "claude":
//   - Case does not matter, like GitLab usernames: "@Claude" matches.
//   - The mention must start a word: "a@claude.com" does not match.
//   - The mention must end the username: "@claudebot" and "@claude.bot" do
//     not match.
//   - Trailing "." or "-" is punctuation, since GitLab usernames cannot end
//     with them: "thanks @claude." matches.
//   - Mentions inside code or quotes do not count (see maskCode).
func matchMention(note, botUsername string) bool {
	if botUsername == "" {
		return false
	}

	mention := "@" + asciiLower(botUsername)
	// maskCode blanks out code without moving anything, so positions in
	// lower are the same as in note.
	lower := asciiLower(maskCode(note))

	// Look at each place the mention text appears, until one is a real
	// mention.
	for from := 0; ; {
		i := strings.Index(lower[from:], mention)
		if i < 0 {
			return false // no more places to check
		}

		start := from + i
		end := start + len(mention)
		from = start + 1 // next time, search after this place

		// Rule: start a word. The character before must not be part of a
		// username, or another "@".
		if start > 0 && (isUsernameChar(lower[start-1]) || lower[start-1] == '@') {
			continue
		}

		// Rule: trailing "." or "-" is punctuation. Skip over it.
		after := end
		for after < len(lower) && (lower[after] == '.' || lower[after] == '-') {
			after++
		}

		// Rule: end the username. If a username character comes next, this
		// is a longer username, like "@claudebot" or "@claude.bot".
		if after < len(lower) && isUsernameChar(lower[after]) {
			continue
		}

		return true
	}
}

// maskCode returns note with markdown code and quotes blanked out (replaced
// by spaces, keeping byte offsets): fenced code blocks (``` or ~~~), lines
// starting with ">" (quote-replies), and inline code spans. Leading spaces
// and tabs are treated alike.
//
// TODO (deferred): indented code blocks, lazy quote continuation lines, code
// spans crossing a newline, and escaped backticks.
func maskCode(note string) string {
	lines := strings.Split(note, "\n")

	var fenceChar byte // fence character while inside a block, else 0

	var fenceLen int

	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")

		char, n := fenceRun(trimmed)
		switch {
		case fenceChar != 0:
			// Only a bare run at least as long as the opener closes it; a
			// line with an info string (```go) stays inside.
			if char == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				fenceChar = 0
			}

			lines[i] = blank(line)
		case n >= 3:
			fenceChar, fenceLen = char, n
			lines[i] = blank(line)
		case strings.HasPrefix(trimmed, ">"):
			lines[i] = blank(line)
		default:
			lines[i] = maskInlineCode(line)
		}
	}

	return strings.Join(lines, "\n")
}

// fenceRun returns the leading run of ` or ~ in s and its length, or (0, 0).
func fenceRun(s string) (char byte, n int) {
	if s == "" || (s[0] != '`' && s[0] != '~') {
		return 0, 0
	}

	for n < len(s) && s[n] == s[0] {
		n++
	}

	return s[0], n
}

// maskInlineCode blanks `code` spans: a backtick run closed by a run of the
// same length. An unclosed run is literal text.
func maskInlineCode(line string) string {
	b := []byte(line)
	for i := 0; i < len(b); {
		if b[i] != '`' {
			i++
			continue
		}

		n := countBackticks(b, i)

		closeAt := findClosingRun(b, i+n, n)
		if closeAt < 0 {
			i += n
			continue
		}

		for k := i; k < closeAt+n; k++ {
			b[k] = ' '
		}

		i = closeAt + n
	}

	return string(b)
}

// countBackticks returns the length of the backtick run starting at b[i].
func countBackticks(b []byte, i int) int {
	n := 0
	for i+n < len(b) && b[i+n] == '`' {
		n++
	}

	return n
}

// findClosingRun returns where the first backtick run of exactly n, at or
// after from, starts, or -1 if there is none.
func findClosingRun(b []byte, from, n int) int {
	for k := from; k < len(b); {
		if b[k] != '`' {
			k++
			continue
		}

		m := countBackticks(b, k)
		if m == n {
			return k
		}

		k += m
	}

	return -1
}

func blank(s string) string {
	return strings.Repeat(" ", len(s))
}

// asciiLower lowercases ASCII letters only, so byte offsets are preserved.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}

	return string(b)
}
