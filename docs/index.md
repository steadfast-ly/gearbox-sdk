# Gearbox SDK

Gearbox is an LLM gateway. It accepts a **Call** — one model request — and runs
it as a durable job, so the work continues without the client attached and the
result can be fetched later or replayed.

Applications call Gearbox instead of a model provider. Gearbox chooses the
provider and model, retries and falls over between models, validates and
repairs structured output, enforces idempotency, and accounts for cost.

This site documents the Gearbox API and the two clients in this repository:

- the **Go client**, `github.com/steadfast-ly/gearbox-sdk/gearbox`;
- the **Python package**, `steadfast-gearbox` (import `gearbox`), a sync and
  async client plus a pydantic-ai `Model` adapter.

Both are generated from one OpenAPI 3.1 contract, vendored at
[`api/openapi.yaml`](reference/spec.md). The [API reference](reference/api/index.md)
is rendered from that contract when the site is built.

## Who it is for

- **Application teams moving off a direct provider SDK.** [Adopting
  Gearbox](guides/adopting.md) maps an existing request to a `CallRequest`,
  shows what to delete, and covers idempotency and per-tenant credentials.
- **Go services.** [The Go guide](guides/go.md) covers the client, its
  constructors and its compiled examples.
- **Python services and pydantic-ai agents.** [The Python guide](guides/python.md)
  covers the sync and async clients and the `GearboxModel` adapter.
- **HTTP integrators.** [The API reference](reference/api/index.md) documents
  every Caller endpoint, schema and problem type.

## Start here

1. [Quickstart](guides/quickstart.md) — make your first Call in Go or Python.
2. [For coding agents](guides/agents.md) — point an agent at the docs and the
   shipped skill file.
3. [Environments](guides/environments.md) — one Instance per environment and
   how previews are admitted.
4. [Kubernetes](guides/kubernetes.md) — call from a pod with a projected
   ServiceAccount token and the Instance CA.
5. [Trusting a private CA](guides/private-ca.md) — configure Go, Python,
   Node/TypeScript and curl for a private certificate.
6. [Getting admitted](guides/getting-admitted.md) — request access to an
   Instance and learn what comes back.
7. [Static keys](guides/static-keys.md) — authenticate from outside the
   cluster.
8. [Other languages (HTTP)](guides/http.md) — the raw flow in curl and
   TypeScript.
9. [Troubleshooting](guides/troubleshooting.md) — diagnose connection, auth
   and Call failures.

## The contract is the source

The document is not a description written after the fact. Gearbox's release
publishes it here, the `spec-sync` workflow regenerates the clients from it in
the same commit, and CI fails if the vendored contract and its provenance
record disagree. `just check-generated` regenerates both clients and fails on
any diff; `just docsgen-check` proves the generated reference covers every
operation, schema and problem type. See [the API contract](concepts/contract.md)
and [versioning](concepts/versioning.md).

## Install

See [Installing](guides/installing.md) for the pinned-commit commands and the
release commands that apply from the first release.
