# Versioning

Two versions matter: the **contract version**, the `info.version` of the
vendored OpenAPI document, and the **SDK version**, the tag you pin.

## How a Gearbox release reaches this repository

1. Gearbox cuts a release and pushes `api/openapi.yaml` to the branch
   `spec-sync/vX.Y.Z` of this repository.
2. The branch push starts two workflows: a secret-free `prepare` that
   validates the branch and regenerates from `main`'s code after taking only
   `api/openapi.yaml` from it, and a `publish` that runs the default branch's
   definition, re-checks the result, and lands the spec, its record and the
   clients in one commit before opening a pull request.
3. CI checks the pull request; a maintainer merges it.

The same-commit invariant is the point: a commit in this repository never
carries a spec and a client that disagree. `just check-generated` regenerates
the client and fails on any diff, so `just check` guards the contract, its
provenance record and the generated code together.

## What the SDK version means

This repository's tags are `vX.Y.Z` and version both clients:

- the Go module version, `github.com/steadfast-ly/gearbox-sdk`;
- the Python distribution, `steadfast-gearbox`, whose version is declared in
  `python/pyproject.toml` and checked against the tag by the release workflow.

An SDK minor version adds capability; a patch fixes it. Because `/v1` is
additive and its enums are open (see [the API contract](contract.md)), a client
keeps working when the server moves ahead of it -- you upgrade to use a new
feature, not to stay connected.

## Pinning

Pin a tag, not a branch. The vendored `api/openapi.yaml` at that tag is the
exact contract the client was generated from, and `api.APIVersion()` reports it
at runtime.
