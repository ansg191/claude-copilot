package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/storage"
)

// These are integration tests against a real Postgres. TestMain starts one
// Postgres container (it needs Docker), and each test gets its own freshly
// created and migrated database inside it.

// adminURL connects to the test container's default database. TestMain sets it.
var adminURL string

func TestMain(m *testing.M) {
	ctx := context.Background()

	ctr, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.BasicWaitStrategies())
	if err != nil {
		slog.Error("start postgres container", "err", err)
		os.Exit(1)
	}

	adminURL, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		slog.Error("get postgres connection string", "err", err)
		os.Exit(1)
	}

	code := m.Run()

	if err := testcontainers.TerminateContainer(ctr); err != nil {
		slog.Error("stop postgres container", "err", err)
	}

	os.Exit(code)
}

// openTestStore creates an empty database, opens a migrated Store on it, and
// drops the database when the test ends.
func openTestStore(t *testing.T) *Store {
	t.Helper()
	ctx := t.Context()

	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}

	t.Cleanup(func() { _ = admin.Close(context.WithoutCancel(t.Context())) })

	buf := make([]byte, 8)
	_, _ = rand.Read(buf)

	name := "test_" + hex.EncodeToString(buf)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}

	t.Cleanup(func() {
		_, _ = admin.Exec(context.WithoutCancel(t.Context()), "DROP DATABASE "+name+" WITH (FORCE)")
	})

	u, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("parse admin URL: %v", err)
	}

	u.Path = "/" + name

	s, err := Open(ctx, u.String(), time.Minute)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	t.Cleanup(func() { _ = s.Close() })

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	return s
}

func makeJob(iid int64) *job.Job {
	return &job.Job{
		Target:       job.Target{ProjectID: 7, Kind: job.TargetMergeRequest, IID: iid},
		ProjectPath:  "group/project",
		CloneURL:     "https://gitlab.example.com/group/project.git",
		Ref:          fmt.Sprintf("refs/merge-requests/%d/head", iid),
		SourceBranch: "feature",
		TargetBranch: "main",
		FromFork:     iid%2 == 0, // so both values round-trip
	}
}

func makeMention(body string) *job.Message {
	return &job.Message{
		Reason:       job.ReasonMention,
		Author:       "alice",
		Body:         body,
		NoteID:       42,
		DiscussionID: "d1",
	}
}

func submitMessage(t *testing.T, s *Store, iid int64, body, deliveryID string) storage.SubmitResult {
	t.Helper()

	res, err := s.SubmitMessage(t.Context(), makeJob(iid), makeMention(body), deliveryID)
	if err != nil {
		t.Fatalf("SubmitMessage(%d, %q): %v", iid, body, err)
	}

	return res
}

// submitAs submits a mention on target iid by author.
func submitAs(t *testing.T, s *Store, iid int64, author string) storage.SubmitResult {
	t.Helper()

	m := makeMention("hi from " + author)
	m.Author = author

	res, err := s.SubmitMessage(t.Context(), makeJob(iid), m, "")
	if err != nil {
		t.Fatalf("SubmitMessage(%d) by %s: %v", iid, author, err)
	}

	return res
}

func claimJob(t *testing.T, s *Store) job.Job {
	t.Helper()

	j, err := s.ClaimJob(t.Context())
	if err != nil {
		t.Fatalf("ClaimJob = %v; want a job", err)
	}

	return j
}

func takeMessages(t *testing.T, s *Store, jobID int64) ([]string, bool) {
	t.Helper()

	msgs, err := s.NextMessages(t.Context(), jobID)
	if errors.Is(err, storage.ErrJobClosed) {
		return nil, true
	}

	if err != nil {
		t.Fatalf("NextMessages(%d): %v", jobID, err)
	}

	bodies := make([]string, len(msgs))
	for i, m := range msgs {
		bodies[i] = m.Body
	}

	return bodies, false
}

// backdateHeartbeat makes a running job's lease stale.
func backdateHeartbeat(t *testing.T, s *Store, jobID int64) {
	t.Helper()

	_, err := s.pool.Exec(t.Context(),
		"UPDATE jobs SET heartbeat_at = now() - interval '1 hour' WHERE id = $1", jobID)
	if err != nil {
		t.Fatalf("backdate heartbeat: %v", err)
	}
}

func queryInt(t *testing.T, s *Store, sql string, args ...any) int64 {
	t.Helper()

	var n int64
	if err := s.pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}

	return n
}

func queryJobStatus(t *testing.T, s *Store, jobID int64) string {
	t.Helper()

	var st string
	if err := s.pool.QueryRow(t.Context(), "SELECT status FROM jobs WHERE id = $1", jobID).Scan(&st); err != nil {
		t.Fatalf("job status: %v", err)
	}

	return st
}

func TestMigrateIdempotent(t *testing.T) {
	s := openTestStore(t)
	for range 2 {
		if err := s.Migrate(t.Context()); err != nil {
			t.Fatalf("Migrate again: %v", err)
		}
	}
}

