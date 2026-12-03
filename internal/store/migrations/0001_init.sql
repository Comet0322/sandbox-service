-- +goose Up
CREATE TABLE sandboxes (
    id               text PRIMARY KEY,
    client           text        NOT NULL,
    runtime          text        NOT NULL,
    state            text        NOT NULL,
    reason           text        NOT NULL DEFAULT '',
    message          text        NOT NULL DEFAULT '',
    metadata         jsonb       NOT NULL DEFAULT '{}',
    env_sealed       bytea,
    idle_policy      jsonb,
    renewal_policy   jsonb,
    -- restore_snapshot is what the next incarnation unpacks: a pause's
    -- snapshot, or the snapshot a create named.
    restore_snapshot text,
    generation       integer     NOT NULL DEFAULT 0,
    pod              text,
    namespace        text,
    pod_ip           text,
    attempts         integer     NOT NULL DEFAULT 0,
    auto_pause       boolean     NOT NULL DEFAULT false,
    created_at       timestamptz NOT NULL,
    expires_at       timestamptz,
    paused_at        timestamptz,
    transition_at    timestamptz NOT NULL,
    last_activity_at timestamptz NOT NULL,
    renewed_at       timestamptz,
    op_owner         text,
    op_until         timestamptz,
    ended_at         timestamptz
);
CREATE INDEX sandboxes_state ON sandboxes (state);
CREATE INDEX sandboxes_client_state ON sandboxes (client, state);

CREATE TABLE pods (
    name             text PRIMARY KEY,
    namespace        text        NOT NULL,
    runtime          text        NOT NULL,
    hash             text        NOT NULL,
    -- sandbox_id is empty while the pod is warm.
    sandbox_id       text,
    generation       integer     NOT NULL DEFAULT 0,
    restore_snapshot text,
    -- phase: starting, ready, bound, deleting.
    phase            text        NOT NULL,
    ip               text,
    reason           text        NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL,
    ready_at         timestamptz
);
CREATE INDEX pods_runtime_phase ON pods (runtime, phase);
CREATE INDEX pods_sandbox ON pods (sandbox_id);

CREATE TABLE snapshots (
    id            text PRIMARY KEY,
    client        text        NOT NULL,
    runtime       text        NOT NULL,
    sandbox_id    text        NOT NULL,
    -- kind: client (taken on request, the client's) or pause (the sandbox's).
    kind          text        NOT NULL,
    name          text        NOT NULL DEFAULT '',
    -- state: Creating, Ready, Failed, Deleting.
    state         text        NOT NULL,
    reason        text        NOT NULL DEFAULT '',
    message       text        NOT NULL DEFAULT '',
    object_key    text        NOT NULL,
    size_bytes    bigint,
    sha256        text,
    created_at    timestamptz NOT NULL,
    transition_at timestamptz NOT NULL,
    expires_at    timestamptz,
    op_owner      text,
    op_until      timestamptz
);
CREATE INDEX snapshots_state ON snapshots (state);
CREATE INDEX snapshots_client ON snapshots (client);
CREATE INDEX snapshots_sandbox ON snapshots (sandbox_id);

CREATE TABLE idempotency (
    client     text        NOT NULL,
    key        text        NOT NULL,
    sandbox_id text        NOT NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (client, key)
);

-- +goose Down
DROP TABLE idempotency;
DROP TABLE snapshots;
DROP TABLE pods;
DROP TABLE sandboxes;
