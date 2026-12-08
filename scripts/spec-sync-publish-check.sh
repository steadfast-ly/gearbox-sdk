#!/usr/bin/env bash
# Re-validates the prepared artifact in the credentialed publish workflow.
#
# The push event's workflow file is untrusted, so nothing the prepare run
# decided is taken on trust: the branch, the head SHA, the base, every path and
# every file are checked again here, and the carried body and author are
# refused if they could smuggle a skip-CI directive into the bot commit.
#
# Usage: spec-sync-publish-check.sh <branch> <expected-head-sha> <artifact-dir>
# Emits version=<vX.Y.Z> on success.
set -euo pipefail

branch="${1:-}"
head="${2:-}"
out="${3:-}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
paths="$here/spec-sync-paths.txt"
# shellcheck source=scripts/spec-sync-allowlist.sh
source "$here/spec-sync-allowlist.sh"
skip_ci='\[(skip ci|ci skip|no ci|skip actions|actions skip)\]|skip-checks: ?true'

fail() {
    echo "refusing: $1" >&2
    exit 1
}

emit() {
    if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
        echo "$1" >> "$GITHUB_OUTPUT"
    else
        echo "$1"
    fi
}

[[ "$branch" =~ ^spec-sync/v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "branch '${branch}' is not spec-sync/vX.Y.Z"
[[ -n "$head" ]] || fail "the triggering run has no head SHA"
[[ -d "$out" ]] || fail "no artifact directory"

[[ "$(cat "$out/head_sha")" == "$head" ]] \
    || fail "artifact head $(cat "$out/head_sha") is not the triggering head ${head}"
[[ "$(cat "$out/ref")" == "$branch" ]] \
    || fail "artifact ref $(cat "$out/ref") is not ${branch}"
version="$(cat "$out/version")"
[[ "$version" == "v${branch#spec-sync/v}" ]] \
    || fail "artifact version ${version} does not match ${branch}"

base="$(cat "$out/base_sha")"
current="$(git rev-parse origin/main)"
[[ "$base" == "$current" ]] \
    || fail "origin/main moved past the artifact base (${base:0:12} -> ${current:0:12}); re-run the Spec sync (prepare) workflow so it regenerates on the new main"

# The body and author are copied into the bot commit. A skip-CI directive in
# either would suppress the PR's CI and the re-trigger, so they are refused
# rather than stripped.
for file in commit-body.txt commit-author.txt; do
    [[ -f "$out/$file" ]] || fail "the artifact has no ${file}"
done
if grep -Eiq "$skip_ci" "$out/commit-body.txt" "$out/commit-author.txt"; then
    fail "the artifact carries a skip-CI directive"
fi

test -s "$out/manifest.txt" || fail "the artifact carries no files"
grep -qxF 'api/openapi.yaml' "$out/manifest.txt" \
    || fail "the artifact does not carry api/openapi.yaml"

allowed="$(allowlist "$paths")"
while IFS= read -r path; do
    case "$path" in
        /*|*..*) fail "path '${path}' is absolute or escapes the tree" ;;
    esac
    grep -qxF "$path" <<<"$allowed" || fail "path '${path}' is not on the publish allowlist"
    [[ -f "$out/$path" && ! -L "$out/$path" ]] \
        || fail "path '${path}' is not a regular file in the artifact"
done < "$out/manifest.txt"

emit "version=${version}"
echo "ok: ${branch} at ${head:0:12}, base ${base:0:12}"
