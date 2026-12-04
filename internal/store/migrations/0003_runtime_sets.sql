-- +goose Up
-- The runtimes and execd every replica runs on, one row per version; the
-- highest version that a replica can read is what it runs (ADR 0005).
-- Rows are never changed: a rollback is a new version.
CREATE TABLE runtime_sets (
    version    bigint      PRIMARY KEY CHECK (version > 0),
    format     integer     NOT NULL CHECK (format > 0),
    digest     text        NOT NULL,
    document   jsonb       NOT NULL,
    written_by text        NOT NULL,
    written_at timestamptz NOT NULL DEFAULT now()
);

-- Warm pods created per runtime, for the per-minute bound across replicas.
CREATE TABLE warm_creations (
    runtime    text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX warm_creations_runtime_at ON warm_creations (runtime, created_at);

-- +goose Down
DROP TABLE warm_creations;
DROP TABLE runtime_sets;
