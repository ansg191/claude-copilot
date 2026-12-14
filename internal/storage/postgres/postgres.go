// Package postgres implements storage.Store on PostgreSQL.
//
// Queries live in queries.sql; sqlc turns them into the sqlcdb package. Bazel
// generates sqlcdb itself (//internal/storage/postgres:sqlcdb_gen). For plain
// `go build` or `go test`, generate the gitignored local copy first:
//
//	cd internal/storage/postgres && go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate
package postgres

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/storage"
	"github.com/ansg191/claude-copilot/internal/storage/postgres/sqlcdb"
)

// migrations holds the goose SQL migrations compiled into the binary. The same
// directory also works with the goose CLI:
//
//	goose -dir internal/storage/postgres/migrations postgres "$DATABASE_URL" status
//
//go:embed migrations/*.sql
var migrations embed.FS

// Compile-time checks that Store has the methods of these interfaces.
var (
	_ storage.Store = (*Store)(nil)
	_ io.Closer     = (*Store)(nil)
)

var (
	// errRetry asks SubmitMessage to restart its transaction: a concurrent
	// transaction changed the active job between two statements. The
	// window is narrow (another job for the target is created and then moved to
	// finishing between InsertActiveJob and the fallback LockActiveJob), so the
	// retry is defensive; a second failure surfaces as an error and GitLab
	// redelivers the webhook.
	errRetry = errors.New("postgres: concurrent update, retry")

	// errDuplicate rolls back a SubmitMessage transaction whose message lost a
	// delivery_id race.
	errDuplicate = errors.New("postgres: duplicate delivery")

	// errFixLimit rolls back a SubmitMessage transaction whose pipeline
	// failure is one fix too many.
	errFixLimit = errors.New("postgres: pipeline fix limit reached")
)

// Store wraps a pgx pool and the sqlc-generated queries. Each method is a
// short Go transaction over the generated per-statement queries
// (Queries.WithTx).
type Store struct {
	pool         *pgxpool.Pool
	q            *sqlcdb.Queries
	leaseTimeout pgtype.Interval
}

// Open connects to dsn and checks the connection. A running job whose
// heartbeat is older than leaseTimeout is treated as dead. Call Close when
// done.
func Open(ctx context.Context, dsn string, leaseTimeout time.Duration) (*Store, error) {
	if leaseTimeout <= 0 {
		return nil, fmt.Errorf("postgres: lease timeout must be positive, got %v", leaseTimeout)
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres: create pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: ping: %w", err)
	}

	return &Store{
		pool:         pool,
		q:            sqlcdb.New(pool),
		leaseTimeout: pgtype.Interval{Microseconds: leaseTimeout.Microseconds(), Valid: true},
	}, nil
}

// Close closes the connection pool. It always returns nil; the error is
// there so Store matches io.Closer.
func (s *Store) Close() error {
	s.pool.Close()
	return nil
}

// Migrate applies the pending goose migrations from the embedded migrations
// FS. goose's own version table records what has been applied, and a Postgres
// advisory lock serializes replicas migrating at the same time.
func (s *Store) Migrate(ctx context.Context) error {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("postgres: migrations fs: %w", err)
	}

	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("postgres: migration locker: %w", err)
	}

	// goose needs a database/sql handle. This one borrows connections from
	// our pool; closing it does not close the pool.
	db := stdlib.OpenDBFromPool(s.pool)

	p, err := goose.NewProvider(goose.DialectPostgres, db, sub, goose.WithSessionLocker(locker))
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("postgres: goose provider: %w", err)
	}

	// Closing the provider also closes db. Its error does not matter: the
	// migrations have already run (or failed) by then.
	defer func() { _ = p.Close() }()

	results, err := p.Up(ctx)
	if err != nil {
		return fmt.Errorf("postgres: migrate: %w", err)
	}

	log := logging.Get(ctx)
	for _, r := range results {
		log.Info("postgres: applied migration", "version", r.Source.Version, "path", r.Source.Path, "took", r.Duration)
	}

	if len(results) == 0 {
		log.Debug("postgres: database schema is up to date")
	}

	return nil
}

