-- +goose Up
CREATE TABLE pod_admission (
    namespace text PRIMARY KEY,
    -- Empty during a quota cooldown. Otherwise the Pod attempting Create.
    holder text NOT NULL,
    until_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE pod_admission;
