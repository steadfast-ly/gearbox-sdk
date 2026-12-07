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
| Source revision | `60c77e817b1493e5200b0e82a67b126ddc916c63` |
| Source path | `api/openapi.yaml` |
| SHA-256 | `f62ad20d7aa33bab3ad670ecf0f13acad4077b11a075b3cefe0d881775f3e4a4` |
| Contract version | `0.1.0` |
| Vendored on | 2026-12-07 |