// SubmitMessage adds a message to the active job of its target and author,
// creating the job if needed. See storage.Store for the full behavior.
//
// Another submit for the same target and author can change things halfway
// through our transaction. When that happens, we run the whole transaction
// again, once.
func (s *Store) SubmitMessage(ctx context.Context, j *job.Job, m *job.Message, deliveryID string) (storage.SubmitResult, error) {
	res, err := s.submitMessageTx(ctx, j, m, deliveryID)
	if isUniqueViolation(err) || errors.Is(err, errRetry) {
		res, err = s.submitMessageTx(ctx, j, m, deliveryID)
	}

	return res, err
}

// submitMessageTx is one attempt of SubmitMessage.
func (s *Store) submitMessageTx(ctx context.Context, j *job.Job, m *job.Message, deliveryID string) (storage.SubmitResult, error) {
	var res storage.SubmitResult

	var expiredID int64 // a job this transaction expired, logged once it commits

	did := pgtype.Text{String: deliveryID, Valid: deliveryID != ""}

	kind, err := encodeTargetKind(j.Target.Kind)
	if err != nil {
		return res, err
	}

	err = s.runTx(ctx, func(q *sqlcdb.Queries) error {
		res = storage.SubmitResult{}
		expiredID = 0

		delivered, err := isDelivered(ctx, q, did)
		if err != nil {
			return err
		}

		if delivered {
			res.Duplicate = true
			return nil
		}

		if err := numberPipelineFix(ctx, q, j.Target, kind, m.Pipeline); err != nil {
			return err
		}

		active, err := s.findOrCreateJob(ctx, q, j, m.Author, kind)
		if err != nil {
			return err
		}

		res.JobID, res.CreatedJob, expiredID = active.id, active.created, active.expiredID

		return insertMessage(ctx, q, active.id, did, m)
	})

	if errors.Is(err, errDuplicate) {
		return storage.SubmitResult{Duplicate: true}, nil
	}

	if errors.Is(err, errFixLimit) {
		return storage.SubmitResult{FixLimitReached: true}, nil
	}

	if err != nil {
		return storage.SubmitResult{}, fmt.Errorf("postgres: submit message: %w", err)
	}

	if expiredID != 0 {
		logExpiredJob(ctx, expiredID)
	}

	return res, nil
}

// isDelivered reports whether a message with deliveryID is already stored.
// A message without a deliveryID never is.
func isDelivered(ctx context.Context, q *sqlcdb.Queries, deliveryID pgtype.Text) (bool, error) {
	if !deliveryID.Valid {
		return false, nil
	}

	exists, err := q.DeliveryExists(ctx, deliveryID)
	if err != nil {
		return false, fmt.Errorf("delivery exists: %w", err)
	}

	return exists, nil
}

// numberPipelineFix sets p.Attempt to the number of target's pipeline
// fixes in a row, this one included, or returns errFixLimit if there would
// be more than p.MaxAttempts. It does nothing if p is nil. It holds a lock on
// target until the transaction ends, so two failures on one target are
// numbered one after the other.
func numberPipelineFix(ctx context.Context, q *sqlcdb.Queries, target job.Target, kind string, p *job.Pipeline) error {
	if p == nil {
		return nil
	}

	err := q.LockPipelineFixes(ctx, sqlcdb.LockPipelineFixesParams{
		ProjectID:  target.ProjectID,
		TargetKind: kind,
		TargetIid:  target.IID,
	})
	if err != nil {
		return fmt.Errorf("lock pipeline fixes: %w", err)
	}

	n, err := q.CountPipelineFixes(ctx, sqlcdb.CountPipelineFixesParams{
		ProjectID:  target.ProjectID,
		TargetKind: kind,
		TargetIid:  target.IID,
	})
	if err != nil {
		return fmt.Errorf("count pipeline fixes: %w", err)
	}

	if int(n) >= p.MaxAttempts {
		return errFixLimit
	}

	p.Attempt = int(n) + 1

	return nil
}

// activeJob is the job a submitted message goes to.
type activeJob struct {
	id        int64
	created   bool  // the job was created for this message
	expiredID int64 // a running job whose lease ran out, expired on the way; 0 if none
}

