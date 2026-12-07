# gearbox-sdk

Clients for [Gearbox](https://steadfast-ly.github.io/gearbox-sdk/), the LLM
gateway that runs each Call -- one model request -- as a durable job.

| Package | Install |
| --- | --- |
| Go | `go get github.com/steadfast-ly/gearbox-sdk` |
| Python | `pip install steadfast-gearbox` (import `gearbox`) |

Documentation: **https://steadfast-ly.github.io/gearbox-sdk/**

## Status

The OpenAPI contract is vendored at [`api/openapi.yaml`](api/README.md) and the
Go client is generated from it into `internal/gen` and wrapped by the
`gearbox` package. The Python client ships in the first tagged release.

## Layout

| Path | What it is |
| --- | --- |
| `api/` | The vendored OpenAPI 3.1 contract, its provenance (`api/README.md`), and the `api` Go package that embeds it. |
| `gearbox/` | The Go client: auth, idempotency, credentials, sync/async, Session cancel and the re-exported schema types. |
| `internal/gen/` | Generated from `api/openapi.yaml` by `just generate`; never hand-edited. |
| `python/` | The `steadfast-gearbox` distribution (import `gearbox`). |
| `docs/` | The mkdocs-material site; `docs/requirements.txt` pins its toolchain. |
| `tools/` | Build-time tools; `provenance` writes `api/README.md` for a vendored copy and `specprep` prepares the contract for the generator. Nothing here is a runtime dependency. |
| `scripts/` | The workflows' decision logic as shell: the spec-sync branch validator, the publish-side artifact checker and the PyPI upload plan, each replayed against fixtures by `just check`. |

### Why this layout

- **The Go module is the repository root.** `go get github.com/steadfast-ly/gearbox-sdk`
  resolves without a subdirectory suffix, and one tag versions the module.
- **`api/` holds the contract and the package that embeds it.** Go's `embed`
  reads only files inside the package's directory, and Gearbox's release fixes
  the path at `api/openapi.yaml`; putting the package there embeds the file
  rather than copying it.
- **`gearbox/` is the public surface; `internal/gen` is generated.** The hand
  layer owns auth, idempotency, credentials, sync/async and Session cancel, and
  re-exports the schema types. `internal/gen` is never edited, and `just check`
  builds a `go/types` snapshot of every exported identifier of `./gearbox` —
  alias targets expanded, exported fields with their JSON tags and pointer-ness,
  value and pointer method sets, and constant values — and fails when it
  differs from `gearbox/testdata/api.golden`; `just api-golden` updates the
  golden deliberately.
- **`python/` is a distribution root of its own.** Its build metadata and source
  tree stay out of the Go module's way, and the directory name is what
  `python -m build python/` expects.
- **`docs/` and `tools/`** keep the site and its build-time tools out of both
  packages.

## Development

```sh
just                    # list recipes
just check              # fmt-check, vet, the spec contract test, the
                        # generated-client gate, the exported-API golden, the
                        # race suite, build, licence sync, and the Python
                        # build/import check
just tools              # install the pinned oapi-codegen
just generate           # regenerate internal/gen from api/openapi.yaml
just check-generated    # fail when internal/gen and the contract disagree
just api-check          # fail when the exported API differs from its golden
just api-golden         # rewrite the exported-API golden after a public change
just provenance v0.1.0  # rewrite api/README.md for a vendored copy
just docs-build         # mkdocs build --strict
just docs-serve         # live preview
```

`just check` is exactly what CI runs, and needs Go, `just`, `uv` and the pinned
generator (`just tools`). The contract test fails when `api/openapi.yaml` is
missing, is not OpenAPI 3.1, drops an operation the clients use, or disagrees
with its provenance record.

## Versioning

A Gearbox release pushes `api/openapi.yaml` to the branch `spec-sync/vX.Y.Z`;
the `spec-sync` workflow refreshes `api/README.md`, regenerates the clients, and
lands all of it in the same commit, then opens a pull request. This repository's
own tags (`vX.Y.Z`) version the Go module and the Python package together. See
[docs/concepts/versioning.md](docs/concepts/versioning.md).

## Licence

Apache-2.0 -- see [`LICENSE`](LICENSE).

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md). External contributions are not
accepted.
