# Gearbox SDK.
#
# api/openapi.yaml is VENDORED from Gearbox's release and api/ embeds it.
# internal/gen is generated from it and is never hand-edited: `just generate` is
# the only sanctioned way to change it, and `just check-generated` fails the
# build when the committed code and the vendored spec disagree.

# Recipe arguments reach the shell as "$1", "$2", ... -- never as template
# interpolation -- so a branch-derived value cannot become shell syntax.
set positional-arguments

GO           := env_var_or_default("GO", "go")
PYTHON       := env_var_or_default("PYTHON", "python3")
DOCS_REQ     := "docs/requirements.txt"
# The pinned generator, resolved at runtime: whatever is on PATH, falling back
# to GOPATH/bin. `check-codegen-version` refuses to run against another version.
OAPI_CODEGEN := `command -v oapi-codegen 2>/dev/null || echo "$(go env GOPATH)/bin/oapi-codegen"`
OAPI_VERSION := "v2.8.0"
SPEC         := "api/openapi.yaml"
GEN_DIR      := "internal/gen"
GEN_FILE     := "internal/gen/client.gen.go"
PYGEN_REQ    := "tools/pygen/requirements.txt"
PYGEN_DIR    := "python/src/gearbox/_gen"
# Generated at docs-build time and never committed: the spec is the source, so
# a reference page that disagrees with it cannot exist.
DOCS_REF     := "docs/reference/api"
DOCS_PROBLEMS := "docs/problems"

# List the available recipes
default:
    @just --list

# Everything CI runs.
# Format check, vet, the spec contract test, the generated-client gate, the
# API-reference completeness test, the race suite, the exported-API golden, the
# build, the licence sync, the Python lint/type/test/floor/build gates, the
# script tests, and the live contract suite's packages compiled and linted
# (never run: it needs a server).
check: fmt-check vet spec-check check-generated docsgen-check api-check test build license-check python-check scripts-test contract-check

build:
    {{ GO }} build ./...

test:
    # Download the whole module graph: the docs harness builds snippets with GOPROXY=off.
    {{ GO }} mod download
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

# Install the pinned code generator
tools:
    {{ GO }} install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@{{ OAPI_VERSION }}

# The generator's output changes between releases, so `check-generated`
# compares committed code against whatever is on PATH. Assert the version
# before either target runs, so a newer generator is not mistaken for contract
# drift and an older one cannot hide it.
check-codegen-version:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ ! -x "{{ OAPI_CODEGEN }}" ]]; then
        echo "oapi-codegen not found; run 'just tools'" >&2
        exit 1
    fi
    found="$("{{ OAPI_CODEGEN }}" --version | tail -1)"
    if [[ "$found" != "{{ OAPI_VERSION }}" ]]; then
        echo "ERROR: oapi-codegen $found found, but this repo pins {{ OAPI_VERSION }}." >&2
        echo "       Run 'just tools' to install the pinned version." >&2
        exit 1
    fi

# Regenerate both clients from the vendored spec. specprep rewrites the two
# shapes oapi-codegen cannot type from this document as it is; the vendored
# file is never edited. The Python generator is a small checked-in tool; ruff
# formats its output so the committed bytes do not depend on the author.
generate: spec-contract check-codegen-version
    #!/usr/bin/env bash
    set -euo pipefail
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    {{ GO }} run ./tools/specprep -in {{ SPEC }} -out "$tmp/openapi.yaml"
    (cd {{ GEN_DIR }} && "{{ OAPI_CODEGEN }}" --config oapi-codegen.yaml "$tmp/openapi.yaml")
    gofmt -w {{ GEN_FILE }}
    uv run --quiet --with-requirements {{ PYGEN_REQ }} python tools/pygen/generate.py --spec {{ SPEC }} --out {{ PYGEN_DIR }}
    uv run --quiet --directory python ruff format --quiet "$PWD/{{ PYGEN_DIR }}"

# The gate. Regenerates into a scratch tree and diffs; a mismatch means either
# the spec was revendored without regenerating, or the generated file was
# hand-edited. Both are the same failure: the committed client no longer
# describes the committed contract.
check-generated: check-codegen-version
    #!/usr/bin/env bash
    set -euo pipefail
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    {{ GO }} run ./tools/specprep -in {{ SPEC }} -out "$tmp/openapi.yaml"
    mkdir -p "$tmp/out"
    cp {{ GEN_DIR }}/oapi-codegen.yaml "$tmp/out/"
    (cd "$tmp/out" && "{{ OAPI_CODEGEN }}" --config oapi-codegen.yaml "$tmp/openapi.yaml")
    gofmt -w "$tmp/out/client.gen.go"
    if ! diff -u {{ GEN_FILE }} "$tmp/out/client.gen.go" > "$tmp/drift.diff"; then
        echo "ERROR: {{ GEN_FILE }} does not match {{ SPEC }}." >&2
        echo "       Run 'just generate' and commit the result." >&2
        head -60 "$tmp/drift.diff"
        exit 1
    fi
    uv run --quiet --with-requirements {{ PYGEN_REQ }} python tools/pygen/generate.py --spec {{ SPEC }} --out "$tmp/py"
    uv run --quiet --directory python ruff format --quiet --config pyproject.toml "$tmp/py"
    for file in models.py problems.py __init__.py; do
        if ! diff -u "{{ PYGEN_DIR }}/$file" "$tmp/py/$file" > "$tmp/py-$file.diff"; then
            echo "ERROR: {{ PYGEN_DIR }}/$file does not match {{ SPEC }}." >&2
            echo "       Run 'just generate' and commit the result." >&2
            head -60 "$tmp/py-$file.diff"
            exit 1
        fi
    done
    echo "generated Go and Python clients match {{ SPEC }}"

