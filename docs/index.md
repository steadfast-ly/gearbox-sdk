# Gearbox SDK

Gearbox is an LLM gateway. It accepts a **Call** -- one model request -- and
runs it as a durable job, so the work continues without the client attached and
the result can be fetched later or replayed.

This repository holds the clients for Gearbox and this documentation site. The
clients are built from one file, the vendored OpenAPI contract at
[`api/openapi.yaml`](reference/spec.md):

- the **Go client**, `github.com/steadfast-ly/gearbox-sdk/gearbox`,
- the **Python package**, `steadfast-gearbox` (import `gearbox`), a plain
  sync/async client plus a pydantic-ai `Model` adapter.

## The contract is the source

The document is not a description written after the fact. Gearbox's release
publishes it here, the `spec-sync` workflow regenerates the clients from it in
the same commit, and CI fails if the vendored contract and its provenance
record disagree. `just check-generated` regenerates both clients and fails on
any diff. See [the API contract](concepts/contract.md),
[versioning](concepts/versioning.md), [the Go guide](guides/go.md) and
[the Python guide](guides/python.md).

## Install

Releases are tagged `vX.Y.Z`; pin a tag.

```sh
go get github.com/steadfast-ly/gearbox-sdk@vX.Y.Z
```

```sh
pip install steadfast-gearbox
```

See [Installing](guides/installing.md) for requirements and versions.

## Status

The Go client is the `gearbox` package, generated from the vendored contract
and adding idempotency, credential attachment, open enums, sync/async handling
and Session cancel. The Python package is the same surface in a sync and an
async client, plus a pydantic-ai `Model` adapter that sends `output_schema` and
leaves repair to Gearbox.
