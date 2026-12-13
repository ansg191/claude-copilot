-- +goose Up
-- Where on a merge request's diff a mention's thread is (job.DiffLine).
-- NULL means missing, as a nil field does in job.DiffLine. A thread on the
-- diff has at least one path, so a row with neither path is not on the diff.
ALTER TABLE job_messages
    ADD COLUMN diff_old_path text,
    ADD COLUMN diff_old_line bigint,
    ADD COLUMN diff_new_path text,
    ADD COLUMN diff_new_line bigint,
    -- A line without its file would be lost when read back.
    ADD CONSTRAINT job_messages_diff_old_line_has_path
        CHECK (diff_old_line IS NULL OR diff_old_path IS NOT NULL),
    ADD CONSTRAINT job_messages_diff_new_line_has_path
        CHECK (diff_new_line IS NULL OR diff_new_path IS NOT NULL);

-- +goose Down
ALTER TABLE job_messages
    DROP CONSTRAINT job_messages_diff_new_line_has_path,
    DROP CONSTRAINT job_messages_diff_old_line_has_path,
    DROP COLUMN diff_old_path,
    DROP COLUMN diff_old_line,
    DROP COLUMN diff_new_path,
    DROP COLUMN diff_new_line;
