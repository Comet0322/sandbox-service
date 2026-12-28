-- +goose Up
ALTER TABLE sandboxes ADD COLUMN revision bigint NOT NULL DEFAULT 1;

-- Cover every writer, including engine completion, failure and expiry.
-- +goose StatementBegin
CREATE FUNCTION advance_lifecycle_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.revision := OLD.revision + 1;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER advance_revision BEFORE UPDATE OF state, generation ON sandboxes
    FOR EACH ROW WHEN (OLD.state <> NEW.state OR OLD.generation <> NEW.generation)
    EXECUTE FUNCTION advance_lifecycle_revision();

CREATE TABLE lifecycle_terms (
    client text NOT NULL,
    scope text NOT NULL,
    term bigint NOT NULL CHECK (term > 0),
    PRIMARY KEY (client, scope)
);

-- Independent of both the sandbox and the one-day legacy key retention.
CREATE TABLE lifecycle_creates (
    client text NOT NULL,
    scope text NOT NULL,
    runtime text NOT NULL,
    request_key text NOT NULL,
    sandbox_id text NOT NULL,
    PRIMARY KEY (client, scope, runtime, request_key)
);

-- +goose Down
DROP TABLE lifecycle_creates;
DROP TABLE lifecycle_terms;
DROP TRIGGER advance_revision ON sandboxes;
DROP FUNCTION advance_lifecycle_revision();
ALTER TABLE sandboxes DROP COLUMN revision;
