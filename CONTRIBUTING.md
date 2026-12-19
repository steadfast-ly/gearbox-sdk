# Contributing

External contributions are not accepted. This document is the maintainer
runbook: how the vendored contract arrives, and how a release is cut.

## The vendored contract

`api/openapi.yaml` is **not** edited here. Gearbox's release pushes it to the
branch `spec-sync/vX.Y.Z`; that push runs two workflows.

1. **prepare** (`.github/workflows/spec-sync.yaml`) is **secret-free** and
   read-only. A push event runs the workflow file from the pushed commit, and
   the push credential chooses that commit's parent, so this half cannot be the
   security boundary. It checks the ref and branch shape, copies only
   `api/openapi.yaml` from the pushed commit onto a checkout of `main` at a
   recorded base SHA, runs main's `just generate` and `just provenance`, and
   uploads the changed files as an artifact. Its gate is the input contract
   plus generation -- a spec that breaks handwritten client code is the PR's CI
   to judge.
2. **publish** (`.github/workflows/spec-sync-publish.yaml`) runs on
   `workflow_run`, so it executes the **default branch's** definition. It
   downloads the artifact by run id, re-checks the branch name, head SHA, base
   and every path itself, applies onto the recorded base (refusing if `main`
   has moved), and commits as the bot with
   `chore(spec): sync api/openapi.yaml from gearbox vX.Y.Z`. The incoming body
   is carried only when it carries no skip-CI directive, and the incoming
   author is a `Co-authored-by` trailer. It mints the spec-sync App token only after
   that, pushes with a lease, and opens or updates the pull request. The token
   travels in git's config environment, never argv.

`internal/gen/client.gen.go` is on `scripts/spec-sync-paths.txt`; when a
generated client adds a path, add it there too. Both workflows refuse anything
not on that list.

The token comes from a separate App with Contents and Pull requests write only
-- never the Renovate App's Workflows write, which a compromised spec push
could otherwise use to edit `.github/workflows/`.

Both spec-sync secrets are **environment secrets** of `spec-sync`, never
repository secrets. A push event runs the workflow file from the pushed commit,
so the push credential can replay any historical version of a push-triggered
workflow; the environment's deployment policy allows only `main`, and no
push-triggered run is a deployment from `main`, so none of them can read the
credential.

The App-token push re-triggers prepare once. The second run regenerates the
same output, publish finds the branch tip already carries it, and exits after
refreshing the pull request -- the content comparison, not a marker or an actor
name, is the recursion terminator. CI then runs on the pull request like any
other.

### A spec that breaks the clients

`prepare` exits **success** without an artifact whenever the branch is not the
shape the bot expects: more than one commit, a maintainer's tip, a path outside
the allowlist, an empty message, or a commit message carrying a skip-CI
directive. Publish then does nothing, and the branch is
judged by PR CI. That is the fix path: **fix on the spec-sync branch, then
squash-merge**. Never push the spec alone to `main`.

If the release's spec push itself fails, the Gearbox release summary carries
the manual remedy: copy `api/openapi.yaml` from the Gearbox checkout, run
`just generate` and
`just provenance vX.Y.Z "$(git log -1 --format=%cs <gearbox-sha>)"`, and commit
all of it in one commit on a branch.

`just check` fails when `api/README.md`'s SHA-256 or contract version disagrees
with `api/openapi.yaml`, so a hand edit, or a sync that forgot the provenance
step, is caught in CI. `just check-generated` is the regenerate-and-diff gate
for `internal/gen`: it regenerates into a scratch tree and fails on any diff.
`just api-check` rebuilds a `go/types` snapshot of every exported identifier of
`./gearbox` — alias targets expanded transitively, exported fields with JSON
tags and pointer-ness, value and pointer method sets, and constant values — and
diffs it against `gearbox/testdata/api.golden`, so a regeneration or a hand
edit that changes the exported API fails until `just api-golden` records it
deliberately.

## The live contract suite

`just check` proves the clients against a recorded contract. `just contract-test`
proves them against a running Gearbox and a provider it can dispatch to. It
never skips: an incomplete environment is a failed run that names what is
missing.

