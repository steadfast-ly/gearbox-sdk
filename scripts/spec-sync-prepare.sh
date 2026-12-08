#!/usr/bin/env bash
# Validates an incoming spec-sync branch and records what publish needs.
#
# This runs in the SECRET-FREE prepare workflow, from the pushed commit's own
# workflow file -- so it is not the security boundary. The publish workflow
# (default-branch definition, environment-scoped credential) re-checks
# everything and holds the token.
#
# Usage: spec-sync-prepare.sh <ref-name> <head-sha>
#
# Emits to $GITHUB_OUTPUT (or stdout when unset):
#   proceed=true|false, reason=..., base_sha=..., version=...
#
# Exit 0 for "nothing to publish" (a branch the bot does not expect, which is
# judged by PR CI instead). Nothing here refuses: without a secret there is
# nothing to protect, and a branch based on an older main is simply regenerated
# on the current one.
set -euo pipefail

ref="${1:-}"
sha="${2:-}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
paths="$here/spec-sync-paths.txt"
# shellcheck source=scripts/spec-sync-allowlist.sh
source "$here/spec-sync-allowlist.sh"
release_identity="gearbox-release@users.noreply.github.com"
# Matched case-insensitively against the whole incoming message. The body is
# carried into the bot commit, so a marker must stop the sync rather than be
# stripped: stripping `[sk[skip ci]ip ci]` would produce `[skip ci]`.
skip_ci='\[(skip ci|ci skip|no ci|skip actions|actions skip)\]|skip-checks: ?true'

emit() {
    if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
        echo "$1" >> "$GITHUB_OUTPUT"
    else
        echo "$1"
    fi
}

skip() { # reason
    echo "notice: ${ref}: $1; nothing to publish" >&2
    emit "proceed=false"
    emit "reason=$1"
    exit 0
}

if [[ ! "$ref" =~ ^spec-sync/v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    skip "not a spec-sync/vX.Y.Z branch"
fi

if [[ -z "$sha" ]] || ! git cat-file -e "${sha}^{commit}" 2>/dev/null; then
    skip "the pushed head is not a commit in this checkout"
fi

# One read of origin/main: it is both the base this artifact is generated on and
# the tree the worktree is left at, so a main that moves mid-run cannot make the
# record disagree with the bytes.
base="$(git rev-parse origin/main)"

commits="$(git rev-list --count "${base}..${sha}")"
if [[ "$commits" != "1" ]]; then
    skip "${commits} commits on top of origin/main, want exactly 1"
fi

author_email="$(git log -1 --format=%ae "$sha")"
author_name="$(git log -1 --format=%an "$sha")"
if [[ "$author_email" != "$release_identity" && "$author_name" != "gearbox-release[bot]" ]]; then
    skip "the tip is not authored by the gearbox release identity"
fi

message="$(git log -1 --format=%B "$sha")"
if [[ -z "${message//[[:space:]]/}" ]]; then
    skip "the tip has an empty commit message"
fi
if grep -Eiq "$skip_ci" <<<"$message"; then
    skip "the commit message carries a skip-CI directive"
fi

changed="$(git diff --name-only "${base}..${sha}")"
if ! grep -qxF 'api/openapi.yaml' <<<"$changed"; then
    skip "the commit does not change api/openapi.yaml"
fi

allowed="$(allowlist "$paths")"
while IFS= read -r path; do
    [[ -z "$path" ]] && continue
    if ! grep -qxF "$path" <<<"$allowed"; then
        skip "${path} is not a path this workflow may publish"
    fi
done <<<"$changed"

# Leave the worktree at exactly the recorded base: the workflow copies the spec
# onto this tree and generates from it.
git checkout -q --detach "$base"

version="${ref#spec-sync/}"
echo "ok: ${ref} is one commit on ${base:0:12} touching only allowlisted paths" >&2
emit "proceed=true"
emit "base_sha=${base}"
emit "version=${version}"
