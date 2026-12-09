-- +goose Up
-- The domains a sandbox may reach through the egress proxy, normalised; an
-- empty list reaches none.
ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS egress_domains jsonb NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE sandboxes DROP COLUMN IF EXISTS egress_domains;
