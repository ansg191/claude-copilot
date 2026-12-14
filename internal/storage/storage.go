// Package storage defines the persistence boundary for jobs, their
// messages, and project webhook tokens.
package storage

import (
	"context"
	"errors"

	"github.com/ansg191/claude-copilot/internal/job"
)

// ErrLeaseLost means the job is no longer owned by the calling worker: its
// lease expired and it was failed, or it already finished. The worker must
// stop the job's session.
var ErrLeaseLost = errors.New("storage: job lease lost")

// ErrNotFound means the thing asked for is not stored.
var ErrNotFound = errors.New("storage: not found")

// ErrQueueEmpty means ClaimJob found no queued job it could claim.
var ErrQueueEmpty = errors.New("storage: no queued job")

// ErrJobClosed means NextMessages found no new messages, so it moved the job
// to finishing. New messages for its target and author now go to a new job.
var ErrJobClosed = errors.New("storage: job closed")

// Store persists jobs and messages and hands jobs out to workers.
// Implementations must be safe for concurrent use by multiple goroutines and
// processes.
//
// Invariants: a job serves one author, the author of all its messages. At
// most one job per target and author is queued or running, and at most one
// job per target is running. Every
// worker-side write (Heartbeat, NextMessages, FinishJob) checks job status
// and returns ErrLeaseLost if the job is no longer the worker's; expired jobs
// are never re-claimed, so this check is the whole fence.
type Store interface {
	// SubmitMessage records m for j.Target in one transaction:
	//  1. If deliveryID is non-empty and already stored, report Duplicate and
	//     write nothing.
	//  2. If m is a pipeline failure (m.Pipeline set), count the pipeline
	//     failures sent on j.Target since the last message of another kind
	//     there, whoever their author, with no other submit counting the
	//     same target at once. If there are m.Pipeline.MaxAttempts or more,
	//     report FixLimitReached and write nothing. Otherwise set
	//     m.Pipeline.Attempt to the count plus one.
	//  3. If the running job of j.Target and m.Author has a stale lease,
	//     expire it.
	//  4. Find or create the active (queued or running) job of j.Target and
	//     m.Author. A new job's Author is m.Author.
	//  5. Insert m. On a delivery_id conflict, or a pipeline that already has
	//     a message, roll back and report Duplicate.
	// deliveryID "" means no dedup.
	SubmitMessage(ctx context.Context, j *job.Job, m *job.Message, deliveryID string) (SubmitResult, error)

	// ClaimJob first expires running jobs with stale leases, then moves the
	// oldest queued job whose target has no running job to running (FOR
	// UPDATE SKIP LOCKED) and sets started_at and heartbeat_at. It returns
	// ErrQueueEmpty when there is no such job, or when another worker just
	// claimed a job of the same target.
	ClaimJob(ctx context.Context) (job.Job, error)

	// Heartbeat refreshes heartbeat_at for a running or finishing job, or
	// returns ErrLeaseLost.
	Heartbeat(ctx context.Context, jobID int64) error

	// NextMessages locks the job, which must be running (else ErrLeaseLost),
	// and takes all undelivered messages, oldest first, marking them
	// delivered. If there are none, it sets the job to finishing and returns
	// ErrJobClosed. The caller must only call it while the agent is idle.
	NextMessages(ctx context.Context, jobID int64) ([]job.Message, error)

	// FinishJob records the outcome of a running or finishing job (else
	// ErrLeaseLost), sets finished_at, and marks any undelivered messages
	// delivered (consumed, never requeued).
	FinishJob(ctx context.Context, id int64, o job.Outcome) error
}

// WebhookTokens reads and changes the signing tokens of the webhooks
// claude-copilot added to projects.
type WebhookTokens interface {
	// FindWebhookToken returns projectID's token, or ErrNotFound.
	FindWebhookToken(ctx context.Context, projectID int64) (string, error)
	// SaveWebhookToken stores token as projectID's token, replacing any
	// token stored before.
	SaveWebhookToken(ctx context.Context, projectID int64, token string) error
	// DeleteWebhookToken forgets projectID's token. It does nothing if there
	// is none.
	DeleteWebhookToken(ctx context.Context, projectID int64) error
}

// SubmitResult describes what SubmitMessage did.
type SubmitResult struct {
	JobID      int64
	CreatedJob bool // false: appended to the existing active job
	Duplicate  bool // deliveryID, or the pipeline, already seen; nothing written
	// FixLimitReached means the message was a pipeline failure, and the bot
	// already made the most fixes in a row it may on the target; nothing
	// written.
	FixLimitReached bool
}
