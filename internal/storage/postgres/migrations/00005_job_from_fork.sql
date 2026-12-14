-- +goose Up
-- job.Job.FromFork: the job is on a merge request from a fork, so it must
-- never push. Jobs from before this column are merge requests of the
-- project itself as far as anyone knows; new ones always set it.
ALTER TABLE jobs ADD COLUMN from_fork boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE jobs DROP COLUMN from_fork;