// findOrCreateJob locks the active job of j's target and author, or creates
// one if there is none. A running job whose lease ran out is expired first.
func (s *Store) findOrCreateJob(ctx context.Context, q *sqlcdb.Queries, j *job.Job, author, kind string) (activeJob, error) {
	lockParams := sqlcdb.LockActiveJobParams{
		ProjectID:  j.Target.ProjectID,
		TargetKind: kind,
		TargetIid:  j.Target.IID,
		Author:     author,
	}

	found, err := s.lockLiveJob(ctx, q, lockParams)
	if err != nil {
		return activeJob{}, err
	}

	if found.id != 0 {
		return found, nil
	}

	created, err := createJob(ctx, q, j, lockParams)
	if err != nil {
		return activeJob{}, err
	}

	created.expiredID = found.expiredID

	return created, nil
}

// lockLiveJob locks the active job that lockParams names. If it is running
// with a lease that ran out, it is expired, and the result has no id but
// the expired job's expiredID. The result is empty when there is no job.
func (s *Store) lockLiveJob(ctx context.Context, q *sqlcdb.Queries, lockParams sqlcdb.LockActiveJobParams) (activeJob, error) {
	active, err := q.LockActiveJob(ctx, lockParams)
	if errors.Is(err, pgx.ErrNoRows) {
		return activeJob{}, nil
	}

	if err != nil {
		return activeJob{}, fmt.Errorf("lock active job: %w", err)
	}

	if active.Status != string(job.StatusRunning) {
		return activeJob{id: active.ID}, nil
	}

	expired, err := s.expireJob(ctx, q, active.ID)
	if err != nil {
		return activeJob{}, err
	}

	if expired {
		// A replacement, if any, is picked up by createJob.
		return activeJob{expiredID: active.ID}, nil
	}

	return activeJob{id: active.ID}, nil
}

// createJob creates the active job of j's target and lockParams' author. If
// a concurrent submit created it first, createJob locks that one instead.
func createJob(ctx context.Context, q *sqlcdb.Queries, j *job.Job, lockParams sqlcdb.LockActiveJobParams) (activeJob, error) {
	id, err := q.InsertActiveJob(ctx, sqlcdb.InsertActiveJobParams{
		ProjectID:    lockParams.ProjectID,
		TargetKind:   lockParams.TargetKind,
		TargetIid:    lockParams.TargetIid,
		Author:       lockParams.Author,
		ProjectPath:  j.ProjectPath,
		CloneUrl:     j.CloneURL,
		Ref:          j.Ref,
		SourceBranch: j.SourceBranch,
		TargetBranch: j.TargetBranch,
		FromFork:     j.FromFork,
	})
	if err == nil {
		return activeJob{id: id, created: true}, nil
	}

	if !errors.Is(err, pgx.ErrNoRows) {
		return activeJob{}, fmt.Errorf("insert active job: %w", err)
	}

	// A concurrent creator won. Its job may be running with a stale lease;
	// we append anyway, and the next ClaimJob sweep moves the undelivered
	// message to a replacement.
	active, err := q.LockActiveJob(ctx, lockParams)
	if errors.Is(err, pgx.ErrNoRows) {
		return activeJob{}, errRetry
	}

	if err != nil {
		return activeJob{}, fmt.Errorf("lock active job: %w", err)
	}

	return activeJob{id: active.ID}, nil
}

// insertMessage stores m in the job jobID. It returns errDuplicate if a
// concurrent submit stored the same deliveryID first, or if m is about a
// pipeline that already has a message.
func insertMessage(ctx context.Context, q *sqlcdb.Queries, jobID int64, deliveryID pgtype.Text, m *job.Message) error {
	// A nil DiffLine is stored as four NULLs.
	var diff job.DiffLine
	if m.DiffLine != nil {
		diff = *m.DiffLine
	}

	params := sqlcdb.InsertMessageParams{
		JobID:        jobID,
		DeliveryID:   deliveryID,
		Reason:       string(m.Reason),
		Author:       m.Author,
		Body:         m.Body,
		NoteID:       m.NoteID,
		DiscussionID: m.DiscussionID,
		DiffOldPath:  makeText(diff.OldPath),
		DiffOldLine:  makeInt8(diff.OldLine),
		DiffNewPath:  makeText(diff.NewPath),
		DiffNewLine:  makeInt8(diff.NewLine),
	}

	// A nil Pipeline is stored as three NULLs.
	if p := m.Pipeline; p != nil {
		params.PipelineID = pgtype.Int8{Int64: p.ID, Valid: true}
		params.PipelineAttempt = pgtype.Int4{Int32: int32(p.Attempt), Valid: true}
		params.PipelineMaxAttempts = pgtype.Int4{Int32: int32(p.MaxAttempts), Valid: true}
	}

	n, err := q.InsertMessage(ctx, params)
	if err != nil {
		return fmt.Errorf("insert message: %w", err)
	}

	if n == 0 {
		// The caller's transaction rolls back, undoing any job it created.
		return errDuplicate
	}

	return nil
}

