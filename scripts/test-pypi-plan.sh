#!/usr/bin/env bash
# Replays scripts/pypi-plan.sh against fixtures: absent, all matching, partial,
# mismatched, and an unavailable index.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
plan="$here/pypi-plan.sh"
data="$here/testdata/pypi"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cp -r "$data/dist" "$tmp/dist"

wheel="steadfast_gearbox-0.1.0-py3-none-any.whl"
sdist="steadfast_gearbox-0.1.0.tar.gz"

expect() { # name, code, fixture, expected stdout
    local got
    if ! got="$("$plan" "$2" "$data/$3" "$tmp/dist")"; then
        echo "FAIL: $1: exited non-zero" >&2
        exit 1
    fi
    if [[ "$got" != "$4" ]]; then
        echo "FAIL: $1: staged [$got], want [$4]" >&2
        exit 1
    fi
    echo "ok: $1"
}

fatal() { # name, code, fixture, expected stderr
    local out
    if out="$("$plan" "$2" "$data/$3" "$tmp/dist" 2>&1)"; then
        echo "FAIL: $1: accepted" >&2
        exit 1
    fi
    grep -qF "$4" <<<"$out" || { echo "FAIL: $1: wrong message: $out" >&2; exit 1; }
    echo "ok: $1"
}

expect "nothing published" 404 none.json "${wheel}
${sdist}"
expect "all published" 200 match.json ""
expect "partial: sdist missing" 200 partial.json "${sdist}"
fatal "digest mismatch" 200 mismatch.json "already carries ${wheel}"
fatal "index unavailable" 503 unavailable.json "refusing to publish blind"

echo "pypi plan: all cases pass"
