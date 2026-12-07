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
release pipeline is in place. The Go and Python clients are generated from it
and ship in the first tagged release.

## Layout

| Path | What it is |
| --- | --- |
| `api/` | The vendored OpenAPI 3.1 contract, its provenance (`api/README.md`), and the `api` Go package that embeds it. |
| `python/` | The `steadfast-gearbox` distribution (import `gearbox`). |
| `docs/` | The mkdocs-material site; `docs/requirements.txt` pins its toolchain. |
| `tools/` | Build-time tools; `provenance` writes `api/README.md` for a vendored copy. Nothing here is a runtime dependency. |
| `scripts/` | The workflows' decision logic as shell: the spec-sync branch validator, the publish-side artifact checker and the PyPI upload plan, each replayed against fixtures by `just check`. |

The Go client package (`gearbox/`) lands with the first tagged release.

### Why this layout

- **The Go module is the repository root.** `go get github.com/steadfast-ly/gearbox-sdk`
  resolves without a subdirectory suffix, and one tag versions the module.
- **`api/` holds the contract and the package that embeds it.** Go's `embed`
  reads only files inside the package's directory, and Gearbox's release fixes
  the path at `api/openapi.yaml`; putting the package there embeds the file
  rather than copying it.
- **`python/` is a distribution root of its own.** Its build metadata and source
  tree stay out of the Go module's way, and the directory name is what
  `python -m build python/` expects.
- **`docs/` and `tools/`** keep the site and its build-time tools out of both
  packages.

## Development

```sh
just                    # list recipes
just check              # fmt-check, vet, the spec contract test, the race suite,
                        # build, licence sync, and the Python build/import check
just generate           # validate the contract (client regeneration lands with it)
just provenance v0.1.0  # rewrite api/README.md for a vendored copy
just docs-build         # mkdocs build --strict
just docs-serve         # live preview
```

`just check` is exactly what CI runs, and needs Go, `just` and `uv`. The
contract test fails when `api/openapi.yaml` is missing, is not OpenAPI 3.1,
drops an operation the clients use, or disagrees with its provenance record.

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
