# Installing

Install a released version and pin it exactly. Releases are tagged `vX.Y.Z`;
pin a tag rather than a branch.

## Go

Write the code that imports the SDK first:

```go
import "github.com/steadfast-ly/gearbox-sdk/gearbox"
```

Then start the module in a fresh directory (skip the `go mod init` line in an
existing module), fetch the release module, and tidy its dependencies:

```sh
go mod init <module>
go get github.com/steadfast-ly/gearbox-sdk@v0.2.0
go mod tidy
```

The code must import the SDK before `go mod tidy`: with no such import, `go mod
tidy` drops the requirement, and a later tidy resolves the import to the latest
release instead of your pinned version.

The module is `github.com/steadfast-ly/gearbox-sdk`. The client is the
`gearbox` package; `internal/gen` is generated from the vendored contract and
is not a public API. The contract is embedded in the module, so building
against it needs nothing from a Gearbox installation. See
[the Go guide](go.md).

## Python

```sh
pip install steadfast-gearbox==0.2.0
```

```python
import gearbox
```

The Python examples import `httpx` directly for CA trust; `httpx` is a runtime
dependency of `steadfast-gearbox`, so the install above provides it.

Python 3.11 or newer. The pydantic-ai `Model` adapter is an optional extra
from the same release:

```sh
pip install 'steadfast-gearbox[pydantic-ai]==0.2.0'
```

See [the Python guide](python.md).

## Agent skill

The site serves the skill file at
https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md and the OpenAPI
document at https://steadfast-ly.github.io/gearbox-sdk/openapi.yaml, built from
`main`: these URLs track the latest `main`, which matches the latest release
once the release is tagged. For a pinned copy, fetch from the release tag you
install:

- skill: https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/vX.Y.Z/skills/gearbox/SKILL.md
- OpenAPI: https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/vX.Y.Z/api/openapi.yaml

```sh
mkdir -p .claude/skills/gearbox
curl -fsSL \
  "https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md" \
  -o .claude/skills/gearbox/SKILL.md
```

See [For coding agents](agents.md) for project-level Claude Code, OpenCode and
Codex-style installs.

## Checking the contract version

`api.APIVersion()` (Go) reports the `info.version` of the contract the client
was built from. See [the OpenAPI document](../reference/spec.md).
