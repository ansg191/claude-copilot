-- +goose Up
CREATE TABLE project_webhook_secrets (
    project_id bigint PRIMARY KEY,
    secret text NOT NULL
);

-- +goose Down
DROP TABLE project_webhook_secrets;