// logExpiredJob logs that the job with the given ID was expired: its worker
// stopped heartbeating, so it was failed and its unread messages moved to a
// new job. Call it only after the transaction that expired it commits.
func logExpiredJob(ctx context.Context, jobID int64) {
	logging.Get(ctx).Warn("postgres: expired a job whose lease ran out", "expired_job", jobID)
}

// ClaimJob expires dead jobs, then takes the oldest queued job whose target
// has no running job and marks it running. It returns storage.ErrQueueEmpty
// when there is no such job.
func (s *Store) ClaimJob(ctx context.Context) (job.Job, error) {
	var (
		row     sqlcdb.Job
		found   bool
		expired []int64 // jobs this transaction expired, logged once it commits
	)

	err := s.runTx(ctx, func(q *sqlcdb.Queries) error {
		var err error

		expired, err = s.expireStaleJobs(ctx, q)
		if err != nil {
			return err
		}

		row, err = q.ClaimJob(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			// Return nil here, not ErrQueueEmpty: an error would roll back
			// the expired jobs above.
			return nil
		}

		if err != nil {
			return fmt.Errorf("claim job: %w", err)
		}

		found = true

		return nil
	})

	if isUniqueViolation(err) {
		// Another worker claimed a job of the same target at the same time.
		// Ours waits until that one is done.
		return job.Job{}, storage.ErrQueueEmpty
	}

	if err != nil {
		return job.Job{}, fmt.Errorf("postgres: claim job: %w", err)
	}

	for _, id := range expired {
		logExpiredJob(ctx, id)
	}

	if !found {
		return job.Job{}, storage.ErrQueueEmpty
	}

	j, err := decodeJob(&row)
	if err != nil {
		return job.Job{}, fmt.Errorf("postgres: claim job: %w", err)
	}

	return j, nil
}

// expireStaleJobs expires every running job whose lease ran out, and
// returns the ones it expired.
func (s *Store) expireStaleJobs(ctx context.Context, q *sqlcdb.Queries) ([]int64, error) {
	stale, err := q.ListStaleJobs(ctx, s.leaseTimeout)
	if err != nil {
		return nil, fmt.Errorf("list stale jobs: %w", err)
	}

	var expired []int64

	for _, id := range stale {
		ok, err := s.expireJob(ctx, q, id)
		if err != nil {
			return nil, err
		}

		if ok {
			expired = append(expired, id)
		}
	}

	return expired, nil
}

// Heartbeat runs the sqlc Heartbeat query; 0 rows means ErrLeaseLost.
func (s *Store) Heartbeat(ctx context.Context, jobID int64) error {
	n, err := s.q.Heartbeat(ctx, jobID)
	if err != nil {
		return fmt.Errorf("postgres: heartbeat: %w", err)
	}

	if n == 0 {
		return storage.ErrLeaseLost
	}

	return nil
}

