#!/usr/bin/env bash
# Decides which built artifacts still need uploading to PyPI.
#
# Prints one filename per line for the files to upload, and nothing when every
# file is already published byte-identically. Any other state is fatal: a PyPI
# version is immutable, so a partial or different upload must never be papered
# over.
#
# Usage: pypi-plan.sh <http-code> <body-file> <dist-dir>
set -euo pipefail

code="${1:?usage: pypi-plan.sh <http-code> <body-file> <dist-dir>}"
body="${2:?usage: pypi-plan.sh <http-code> <body-file> <dist-dir>}"
dist="${3:?usage: pypi-plan.sh <http-code> <body-file> <dist-dir>}"

case "$code" in
    404)
        for file in "$dist"/*; do basename "$file"; done
        exit 0
        ;;
    200) ;;
    *)
        echo "fatal: PyPI answered ${code}; refusing to publish blind" >&2
        exit 1
        ;;
esac

for file in "$dist"/*; do
    name="$(basename "$file")"
    want="$(sha256sum "$file" | cut -d' ' -f1)"
    got="$(jq -r --arg name "$name" '.urls[]? | select(.filename == $name) | .digests.sha256' "$body")"
    if [[ -z "$got" ]]; then
        echo "$name"
    elif [[ "$got" != "$want" ]]; then
        echo "fatal: PyPI already carries ${name} with sha256 ${got}; this build is ${want}" >&2
        exit 1
    fi
done
