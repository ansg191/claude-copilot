-- +goose Up
-- One row per agent session on a target.
CREATE TABLE jobs (
    id            bigserial PRIMARY KEY,
    status        text NOT NULL DEFAULT 'queued'
                  CHECK (status IN ('queued', 'running', 'finishing', 'done', 'failed')),
    project_id    bigint NOT NULL,
    target_kind   text NOT NULL CHECK (target_kind IN ('issue', 'merge_request')),
    target_iid    bigint NOT NULL,
    project_path  text NOT NULL,
    clone_url     text NOT NULL,
    ref           text NOT NULL,
    source_branch text NOT NULL DEFAULT '',
    target_branch text NOT NULL DEFAULT '',
    summary       text,
    session_id    text,
    cost_usd      double precision,
    created_at    timestamptz NOT NULL DEFAULT now(),
    started_at    timestamptz,
    heartbeat_at  timestamptz,
    finished_at   timestamptz
);

-- At most one active job per target.
CREATE UNIQUE INDEX jobs_one_active_per_target
    ON jobs (project_id, target_kind, target_iid)
    WHERE status IN ('queued', 'running');

CREATE INDEX jobs_status_created_at ON jobs (status, created_at);

-- One row per request addressed to the bot: the trigger or a follow-up.
CREATE TABLE job_messages (
    id            bigserial PRIMARY KEY,
    job_id        bigint NOT NULL REFERENCES jobs (id),
    delivery_id   text UNIQUE, -- nullable; NULLs never collide
    reason        text NOT NULL CHECK (reason IN ('mention', 'assigned', 'review_requested')),
    author        text NOT NULL,
    body          text NOT NULL DEFAULT '',
    note_id       bigint NOT NULL DEFAULT 0,
    discussion_id text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    delivered_at  timestamptz
);

CREATE INDEX job_messages_job_id_delivered_at ON job_messages (job_id, delivered_at);

-- +goose Down
DROP TABLE job_messages;
DROP TABLE jobs;
