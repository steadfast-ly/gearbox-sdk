# Installing

Gearbox SDK has no tagged release yet; install from this pinned commit.
Release installs (`@vX.Y.Z`, PyPI `steadfast-gearbox`) apply from the first
release.

## Go

```sh
go get github.com/steadfast-ly/gearbox-sdk@ec0427121e290111c591efa4e16841621798b713
```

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

No tagged release yet. Pin the skill file to the commit you installed — the
commit SHA from `git ls-remote https://github.com/steadfast-ly/gearbox-sdk refs/heads/main`
while pre-release, or a release tag once one exists — replacing `<commit>`:

```sh
mkdir -p .claude/skills/gearbox
curl -fsSL \
  "https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/<commit>/skills/gearbox/SKILL.md" \
  -o .claude/skills/gearbox/SKILL.md
```

See [For coding agents](agents.md) for project-level Claude Code, OpenCode and
Codex-style installs.

## Checking the contract version

`api.APIVersion()` (Go) reports the `info.version` of the contract the client
was built from. See [the OpenAPI document](../reference/spec.md).
