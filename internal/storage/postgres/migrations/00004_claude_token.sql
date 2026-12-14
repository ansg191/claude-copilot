-- +goose Up
-- The SHA-256 of the job's token for the Claude proxy (internal/claudeproxy).
-- Only the hash is stored, so reading the table gives away no token.
ALTER TABLE jobs ADD COLUMN claude_token_sha256 bytea UNIQUE;

-- +goose Down
ALTER TABLE jobs DROP COLUMN claude_token_sha256;
