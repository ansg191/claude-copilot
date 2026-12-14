package dispatch

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/storage"
)

const (
	testPoll  = 10 * time.Millisecond
	testLease = 40 * time.Millisecond // heartbeat every 10ms
	testMax   = time.Second
	// testLimit is when a heartbeat outage cancels the job: 3/4 of testLease.
	testLimit = 30 * time.Millisecond
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

type finishCall struct {
	id          int64
	outcome     job.Outcome
	ctxErr      error // finish ctx error at call time
	hasDeadline bool
	deadline    time.Time
}

// fakeStore is a storage.Store whose behavior tests override via the *Fn
// fields. Unset hooks use the defaults: ClaimJob pops queue, Heartbeat and
// FinishJob succeed.
type fakeStore struct {
	mu          sync.Mutex
	queue       []job.Job
	claimTimes  []time.Time
	heartbeats  int
	claimFn     func(ctx context.Context) (job.Job, error)
	heartbeatFn func(ctx context.Context, id int64, n int) error // n is the 1-based call count
	finishFn    func(ctx context.Context, id int64, o job.Outcome) error
	finishedCh  chan finishCall
}

func newFakeStore(jobs ...job.Job) *fakeStore {
	return &fakeStore{queue: jobs, finishedCh: make(chan finishCall, 64)}
}

func (s *fakeStore) SubmitMessage(context.Context, *job.Job, *job.Message, string) (storage.SubmitResult, error) {
	return storage.SubmitResult{}, errors.New("unexpected SubmitMessage")
}

func (s *fakeStore) ClaimJob(ctx context.Context) (job.Job, error) {
	s.mu.Lock()
	s.claimTimes = append(s.claimTimes, time.Now())
	fn := s.claimFn

	var j job.Job

	err := storage.ErrQueueEmpty
	if fn == nil && len(s.queue) > 0 {
		j, s.queue, err = s.queue[0], s.queue[1:], nil
	}
	s.mu.Unlock()

	if fn != nil {
		return fn(ctx)
	}

	return j, err
}

func (s *fakeStore) Heartbeat(ctx context.Context, id int64) error {
	s.mu.Lock()
	s.heartbeats++
	n := s.heartbeats
	fn := s.heartbeatFn
	s.mu.Unlock()

	if fn != nil {
		return fn(ctx, id, n)
	}

	return nil
}

func (s *fakeStore) NextMessages(context.Context, int64) ([]job.Message, error) {
	return nil, errors.New("unexpected NextMessages")
}

func (s *fakeStore) FinishJob(ctx context.Context, id int64, o job.Outcome) error {
	dl, has := ctx.Deadline()
	s.finishedCh <- finishCall{id: id, outcome: o, ctxErr: ctx.Err(), hasDeadline: has, deadline: dl}

	if s.finishFn != nil {
		return s.finishFn(ctx, id, o)
	}

	return nil
}

func (s *fakeStore) CountPipelineFixJobs(context.Context, job.Target) (int64, error) {
	return 0, errors.New("unexpected CountPipelineFixJobs")
}

func (s *fakeStore) heartbeatCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.heartbeats
}

func (s *fakeStore) claimCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.claimTimes)
}

type runnerFunc func(ctx context.Context, j *job.Job) (job.Outcome, error)

func (f runnerFunc) RunJob(ctx context.Context, j *job.Job) (job.Outcome, error) { return f(ctx, j) }

func newTestDispatcher(s storage.Store, r jobRunner, workers int) *Dispatcher {
	return &Dispatcher{
		store:          s,
		runner:         r,
		workers:        workers,
		pollInterval:   testPoll,
		leaseTimeout:   testLease,
		maxJobDuration: testMax,
	}
}

// blockUntilDone is a runner that waits for the job context and reports its
// error, like a real runner whose session was torn down.
func blockUntilDone(ctx context.Context, _ *job.Job) (job.Outcome, error) {
	<-ctx.Done()
	return job.Outcome{}, ctx.Err()
}

func TestRunsJobAndRecordsOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 7, ProjectPath: "g/p"})
		want := job.Outcome{Status: job.StatusDone, Summary: "ok", SessionID: "sess", CostUSD: 1.5}

		var gotJob job.Job

		d := newTestDispatcher(s, runnerFunc(func(_ context.Context, j *job.Job) (job.Outcome, error) {
			gotJob = *j
			return want, nil
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		fc := <-s.finishedCh
		if fc.id != 7 || fc.outcome != want {
			t.Errorf("FinishJob(%d, %+v), want (7, %+v)", fc.id, fc.outcome, want)
		}

		if gotJob.ID != 7 || gotJob.ProjectPath != "g/p" {
			t.Errorf("RunJob got job %+v", gotJob)
		}

		cancel()
	})
}

func TestRunJobErrorFailsJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 3})
		d := newTestDispatcher(s, runnerFunc(func(context.Context, *job.Job) (job.Outcome, error) {
			// A partial outcome must be discarded in favor of the failure.
			return job.Outcome{Status: job.StatusDone, Summary: "partial"}, errors.New("boom")
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		fc := <-s.finishedCh

		want := job.Outcome{Status: job.StatusFailed, Summary: "boom"}
		if fc.id != 3 || fc.outcome != want {
			t.Errorf("FinishJob(%d, %+v), want (3, %+v)", fc.id, fc.outcome, want)
		}

		cancel()
	})
}

func TestRunnerPanicFailsJobAndWorkerContinues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1}, job.Job{ID: 2})
		d := newTestDispatcher(s, runnerFunc(func(_ context.Context, j *job.Job) (job.Outcome, error) {
			if j.ID == 1 {
				panic("kaboom")
			}

			return job.Outcome{Status: job.StatusDone}, nil
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		fc := <-s.finishedCh

		want := job.Outcome{Status: job.StatusFailed, Summary: "runner panic: kaboom"}
		if fc.id != 1 || fc.outcome != want || fc.ctxErr != nil {
			t.Errorf("FinishJob(%d, %+v, ctxErr %v), want (1, %+v, nil)", fc.id, fc.outcome, fc.ctxErr, want)
		}

		fc = <-s.finishedCh
		if fc.id != 2 || fc.outcome.Status != job.StatusDone {
			t.Errorf("FinishJob(%d, %+v), want job 2 done", fc.id, fc.outcome)
		}

		cancel()
		synctest.Wait()

		if got := s.heartbeatCount(); got != 0 {
			t.Errorf("heartbeats = %d, want 0 (jobs finished instantly)", got)
		}
	})
}

func TestStorePanicIsRecoveredAndWorkerSleeps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore()
		s.claimFn = func(context.Context) (job.Job, error) { panic("claim kaboom") }
		d := newTestDispatcher(s, runnerFunc(blockUntilDone), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		time.Sleep(10*testPoll + testPoll/2)

		if got := s.claimCount(); got != 11 {
			t.Errorf("claims in 10.5 polls = %d, want 11", got)
		}

		cancel()
	})
}

func TestPollsWithoutBusyLoop(t *testing.T) {
	cases := map[string]func(*fakeStore){
		"empty queue": func(*fakeStore) {},
		"claim error": func(s *fakeStore) {
			s.claimFn = func(context.Context) (job.Job, error) {
				return job.Job{}, errors.New("db down")
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newFakeStore()
				setup(s)
				d := newTestDispatcher(s, runnerFunc(func(context.Context, *job.Job) (job.Outcome, error) {
					t.Error("RunJob called with no job")
					return job.Outcome{}, nil
				}), 1)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				d.Start(ctx)

				// Claims at t=0,10,...,100ms.
				time.Sleep(10*testPoll + testPoll/2)

				if got := s.claimCount(); got != 11 {
					t.Errorf("claims in 10.5 polls = %d, want 11", got)
				}

				cancel()
			})
		})
	}
}

func TestFinishErrorSleepsBeforeNextClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1}, job.Job{ID: 2})
		s.finishFn = func(context.Context, int64, job.Outcome) error { return storage.ErrLeaseLost }
		d := newTestDispatcher(s, runnerFunc(func(context.Context, *job.Job) (job.Outcome, error) {
			return job.Outcome{Status: job.StatusDone}, nil
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		// Job 1: FinishJob fails and is never retried; then job 2.
		for _, id := range []int64{1, 2} {
			if fc := <-s.finishedCh; fc.id != id {
				t.Fatalf("FinishJob id = %d, want %d", fc.id, id)
			}
		}

		s.mu.Lock()
		times := append([]time.Time(nil), s.claimTimes...)
		s.mu.Unlock()

		if len(times) < 2 {
			t.Fatalf("claims = %d, want >= 2", len(times))
		}

		if gap := times[1].Sub(times[0]); gap != testPoll {
			t.Errorf("gap after finish error = %v, want %v", gap, testPoll)
		}

		select {
		case fc := <-s.finishedCh:
			t.Errorf("unexpected extra FinishJob %+v", fc)
		default:
		}

		cancel()
	})
}

func TestHeartbeatInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		release := make(chan struct{})
		d := newTestDispatcher(s, runnerFunc(func(context.Context, *job.Job) (job.Outcome, error) {
			<-release
			return job.Outcome{Status: job.StatusDone}, nil
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		// Heartbeats at 10, 20, 30, 40ms.
		time.Sleep(45 * time.Millisecond)

		if got := s.heartbeatCount(); got != 4 {
			t.Errorf("heartbeats at 45ms = %d, want 4", got)
		}

		close(release)
		<-s.finishedCh
		cancel()
		synctest.Wait()

		// The heartbeat stopped with the job.
		if got := s.heartbeatCount(); got != 4 {
			t.Errorf("heartbeats after finish = %d, want 4", got)
		}
	})
}

func TestLeaseLostCancelsJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		s.heartbeatFn = func(_ context.Context, _ int64, n int) error {
			if n == 2 {
				return storage.ErrLeaseLost
			}

			return nil
		}
		start := time.Now()

		var cancelledAt time.Duration

		d := newTestDispatcher(s, runnerFunc(func(ctx context.Context, j *job.Job) (job.Outcome, error) {
			out, err := blockUntilDone(ctx, j)
			cancelledAt = time.Since(start)

			return out, err
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		fc := <-s.finishedCh

		if cancelledAt != 20*time.Millisecond {
			t.Errorf("job cancelled at %v, want 20ms (second heartbeat)", cancelledAt)
		}

		if fc.outcome.Status != job.StatusFailed {
			t.Errorf("outcome = %+v, want failed", fc.outcome)
		}

		cancel()
		synctest.Wait()

		if got := s.heartbeatCount(); got != 2 {
			t.Errorf("heartbeats = %d, want 2 (stopped after lease lost)", got)
		}
	})
}

func TestHeartbeatErrorsForLeaseTimeoutCancelJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		s.heartbeatFn = func(context.Context, int64, int) error { return errors.New("db down") }
		start := time.Now()

		var cancelledAt time.Duration

		d := newTestDispatcher(s, runnerFunc(func(ctx context.Context, j *job.Job) (job.Outcome, error) {
			out, err := blockUntilDone(ctx, j)
			cancelledAt = time.Since(start)

			return out, err
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		fc := <-s.finishedCh
		if fc.outcome.Status != job.StatusFailed {
			t.Errorf("outcome = %+v, want failed", fc.outcome)
		}

		if cancelledAt != testLimit {
			t.Errorf("job cancelled at %v, want %v", cancelledAt, testLimit)
		}

		cancel()
		synctest.Wait()

		if got := s.heartbeatCount(); got != 2 {
			t.Errorf("heartbeats = %d, want 2 (none after cancel)", got)
		}
	})
}

func TestIntermittentHeartbeatErrorsDoNotCancelJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		// Alternating failure and success: never reaches the 30ms limit.
		s.heartbeatFn = func(_ context.Context, _ int64, n int) error {
			if n%2 != 0 {
				return errors.New("flaky")
			}

			return nil
		}
		release := make(chan struct{})
		ctxCh := make(chan context.Context, 1)
		d := newTestDispatcher(s, runnerFunc(func(ctx context.Context, _ *job.Job) (job.Outcome, error) {
			ctxCh <- ctx

			<-release

			return job.Outcome{Status: job.StatusDone}, nil
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		jobCtx := <-ctxCh

		time.Sleep(205 * time.Millisecond)

		if err := jobCtx.Err(); err != nil {
			t.Errorf("job ctx cancelled: %v", err)
		}

		if got := s.heartbeatCount(); got != 20 {
			t.Errorf("heartbeats = %d, want 20", got)
		}

		close(release)

		fc := <-s.finishedCh
		if fc.outcome.Status != job.StatusDone {
			t.Errorf("outcome = %+v, want done", fc.outcome)
		}

		cancel()
	})
}

