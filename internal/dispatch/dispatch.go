// Package dispatch runs worker goroutines that claim and execute queued jobs.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/runner"
	"github.com/ansg191/claude-copilot/internal/storage"
)

// finishTimeout bounds FinishJob, which runs even after the job's context
// is cancelled so the outcome is still recorded.
const finishTimeout = 10 * time.Second

// jobRunner runs one job to completion. *runner.Runner implements it.
type jobRunner interface {
	RunJob(ctx context.Context, j *job.Job) (job.Outcome, error)
}

// Dispatcher claims queued jobs from storage and runs them.
type Dispatcher struct {
	store          storage.Store
	runner         jobRunner
	workers        int
	pollInterval   time.Duration
	leaseTimeout   time.Duration
	maxJobDuration time.Duration
	wg             sync.WaitGroup // running workers
}

// Defaults substituted by NewDispatcher for non-positive arguments. A zero
// leaseTimeout would make the heartbeat ticker panic; a zero poll would busy
// loop.
const (
	defaultWorkers      = 1
	defaultPollInterval = time.Second
	minLeaseTimeout     = time.Second
)

// NewDispatcher returns a Dispatcher. poll is the idle wait between claims;
// leaseTimeout is how long a job may go without a successful heartbeat;
// maxJobDuration bounds one job end to end.
//
// Non-positive workers, poll or leaseTimeout are clamped (to 1, 1s and 1s)
// with a logged warning rather than rejected.
func NewDispatcher(s storage.Store, r *runner.Runner, workers int, poll, leaseTimeout, maxJobDuration time.Duration) *Dispatcher {
	if workers <= 0 {
		slog.Warn("dispatch: workers must be positive, clamping", "workers", workers, "using", defaultWorkers)
		workers = defaultWorkers
	}

	if poll <= 0 {
		slog.Warn("dispatch: poll interval must be positive, clamping", "poll", poll, "using", defaultPollInterval)
		poll = defaultPollInterval
	}

	if leaseTimeout < minLeaseTimeout {
		slog.Warn("dispatch: lease timeout too small, clamping", "leaseTimeout", leaseTimeout, "using", minLeaseTimeout)
		leaseTimeout = minLeaseTimeout
	}

	return &Dispatcher{
		store:          s,
		runner:         r,
		workers:        workers,
		pollInterval:   poll,
		leaseTimeout:   leaseTimeout,
		maxJobDuration: maxJobDuration,
	}
}

// Start launches the workers and returns immediately. Each worker:
//   - loops ClaimJob -> RunJob -> FinishJob, heartbeating the job throughout
//   - sleeps pollInterval when the queue is empty or on error
//   - runs each iteration in a closure that defers a recover and logs the
//     panic; the sleep after a panic happens outside that closure, so it is
//     never a busy loop
//
// Until storage is implemented, each worker logs one recovered panic per
// pollInterval. That is expected.
func (d *Dispatcher) Start(ctx context.Context) {
	logging.Get(ctx).Info("dispatch: starting workers",
		"workers", d.workers, "poll_interval", d.pollInterval,
		"lease_timeout", d.leaseTimeout, "max_job_duration", d.maxJobDuration)

	for i := range d.workers {
		workerCtx := logging.AddAttrs(ctx, "worker", i+1)

		d.wg.Go(func() { d.work(workerCtx) })
	}
}

// Wait blocks until every worker has exited, which happens after the context
// passed to Start is cancelled and in-flight jobs have been finished.
func (d *Dispatcher) Wait() {
	d.wg.Wait()
}

// work loops until ctx is done, running one iteration at a time.
func (d *Dispatcher) work(ctx context.Context) {
	defer logging.Get(ctx).Debug("dispatch: worker stopped")

	for ctx.Err() == nil {
		if d.runIteration(ctx) {
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(d.pollInterval):
		}
	}
}

// runIteration claims and runs at most one job. It reports whether a job was
// processed without error or panic; false means the caller should sleep.
//
// The job runs under jobCtx, which is cancelled by the maxJobDuration
// deadline, by ctx (shutdown), or by the heartbeat on lease loss. FinishJob
// runs on a context detached from all three, so the outcome is still
// recorded; the heartbeat keeps running until FinishJob returns.
func (d *Dispatcher) runIteration(ctx context.Context) (busy bool) {
	defer func() {
		if r := recover(); r != nil {
			logging.Get(ctx).Error("dispatch: worker panic", "panic", r, "stack", string(debug.Stack()))

			busy = false
		}
	}()

	j, err := d.store.ClaimJob(ctx)
	if errors.Is(err, storage.ErrQueueEmpty) {
		return false
	}

	if err != nil {
		logging.Get(ctx).Error("dispatch: claim job", "err", err)
		return false
	}

	// From here on, every line logged for this job says which job it is.
	ctx = logging.AddAttrs(ctx, "job", j.ID, "target", j.Target, "author", j.Author)
	log := logging.Get(ctx)
	log.Info("dispatch: claimed job", "project_path", j.ProjectPath, "ref", j.Ref,
		"source_branch", j.SourceBranch, "target_branch", j.TargetBranch, "from_fork", j.FromFork)

	start := time.Now()

	jobCtx, cancelJob := context.WithTimeout(ctx, d.maxJobDuration)
	defer cancelJob()

	stopHeartbeat := d.startHeartbeat(ctx, j.ID, cancelJob)
	defer stopHeartbeat()

	outcome, err := d.runJobSafely(jobCtx, &j)
	if err != nil {
		log.Error("dispatch: run job", "err", err, "took", time.Since(start))
		outcome = job.Outcome{Status: job.StatusFailed, Summary: err.Error()}
	}

	finishCtx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancelFinish()

	if err := d.store.FinishJob(finishCtx, j.ID, outcome); err != nil {
		// ErrLeaseLost: the job was expired and its messages handed on. Log
		// it; never retry.
		log.Error("dispatch: finish job", "err", err)
		return false
	}

	logOutcome(log, outcome, time.Since(start))

	return true
}

