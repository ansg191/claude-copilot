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
func DetectJob(event any, botUsername string) (job.Job, job.Message, bool) {
	if botUsername == "" {
		return job.Job{}, job.Message{}, false
	}

	switch e := event.(type) {
	case *gitlab.IssueCommentEvent:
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

	case *gitlab.MergeCommentEvent:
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

		return j,
			msg,
			true

	case *gitlab.IssueEvent:
		if e.User == nil || isBot(e.User.Username, botUsername) {
			return job.Job{}, job.Message{}, false
		}

		if e.ObjectAttributes.Action == "open" {
			if e.Assignees == nil || !containsUserValue(*e.Assignees, botUsername) {
				return job.Job{}, job.Message{}, false
			}
		} else if ch := e.Changes.Assignees; !containsUser(ch.Current, botUsername) || containsUser(ch.Previous, botUsername) {
			return job.Job{}, job.Message{}, false
		}

		return buildIssueJob(e.Project.ID, e.ObjectAttributes.IID, e.Project.PathWithNamespace, e.Project.DefaultBranch),
			job.Message{Reason: job.ReasonAssigned, Author: e.User.Username},
			true

	case *gitlab.MergeEvent:
		if e.User == nil || isBot(e.User.Username, botUsername) {
			return job.Job{}, job.Message{}, false
		}

		oa := e.ObjectAttributes
		if oa.State != "opened" {
			return job.Job{}, job.Message{}, false
		}

		if oa.Action == "open" {
			if !containsReviewer(e.Reviewers, botUsername) {
				return job.Job{}, job.Message{}, false
			}
		} else if ch := e.Changes.Reviewers; !containsReviewer(ch.Current, botUsername) || containsReviewer(ch.Previous, botUsername) {
			return job.Job{}, job.Message{}, false
		}

		j := buildMergeRequestJob(e.Project.ID, oa.IID, e.Project.PathWithNamespace, oa.SourceBranch, oa.TargetBranch)
		j.FromFork = isFork(oa.SourceProjectID, oa.TargetProjectID)

		return j,
			job.Message{Reason: job.ReasonReviewRequested, Author: e.User.Username},
			true
	}

	return job.Job{}, job.Message{}, false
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
func fenceRun(s string) (byte, int) {
	if s == "" || (s[0] != '`' && s[0] != '~') {
		return 0, 0
	}

	n := 0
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

		n := 0
		for i+n < len(b) && b[i+n] == '`' {
			n++
		}

		closeAt := -1

		for k := i + n; k < len(b); {
			if b[k] != '`' {
				k++
				continue
			}

			m := 0
			for k+m < len(b) && b[k+m] == '`' {
				m++
			}

			if m == n {
				closeAt = k
				break
			}

			k += m
		}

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