func TestHeartbeatContinuesUntilFinishJobReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		gate := make(chan struct{})
		s.finishFn = func(context.Context, int64, job.Outcome) error {
			<-gate
			return nil
		}
		d := newTestDispatcher(s, runnerFunc(func(context.Context, *job.Job) (job.Outcome, error) {
			return job.Outcome{Status: job.StatusDone}, nil
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		<-s.finishedCh // FinishJob entered and is blocked
		time.Sleep(25 * time.Millisecond)

		if got := s.heartbeatCount(); got != 2 {
			t.Errorf("heartbeats during FinishJob = %d, want 2", got)
		}

		close(gate)
		cancel()
		synctest.Wait()

		if got := s.heartbeatCount(); got != 2 {
			t.Errorf("heartbeats after FinishJob = %d, want 2", got)
		}
	})
}

func TestShutdownStillFinishesJobWithLiveContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		gate := make(chan struct{})

		var finishCtxErrAfter error

		s.finishFn = func(ctx context.Context, _ int64, _ job.Outcome) error {
			<-gate

			finishCtxErrAfter = ctx.Err()

			return nil
		}

		var (
			hbMu      sync.Mutex
			hbCtxErrs []error
		)

		s.heartbeatFn = func(ctx context.Context, _ int64, _ int) error {
			hbMu.Lock()

			hbCtxErrs = append(hbCtxErrs, ctx.Err())
			hbMu.Unlock()

			return nil
		}
		started := make(chan struct{})
		d := newTestDispatcher(s, runnerFunc(func(ctx context.Context, j *job.Job) (job.Outcome, error) {
			close(started)
			return blockUntilDone(ctx, j)
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		<-started
		cancel() // shutdown while the job runs

		fc := <-s.finishedCh
		if fc.ctxErr != nil {
			t.Errorf("FinishJob ctx already done: %v", fc.ctxErr)
		}

		if !fc.hasDeadline {
			t.Error("FinishJob ctx has no deadline")
		}

		if fc.outcome.Status != job.StatusFailed || fc.outcome.Summary != context.Canceled.Error() {
			t.Errorf("outcome = %+v, want failed/context canceled", fc.outcome)
		}

		// Parent is cancelled but heartbeats continue during FinishJob.
		time.Sleep(25 * time.Millisecond)
		close(gate)
		synctest.Wait()

		if finishCtxErrAfter != nil {
			t.Errorf("FinishJob ctx done while finishing: %v", finishCtxErrAfter)
		}

		hbMu.Lock()
		defer hbMu.Unlock()

		checkLiveHeartbeats(t, hbCtxErrs)
	})
}

// checkLiveHeartbeats checks that at least two heartbeats ran, each with a
// live ctx. ctxErrs holds each heartbeat's ctx.Err().
func checkLiveHeartbeats(t *testing.T, ctxErrs []error) {
	t.Helper()

	if len(ctxErrs) < 2 {
		t.Fatalf("heartbeats during shutdown = %d, want >= 2", len(ctxErrs))
	}

	for _, err := range ctxErrs {
		if err != nil {
			t.Errorf("heartbeat ctx done: %v", err)
		}
	}
}

func TestMaxJobDurationCancelsJobButFinishRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		start := time.Now()

		var (
			ctxErr error
			doneAt time.Duration
		)

		d := newTestDispatcher(s, runnerFunc(func(ctx context.Context, j *job.Job) (job.Outcome, error) {
			out, err := blockUntilDone(ctx, j)
			ctxErr, doneAt = ctx.Err(), time.Since(start)

			return out, err
		}), 1)
		d.maxJobDuration = 50 * time.Millisecond
		d.leaseTimeout = time.Hour // keep heartbeat out of the way

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		fc := <-s.finishedCh

		if !errors.Is(ctxErr, context.DeadlineExceeded) || doneAt != 50*time.Millisecond {
			t.Errorf("job ctx err %v at %v, want deadline exceeded at 50ms", ctxErr, doneAt)
		}

		if fc.outcome.Status != job.StatusFailed || fc.outcome.Summary != context.DeadlineExceeded.Error() {
			t.Errorf("outcome = %+v, want failed/deadline exceeded", fc.outcome)
		}

		if fc.ctxErr != nil {
			t.Errorf("FinishJob ctx already done: %v", fc.ctxErr)
		}

		if want := time.Now().Add(finishTimeout); fc.deadline != want {
			t.Errorf("FinishJob deadline = %v, want %v", fc.deadline, want)
		}

		cancel()
	})
}

func TestStartRunsWorkersConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const n = 4

		jobs := make([]job.Job, n)
		for i := range jobs {
			jobs[i] = job.Job{ID: int64(i + 1)}
		}

		s := newFakeStore(jobs...)
		started := make(chan int64, n)
		release := make(chan struct{})
		d := newTestDispatcher(s, runnerFunc(func(_ context.Context, j *job.Job) (job.Outcome, error) {
			started <- j.ID

			<-release

			return job.Outcome{Status: job.StatusDone}, nil
		}), n)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		// All n jobs must be running at once before any is released.
		seen := map[int64]bool{}
		for range n {
			seen[<-started] = true
		}

		if len(seen) != n {
			t.Errorf("started jobs = %v, want %d distinct", seen, n)
		}

		close(release)

		for range n {
			<-s.finishedCh
		}

		cancel()
	})
}

func TestWorkersExitAfterContextCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore()
		d := newTestDispatcher(s, runnerFunc(blockUntilDone), 3)

		ctx, cancel := context.WithCancel(t.Context())
		d.Start(ctx)
		time.Sleep(25 * time.Millisecond) // workers idle in their poll sleep
		cancel()
		// Wait returns once every worker is durably blocked or gone; the claim
		// count below shows none is still polling.
		synctest.Wait()

		before := s.claimCount()

		time.Sleep(time.Second)

		if got := s.claimCount(); got != before {
			t.Errorf("claims after cancel went %d -> %d", before, got)
		}
	})
}

func TestHungHeartbeatCancelsJobAtLeaseTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		s.heartbeatFn = func(ctx context.Context, _ int64, _ int) error {
			<-ctx.Done() // store hangs until the call's deadline
			return ctx.Err()
		}
		start := time.Now()

		var cancelledAt time.Duration

		d := newTestDispatcher(s, runnerFunc(func(ctx context.Context, j *job.Job) (job.Outcome, error) {
			out, err := blockUntilDone(ctx, j)
			cancelledAt = time.Since(start)

			return out, err
		}), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		<-s.finishedCh

		if cancelledAt != testLimit {
			t.Errorf("job cancelled at %v, want %v", cancelledAt, testLimit)
		}

		cancel()
	})
}

func TestHeartbeatPanicCancelsJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		s.heartbeatFn = func(context.Context, int64, int) error { panic("hb kaboom") }
		d := newTestDispatcher(s, runnerFunc(blockUntilDone), 1)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		d.Start(ctx)

		fc := <-s.finishedCh
		if fc.outcome.Status != job.StatusFailed {
			t.Errorf("outcome = %+v, want failed", fc.outcome)
		}

		cancel()
	})
}

func TestNewDispatcherClampsNonPositiveSettings(t *testing.T) {
	d := NewDispatcher(newFakeStore(), nil, 0, 0, 0, time.Hour)
	if d.workers != defaultWorkers || d.pollInterval != defaultPollInterval || d.leaseTimeout != minLeaseTimeout {
		t.Errorf("got workers=%d poll=%v lease=%v", d.workers, d.pollInterval, d.leaseTimeout)
	}

	if d.maxJobDuration != time.Hour {
		t.Errorf("maxJobDuration = %v, want unchanged", d.maxJobDuration)
	}
}

func TestWaitBlocksUntilWorkersExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeStore(job.Job{ID: 1})
		release := make(chan struct{})
		d := newTestDispatcher(s, runnerFunc(func(context.Context, *job.Job) (job.Outcome, error) {
			<-release
			return job.Outcome{Status: job.StatusDone}, nil
		}), 2)

		ctx, cancel := context.WithCancel(t.Context())
		d.Start(ctx)
		synctest.Wait()
		cancel()

		waited := make(chan struct{})

		go func() {
			d.Wait()
			close(waited)
		}()

		synctest.Wait()

		select {
		case <-waited:
			t.Fatal("Wait returned while a job was still running")
		default:
		}

		close(release)
		<-waited

		if len(s.finishedCh) != 1 {
			t.Errorf("finished jobs = %d, want 1 (recorded before Wait returned)", len(s.finishedCh))
		}
	})
}