// maxLoggedSummary caps how much of a job's summary is logged.
const maxLoggedSummary = 2000

// logOutcome logs a finished job's outcome: as info if it is done, as a
// warning with its summary if it failed.
func logOutcome(log *slog.Logger, o job.Outcome, took time.Duration) {
	log = log.With("status", o.Status, "took", took, "cost_usd", o.CostUSD, "session_id", o.SessionID)
	if o.Status == job.StatusFailed {
		log.Warn("dispatch: job failed", "summary", logging.Shorten(o.Summary, maxLoggedSummary))
		return
	}

	log.Info("dispatch: job done")
}

// runJobSafely calls RunJob and turns a panic into an error, so the job is
// still finished as failed instead of waiting for its lease to expire.
func (d *Dispatcher) runJobSafely(ctx context.Context, j *job.Job) (outcome job.Outcome, err error) {
	defer func() {
		if r := recover(); r != nil {
			logging.Get(ctx).Error("dispatch: runner panic", "panic", r, "stack", string(debug.Stack()))
			outcome, err = job.Outcome{}, fmt.Errorf("runner panic: %v", r)
		}
	}()

	return d.runner.RunJob(ctx, j)
}

// startHeartbeat keeps job jobID's lease alive, with a heartbeat every
// leaseTimeout/4, until the returned stop function is called.
//
// It gives up, calls cancelJob, and stops when either:
//   - the store says the lease is lost (storage.ErrLeaseLost), or
//   - no heartbeat has worked for 3/4 of leaseTimeout, for example while the
//     database is down. With a heartbeat every 1/4, that means two failures
//     in a row.
//
// Heartbeats ignore ctx being cancelled, so the lease stays held until
// FinishJob has run.
func (d *Dispatcher) startHeartbeat(ctx context.Context, jobID int64, cancelJob context.CancelFunc) (stop func()) {
	hbCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	log := logging.Get(ctx)

	var wg sync.WaitGroup
	wg.Go(func() {
		// A panic here must not crash the worker. Stop the job instead,
		// since nothing keeps its lease alive anymore.
		defer func() {
			if r := recover(); r != nil {
				log.Error("dispatch: heartbeat panic", "panic", r, "stack", string(debug.Stack()))
				cancelJob()
			}
		}()

		d.sendHeartbeats(hbCtx, jobID, cancelJob)
	})

	return func() {
		cancel()
		wg.Wait()
	}
}

// sendHeartbeats is startHeartbeat's loop. It returns when hbCtx is
// cancelled (stop was called) or after it gives up and calls cancelJob.
func (d *Dispatcher) sendHeartbeats(hbCtx context.Context, jobID int64, cancelJob context.CancelFunc) {
	log := logging.Get(hbCtx)

	ticker := time.NewTicker(d.leaseTimeout / 4)
	defer ticker.Stop()

	// The lease expires leaseTimeout after the store's last recorded
	// heartbeat, which is no later than the start of the last successful
	// call. Give up at 3/4 of it, so this worker stops the job before the
	// server can expire the lease and start a second job on the target.
	limit := d.leaseTimeout * 3 / 4
	lastOK := time.Now()

	for {
		// Wait for the next tick, or for stop.
		select {
		case <-hbCtx.Done():
			return
		case <-ticker.C:
		}

		// Give the call only the time left before the limit, so a hung
		// store cannot keep the job alive past it.
		remaining := limit - time.Since(lastOK)
		if remaining <= 0 {
			log.Error("dispatch: no heartbeat within lease timeout; stopping the job", "last_ok", lastOK)
			cancelJob()

			return
		}

		callStart := time.Now()
		callCtx, cancelCall := context.WithTimeout(hbCtx, remaining)
		err := d.store.Heartbeat(callCtx, jobID)

		cancelCall()

		switch {
		case err == nil:
			lastOK = callStart
			log.Debug("dispatch: heartbeat", "took", time.Since(callStart))

		case errors.Is(err, storage.ErrLeaseLost):
			log.Error("dispatch: lease lost; stopping the job")
			cancelJob()

			return

		case hbCtx.Err() != nil:
			return // stop was called during the heartbeat

		default:
			// Some other error, like the database being down. Keep
			// trying until the limit.
			log.Warn("dispatch: heartbeat failed; will retry", "err", err, "last_ok", lastOK)

			if time.Since(lastOK) >= limit {
				log.Error("dispatch: no heartbeat within lease timeout; stopping the job", "last_ok", lastOK)
				cancelJob()

				return
			}
		}
	}
}
