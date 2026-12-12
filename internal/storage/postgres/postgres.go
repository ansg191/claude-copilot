// Package postgres implements storage.Store on PostgreSQL.
package postgres

import (
	"context"
	"embed"
	"time"

	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/storage"
)

// migrations holds the goose SQL migrations compiled into the binary. The same
// directory also works with the goose CLI:
//
//	goose -dir internal/storage/postgres/migrations postgres "$DATABASE_URL" status
//
//go:embed migrations/*.sql
var migrations embed.FS

var _ storage.Store = (*Store)(nil)

// Store will wrap a *pgxpool.Pool and the sqlc-generated *sqlcdb.Queries.
// Each method is a short Go transaction over the generated per-statement
// queries (Queries.WithTx).
type Store struct {
	dsn          string // later: pool *pgxpool.Pool; q *sqlcdb.Queries
	leaseTimeout time.Duration
}

// Open returns a Store for dsn. A running job whose heartbeat is older than
// leaseTimeout is treated as dead. Open does not connect yet; the connection
// pool arrives with the storage bodies.
func Open(ctx context.Context, dsn string, leaseTimeout time.Duration) (*Store, error) {
	return &Store{dsn: dsn, leaseTimeout: leaseTimeout}, nil
}

// Migrate applies the pending goose migrations. Body, once filled in:
//
//	sub, _ := fs.Sub(migrations, "migrations")
//	p, _ := goose.NewProvider(goose.DialectPostgres, db, sub)
//	p.Up(ctx)
//
// goose's own version table records what has been applied. The goose import
// arrives with this body, in line with Principle 5.
func (s *Store) Migrate(ctx context.Context) error {
	panic("TODO: apply goose migrations from the embedded migrations FS")
}

// SubmitMessage, in one transaction: DeliveryExists (Duplicate if so); if the
// target's running job is stale, expireJob; InsertActiveJob, else
// LockActiveJob; InsertMessage (0 rows: roll back, Duplicate). A unique
// violation from a concurrent creator restarts the transaction once.
func (s *Store) SubmitMessage(ctx context.Context, j job.Job, m job.Message, deliveryID string) (storage.SubmitResult, error) {
	panic("TODO: dedup, expire stale, find-or-create active job, insert message")
}

// ClaimJob runs ListStaleJobs and expireJob for each, then the sqlc ClaimJob
// query (FOR UPDATE SKIP LOCKED). ok is false on pgx.ErrNoRows.
func (s *Store) ClaimJob(ctx context.Context) (job.Job, bool, error) {
	panic("TODO: sweep stale jobs, claim oldest queued job")
}

// Heartbeat runs the sqlc Heartbeat query; 0 rows means ErrLeaseLost.
func (s *Store) Heartbeat(ctx context.Context, jobID int64) error {
	panic("TODO: refresh heartbeat_at or report lease lost")
}

// NextMessages, in one transaction: LockRunningJob (no row: ErrLeaseLost);
// TakeUndelivered; if none, SetFinishing and report closed.
func (s *Store) NextMessages(ctx context.Context, jobID int64) ([]job.Message, bool, error) {
	panic("TODO: take undelivered messages or move job to finishing")
}

// FinishJob, in one transaction: the sqlc FinishJob query (0 rows:
// ErrLeaseLost), then ConsumeUndelivered.
func (s *Store) FinishJob(ctx context.Context, id int64, o job.Outcome) error {
	panic("TODO: record outcome and consume undelivered messages")
}

// expireJob runs inside the caller's transaction: ExpireJob (no row: nothing
// to do); if CountUndelivered > 0, InsertQueuedJobFrom and MoveUndelivered.
// It never creates an empty replacement job.
func (s *Store) expireJob(ctx context.Context, jobID int64) error {
	panic("TODO: fail stale job and hand its undelivered messages to a replacement")
}
