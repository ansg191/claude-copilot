-- +goose Up
-- The webhooks claude-copilot added to projects where the bot is a
-- Developer or above. signing_token is the webhook's signing token
-- ("whsec_..."). It is stored as is, not hashed, because checking a
-- delivery's signature needs the token itself.
CREATE TABLE project_webhooks (
    project_id    bigint PRIMARY KEY,
    signing_token text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE project_webhooks;
