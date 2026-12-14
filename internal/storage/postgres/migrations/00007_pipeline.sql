-- +goose Up
-- job.Message.PipelineID: the failed pipeline of a pipeline_failed message,
-- 0 for every other message. A message that has one always starts a new
-- job: another failure of the same merge request means the fix did not
-- work, and the count of these jobs is the retry cap.
ALTER TABLE job_messages ADD COLUMN pipeline_id bigint NOT NULL DEFAULT 0;

ALTER TABLE job_messages DROP CONSTRAINT job_messages_reason_check;
ALTER TABLE job_messages ADD CONSTRAINT job_messages_reason_check
    CHECK (reason IN ('mention', 'assigned', 'review_requested', 'pipeline_failed'));

-- +goose Down
ALTER TABLE job_messages DROP CONSTRAINT job_messages_reason_check;
ALTER TABLE job_messages ADD CONSTRAINT job_messages_reason_check
    CHECK (reason IN ('mention', 'assigned', 'review_requested'));
ALTER TABLE job_messages DROP COLUMN pipeline_id;
