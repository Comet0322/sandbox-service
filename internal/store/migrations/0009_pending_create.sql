-- +goose Up
-- Null on legacy Pods and on acknowledged creates.
ALTER TABLE pods ADD COLUMN create_attempt text,
    ADD COLUMN observed_uid text,
    ADD COLUMN confirm_after timestamptz;

-- +goose Down
ALTER TABLE pods DROP COLUMN confirm_after,
    DROP COLUMN observed_uid, DROP COLUMN create_attempt;
