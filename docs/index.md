# Gearbox SDK

Gearbox is an LLM gateway. It accepts a **Call** -- one model request -- and
runs it as a durable job, so the work continues without the client attached and
the result can be fetched later or replayed.

This repository holds the clients for Gearbox and this documentation site. The
clients are built from one file, the vendored OpenAPI contract at
[`api/openapi.yaml`](reference/spec.md):

- the **Go client**, `github.com/steadfast-ly/gearbox-sdk`,
- the **Python package**, `steadfast-gearbox` (import `gearbox`).

## The contract is the source

The document is not a description written after the fact. Gearbox's release
publishes it here, the `spec-sync` workflow regenerates the clients from it in
the same commit, and CI fails if the vendored contract and its provenance
record disagree. The regenerate-and-diff gate for the clients lands with them.
See [the API contract](concepts/contract.md) and
[versioning](concepts/versioning.md).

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

The contract is vendored and the release pipeline is in place. The Go and
Python clients are generated from it and ship in the first tagged release.
