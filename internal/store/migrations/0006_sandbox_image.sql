-- +goose Up
-- A sandbox's own image and entrypoint (an image_override client's); null
-- runs the runtime's workload.
ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS image jsonb;

-- +goose Down
ALTER TABLE sandboxes DROP COLUMN IF EXISTS image;
