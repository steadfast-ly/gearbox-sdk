# Gearbox SDK.
#
# api/openapi.yaml is VENDORED from Gearbox's release and api/ embeds it. The
# generated clients are never hand-edited: `just generate` is the only
# sanctioned way to regenerate them. The regenerate-and-diff gate that enforces
# that in CI lands with the generated client.

# Recipe arguments reach the shell as "$1", "$2", ... -- never as template
# interpolation -- so a branch-derived value cannot become shell syntax.
set positional-arguments

GO       := env_var_or_default("GO", "go")
PYTHON   := env_var_or_default("PYTHON", "python3")
DOCS_REQ := "docs/requirements.txt"

# List the available recipes
default:
    @just --list

# Everything CI runs.
# Format check, vet, the spec contract test, the race suite, the build, the
# licence sync, the Python build/import check, and the script tests.
check: fmt-check vet spec-check test build license-check python-check scripts-test

build:
    {{ GO }} build ./...

test:
    {{ GO }} test -race -count=1 ./...

vet:
    {{ GO }} vet ./...

fmt:
    gofmt -w .

fmt-check:
    #!/usr/bin/env bash
    set -euo pipefail
    unformatted="$(gofmt -l .)"
    if [ -n "$unformatted" ]; then
        echo "gofmt would change:"
        echo "$unformatted"
        exit 1
    fi

# The input contract: the dialect and the operations the clients use.
# `generate` runs this on an incoming spec BEFORE its provenance record is
# rewritten, so it must not require that record to be current.

# Validate the vendored contract's dialect and operations
spec-contract:
    {{ GO }} test -count=1 ./api -run 'TestVendoredSpec|TestSpecDeclares'

# The full contract gate: the input contract plus its provenance record.
# `just test` runs both as part of the suite.
spec-check: spec-contract
    {{ GO }} test -count=1 ./api -run 'TestProvenance'

# There is no generated output yet, so this validates the contract -- which is
# also what spec-sync runs on an incoming spec. The Go client (oapi-codegen)
# and the API reference pages extend this recipe when they land.

# Regenerate the clients from the vendored spec
generate: spec-contract
    @echo "api/openapi.yaml is valid; nothing is generated from it yet"

# Rewrite api/README.md's provenance table for a vendored copy.
# The revision is Gearbox's release tag, or the commit of an untagged vendor;
# the date is the source commit's (`git log -1 --format=%cs`), so re-running a
# sync renders the same document. spec-sync runs this in the same commit.
provenance revision date:
    {{ GO }} run ./tools/provenance -revision "$1" -date "$2"

# python/ is a build root, so its licence is a copy of the repository's.
license-check:
    cmp -s LICENSE python/LICENSE || { echo "python/LICENSE differs from LICENSE" >&2; exit 1; }

# The Python package must build, install, and report the version its metadata
# declares. PyPI versions are immutable, so this must fail here, not there.
python-check:
    #!/usr/bin/env bash
    set -euo pipefail
    declared="$("{{ PYTHON }}" -c 'import tomllib; print(tomllib.load(open("python/pyproject.toml", "rb"))["project"]["version"])')"
    out="$(mktemp -d)"
    trap 'rm -rf "$out"' EXIT
    uv build --quiet --out-dir "$out/dist" python/
    uv venv --quiet "$out/venv"
    uv pip install --quiet --python "$out/venv/bin/python" "$out/dist"/*.whl
    got="$("$out/venv/bin/python" -c 'import gearbox; print(gearbox.__version__)')"
    if [[ "$got" != "$declared" ]]; then
        echo "gearbox.__version__ = $got, python/pyproject.toml declares $declared" >&2
        exit 1
    fi
    echo "python package $got builds, imports, and matches its metadata"

# The spec-sync and PyPI decision logic, replayed against fixtures.
scripts-test:
    scripts/test-spec-sync-prepare.sh
    scripts/test-spec-sync-publish-check.sh
    scripts/test-pypi-plan.sh

# Build the docs site exactly as CI does.
docs: docs-build

docs-build:
    uvx --with-requirements {{ DOCS_REQ }} mkdocs build --strict

docs-serve:
    uvx --with-requirements {{ DOCS_REQ }} mkdocs serve

# ---------------------------------------------------------------------------
# Release
#
# A release is an ANNOTATED semver tag pushed to origin -- NOTHING releases on
# a merge to main. `.github/workflows/release.yaml` matches v* on tag push,
# builds the Python sdist and wheel, publishes to PyPI with trusted publishing,
# and attaches the wheel to the GitHub Release. The Go module is fetched from
# this repository at the same tag, so nothing is built for it.
#
# Tags are IMMUTABLE: the recipe refuses one that exists, and the release
# workflow refuses a tag whose version `python/pyproject.toml` does not
# declare. Repair a bad release by cutting the NEXT version.
#
# The tag targets origin/main's freshly-fetched HEAD, never the local checkout,
# so a stale or dirty worktree cannot release unpushed code.
#
# A tag target whose commit message carries a GitHub skip marker is REFUSED:
# GitHub applies those markers from the tagged commit's message to tag-push
# events, so such a tag never starts the Release workflow -- it burns silently.
# ---------------------------------------------------------------------------

# Cut release vX.Y.Z: verify, tag origin/main, push (the tag starts the build)
release version:
    #!/usr/bin/env bash
    set -euo pipefail
    v="$1"; v="${v#v}"
    if [[ ! "$v" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        echo "usage: just release X.Y.Z (got '$1')" >&2; exit 1
    fi

    git fetch origin
    target="$(git rev-parse origin/main)"

    # Read the version from the exact commit the tag will point at, never the
    # working tree: a stale checkout must not tag a version the commit does not
    # declare.
    declared="$(git show "${target}:python/pyproject.toml" \
        | "{{ PYTHON }}" -c 'import sys, tomllib; print(tomllib.load(sys.stdin.buffer)["project"]["version"])')"
    if [[ "$declared" != "$v" ]]; then
        echo "error: ${target:0:12} declares $declared, the tag would be v$v" >&2
        echo "       bump the version in one commit, land it, then release" >&2
        exit 1
    fi

    if git rev-parse -q --verify "refs/tags/v$v" > /dev/null \
       || git ls-remote --exit-code --tags origin "refs/tags/v$v" > /dev/null 2>&1; then
        echo "error: v$v already exists -- tags are immutable, cut the next version" >&2
        exit 1
    fi

    msg="$(git log -1 --format=%B "$target")"
    if grep -qiE '\[(skip ci|ci skip|no ci|skip actions|actions skip)\]' <<<"$msg"; then
        echo "error: the tag target's commit message suppresses tag workflows" >&2
        echo "       $(git log -1 --format='%h %s' "$target")" >&2
        echo "       land a workflow-eligible commit first, then re-run: just release $v" >&2
        exit 1
    fi

    echo "==> previous release: $(git tag --sort=-v:refname | head -1)"
    echo "==> v$v will tag origin/main:"
    git log -1 --oneline "$target"
    read -r -p "==> push tag v$v? [y/N] " answer
    [[ "$answer" == [yY]* ]] || { echo "aborted; nothing pushed"; exit 1; }
    git tag -a "v$v" -m "v$v" "$target"
    git push origin "v$v"
    echo "==> v$v pushed; the release workflow is running under GitHub Actions"
