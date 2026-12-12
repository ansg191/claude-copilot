// Package trigger decides whether a GitLab event addresses the bot.
package trigger

import "github.com/ansg191/claude-copilot/internal/job"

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
//     ObjectAttributes.DiscussionID).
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
	panic("TODO: match client-go webhook event types and build the generic job and message")
}
