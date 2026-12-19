# api/

`openapi.yaml` is the Gearbox API contract, vendored verbatim from the Gearbox
repository and licensed under this repository's Apache-2.0 licence. Hand edits
are overwritten by the next sync; the file changes only through a Gearbox
release (see [Versioning](../docs/concepts/versioning.md)).

`spec.go` embeds the document so a client can report the contract it was
generated from, and `spec_test.go` fails the build when the vendored file is
missing, is not OpenAPI 3.1, drops an operation the clients use, or disagrees
with the provenance table below.

## Provenance

Written by `just provenance <revision> <date>`, which `spec-sync` runs in the
same commit as the file. For a release the revision is Gearbox's tag; the
initial vendor records the commit because no tag carried it yet. The date is
the source commit's, never the wall clock, so re-running a sync renders the same
document. `just check` fails if the SHA-256 or contract version here disagrees
with `openapi.yaml`.

| Field | Value |
| --- | --- |
| Source repository | `steadfast-ly/gearbox` |
| Source revision | `v0.3.0` |
| Source path | `api/openapi.yaml` |
| SHA-256 | `92aa960c57c26170b61b183ec612d5cade78499c9ca68917bb1ac9afe47129c4` |
| Contract version | `0.1.0` |
| Vendored on | 2026-12-19 |
