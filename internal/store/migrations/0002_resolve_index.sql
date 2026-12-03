-- +goose Up
-- GET /v1/resolve looks a sandbox up by its pod address on every call.
CREATE INDEX sandboxes_namespace_pod_ip ON sandboxes (namespace, pod_ip) WHERE pod_ip IS NOT NULL;

-- +goose Down
DROP INDEX sandboxes_namespace_pod_ip;