func TestSubmitMessage(t *testing.T) {
	s := openTestStore(t)

	first := submitMessage(t, s, 1, "first", "d-1")
	if !first.CreatedJob || first.Duplicate || first.JobID == 0 {
		t.Fatalf("first submit = %+v; want a created job", first)
	}

	appended := submitMessage(t, s, 1, "second", "d-2")
	if appended.CreatedJob || appended.Duplicate || appended.JobID != first.JobID {
		t.Fatalf("append = %+v; want appended to job %d", appended, first.JobID)
	}

	dup := submitMessage(t, s, 1, "retry of first", "d-1")
	if !dup.Duplicate {
		t.Fatalf("duplicate deliveryID = %+v; want Duplicate", dup)
	}
	// A duplicate never creates a job, even for another target.
	dup = submitMessage(t, s, 99, "retry elsewhere", "d-2")
	if !dup.Duplicate {
		t.Fatalf("duplicate deliveryID on another target = %+v; want Duplicate", dup)
	}

	for range 2 {
		r := submitMessage(t, s, 1, "no dedup", "")
		if r.Duplicate || r.JobID != first.JobID {
			t.Fatalf("empty deliveryID = %+v; want appended", r)
		}
	}

	other := submitMessage(t, s, 2, "other target", "d-3")
	if !other.CreatedJob || other.JobID == first.JobID {
		t.Fatalf("other target = %+v; want a new job", other)
	}

	if n := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE job_id = $1", first.JobID); n != 4 {
		t.Errorf("messages on job %d = %d; want 4", first.JobID, n)
	}

	if n := queryInt(t, s, "SELECT count(*) FROM jobs"); n != 2 {
		t.Errorf("jobs = %d; want 2", n)
	}

	if n := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE delivery_id IS NULL"); n != 2 {
		t.Errorf("messages with NULL delivery_id = %d; want 2", n)
	}
}

func TestSubmitMessageConcurrent(t *testing.T) {
	s := openTestStore(t)

	const n = 20

	results := make([]storage.SubmitResult, n)
	errs := make([]error, n)

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			results[i], errs[i] = s.SubmitMessage(t.Context(), makeJob(1),
				makeMention(fmt.Sprint(i)), fmt.Sprintf("d-%d", i))
		})
	}

	wg.Wait()

	created := 0

	for i, r := range results {
		if errs[i] != nil {
			t.Fatalf("SubmitMessage %d: %v", i, errs[i])
		}

		if r.Duplicate || r.JobID != results[0].JobID {
			t.Errorf("result %d = %+v; want job %d", i, r, results[0].JobID)
		}

		if r.CreatedJob {
			created++
		}
	}

	if created != 1 {
		t.Errorf("CreatedJob count = %d; want 1", created)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs"); got != 1 {
		t.Errorf("jobs = %d; want 1", got)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages"); got != n {
		t.Errorf("messages = %d; want %d", got, n)
	}
}

