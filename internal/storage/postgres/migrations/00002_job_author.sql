-- +goose Up
-- Each job serves one user: the author of its messages. Requests from
-- another user on the same target go to a job of their own, which runs
-- with that user's permissions.
ALTER TABLE jobs ADD COLUMN author text NOT NULL DEFAULT '';
UPDATE jobs SET author = (
    SELECT m.author FROM job_messages m WHERE m.job_id = jobs.id ORDER BY m.id LIMIT 1
)
WHERE EXISTS (SELECT 1 FROM job_messages m WHERE m.job_id = jobs.id);
ALTER TABLE jobs ALTER COLUMN author DROP DEFAULT;

DROP INDEX jobs_one_active_per_target;

-- At most one active job per target and author.
CREATE UNIQUE INDEX jobs_one_active_per_author
    ON jobs (project_id, target_kind, target_iid, author)
    WHERE status IN ('queued', 'running');

-- At most one running job per target, so two jobs never work on the same
-- issue or merge request at once.
CREATE UNIQUE INDEX jobs_one_running_per_target
    ON jobs (project_id, target_kind, target_iid)
    WHERE status = 'running';

-- +goose Down
DROP INDEX jobs_one_running_per_target;
DROP INDEX jobs_one_active_per_author;
CREATE UNIQUE INDEX jobs_one_active_per_target
    ON jobs (project_id, target_kind, target_iid)
    WHERE status IN ('queued', 'running');
ALTER TABLE jobs DROP COLUMN author;