The suite reads `GEARBOX_URL`, `GEARBOX_CA_FILE` (optional),
`GEARBOX_KEY_SYNC` (an interactive Caller), `GEARBOX_KEY_BULK` (a bulk Caller
with `queue_depth: 1`) and `GEARBOX_STUB_URL`. [`contract/instance.yaml`][frag]
is the Instance fragment the two keys authenticate into: the Callers, the Alias
`contract` and the Deployment that points at the stub. The server must also run
with `GEARBOX_API_SESSION_CANCEL_BATCH=1`: the Session-cancel scenario counts
the cancel requests the client actually sends and fails when there is only one.
Run the two suites serially against one server; they share the bulk Caller's
single queue slot.

The scenarios live in `contract/go` and `contract/python`; the reference
provider stub lives in `contract/stub`. Both are separate Go modules, so the
ordinary `go test ./...` needs no server, and `just contract-check` (part of
`just check`) compiles, lints and type-checks them and runs the stub's unit
tests.
[`contract/README.md`][contract-readme] specifies the stub's behaviour and the
scenario list. The public repository owns both sides of the test contract: a
server build runs the stub from this repository rather than inventing its own.

For a local end-to-end run, `GEARBOX_BIN=/path/to/gearbox just contract-local`
starts Postgres, the binary and the stub, runs the suite, and tears everything
down.

[frag]: contract/instance.yaml
[contract-readme]: contract/README.md

## Release

A release is a tag on `origin/main`. Tags are immutable: repair a bad release
with the next patch version, never by moving a tag.

The first release, `0.2.0`, was cut after S3. Before the Python client
existed the distribution was an empty package, and publishing `0.1.0` would
have spent an immutable version on nothing.

```sh
just release 0.2.0
```

The recipe checks that `python/pyproject.toml` already declares `0.2.0`, that
the tag does not exist locally or on the remote, that the tagged commit's
message does not carry a GitHub skip marker (a tag on such a commit never starts
the Release workflow), tags `origin/main`'s HEAD, and pushes the tag.

The tag versions both packages:

- **Go** -- consumers fetch `github.com/steadfast-ly/gearbox-sdk@v0.2.0`; no
  artifacts are published.
- **Python** -- `release.yaml` creates the GitHub Release, builds the sdist and
  wheel, imports the wheel, publishes to PyPI with trusted publishing and
  attestations, and attaches both artifacts to the Release. A re-run is safe:
  the PyPI step is skipped only when the published digests match the build.

## Repository settings the owner creates once

| What | Value |
| --- | --- |
| PyPI trusted publisher | owner `steadfast-ly`, repository `gearbox-sdk`, workflow `release.yaml`, environment `pypi` |
| GitHub environment | `pypi` -- required reviewer; deployment tags limited to `v*` |
| GitHub environment | `spec-sync` -- deployment branches: `main` only; holds `SPEC_SYNC_APP_ID` and `SPEC_SYNC_APP_PRIVATE_KEY` |
| Tag ruleset | `v*` creation restricted to maintainers; the bypass list excludes the gearbox push PAT and both Apps |
| `main` ruleset | Pull request required, no force push, no direct push |
| Pages | Source: GitHub Actions |
| Repository secrets | `RENOVATE_APP_ID`, `RENOVATE_APP_PRIVATE_KEY` (Renovate only -- the spec-sync secrets belong to the `spec-sync` environment) |
| Renovate App permissions | Contents read+write, Pull requests read+write, Issues read+write, Workflows read+write, Metadata read |
| spec-sync App permissions | Contents read+write, Pull requests read+write, Metadata read -- and **not** Workflows read+write |

Both Apps are installed on this repository, and the secrets are repository
secrets -- they are not inherited from anywhere. They are separate on purpose:
`spec-sync` executes a branch written by the spec-push credential, so its token
must not be able to edit `.github/workflows/`.

On the Gearbox side, `SDK_SPEC_PUSH_TOKEN` is the credential that pushes the
`spec-sync/vX.Y.Z` branch here.