// NextMessages returns the job's new messages, oldest first. If there are
// none, it marks the job finishing and returns storage.ErrJobClosed.
func (s *Store) NextMessages(ctx context.Context, jobID int64) ([]job.Message, error) {
	var msgs []job.Message

	err := s.runTx(ctx, func(q *sqlcdb.Queries) error {
		msgs = nil

		if err := lockRunningJob(ctx, q, jobID); err != nil {
			return err
		}

		rows, err := q.TakeUndelivered(ctx, jobID)
		if err != nil {
			return fmt.Errorf("take undelivered: %w", err)
		}

		if len(rows) == 0 {
			if err := q.SetFinishing(ctx, jobID); err != nil {
				return fmt.Errorf("set finishing: %w", err)
			}
			// Return nil here, not ErrJobClosed: an error would roll back
			// SetFinishing.
			return nil
		}

		msgs = makeMessages(rows)

		return nil
	})

	if errors.Is(err, storage.ErrLeaseLost) {
		return nil, err
	}

	if err != nil {
		return nil, fmt.Errorf("postgres: next messages: %w", err)
	}

	if len(msgs) == 0 {
		return nil, storage.ErrJobClosed
	}

	return msgs, nil
}

// lockRunningJob locks the job jobID. It returns storage.ErrLeaseLost if the
// job is no longer running.
func lockRunningJob(ctx context.Context, q *sqlcdb.Queries, jobID int64) error {
	_, err := q.LockRunningJob(ctx, jobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.ErrLeaseLost
	}

	if err != nil {
		return fmt.Errorf("lock running job: %w", err)
	}

	return nil
}

// makeMessages converts message rows to job.Messages.
func makeMessages(rows []sqlcdb.TakeUndeliveredRow) []job.Message {
	msgs := make([]job.Message, 0, len(rows))

	for i := range rows {
		r := &rows[i]
		msgs = append(msgs, job.Message{
			ID:           r.ID,
			Reason:       job.Reason(r.Reason),
			Author:       r.Author,
			Body:         r.Body,
			NoteID:       r.NoteID,
			DiscussionID: r.DiscussionID,
			DiffLine:     readDiffLine(r),
			Pipeline:     readPipeline(r),
		})
	}

	return msgs
}

// readDiffLine returns a message row's DiffLine, or nil if the message is not
// on the diff. A thread on the diff always has a path.
func readDiffLine(r *sqlcdb.TakeUndeliveredRow) *job.DiffLine {
	if !r.DiffOldPath.Valid && !r.DiffNewPath.Valid {
		return nil
	}

	return &job.DiffLine{
		OldPath: readText(r.DiffOldPath),
		OldLine: readInt8(r.DiffOldLine),
		NewPath: readText(r.DiffNewPath),
		NewLine: readInt8(r.DiffNewLine),
	}
}

// readPipeline returns a message row's Pipeline, or nil if the message is
// not about a pipeline.
func readPipeline(r *sqlcdb.TakeUndeliveredRow) *job.Pipeline {
	if !r.PipelineID.Valid {
		return nil
	}

	return &job.Pipeline{
		ID:          r.PipelineID.Int64,
		Attempt:     int(r.PipelineAttempt.Int32),
		MaxAttempts: int(r.PipelineMaxAttempts.Int32),
	}
}

// makeText turns nil into NULL.
func makeText(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}

	return pgtype.Text{String: *s, Valid: true}
}

// makeInt8 turns nil into NULL.
func makeInt8(n *int64) pgtype.Int8 {
	if n == nil {
		return pgtype.Int8{}
	}

	return pgtype.Int8{Int64: *n, Valid: true}
}

// readText turns NULL into nil.
func readText(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}

	return &t.String
}

// readInt8 turns NULL into nil.
func readInt8(n pgtype.Int8) *int64 {
	if !n.Valid {
		return nil
	}

	return &n.Int64
}

// SetClaudeToken stores sha256, the hash of the job's Claude proxy token,
// with the job. The job must be running, else ErrLeaseLost.
func (s *Store) SetClaudeToken(ctx context.Context, jobID int64, sha256 []byte) error {
	n, err := s.q.SetClaudeToken(ctx, sqlcdb.SetClaudeTokenParams{ID: jobID, ClaudeTokenSha256: sha256})
	if err != nil {
		return fmt.Errorf("postgres: set Claude token: %w", err)
	}

	if n == 0 {
		return storage.ErrLeaseLost
	}

	return nil
}

