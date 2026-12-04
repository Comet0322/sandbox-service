# OpenSandbox's lifecycle API, as this service is checked against

`lifecycle-schemas.json` holds the response schemas of OpenSandbox's
lifecycle API (`specs/sandbox-lifecycle.yml`, OpenAPI 3.1, spec version
0.1.0), extracted by `gen/`: the component schemas as JSON Schema `$defs`
and, under `x-operations`, the schema of each operation's response per
status. Descriptions and examples are left out. `x-source` names the
upstream commit and the SHA-256 of the file it was read from.

Source: <https://github.com/alibaba/OpenSandbox>, Apache License 2.0,
at `4ecb90c0ae1872f5e8e2bb8d6dd56a4a3cb5f5ab` (the upstream the execd
security fork is built on).

Used by:

- `internal/api/schema_test.go`: every response body the API writes,
  rendered through the handlers' own types, must validate. Known
  deviations are listed there and must stay true.
- `test/sdk`: OpenSandbox's Python and Go SDKs parse those responses (CI,
  from a fake server) and the live service's (kind).

Regenerate when moving to another upstream (with the execd pin, ADR 0002):

```bash
rev=<upstream commit>
git -C ../opensandbox show "$rev:specs/sandbox-lifecycle.yml" >/tmp/lifecycle.yml
go run ./api/opensandbox/gen -rev "$rev" /tmp/lifecycle.yml >api/opensandbox/lifecycle-schemas.json
go test ./internal/api && test/sdk/fake.sh
```