// The same deliveryID submitted concurrently is stored once.
func TestSubmitMessageConcurrentSameDelivery(t *testing.T) {
	s := openTestStore(t)

	const n = 20

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		fresh int
	)

	for range n {
		wg.Go(func() {
			r, err := s.SubmitMessage(t.Context(), makeJob(2), makeMention("x"), "same")
			if err != nil {
				t.Errorf("SubmitMessage: %v", err)
				return
			}

			if !r.Duplicate {
				mu.Lock()
				fresh++
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	if fresh != 1 {
		t.Errorf("non-duplicate results for one deliveryID = %d; want 1", fresh)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE delivery_id = 'same'"); got != 1 {
		t.Errorf("messages with deliveryID same = %d; want 1", got)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs WHERE target_iid = 2"); got != 1 {
		t.Errorf("jobs for target 2 = %d; want 1", got)
	}
}

func TestClaimJob(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	if _, err := s.ClaimJob(ctx); !errors.Is(err, storage.ErrQueueEmpty) {
		t.Fatalf("ClaimJob on empty queue = %v; want ErrQueueEmpty", err)
	}

	var want []int64
	for iid := int64(1); iid <= 3; iid++ {
		want = append(want, submitMessage(t, s, iid, "go", "").JobID)
	}

	for i, id := range want {
		j := claimJob(t, s)
		if j.ID != id {
			t.Fatalf("claim %d = job %d; want %d (oldest first)", i, j.ID, id)
		}

		if exp := makeJob(int64(i + 1)); j.Target != exp.Target || j.Ref != exp.Ref ||
			j.CloneURL != exp.CloneURL || j.SourceBranch != exp.SourceBranch || j.FromFork != exp.FromFork {
			t.Errorf("claimed job = %+v; want fields of %+v", j, exp)
		}

		if st := queryJobStatus(t, s, id); st != "running" {
			t.Errorf("status = %q; want running", st)
		}
	}

	if _, err := s.ClaimJob(ctx); !errors.Is(err, storage.ErrQueueEmpty) {
		t.Fatalf("ClaimJob after draining = %v; want ErrQueueEmpty", err)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs WHERE started_at IS NULL OR heartbeat_at IS NULL"); got != 0 {
		t.Errorf("claimed jobs missing started_at/heartbeat_at: %d", got)
	}
}

func TestSubmitMessageSeparatesAuthors(t *testing.T) {
	s := openTestStore(t)

	alice := submitAs(t, s, 1, "alice")

	bob := submitAs(t, s, 1, "bob")
	if !bob.CreatedJob || bob.JobID == alice.JobID {
		t.Fatalf("bob's submit = %+v; want a new job, not alice's job %d", bob, alice.JobID)
	}

	if again := submitAs(t, s, 1, "bob"); again.CreatedJob || again.JobID != bob.JobID {
		t.Errorf("bob's second submit = %+v; want appended to job %d", again, bob.JobID)
	}

	for id, want := range map[int64]string{alice.JobID: "alice", bob.JobID: "bob"} {
		var got string
		if err := s.pool.QueryRow(t.Context(), "SELECT author FROM jobs WHERE id = $1", id).Scan(&got); err != nil {
			t.Fatalf("job author: %v", err)
		}

		if got != want {
			t.Errorf("author of job %d = %q; want %q", id, got, want)
		}
	}
}

// TestClaimJobOneRunningPerTarget checks that a queued job waits while
// another job of its target runs, and that jobs of other targets don't.
func TestClaimJobOneRunningPerTarget(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	alice := submitAs(t, s, 1, "alice")
	bob := submitAs(t, s, 1, "bob")
	carol := submitAs(t, s, 2, "carol")

	if j := claimJob(t, s); j.ID != alice.JobID || j.Author != "alice" {
		t.Fatalf("first claim = job %d by %q; want alice's job %d", j.ID, j.Author, alice.JobID)
	}

	if j := claimJob(t, s); j.ID != carol.JobID {
		t.Fatalf("second claim = job %d; want carol's job %d on the other target", j.ID, carol.JobID)
	}

	if _, err := s.ClaimJob(ctx); !errors.Is(err, storage.ErrQueueEmpty) {
		t.Fatalf("claim while alice's job runs on the target = %v; want ErrQueueEmpty", err)
	}

	// Once alice's job stops running (here: finishing), bob's job can run.
	takeMessages(t, s, alice.JobID)

	if _, closed := takeMessages(t, s, alice.JobID); !closed {
		t.Fatalf("alice's job not closed")
	}

	if j := claimJob(t, s); j.ID != bob.JobID || j.Author != "bob" {
		t.Fatalf("claim after alice's job = job %d by %q; want bob's job %d", j.ID, j.Author, bob.JobID)
	}
}

// TestClaimJobRacesClaimOnSameTarget: another worker claims alice's job,
// uncommitted, while ClaimJob claims bob's job of the same target. Our claim
// must fail on jobs_one_running_per_target, report ErrQueueEmpty, and leave
// bob's job queued.
func TestClaimJobRacesClaimOnSameTarget(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	alice := submitAs(t, s, 1, "alice")
	bob := submitAs(t, s, 1, "bob")

	tx := lockJob(t, s, alice.JobID)
	if _, err := tx.Exec(ctx, "UPDATE jobs SET status = 'running', heartbeat_at = now() WHERE id = $1", alice.JobID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := s.ClaimJob(ctx)
		done <- err
	}()

	waitForLockWaiters(t, s, 1)

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := receiveWithin(t, done); !errors.Is(err, storage.ErrQueueEmpty) {
		t.Fatalf("ClaimJob = %v; want ErrQueueEmpty", err)
	}

	if st := queryJobStatus(t, s, bob.JobID); st != "queued" {
		t.Errorf("bob's job = %q; want queued", st)
	}
}

func TestClaimJobConcurrent(t *testing.T) {
	s := openTestStore(t)

	const jobs, workers = 30, 8
	for iid := range int64(jobs) {
		submitMessage(t, s, iid, "go", "")
	}

	var (
		mu      sync.Mutex
		claimed []int64
		wg      sync.WaitGroup
	)
	for range workers {
		wg.Go(func() {
			for {
				j, err := s.ClaimJob(t.Context())
				if errors.Is(err, storage.ErrQueueEmpty) {
					return
				}

				if err != nil {
					t.Errorf("ClaimJob: %v", err)
					return
				}

				mu.Lock()

				claimed = append(claimed, j.ID)
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	slices.Sort(claimed)

	if len(claimed) != jobs || len(slices.Compact(slices.Clone(claimed))) != jobs {
		t.Fatalf("claimed %d jobs (%v); want %d distinct", len(claimed), claimed, jobs)
	}
}

func TestStaleLeaseHandsOffUndelivered(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	submitMessage(t, s, 1, "m1", "")

	old := claimJob(t, s)
	if bodies, _ := takeMessages(t, s, old.ID); !slices.Equal(bodies, []string{"m1"}) {
		t.Fatalf("first turn = %v; want [m1]", bodies)
	}

	if r := submitMessage(t, s, 1, "m2", ""); r.JobID != old.ID {
		t.Fatalf("follow-up went to job %d; want running job %d", r.JobID, old.ID)
	}

	backdateHeartbeat(t, s, old.ID)

	repl := claimJob(t, s)
	if repl.ID == old.ID || repl.Target != old.Target {
		t.Fatalf("claimed %+v; want a replacement for %+v", repl, old)
	}

	if st := queryJobStatus(t, s, old.ID); st != "failed" {
		t.Errorf("expired job status = %q; want failed", st)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs a JOIN jobs b ON a.created_at = b.created_at WHERE a.id = $1 AND b.id = $2", old.ID, repl.ID); got != 1 {
		t.Error("replacement did not keep the expired job's created_at")
	}

	if bodies, _ := takeMessages(t, s, repl.ID); !slices.Equal(bodies, []string{"m2"}) {
		t.Errorf("replacement messages = %v; want [m2] (delivered m1 is not requeued)", bodies)
	}

	if err := s.Heartbeat(ctx, old.ID); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("Heartbeat(expired) = %v; want ErrLeaseLost", err)
	}

	if _, err := s.NextMessages(ctx, old.ID); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("NextMessages(expired) = %v; want ErrLeaseLost", err)
	}

	if err := s.FinishJob(ctx, old.ID, job.Outcome{Status: job.StatusDone}); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("FinishJob(expired) = %v; want ErrLeaseLost", err)
	}
	// An expired job stays expired: a second sweep changes nothing.
	if _, err := s.ClaimJob(ctx); !errors.Is(err, storage.ErrQueueEmpty) {
		t.Errorf("ClaimJob = %v; want ErrQueueEmpty", err)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs"); got != 2 {
		t.Errorf("jobs = %d; want 2", got)
	}
}

func TestStaleLeaseNoEmptyReplacement(t *testing.T) {
	s := openTestStore(t)

	submitMessage(t, s, 1, "m1", "")
	j := claimJob(t, s)
	takeMessages(t, s, j.ID)
	backdateHeartbeat(t, s, j.ID)

	if _, err := s.ClaimJob(t.Context()); !errors.Is(err, storage.ErrQueueEmpty) {
		t.Fatalf("ClaimJob = %v; want ErrQueueEmpty", err)
	}

	if st := queryJobStatus(t, s, j.ID); st != "failed" {
		t.Errorf("status = %q; want failed", st)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs"); got != 1 {
		t.Errorf("jobs = %d; want 1 (no empty replacement)", got)
	}
}

func TestSubmitMessageExpiresStaleJob(t *testing.T) {
	s := openTestStore(t)

	// Stale job with nothing undelivered: the mention starts a fresh job.
	submitMessage(t, s, 1, "m1", "")
	a := claimJob(t, s)
	takeMessages(t, s, a.ID)
	backdateHeartbeat(t, s, a.ID)

	r := submitMessage(t, s, 1, "m2", "")
	if !r.CreatedJob || r.JobID == a.ID {
		t.Errorf("submit after stale (none undelivered) = %+v; want a new job", r)
	}

	if st := queryJobStatus(t, s, a.ID); st != "failed" {
		t.Errorf("stale job status = %q; want failed", st)
	}

	// Stale job with undelivered messages: they and the new mention share
	// the replacement.
	submitMessage(t, s, 2, "b1", "")

	b := claimJob(t, s)
	if b.Target.IID != 2 {
		b = claimJob(t, s) // skip target 1's fresh job
	}

	backdateHeartbeat(t, s, b.ID)

	r = submitMessage(t, s, 2, "b2", "")
	if r.JobID == b.ID {
		t.Fatalf("submit after stale = %+v; want the replacement job", r)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE job_id = $1 AND delivered_at IS NULL", r.JobID); got != 2 {
		t.Errorf("undelivered on replacement = %d; want 2", got)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs WHERE target_iid = 2 AND status IN ('queued', 'running')"); got != 1 {
		t.Errorf("active jobs for target 2 = %d; want 1", got)
	}
}

func TestHeartbeat(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	queued := submitMessage(t, s, 1, "m1", "")
	if err := s.Heartbeat(ctx, queued.JobID); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("Heartbeat(queued) = %v; want ErrLeaseLost", err)
	}

	j := claimJob(t, s)
	backdateHeartbeat(t, s, j.ID)

	if err := s.Heartbeat(ctx, j.ID); err != nil {
		t.Fatalf("Heartbeat(running) = %v", err)
	}
	// The refreshed lease survives a sweep.
	if _, err := s.ClaimJob(ctx); !errors.Is(err, storage.ErrQueueEmpty) {
		t.Fatalf("ClaimJob = %v; want ErrQueueEmpty", err)
	}

	if st := queryJobStatus(t, s, j.ID); st != "running" {
		t.Fatalf("status after heartbeat and sweep = %q; want running", st)
	}

	takeMessages(t, s, j.ID)

	if _, closed := takeMessages(t, s, j.ID); !closed {
		t.Fatal("NextMessages did not close")
	}

	if err := s.Heartbeat(ctx, j.ID); err != nil {
		t.Errorf("Heartbeat(finishing) = %v", err)
	}

	if err := s.FinishJob(ctx, j.ID, job.Outcome{Status: job.StatusDone}); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}

	if err := s.Heartbeat(ctx, j.ID); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("Heartbeat(done) = %v; want ErrLeaseLost", err)
	}
}

// findClaudeTokenJob returns the job FindClaudeTokenJob finds for sha256,
// or 0 if it finds none.
func findClaudeTokenJob(t *testing.T, s *Store, sha256 []byte) int64 {
	t.Helper()

	jobID, found, err := s.FindClaudeTokenJob(t.Context(), sha256)
	if err != nil {
		t.Fatalf("FindClaudeTokenJob: %v", err)
	}

	if !found {
		return 0
	}

	return jobID
}

func TestClaudeTokenLivesWithTheJob(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	sha := []byte("hash-of-token-one")

	queued := submitMessage(t, s, 1, "m1", "")
	if err := s.SetClaudeToken(ctx, queued.JobID, sha); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("SetClaudeToken(queued) = %v; want ErrLeaseLost", err)
	}

	j := claimJob(t, s)
	if err := s.SetClaudeToken(ctx, j.ID, sha); err != nil {
		t.Fatalf("SetClaudeToken(running): %v", err)
	}

	if got := findClaudeTokenJob(t, s, sha); got != j.ID {
		t.Errorf("running: found job %d; want %d", got, j.ID)
	}

	if got := findClaudeTokenJob(t, s, []byte("some other hash")); got != 0 {
		t.Errorf("other hash: found job %d; want none", got)
	}

	takeMessages(t, s, j.ID)

	if _, closed := takeMessages(t, s, j.ID); !closed {
		t.Fatal("NextMessages did not close")
	}

	if got := findClaudeTokenJob(t, s, sha); got != j.ID {
		t.Errorf("finishing: found job %d; want %d", got, j.ID)
	}

	if err := s.FinishJob(ctx, j.ID, job.Outcome{Status: job.StatusDone}); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}

	if got := findClaudeTokenJob(t, s, sha); got != 0 {
		t.Errorf("done: found job %d; want none", got)
	}
}

