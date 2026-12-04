-- +goose Up
-- Set when this migration runs on a database no runtime set was ever stored
-- in: one that v0.1.0 (or nothing) ran on, whose replicas may still be
-- running beside this version, each on its own config.yaml. While it is
-- set, warm pools are left alone; a replica clears it once no other client
-- is connected as the service's database user (store.UpgradeGuard). A
-- database v0.2.0 ran on always has a runtime set and never gets it.
CREATE TABLE upgrade_guard (
    id     integer     PRIMARY KEY CHECK (id = 1),
    reason text        NOT NULL,
    since  timestamptz NOT NULL DEFAULT now()
);
INSERT INTO upgrade_guard (id, reason)
SELECT 1, 'migrated from before v0.2.0: no runtime set was stored'
WHERE NOT EXISTS (SELECT 1 FROM runtime_sets);

-- +goose Down
DROP TABLE upgrade_guard;
