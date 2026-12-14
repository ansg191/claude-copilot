-- +goose Up
CREATE TABLE project_webhook_secrets (
    project_id bigint PRIMARY KEY,
    secret text NOT NULL UNIQUE
);

-- +goose Down
DROP TABLE project_webhook_secrets;