// TestClaudeTokenDiesWithTheLease checks that a token stops working once its
// worker stops sending heartbeats, before any sweep expires the job.
func TestClaudeTokenDiesWithTheLease(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	sha := []byte("hash-of-token-two")

	submitMessage(t, s, 1, "m1", "")

	j := claimJob(t, s)
	if err := s.SetClaudeToken(ctx, j.ID, sha); err != nil {
		t.Fatalf("SetClaudeToken: %v", err)
	}

	backdateHeartbeat(t, s, j.ID)

	if got := findClaudeTokenJob(t, s, sha); got != 0 {
		t.Errorf("stale lease: found job %d; want none", got)
	}

	if st := queryJobStatus(t, s, j.ID); st != "running" {
		t.Errorf("status = %q; want running (not yet swept)", st)
	}
}

func TestNextMessages(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	const n = 50

	var want []string

	for i := range n {
		body := fmt.Sprintf("m%02d", i)
		want = append(want, body)
		submitMessage(t, s, 1, body, "")
	}
	// Rewrite the oldest rows so heap order no longer matches id order.
	if _, err := s.pool.Exec(ctx, "UPDATE job_messages SET author = author WHERE id IN (SELECT id FROM job_messages ORDER BY id LIMIT 10)"); err != nil {
		t.Fatal(err)
	}

	j := claimJob(t, s)

	bodies, closed := takeMessages(t, s, j.ID)
	if closed || !slices.Equal(bodies, want) {
		t.Fatalf("NextMessages = %v, closed %v; want %v oldest first", bodies, closed, want)
	}

	submitMessage(t, s, 1, "follow-up", "")

	if bodies, closed := takeMessages(t, s, j.ID); closed || !slices.Equal(bodies, []string{"follow-up"}) {
		t.Fatalf("NextMessages = %v, closed %v; want [follow-up]", bodies, closed)
	}

	if bodies, closed := takeMessages(t, s, j.ID); !closed || len(bodies) != 0 {
		t.Fatalf("NextMessages = %v, closed %v; want closed", bodies, closed)
	}

	if st := queryJobStatus(t, s, j.ID); st != "finishing" {
		t.Fatalf("status = %q; want finishing", st)
	}

	if _, err := s.NextMessages(ctx, j.ID); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("NextMessages(finishing) = %v; want ErrLeaseLost", err)
	}

	// A mention while the job is finishing starts a new job.
	r := submitMessage(t, s, 1, "late", "")
	if !r.CreatedJob || r.JobID == j.ID {
		t.Fatalf("submit while finishing = %+v; want a new job", r)
	}

	if err := s.FinishJob(ctx, j.ID, job.Outcome{Status: job.StatusDone}); err != nil {
		t.Fatalf("FinishJob(finishing): %v", err)
	}

	next := claimJob(t, s)
	if bodies, _ := takeMessages(t, s, next.ID); next.ID != r.JobID || !slices.Equal(bodies, []string{"late"}) {
		t.Errorf("new job %d messages = %v; want job %d with [late]", next.ID, bodies, r.JobID)
	}
}