// FindClaudeTokenJob returns the job whose Claude proxy token hashes to
// sha256. found is false if there is no such job, or if its lease is no
// longer live: it ended, or its worker stopped sending heartbeats.
func (s *Store) FindClaudeTokenJob(ctx context.Context, sha256 []byte) (jobID int64, found bool, err error) {
	jobID, err = s.q.FindClaudeTokenJob(ctx, sqlcdb.FindClaudeTokenJobParams{
		ClaudeTokenSha256: sha256,
		LeaseTimeout:      s.leaseTimeout,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}

	if err != nil {
		return 0, false, fmt.Errorf("postgres: find Claude token job: %w", err)
	}

	return jobID, true, nil
}

// unlockTimeout is how long RunWithProjectLock waits to release a lock.
const unlockTimeout = 10 * time.Second

// RunWithProjectLock runs fn while it holds the lock of projectID's
// webhook, so two replicas never change one project's webhook at once.
//
// The lock is a Postgres advisory lock held by one connection, and fn's
// tokens run their queries on that same connection. So each caller needs
// one connection, never two: with every pool connection holding a lock,
// queries that each needed a second connection would wait forever. Each
// query commits on its own, as soon as it runs.
func (s *Store) RunWithProjectLock(ctx context.Context, projectID int64, fn func(tokens storage.WebhookTokens) error) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("postgres: lock webhook of project %d: get a connection: %w", projectID, err)
	}
	defer conn.Release()

	q := sqlcdb.New(conn)
	if err := q.LockProjectWebhook(ctx, projectID); err != nil {
		return fmt.Errorf("postgres: lock webhook of project %d: %w", projectID, err)
	}
	defer unlockProjectWebhook(ctx, conn, q, projectID)

	return fn(webhookTokens{q: q})
}

// unlockProjectWebhook releases projectID's lock, which conn holds. It
// unlocks even after ctx is canceled. If it cannot, it closes conn, which
// releases the lock too, so the pool never hands out a connection that
// still holds it.
func unlockProjectWebhook(ctx context.Context, conn *pgxpool.Conn, q *sqlcdb.Queries, projectID int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
	defer cancel()

	if err := q.UnlockProjectWebhook(ctx, projectID); err != nil {
		logging.Get(ctx).Warn("postgres: unlock webhook: closing the connection instead", "project", projectID, "err", err)
		_ = conn.Conn().Close(ctx)
	}
}

// FindWebhookToken returns the signing token of projectID's webhook, or
// storage.ErrNotFound if claude-copilot has not added a webhook to the
// project. To change tokens, use RunWithProjectLock.
func (s *Store) FindWebhookToken(ctx context.Context, projectID int64) (string, error) {
	return webhookTokens{q: s.q}.FindWebhookToken(ctx, projectID)
}

// webhookTokens is storage.WebhookTokens on the queries q.
type webhookTokens struct {
	q *sqlcdb.Queries
}

func (t webhookTokens) FindWebhookToken(ctx context.Context, projectID int64) (string, error) {
	token, err := t.q.FindWebhookToken(ctx, projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", storage.ErrNotFound
	}

	if err != nil {
		return "", fmt.Errorf("postgres: find webhook token of project %d: %w", projectID, err)
	}

	return token, nil
}

func (t webhookTokens) SaveWebhookToken(ctx context.Context, projectID int64, token string) error {
	err := t.q.SaveWebhookToken(ctx, sqlcdb.SaveWebhookTokenParams{ProjectID: projectID, SigningToken: token})
	if err != nil {
		return fmt.Errorf("postgres: save webhook token of project %d: %w", projectID, err)
	}

	return nil
}

func (t webhookTokens) DeleteWebhookToken(ctx context.Context, projectID int64) error {
	if err := t.q.DeleteWebhookToken(ctx, projectID); err != nil {
		return fmt.Errorf("postgres: delete webhook token of project %d: %w", projectID, err)
	}

	return nil
}

// ListWebhookProjects lists the projects that have a webhook token.
func (s *Store) ListWebhookProjects(ctx context.Context) ([]int64, error) {
	ids, err := s.q.ListWebhookProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("postgres: list webhook projects: %w", err)
	}

	return ids, nil
}