# Rewrite the exported-API golden. Run this deliberately after a public change.
api-golden:
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p gearbox/testdata
    tmp="$(mktemp)"
    trap 'rm -f "$tmp"' EXIT
    {{ GO }} run ./tools/apigolden > "$tmp"
    mv "$tmp" gearbox/testdata/api.golden

# Fail when the exported API differs from the committed golden.
api-check:
    #!/usr/bin/env bash
    set -euo pipefail
    tmp="$(mktemp)"
    trap 'rm -f "$tmp"' EXIT
    {{ GO }} run ./tools/apigolden > "$tmp"
    diff -u gearbox/testdata/api.golden "$tmp"

# Rewrite api/README.md's provenance table for a vendored copy.
# The revision is Gearbox's release tag, or the commit of an untagged vendor;
# the date is the source commit's (`git log -1 --format=%cs`), so re-running a
# sync renders the same document. spec-sync runs this in the same commit.
provenance revision date:
    {{ GO }} run ./tools/provenance -revision "$1" -date "$2"

# python/ is a build root, so its licence is a copy of the repository's.
license-check:
    cmp -s LICENSE python/LICENSE || { echo "python/LICENSE differs from LICENSE" >&2; exit 1; }

# The Python gates: ruff (format and lint), mypy strict on the package, pytest
# on the default interpreter and on the 3.11 floor, then a wheel build/import.
python-check: python-lint python-types python-test python-floor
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

python-lint:
    uv run --quiet --directory python ruff format --check src tests
    uv run --quiet --directory python ruff check src tests

python-types:
    uv run --quiet --directory python mypy src/gearbox tests/typecheck_public.py

python-test:
    uv run --quiet --directory python pytest

python-floor:
    uv run --quiet --directory python --python 3.11 pytest

# The spec-sync and PyPI decision logic, replayed against fixtures.
scripts-test:
    scripts/test-spec-sync-prepare.sh
    scripts/test-spec-sync-publish-check.sh
    scripts/test-pypi-plan.sh
    scripts/test-contract-certs.sh

# ---------------------------------------------------------------------------
# The live contract suite (contract/README.md).
#
# contract-check is the server-free half: the stub's unit tests, the Go
# scenarios compiled, and the Python scenarios linted and type-checked.
# contract-test is the live run; it needs a running Gearbox and the stub, so it
# is never part of `check`. The suites fail, never skip, when the environment
# is incomplete.
# ---------------------------------------------------------------------------

# Compile and lint the live contract suite without a server
contract-check:
    #!/usr/bin/env bash
    set -euo pipefail
    (cd contract/stub && {{ GO }} vet ./... && {{ GO }} test -count=1 ./...)
    (cd contract/go && {{ GO }} vet ./...)
    (cd contract/python && uv run --quiet --project ../../python ruff format --check .)
    (cd contract/python && uv run --quiet --project ../../python ruff check .)
    (cd contract/python && uv run --quiet --project ../../python mypy .)
    (cd contract/python && uv run --quiet --project ../../python pytest test_support.py)

# Run the Go, Python and TypeScript live suites against GEARBOX_URL
contract-test:
    #!/usr/bin/env bash
    set -euo pipefail
    missing=()
    for name in GEARBOX_URL GEARBOX_KEY_SYNC GEARBOX_KEY_BULK GEARBOX_KEY_STREAM GEARBOX_STUB_URL; do
        if [[ -z "${!name:-}" ]]; then
            missing+=("$name")
        fi
    done
    if (( ${#missing[@]} > 0 )); then
        echo "contract-test: set ${missing[*]} to run the live contract suite (see contract/README.md)" >&2
        exit 1
    fi
    # The published examples are generated here, never committed, so the
    # published-example scenario cannot run against a stale copy.
    {{ GO }} run ./tools/docsgen -spec {{ SPEC }} -out {{ DOCS_REF }} -problems-out {{ DOCS_PROBLEMS }}
    (cd contract/go && {{ GO }} test -count=1 ./...)
    (cd contract/python && uv run --quiet --project ../../python pytest)
    if ! command -v node >/dev/null 2>&1; then
        echo "contract-test: node >= 22.6 is required for the TypeScript example" >&2
        exit 1
    fi
    node contract/ts/run.mjs

# Run the reference provider stub (contract/README.md)
contract-stub:
    (cd contract/stub && {{ GO }} run .)

# Start Postgres, GEARBOX_BIN and the stub, then run contract-test
contract-local:
    scripts/contract-local.sh

# Render the API reference from the vendored contract into the site source.
# The output is gitignored: `docs-build` and `docs-serve` regenerate it, so a
# stale copy can never be served.
docsgen:
    {{ GO }} run ./tools/docsgen -spec {{ SPEC }} -out {{ DOCS_REF }} -problems-out {{ DOCS_PROBLEMS }}

# Prove the generator covers every operation, schema and problem type, that
# every link resolves, and that the output is deterministic.
docsgen-check:
    {{ GO }} test -count=1 ./tools/docsgen

# Build the docs site exactly as CI does.
docs: docs-build

docs-build: docsgen
    uvx --with-requirements {{ DOCS_REQ }} mkdocs build --strict

docs-serve: docsgen
    uvx --with-requirements {{ DOCS_REQ }} mkdocs serve

# Fail when the built site renders the theme's source component, whose script
# fetches repository counters from api.github.com.
docs-assets-check:
    scripts/docs-assets-check.sh site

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