// TestNextMessagesKeepsFields checks that a message comes back with every
// field it was submitted with, nil fields of its DiffLine included, and that
// a message not on the diff comes back with a nil DiffLine.
func TestNextMessagesKeepsFields(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	unchanged := makeMention("@claude what does this line do?")
	unchanged.DiffLine = &job.DiffLine{OldPath: new("a.py"), OldLine: new(int64(3)), NewPath: new("b.py"), NewLine: new(int64(4))}
	added := makeMention("@claude why add this line?")
	added.DiffLine = &job.DiffLine{OldPath: new("a.py"), NewPath: new("a.py"), NewLine: new(int64(5))} // no old line
	notOnDiff := makeMention("@claude and in general?")
	failed := makePipelineFailure(900)
	failed.Pipeline.Attempt = 1 // set by SubmitMessage: the mentions came before it

	want := []job.Message{*unchanged, *added, *notOnDiff, *failed}
	for _, m := range want {
		if _, err := s.SubmitMessage(ctx, makeJob(1), &m, ""); err != nil {
			t.Fatalf("SubmitMessage(%q): %v", m.Body, err)
		}
	}

	j := claimJob(t, s)

	got, err := s.NextMessages(ctx, j.ID)
	if err != nil {
		t.Fatalf("NextMessages: %v", err)
	}

	if len(got) != len(want) {
		t.Fatalf("NextMessages = %+v; want %d messages", got, len(want))
	}

	for i := range got {
		got[i].ID = 0 // assigned by storage
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("message %d = %+v (diff line %+v); want %+v (diff line %+v)",
				i, got[i], got[i].DiffLine, want[i], want[i].DiffLine)
		}
	}
}

// makePipelineFailure returns a message about pipeline pipelineID failing,
// for alice like makeMention. The bot may make three fixes in a row.
func makePipelineFailure(pipelineID int64) *job.Message {
	return &job.Message{
		Reason:   job.ReasonPipelineFailed,
		Author:   "alice",
		Pipeline: &job.Pipeline{ID: pipelineID, MaxAttempts: 3},
	}
}

// pipelineFix is what submitting a pipeline failure gave: the store's
// result and the number it gave the fix.
type pipelineFix struct {
	res     storage.SubmitResult
	attempt int
}

// submitPipelineFailure submits a failure of pipeline pipelineID on target
// iid.
func submitPipelineFailure(t *testing.T, s *Store, iid, pipelineID int64) pipelineFix {
	t.Helper()

	m := makePipelineFailure(pipelineID)

	res, err := s.SubmitMessage(t.Context(), makeJob(iid), m, "")
	if err != nil {
		t.Fatalf("SubmitMessage(%d) of pipeline %d: %v", iid, pipelineID, err)
	}

	return pipelineFix{res: res, attempt: m.Pipeline.Attempt}
}

// checkPipelineFix fails t unless submitting a failure of pipeline
// pipelineID on target iid stores it as fix number attempt.
func checkPipelineFix(t *testing.T, s *Store, iid, pipelineID int64, attempt int) {
	t.Helper()

	got := submitPipelineFailure(t, s, iid, pipelineID)
	if got.res.Duplicate || got.res.FixLimitReached || got.attempt != attempt {
		t.Errorf("failure of pipeline %d on %d = %+v; want fix %d", pipelineID, iid, got, attempt)
	}
}

