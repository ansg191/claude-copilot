-- Per-statement queries. postgres.go composes them into transactions
-- (Queries.WithTx); see storage.Store for each method's contract.

-- name: DeliveryExists :one
SELECT EXISTS (SELECT 1 FROM job_messages WHERE delivery_id = $1);

-- name: InsertActiveJob :one
-- Creates the active job of the target and author unless one exists. No row
-- means another active job exists: fall back to LockActiveJob.
INSERT INTO jobs (
    project_id, target_kind, target_iid, author, project_path,
    clone_url, ref, source_branch, target_branch, from_fork
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9, $10
)
ON CONFLICT (project_id, target_kind, target_iid, author)
    WHERE status IN ('queued', 'running')
    DO NOTHING
RETURNING id;

-- name: LockActiveJob :one
SELECT id, status, heartbeat_at FROM jobs
WHERE project_id = $1 AND target_kind = $2 AND target_iid = $3 AND author = $4
  AND status IN ('queued', 'running')
FOR UPDATE;

-- name: InsertMessage :execrows
-- No row means the delivery, or the pipeline, already has a message.
INSERT INTO job_messages (
    job_id, delivery_id, reason, author, body, note_id, discussion_id,
    diff_old_path, diff_old_line, diff_new_path, diff_new_line,
    pipeline_id, pipeline_attempt, pipeline_max_attempts
) VALUES (
    $1, $2, $3, $4, $5, $6, $7,
    $8, $9, $10, $11,
    $12, $13, $14
)
ON CONFLICT DO NOTHING;

-- name: LockPipelineFixes :exec
-- Held until the transaction ends, so two submits never number a target's
-- pipeline fixes at once. The key is a hash of the target: two targets with
-- the same hash only wait for each other. Two-key advisory locks never
-- collide with the one-key locks of LockProjectWebhook.
SELECT pg_advisory_xact_lock(
    hashtext('pipeline_fixes'),
    hashtext(sqlc.arg(project_id)::bigint || ':' || sqlc.arg(target_kind)::text || ':' || sqlc.arg(target_iid)::bigint)
);

-- name: CountPipelineFixes :one
-- The pipeline failures sent to the bot on a target since the last message
-- of another kind there: a person addressing the bot starts the count again.
SELECT count(*) FROM job_messages m
JOIN jobs j ON j.id = m.job_id
WHERE j.project_id = $1 AND j.target_kind = $2 AND j.target_iid = $3
  AND m.reason = 'pipeline_failed'
  AND m.id > COALESCE((
      SELECT max(o.id) FROM job_messages o
      JOIN jobs oj ON oj.id = o.job_id
      WHERE oj.project_id = $1 AND oj.target_kind = $2 AND oj.target_iid = $3
        AND o.reason <> 'pipeline_failed'
  ), 0);

-- name: ListStaleJobs :many
-- Ordered so concurrent sweeps lock jobs in the same order (no deadlock).
SELECT id FROM jobs
WHERE status = 'running'
  AND heartbeat_at < now() - sqlc.arg(lease_timeout)::interval
ORDER BY id;

-- name: ExpireJob :one
-- Conditional, so concurrent sweeps never expire one job twice. No row means
-- someone else expired it or it is alive.
UPDATE jobs SET status = 'failed', summary = 'lease expired', finished_at = now()
WHERE id = $1
  AND status = 'running'
  AND heartbeat_at < now() - sqlc.arg(lease_timeout)::interval
RETURNING *;

-- name: CountUndelivered :one
SELECT count(*) FROM job_messages WHERE job_id = $1 AND delivered_at IS NULL;

-- name: InsertQueuedJobFrom :one
-- Replacement for an expired job that still has undelivered messages. It
-- keeps the expired job's created_at, so it keeps its place in the queue.
INSERT INTO jobs (
    project_id, target_kind, target_iid, author, project_path,
    clone_url, ref, source_branch, target_branch, from_fork, created_at
)
SELECT project_id, target_kind, target_iid, author, project_path,
       clone_url, ref, source_branch, target_branch, from_fork, created_at
FROM jobs WHERE jobs.id = $1
RETURNING id;

-- name: MoveUndelivered :exec
UPDATE job_messages SET job_id = sqlc.arg(to_job_id)
WHERE job_id = sqlc.arg(from_job_id) AND delivered_at IS NULL;

-- name: ClaimJob :one
-- Skips jobs whose target already has a running job. Two workers can still
-- claim two jobs of one target at once; jobs_one_running_per_target then
-- fails the second claim with a unique violation.
UPDATE jobs SET status = 'running', started_at = now(), heartbeat_at = now()
WHERE id = (
    SELECT q.id FROM jobs q
    WHERE q.status = 'queued'
      AND NOT EXISTS (
          SELECT 1 FROM jobs r
          WHERE r.status = 'running' AND r.project_id = q.project_id
            AND r.target_kind = q.target_kind AND r.target_iid = q.target_iid
      )
    ORDER BY q.created_at, q.id
    LIMIT 1
    FOR UPDATE SKIP LOCKED
)
RETURNING *;

-- name: Heartbeat :execrows
UPDATE jobs SET heartbeat_at = now()
WHERE id = $1 AND status IN ('running', 'finishing');

-- name: LockRunningJob :one
SELECT id FROM jobs WHERE id = $1 AND status = 'running' FOR UPDATE;

-- name: TakeUndelivered :many
-- RETURNING has no order guarantee; the CTE lets us return oldest first.
WITH taken AS (
    UPDATE job_messages SET delivered_at = now()
    WHERE job_id = $1 AND delivered_at IS NULL
    RETURNING *
)
SELECT * FROM taken ORDER BY id;

-- name: SetFinishing :exec
UPDATE jobs SET status = 'finishing' WHERE id = $1 AND status = 'running';

-- name: FinishJob :execrows
UPDATE jobs SET status = $2, summary = $3, session_id = $4,
                cost_usd = $5, finished_at = now()
WHERE id = $1 AND status IN ('running', 'finishing');

-- name: ConsumeUndelivered :exec
UPDATE job_messages SET delivered_at = now()
WHERE job_id = $1 AND delivered_at IS NULL;

-- name: SetClaudeToken :execrows
UPDATE jobs SET claude_token_sha256 = $2
WHERE id = $1 AND status = 'running';

-- name: FindClaudeTokenJob :one
-- Only a job with a live lease: running or finishing, with a fresh heartbeat.
SELECT id FROM jobs
WHERE claude_token_sha256 = $1
  AND status IN ('running', 'finishing')
  AND heartbeat_at >= now() - sqlc.arg(lease_timeout)::interval;

-- name: LockProjectWebhook :exec
-- Held by the connection until UnlockProjectWebhook, or until the connection
-- closes. The key is the project ID; goose's own migration lock uses a key
-- far above any project ID.
SELECT pg_advisory_lock(sqlc.arg(project_id)::bigint);

-- name: UnlockProjectWebhook :exec
SELECT pg_advisory_unlock(sqlc.arg(project_id)::bigint);

-- name: FindWebhookToken :one
SELECT signing_token FROM project_webhooks WHERE project_id = $1;

-- name: SaveWebhookToken :exec
INSERT INTO project_webhooks (project_id, signing_token) VALUES ($1, $2)
ON CONFLICT (project_id) DO UPDATE SET signing_token = excluded.signing_token;

-- name: DeleteWebhookToken :exec
DELETE FROM project_webhooks WHERE project_id = $1;

-- name: ListWebhookProjects :many
SELECT project_id FROM project_webhooks ORDER BY project_id;
