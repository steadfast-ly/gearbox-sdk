# Installing

Releases are tagged `vX.Y.Z`; pin a tag rather than a branch.

## Go

```sh
go get github.com/steadfast-ly/gearbox-sdk@vX.Y.Z
```

The module is `github.com/steadfast-ly/gearbox-sdk`. The client is the
`gearbox` package; `internal/gen` is generated from the vendored contract and
is not a public API. The contract is embedded in the module, so building
against it needs nothing from a Gearbox installation. See
[the Go guide](go.md).

## Python

```sh
pip install steadfast-gearbox
```

```python
import gearbox
```

Python 3.11 or newer. The pydantic-ai `Model` adapter is an optional extra:

```sh
pip install 'steadfast-gearbox[pydantic-ai]'
```

See [the Python guide](python.md).

## Checking the contract version

`api.APIVersion()` (Go) reports the `info.version` of the contract the client
was built from. See [the OpenAPI document](../reference/spec.md).