// FinishJob rejects any status other than done or failed, so a job never
// returns to the queue or looks alive. Then, in one transaction: the sqlc
// FinishJob query (0 rows: ErrLeaseLost), then ConsumeUndelivered.
func (s *Store) FinishJob(ctx context.Context, id int64, o job.Outcome) error {
	if o.Status != job.StatusDone && o.Status != job.StatusFailed {
		return fmt.Errorf("postgres: finish job: invalid status %q", o.Status)
	}

	err := s.runTx(ctx, func(q *sqlcdb.Queries) error {
		n, err := q.FinishJob(ctx, sqlcdb.FinishJobParams{
			ID:        id,
			Status:    string(o.Status),
			Summary:   pgtype.Text{String: o.Summary, Valid: o.Summary != ""},
			SessionID: pgtype.Text{String: o.SessionID, Valid: o.SessionID != ""},
			CostUsd:   pgtype.Float8{Float64: o.CostUSD, Valid: true},
		})
		if err != nil {
			return fmt.Errorf("finish job: %w", err)
		}

		if n == 0 {
			return storage.ErrLeaseLost
		}

		if err := q.ConsumeUndelivered(ctx, id); err != nil {
			return fmt.Errorf("consume undelivered: %w", err)
		}

		return nil
	})

	if errors.Is(err, storage.ErrLeaseLost) {
		return err
	}

	if err != nil {
		return fmt.Errorf("postgres: finish job: %w", err)
	}

	return nil
}

// expireJob runs inside the caller's transaction (q): ExpireJob (no row:
// nothing to do, expired is false); if CountUndelivered > 0,
// InsertQueuedJobFrom and MoveUndelivered. It never creates an empty
// replacement job.
func (s *Store) expireJob(ctx context.Context, q *sqlcdb.Queries, jobID int64) (expired bool, err error) {
	_, err = q.ExpireJob(ctx, sqlcdb.ExpireJobParams{ID: jobID, LeaseTimeout: s.leaseTimeout})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("expire job %d: %w", jobID, err)
	}

	n, err := q.CountUndelivered(ctx, jobID)
	if err != nil {
		return true, fmt.Errorf("count undelivered of job %d: %w", jobID, err)
	}

	if n == 0 {
		return true, nil
	}

	newID, err := q.InsertQueuedJobFrom(ctx, jobID)
	if err != nil {
		return true, fmt.Errorf("insert replacement for job %d: %w", jobID, err)
	}

	if err := q.MoveUndelivered(ctx, sqlcdb.MoveUndeliveredParams{ToJobID: newID, FromJobID: jobID}); err != nil {
		return true, fmt.Errorf("move undelivered of job %d: %w", jobID, err)
	}

	return true, nil
}

// runTx runs fn in a transaction, committing if fn returns nil.
func (s *Store) runTx(ctx context.Context, fn func(q *sqlcdb.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(s.q.WithTx(tx))
	})
}

// isUniqueViolation reports whether err is a Postgres unique_violation.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// encodeTargetKind maps a job.TargetKind to its jobs.target_kind value.
func encodeTargetKind(k job.TargetKind) (string, error) {
	switch k {
	case job.TargetIssue:
		return "issue", nil
	case job.TargetMergeRequest:
		return "merge_request", nil
	default:
		return "", fmt.Errorf("postgres: unknown target kind %d", k)
	}
}

// decodeTargetKind maps a jobs.target_kind value to a job.TargetKind.
func decodeTargetKind(s string) (job.TargetKind, error) {
	switch s {
	case "issue":
		return job.TargetIssue, nil
	case "merge_request":
		return job.TargetMergeRequest, nil
	default:
		return 0, fmt.Errorf("postgres: unknown target kind %q", s)
	}
}

// decodeJob converts a jobs row to a job.Job.
func decodeJob(r *sqlcdb.Job) (job.Job, error) {
	kind, err := decodeTargetKind(r.TargetKind)
	if err != nil {
		return job.Job{}, err
	}

	return job.Job{
		ID:           r.ID,
		Target:       job.Target{ProjectID: r.ProjectID, Kind: kind, IID: r.TargetIid},
		Author:       r.Author,
		ProjectPath:  r.ProjectPath,
		CloneURL:     r.CloneUrl,
		Ref:          r.Ref,
		SourceBranch: r.SourceBranch,
		TargetBranch: r.TargetBranch,
		FromFork:     r.FromFork,
	}, nil
}
