-- +goose Up
ALTER TABLE project_webhook_secrets DROP CONSTRAINT IF EXISTS project_webhook_secrets_secret_key;
DELETE FROM project_webhook_secrets WHERE secret NOT LIKE 'whsec\_%' ESCAPE '\';

-- +goose Down
DELETE FROM project_webhook_secrets;