func TestSubmitMessageOnePerPipeline(t *testing.T) {
	s := openTestStore(t)

	checkPipelineFix(t, s, 1, 900, 1)

	// A pipeline can fail again after someone retries a job in it. That
	// is not a new failure to fix.
	if got := submitPipelineFailure(t, s, 1, 900); !got.res.Duplicate {
		t.Errorf("second failure of pipeline 900 = %+v; want a duplicate", got)
	}

	checkPipelineFix(t, s, 1, 901, 2)

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages"); got != 2 {
		t.Errorf("messages = %d; want 2", got)
	}
}

func TestSubmitMessagePipelineFixLimit(t *testing.T) {
	s := openTestStore(t)

	checkPipelineFix(t, s, 1, 900, 1)
	checkPipelineFix(t, s, 1, 901, 2)
	checkPipelineFix(t, s, 3, 902, 1) // another merge request

	// The fixes count across jobs, so finish the first one.
	j := claimJob(t, s)
	if err := s.FinishJob(t.Context(), j.ID, job.Outcome{Status: job.StatusDone}); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}

	checkPipelineFix(t, s, 1, 903, 3)

	if got := submitPipelineFailure(t, s, 1, 904); !got.res.FixLimitReached {
		t.Errorf("fourth failure = %+v; want the limit reached", got)
	}

	// A person addressing the bot starts the count again.
	submitAs(t, s, 1, "bob")
	checkPipelineFix(t, s, 1, 905, 1)

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE pipeline_id = 904"); got != 0 {
		t.Errorf("messages about pipeline 904 = %d; want 0", got)
	}
}

// Failures that arrive at once never get past the limit.
func TestSubmitMessagePipelineFixLimitConcurrent(t *testing.T) {
	s := openTestStore(t)

	const n = 10

	fixes := make([]pipelineFix, n)
	errs := make([]error, n)

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			m := makePipelineFailure(900 + int64(i))
			fixes[i].res, errs[i] = s.SubmitMessage(t.Context(), makeJob(1), m, "")
			fixes[i].attempt = m.Pipeline.Attempt
		})
	}

	wg.Wait()

	var attempts []int

	for i, f := range fixes {
		if errs[i] != nil {
			t.Fatalf("SubmitMessage %d: %v", i, errs[i])
		}

		if !f.res.FixLimitReached {
			attempts = append(attempts, f.attempt)
		}
	}

	slices.Sort(attempts)

	if !slices.Equal(attempts, []int{1, 2, 3}) {
		t.Errorf("stored fixes = %v; want [1 2 3]", attempts)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages"); got != 3 {
		t.Errorf("messages = %d; want 3", got)
	}
}

func TestNextMessagesLeaseLost(t *testing.T) {
	s := openTestStore(t)

	queued := submitMessage(t, s, 1, "m1", "")
	if _, err := s.NextMessages(t.Context(), queued.JobID); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("NextMessages(queued) = %v; want ErrLeaseLost", err)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE delivered_at IS NOT NULL"); got != 0 {
		t.Errorf("delivered = %d; want 0", got)
	}
}

func TestFinishJob(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	queued := submitMessage(t, s, 1, "m1", "")
	if err := s.FinishJob(ctx, queued.JobID, job.Outcome{Status: job.StatusDone}); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("FinishJob(queued) = %v; want ErrLeaseLost", err)
	}

	j := claimJob(t, s)
	submitMessage(t, s, 1, "m2", "") // never delivered

	o := job.Outcome{Status: job.StatusFailed, Summary: "clone failed", SessionID: "sess", CostUSD: 0.25}
	if err := s.FinishJob(ctx, j.ID, o); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}

	var (
		status, summary, session string
		cost                     float64
		finished                 bool
	)

	err := s.pool.QueryRow(ctx,
		"SELECT status, summary, session_id, cost_usd, finished_at IS NOT NULL FROM jobs WHERE id = $1", j.ID).
		Scan(&status, &summary, &session, &cost, &finished)
	if err != nil {
		t.Fatal(err)
	}

	if status != "failed" || summary != o.Summary || session != o.SessionID || cost != o.CostUSD || !finished {
		t.Errorf("finished row = %s %q %q %v finished=%v; want %+v", status, summary, session, cost, finished, o)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE delivered_at IS NULL"); got != 0 {
		t.Errorf("undelivered after FinishJob = %d; want 0 (consumed)", got)
	}

	if err := s.FinishJob(ctx, j.ID, o); !errors.Is(err, storage.ErrLeaseLost) {
		t.Errorf("FinishJob twice = %v; want ErrLeaseLost", err)
	}

	// Empty summary and session ID are stored as NULL.
	submitMessage(t, s, 2, "x", "")

	j2 := claimJob(t, s)
	if err := s.FinishJob(ctx, j2.ID, job.Outcome{Status: job.StatusDone}); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs WHERE id = $1 AND summary IS NULL AND session_id IS NULL", j2.ID); got != 1 {
		t.Error("empty summary/session_id not stored as NULL")
	}

	// Consumed messages are not requeued: the next mention starts clean.
	r := submitMessage(t, s, 1, "m3", "")

	next := claimJob(t, s)
	if bodies, _ := takeMessages(t, s, next.ID); !r.CreatedJob || next.ID != r.JobID || !slices.Equal(bodies, []string{"m3"}) {
		t.Errorf("next job %d messages = %v (submit %+v); want only [m3]", next.ID, bodies, r)
	}
}

func TestFinishJobInvalidStatus(t *testing.T) {
	s := openTestStore(t)
	submitMessage(t, s, 1, "m1", "")

	j := claimJob(t, s)
	for _, st := range []job.Status{"", job.StatusQueued, job.StatusRunning, job.StatusFinishing} {
		if err := s.FinishJob(t.Context(), j.ID, job.Outcome{Status: st}); err == nil {
			t.Errorf("FinishJob(status %q) = nil; want error", st)
		}
	}

	if st := queryJobStatus(t, s, j.ID); st != "running" {
		t.Errorf("status = %q; want running (unchanged)", st)
	}
}

