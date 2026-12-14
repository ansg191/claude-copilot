// Package job defines the unit of work the orchestrator queues and runs.
package job

import (
	"log/slog"
	"strconv"
)

// TargetKind says what kind of GitLab object a Target refers to.
type TargetKind int

const (
	// TargetIssue is a GitLab issue.
	TargetIssue TargetKind = iota
	// TargetMergeRequest is a GitLab merge request.
	TargetMergeRequest
)

// String returns "issue" or "merge_request".
func (k TargetKind) String() string {
	switch k {
	case TargetIssue:
		return "issue"
	case TargetMergeRequest:
		return "merge_request"
	}

	return "unknown(" + strconv.Itoa(int(k)) + ")"
}

// Target identifies the issue or merge request a job is about. It is the key
// for the one-active-job-per-target invariant.
type Target struct {
	ProjectID int64
	Kind      TargetKind
	IID       int64
}

// LogValue makes slog log a Target as a group: project, kind and iid.
func (t Target) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int64("project", t.ProjectID),
		slog.String("kind", t.Kind.String()),
		slog.Int64("iid", t.IID),
	)
}

// Reason records why the bot was addressed. It is context for the prompt
// only, not routing.
type Reason string

const (
	// ReasonMention means the bot was @mentioned in a note.
	ReasonMention Reason = "mention"
	// ReasonAssigned means an issue was assigned to the bot.
	ReasonAssigned Reason = "assigned"
	// ReasonReviewRequested means the bot was added as a merge request reviewer.
	ReasonReviewRequested Reason = "review_requested"
	// ReasonPipelineFailed means a pipeline failed on a merge request the
	// bot opened.
	ReasonPipelineFailed Reason = "pipeline_failed"
)

// Status is the lifecycle state of a job.
type Status string

const (
	// StatusQueued means the job is waiting to be claimed.
	StatusQueued Status = "queued"
	// StatusRunning means a worker has claimed the job and owns its lease.
	StatusRunning Status = "running"
	// StatusFinishing means the session has no pending messages and is
	// closing. Mentions arriving now start a new job.
	StatusFinishing Status = "finishing"
	// StatusDone means the job finished successfully.
	StatusDone Status = "done"
	// StatusFailed means the job finished with an error.
	StatusFailed Status = "failed"
)

// Job is one agent session on a target, serving one user. At most one job per
// target and user is queued or running at a time, and at most one job per
// target is running; per-request data lives in Message.
type Job struct {
	ID           int64 // assigned by storage
	Target       Target
	Author       string // the user whose messages the job serves; set by storage from the first message
	ProjectPath  string // "group/project"
	CloneURL     string // target project's HTTP(S) clone URL, from the GitLab API (never from the webhook)
	Ref          string // issues: default branch; MRs: refs/merge-requests/<iid>/head (works for forks)
	SourceBranch string // MRs: the MR's branch; the job pushes fixes to it unless FromFork
	TargetBranch string // MRs: diff base for review
	// FromFork is true for an MR whose source branch is in another project.
	// SourceBranch then names a branch of the fork, not of this project, so
	// the job must never push: its token gets no push_code.
	FromFork bool
}

// Message is one request addressed to the bot: the trigger that created a
// job, or a follow-up delivered into its running session.
type Message struct {
	ID           int64 // assigned by storage
	Reason       Reason
	Author       string
	Body         string    // mentions: the full note text, trimmed; empty for assigned/review_requested
	NoteID       int64     // mentions: the mentioning note
	DiscussionID string    // mentions: thread to answer in
	DiffLine     *DiffLine // mentions in a thread on an MR's diff; nil otherwise
	Pipeline     *Pipeline // pipeline failures; nil otherwise
}

// Pipeline is the failed pipeline a ReasonPipelineFailed message is about.
type Pipeline struct {
	ID int64 // the pipeline's ID in GitLab
	// Attempt counts the automatic fixes on the merge request since a person
	// last addressed the bot there, this one included: 1 for the first.
	Attempt int
	// MaxAttempts is how many automatic fixes the bot makes in a row
	// (MAX_CI_FIX_ATTEMPTS). On the last one, it tells people that it will
	// not try again on its own.
	MaxAttempts int
}

// DiffLine is the place in a merge request's diff that a thread is on, as
// GitLab gives it. A nil field means that side is missing: an added line has
// no OldLine, a removed line no NewLine, and a thread on a whole file has
// paths but no lines. At least one path is set.
type DiffLine struct {
	OldPath *string
	OldLine *int64
	NewPath *string
	NewLine *int64
}

// Outcome is the recorded result of running a Job.
type Outcome struct {
	Status    Status
	Summary   string  // Claude "result"
	SessionID string  // Claude "session_id"
	CostUSD   float64 // Claude "total_cost_usd"
}
