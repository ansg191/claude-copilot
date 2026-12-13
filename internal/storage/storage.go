// Package storage defines the persistence boundary for jobs and their
// messages.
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

// ErrQueueEmpty means ClaimJob found no queued job to claim.
var ErrQueueEmpty = errors.New("storage: no queued job")

// ErrJobClosed means NextMessages found no new messages, so it moved the job
// to finishing. New messages for the target now go to a new job.
var ErrJobClosed = errors.New("storage: job closed")

// Store persists jobs and messages and hands jobs out to workers.
// Implementations must be safe for concurrent use by multiple goroutines and
// processes.
//
// Invariant: at most one job per target is queued or running. Every
// worker-side write (Heartbeat, NextMessages, FinishJob) checks job status
// and returns ErrLeaseLost if the job is no longer the worker's; expired jobs
// are never re-claimed, so this check is the whole fence.
type Store interface {
	// SubmitMessage records m for j.Target in one transaction:
	//  1. If deliveryID is non-empty and already stored, report Duplicate and
	//     write nothing.
	//  2. If the target's running job has a stale lease, expire it.
	//  3. Find or create the target's active (queued or running) job.
	//  4. Insert m. On a delivery_id conflict, roll back and report Duplicate.
	// deliveryID "" means no dedup.
	SubmitMessage(ctx context.Context, j job.Job, m job.Message, deliveryID string) (SubmitResult, error)

	// ClaimJob first expires running jobs with stale leases, then moves the
	// oldest queued job to running (FOR UPDATE SKIP LOCKED) and sets
	// started_at and heartbeat_at. It returns ErrQueueEmpty when no job is
	// queued.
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

// SubmitResult describes what SubmitMessage did.
type SubmitResult struct {
	JobID      int64
	CreatedJob bool // false: appended to the target's existing active job
	Duplicate  bool // deliveryID already seen; nothing written
}
