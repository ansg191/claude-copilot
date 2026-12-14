-- +goose Up
-- Messages about pipelines that failed on the bot's own merge requests
-- (job.ReasonPipelineFailed), with the pipeline (job.Pipeline). A pipeline
-- gets at most one message, so a pipeline that fails again after a retry
-- does not start another fix.
ALTER TABLE job_messages
    DROP CONSTRAINT job_messages_reason_check,
    ADD CONSTRAINT job_messages_reason_check
        CHECK (reason IN ('mention', 'assigned', 'review_requested', 'pipeline_failed')),
    ADD COLUMN pipeline_id bigint,
    ADD COLUMN pipeline_attempt integer,
    ADD COLUMN pipeline_max_attempts integer,
    -- A pipeline failure has all three, and any other message none.
    ADD CONSTRAINT job_messages_pipeline_fields CHECK (
        (reason = 'pipeline_failed') = (pipeline_id IS NOT NULL)
        AND (pipeline_id IS NULL) = (pipeline_attempt IS NULL)
        AND (pipeline_id IS NULL) = (pipeline_max_attempts IS NULL)
    );

CREATE UNIQUE INDEX job_messages_one_per_pipeline ON job_messages (pipeline_id);

-- For counting a target's messages across its jobs (CountPipelineFixes).
CREATE INDEX jobs_target ON jobs (project_id, target_kind, target_iid);

-- +goose Down
DROP INDEX jobs_target;
DROP INDEX job_messages_one_per_pipeline;
DELETE FROM job_messages WHERE reason = 'pipeline_failed';
ALTER TABLE job_messages
    DROP CONSTRAINT job_messages_pipeline_fields,
    DROP COLUMN pipeline_id,
    DROP COLUMN pipeline_attempt,
    DROP COLUMN pipeline_max_attempts,
    DROP CONSTRAINT job_messages_reason_check,
    ADD CONSTRAINT job_messages_reason_check
        CHECK (reason IN ('mention', 'assigned', 'review_requested'));
