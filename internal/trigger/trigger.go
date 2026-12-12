// Package trigger decides whether a GitLab event addresses the bot.
package trigger

import (
	"fmt"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go"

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
//     "@"+botUsername yield ReasonMention (Body = text after the mention,
//     NoteID = ObjectAttributes.ID, DiscussionID =
//     ObjectAttributes.DiscussionID). Only new notes count: Action must be
//     "create" or empty (older GitLab omits it). Edits (Action "update")
//     and system notes yield ok=false.
//   - *gitlab.IssueEvent where botUsername is in Changes.Assignees.Current
//     but not Previous yields ReasonAssigned.
//   - *gitlab.MergeEvent where botUsername is in Changes.Reviewers.Current
//     but not Previous yields ReasonReviewRequested.
//   - Any other type, or an event authored by botUsername (no self-loops),
//     yields ok=false.
//   - Ref is the project's default branch on issues and
//     refs/merge-requests/<iid>/head on MRs; SourceBranch and TargetBranch
//     come from the MR attributes.
//   - Every match produces the same generic job and one message. The agent
//     decides whether to answer, change code, open an MR, or review
//     (README.md:30-39).
//   - TODO (deferred): restrict which authors may trigger the bot
//     (README.md:90-91).
func DetectJob(event any, botUsername string) (job.Job, job.Message, bool) {
	switch e := event.(type) {
	case *gitlab.IssueCommentEvent:
		if e.User == nil || isBot(e.User.Username, botUsername) || e.ObjectAttributes.System || !isNewNote(e.ObjectAttributes.Action) {
			return noMatch()
		}
		body, ok := matchMention(e.ObjectAttributes.Note, botUsername)
		if !ok {
			return noMatch()
		}
		return buildIssueJob(e.ProjectID, e.Issue.IID, e.Project.PathWithNamespace, e.Project.GitHTTPURL, e.Project.DefaultBranch),
			buildMentionMessage(e.User.Username, body, e.ObjectAttributes.ID, e.ObjectAttributes.DiscussionID),
			true

	case *gitlab.MergeCommentEvent:
		if e.User == nil || isBot(e.User.Username, botUsername) || e.ObjectAttributes.System || !isNewNote(e.ObjectAttributes.Action) {
			return noMatch()
		}
		body, ok := matchMention(e.ObjectAttributes.Note, botUsername)
		if !ok {
			return noMatch()
		}
		mr := e.MergeRequest
		return buildMergeRequestJob(e.ProjectID, mr.IID, e.Project.PathWithNamespace, e.Project.GitHTTPURL, mr.SourceBranch, mr.TargetBranch),
			buildMentionMessage(e.User.Username, body, e.ObjectAttributes.ID, e.ObjectAttributes.DiscussionID),
			true

	case *gitlab.IssueEvent:
		if e.User == nil || isBot(e.User.Username, botUsername) {
			return noMatch()
		}
		ch := e.Changes.Assignees
		if !containsUser(ch.Current, botUsername) || containsUser(ch.Previous, botUsername) {
			return noMatch()
		}
		return buildIssueJob(e.Project.ID, e.ObjectAttributes.IID, e.Project.PathWithNamespace, e.Project.GitHTTPURL, e.Project.DefaultBranch),
			job.Message{Reason: job.ReasonAssigned, Author: e.User.Username},
			true

	case *gitlab.MergeEvent:
		if e.User == nil || isBot(e.User.Username, botUsername) {
			return noMatch()
		}
		ch := e.Changes.Reviewers
		if !containsUser(ch.Current, botUsername) || containsUser(ch.Previous, botUsername) {
			return noMatch()
		}
		oa := e.ObjectAttributes
		return buildMergeRequestJob(e.Project.ID, oa.IID, e.Project.PathWithNamespace, e.Project.GitHTTPURL, oa.SourceBranch, oa.TargetBranch),
			job.Message{Reason: job.ReasonReviewRequested, Author: e.User.Username},
			true
	}
	return noMatch()
}

// isNewNote reports whether a note event is a creation. GitLab sends a fresh
// delivery ID for every edit, so edits must be ignored here; dedup can't
// catch them. Older GitLab versions omit the action, which means create.
func isNewNote(action gitlab.CommentEventAction) bool {
	return action == "" || action == gitlab.CommentEventActionCreate
}

func noMatch() (job.Job, job.Message, bool) {
	return job.Job{}, job.Message{}, false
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

func buildIssueJob(projectID, iid int64, path, cloneURL, defaultBranch string) job.Job {
	return job.Job{
		Target:      job.Target{ProjectID: projectID, Kind: job.TargetIssue, IID: iid},
		ProjectPath: path,
		CloneURL:    cloneURL,
		Ref:         defaultBranch,
	}
}

func buildMergeRequestJob(projectID, iid int64, path, cloneURL, sourceBranch, targetBranch string) job.Job {
	return job.Job{
		Target:       job.Target{ProjectID: projectID, Kind: job.TargetMergeRequest, IID: iid},
		ProjectPath:  path,
		CloneURL:     cloneURL,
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

// isUsernameChar reports whether c can appear in a GitLab username.
func isUsernameChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '_' || c == '-' || c == '.'
}

// matchMention finds the first whole-word "@"+botUsername in note and returns
// the text after it. The match is case-insensitive, like GitLab usernames. It
// must not be preceded by a username character or "@" (so "a@claude.com"
// doesn't match) and must not be followed by a username character, so
// "@claudebot" and "@claude.bot" don't match "claude". A trailing "." or "-" or
// other punctuation ends the mention ("@claude, fix"; "thanks @claude.").
// The body is the rest of the note, trimmed of whitespace and of separator
// punctuation (":", ",", ".", "-") directly after the mention.
func matchMention(note, botUsername string) (string, bool) {
	if botUsername == "" {
		return "", false
	}
	mention := "@" + asciiLower(botUsername)
	lower := asciiLower(note) // same byte offsets as note
	for from := 0; ; {
		i := strings.Index(lower[from:], mention)
		if i < 0 {
			return "", false
		}
		start := from + i
		end := start + len(mention)
		from = start + 1

		if start > 0 && (isUsernameChar(note[start-1]) || note[start-1] == '@') {
			continue
		}
		// GitLab usernames can't end in "." or "-", so a run of them right
		// after the name is punctuation unless a username character follows.
		j := end
		for j < len(note) && (note[j] == '.' || note[j] == '-') {
			j++
		}
		if j < len(note) && isUsernameChar(note[j]) {
			continue
		}
		return strings.TrimSpace(strings.TrimLeft(note[end:], ":,.-")), true
	}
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