func TestOpenRejectsNonPositiveLease(t *testing.T) {
	if _, err := Open(t.Context(), "postgres://unused", 0); err == nil {
		t.Error("Open(lease 0) = nil error; want error")
	}
}

// lockJob begins a transaction holding jobID's row lock, as SubmitMessage and
// NextMessages do, so tests can force an interleaving.
func lockJob(t *testing.T, s *Store, jobID int64) pgx.Tx {
	t.Helper()
	ctx := t.Context()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })

	if _, err := tx.Exec(ctx, "SELECT id FROM jobs WHERE id = $1 FOR UPDATE", jobID); err != nil {
		t.Fatal(err)
	}

	return tx
}

// waitForLockWaiters blocks until n backends in the test database are waiting
// on a lock.
func waitForLockWaiters(t *testing.T, s *Store, n int64) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got := queryInt(t, s, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'")
		if got >= n {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %d lock waiters", n)
}

// Interleaving (d): NextMessages closes the job while SubmitMessage waits on
// its lock. The mention must start a new job, not attach to the finishing one.
func TestSubmitMessageRacesClose(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	submitMessage(t, s, 1, "m1", "")
	j := claimJob(t, s)
	takeMessages(t, s, j.ID)

	tx := lockJob(t, s, j.ID)

	type result struct {
		r   storage.SubmitResult
		err error
	}

	done := make(chan result, 1)

	go func() {
		r, err := s.SubmitMessage(ctx, makeJob(1), makeMention("m2"), "")
		done <- result{r, err}
	}()

	waitForLockWaiters(t, s, 1)

	if _, err := tx.Exec(ctx, "UPDATE jobs SET status = 'finishing' WHERE id = $1", j.ID); err != nil {
		t.Fatal(err)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	res := receiveWithin(t, done)
	if res.err != nil || !res.r.CreatedJob || res.r.JobID == j.ID {
		t.Fatalf("SubmitMessage = %+v, %v; want a new job", res.r, res.err)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE job_id = $1 AND delivered_at IS NULL", j.ID); got != 0 {
		t.Errorf("undelivered on finishing job = %d; want 0", got)
	}
}

// Interleaving (c): a submit holds the lock with its message pending while
// NextMessages waits. NextMessages must then deliver that message.
func TestNextMessagesWaitsForSubmit(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	submitMessage(t, s, 1, "m1", "")
	j := claimJob(t, s)
	takeMessages(t, s, j.ID)

	tx := lockJob(t, s, j.ID)
	if _, err := tx.Exec(ctx, "INSERT INTO job_messages (job_id, reason, author, body) VALUES ($1, 'mention', 'bob', 'm2')", j.ID); err != nil {
		t.Fatal(err)
	}

	type result struct {
		msgs []job.Message
		err  error
	}

	done := make(chan result, 1)

	go func() {
		msgs, err := s.NextMessages(ctx, j.ID)
		done <- result{msgs, err}
	}()

	waitForLockWaiters(t, s, 1)

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	res := receiveWithin(t, done)
	if res.err != nil || len(res.msgs) != 1 || res.msgs[0].Body != "m2" {
		t.Fatalf("NextMessages = %+v, %v; want [m2]", res.msgs, res.err)
	}
}

// receiveWithin returns the next value from ch, failing the test if none
// arrives within 10s (a store call hung after its lock was released).
func receiveWithin[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for store call")
		panic("unreachable")
	}
}

// SubmitMessage and a ClaimJob sweep race to expire the same stale job. Each
// order must leave one active job holding every undelivered message. Postgres
// queues lock waiters in arrival order, so starting the callers one at a time
// forces who expires the job.
func TestSubmitMessageRacesSweep(t *testing.T) {
	ctx := t.Context()
	submit := func(s *Store) error {
		_, err := s.SubmitMessage(ctx, makeJob(1), makeMention("m2"), "")
		return err
	}
	sweep := func(s *Store) error {
		_, err := s.ClaimJob(ctx)
		if errors.Is(err, storage.ErrQueueEmpty) {
			return nil // the sweep ran; there was just nothing to claim
		}

		return err
	}

	t.Run("submit first", func(t *testing.T) { testSubmitMessageRacesSweep(t, submit, sweep) })
	t.Run("sweep first", func(t *testing.T) { testSubmitMessageRacesSweep(t, sweep, submit) })
}

func testSubmitMessageRacesSweep(t *testing.T, first, second func(*Store) error) {
	s := openTestStore(t)
	ctx := t.Context()
	submitMessage(t, s, 1, "m0", "")
	j := claimJob(t, s)
	takeMessages(t, s, j.ID)
	submitMessage(t, s, 1, "m1", "") // undelivered on the stale job
	backdateHeartbeat(t, s, j.ID)

	tx := lockJob(t, s, j.ID)

	errs := make(chan error, 2)
	go func() { errs <- first(s) }()

	waitForLockWaiters(t, s, 1)
	go func() { errs <- second(s) }()

	waitForLockWaiters(t, s, 2)

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := receiveWithin(t, errs); err != nil {
			t.Fatal(err)
		}
	}

	if st := queryJobStatus(t, s, j.ID); st != "failed" {
		t.Errorf("stale job status = %q; want failed", st)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM jobs WHERE status IN ('queued', 'running')"); got != 1 {
		t.Fatalf("active jobs = %d; want 1", got)
	}

	active := queryInt(t, s, "SELECT id FROM jobs WHERE status IN ('queued', 'running')")
	if got := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE job_id = $1 AND delivered_at IS NULL", active); got != 2 {
		t.Errorf("undelivered on active job = %d; want 2 (m1, m2)", got)
	}

	if got := queryInt(t, s, "SELECT count(*) FROM job_messages WHERE delivered_at IS NULL"); got != 2 {
		t.Errorf("undelivered overall = %d; want 2", got)
	}
}

