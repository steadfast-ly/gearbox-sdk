# Installing

Gearbox SDK has no tagged release yet; install from this pinned commit.
Release installs (`@vX.Y.Z`, PyPI `steadfast-gearbox`) apply from the first
release.

## Go

Write the code that imports the SDK first:

```go
import "github.com/steadfast-ly/gearbox-sdk/gearbox"
```

Then start the module in a fresh directory (skip the `go mod init` line in an
existing module), fetch the pinned module, and tidy its dependencies:

```sh
go mod init <module>
go get github.com/steadfast-ly/gearbox-sdk@ec0427121e290111c591efa4e16841621798b713
go mod tidy
```

The code must import the SDK before `go mod tidy`: with no such import, `go mod
tidy` removes the requirement, and a later tidy resolves the import to the
branch tip instead of the pin.

The module is `github.com/steadfast-ly/gearbox-sdk`. The client is the
`gearbox` package; `internal/gen` is generated from the vendored contract and
is not a public API. The contract is embedded in the module, so building
against it needs nothing from a Gearbox installation. See
[the Go guide](go.md).

## Python

```sh
pip install "steadfast-gearbox @ git+https://github.com/steadfast-ly/gearbox-sdk@ec0427121e290111c591efa4e16841621798b713#subdirectory=python"
```

```python
import gearbox
```

The Python examples import `httpx` directly for CA trust; `httpx` is a runtime
dependency of `steadfast-gearbox`, so the install above provides it.

Python 3.11 or newer. The pydantic-ai `Model` adapter is an optional extra
from the same pinned commit:

```sh
pip install "steadfast-gearbox[pydantic-ai] @ git+https://github.com/steadfast-ly/gearbox-sdk@ec0427121e290111c591efa4e16841621798b713#subdirectory=python"
```

See [the Python guide](python.md).

## From a release (not available yet)

Releases are tagged `vX.Y.Z`; pin a tag rather than a branch.

### Go

```sh
go get github.com/steadfast-ly/gearbox-sdk@vX.Y.Z
```

### Python

```sh
pip install steadfast-gearbox
```

The pydantic-ai extra from a release is:

```sh
pip install 'steadfast-gearbox[pydantic-ai]'
```

## Agent skill

The site serves the skill file at
https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md and the OpenAPI
document at https://steadfast-ly.github.io/gearbox-sdk/openapi.yaml, matching
this page's pinned SDK. No tagged release exists yet: these URLs track the
pinned pre-release SDK. After the first release, pin to the release tag
instead of `main`.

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