func TestWebhookTokens(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	if _, err := s.FindWebhookToken(ctx, 5); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("FindWebhookToken before any save: err %v; want ErrNotFound", err)
	}

	for _, save := range []struct {
		project int64
		token   string
	}{{5, "whsec_one"}, {6, "whsec_six"}, {5, "whsec_two"}} {
		err := s.RunWithProjectLock(ctx, save.project, func(tokens storage.WebhookTokens) error {
			return tokens.SaveWebhookToken(ctx, save.project, save.token)
		})
		if err != nil {
			t.Fatalf("SaveWebhookToken(%d): %v", save.project, err)
		}
	}

	if token, err := s.FindWebhookToken(ctx, 5); err != nil || token != "whsec_two" {
		t.Errorf("FindWebhookToken(5) = %q, %v; want the last token saved", token, err)
	}

	projects, err := s.ListWebhookProjects(ctx)
	if err != nil || !slices.Equal(projects, []int64{5, 6}) {
		t.Errorf("ListWebhookProjects = %v, %v; want [5 6]", projects, err)
	}

	for range 2 { // deleting twice is fine
		err := s.RunWithProjectLock(ctx, 5, func(tokens storage.WebhookTokens) error {
			return tokens.DeleteWebhookToken(ctx, 5)
		})
		if err != nil {
			t.Fatalf("DeleteWebhookToken: %v", err)
		}
	}

	if _, err := s.FindWebhookToken(ctx, 5); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("FindWebhookToken(5) after delete: err %v; want ErrNotFound", err)
	}
}

// TestRunWithProjectLock checks that two callers never hold one project's
// lock at once, and that other projects are not held up.
func TestRunWithProjectLock(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	inside := make(chan struct{})
	release := make(chan struct{})

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- s.RunWithProjectLock(ctx, 5, func(storage.WebhookTokens) error {
			close(inside)
			<-release

			return nil
		})
	}()

	<-inside

	// Another project's lock is free.
	if err := s.RunWithProjectLock(ctx, 6, doNothing); err != nil {
		t.Fatalf("RunWithProjectLock(6): %v", err)
	}

	// Project 5's lock waits for the first caller.
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- s.RunWithProjectLock(ctx, 5, doNothing)
	}()

	select {
	case err := <-secondDone:
		t.Fatalf("second RunWithProjectLock(5) ran while the first held the lock (err %v)", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)

	if err := <-firstDone; err != nil {
		t.Fatalf("first RunWithProjectLock(5): %v", err)
	}

	if err := <-secondDone; err != nil {
		t.Fatalf("second RunWithProjectLock(5): %v", err)
	}

	wantErr := errors.New("fn failed")

	err := s.RunWithProjectLock(ctx, 5, func(storage.WebhookTokens) error { return wantErr })
	if !errors.Is(err, wantErr) {
		t.Errorf("RunWithProjectLock returned %v, want fn's error", err)
	}

	if n := countProjectLocks(t, s, 5); n != 0 {
		t.Errorf("after fn failed, %d connections hold project 5's lock, want 0", n)
	}
}

// TestRunWithProjectLockNeedsOneConnection checks that as many callers as
// the pool has connections can hold locks and use their tokens at once.
// When the tokens needed a second connection, they waited forever.
func TestRunWithProjectLockNeedsOneConnection(t *testing.T) {
	s := openTestStore(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	callers := int(s.pool.Config().MaxConns)

	var allInside sync.WaitGroup
	allInside.Add(callers)

	errs := make(chan error, callers)
	for i := range callers {
		projectID := int64(100 + i)
		go func() {
			errs <- s.RunWithProjectLock(ctx, projectID, func(tokens storage.WebhookTokens) error {
				// Wait until every connection holds a lock.
				allInside.Done()
				allInside.Wait()

				if err := tokens.SaveWebhookToken(ctx, projectID, "whsec_x"); err != nil {
					return err
				}

				_, err := tokens.FindWebhookToken(ctx, projectID)

				return err
			})
		}()
	}

	for range callers {
		if err := <-errs; err != nil {
			t.Fatalf("RunWithProjectLock: %v", err)
		}
	}
}

// TestRunWithProjectLockCanceled checks that the lock is released when the
// caller's context is canceled while it holds the lock, so the connection
// goes back to the pool without it.
func TestRunWithProjectLockCanceled(t *testing.T) {
	s := openTestStore(t)
	ctx, cancel := context.WithCancel(t.Context())

	err := s.RunWithProjectLock(ctx, 5, func(storage.WebhookTokens) error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunWithProjectLock returned %v, want context.Canceled", err)
	}

	if n := countProjectLocks(t, s, 5); n != 0 {
		t.Errorf("after cancel, %d connections hold project 5's lock, want 0", n)
	}
}

// doNothing is a RunWithProjectLock fn that does nothing.
func doNothing(storage.WebhookTokens) error { return nil }

// countProjectLocks returns how many connections to s's database hold
// projectID's webhook lock.
func countProjectLocks(t *testing.T, s *Store, projectID int64) int64 {
	t.Helper()
	// A bigint advisory lock key is split into classid (high 32 bits) and
	// objid (low 32 bits); objsubid 1 marks a bigint key.
	return queryInt(t, s, `
		SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND objsubid = 1
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND classid = 0 AND objid = $1`, projectID)
}
