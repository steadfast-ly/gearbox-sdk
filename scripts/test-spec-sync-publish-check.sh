#!/usr/bin/env bash
# Replays scripts/spec-sync-publish-check.sh's refusals against a throwaway repo.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
check="$here/spec-sync-publish-check.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"

git init -q
git config user.email test@example.com
git config user.name test
git checkout -q -b main
git commit -q --allow-empty -m base
git update-ref refs/remotes/origin/main HEAD
base="$(git rev-parse HEAD)"
head="0123456789abcdef0123456789abcdef01234567"

outfile="$tmp/github-output"
rc=0
out=""

run() { # branch, head, artifact
    : > "$outfile"
    if GITHUB_OUTPUT="$outfile" "$check" "$1" "$2" "$3" >/dev/null 2>&1; then
        rc=0
    else
        rc=$?
    fi
    out="$(cat "$outfile")"
}

fail() { echo "FAIL: $1" >&2; exit 1; }

artifact() { # name
    local d="$tmp/$1"
    mkdir -p "$d/api" "$d/internal/gen"
    printf '%s\n' "$base" > "$d/base_sha"
    printf '%s\n' "$head" > "$d/head_sha"
    printf 'spec-sync/v1.2.3\n' > "$d/ref"
    printf 'v1.2.3\n' > "$d/version"
    printf 'api/openapi.yaml\napi/README.md\ninternal/gen/client.gen.go\n' > "$d/manifest.txt"
    printf 'spec\n' > "$d/api/openapi.yaml"
    printf 'readme\n' > "$d/api/README.md"
    printf 'generated\n' > "$d/internal/gen/client.gen.go"
    : > "$d/commit-body.txt"
    printf 'gearbox-release[bot] <gearbox-release@users.noreply.github.com>\n' > "$d/commit-author.txt"
    echo "$d"
}

expect_ok() { # name, branch, head, dir
    run "$2" "$3" "$4"
    [[ "$rc" == "0" ]] || fail "$1: exit ${rc}, want 0"
    grep -qxF 'version=v1.2.3' <<<"$out" || fail "$1: wrong output: ${out}"
    echo "ok: $1"
}

expect_refuse() { # name, branch, head, dir
    run "$2" "$3" "$4"
    [[ "$rc" != "0" ]] || fail "$1: accepted"
    echo "ok: $1 (refused)"
}

expect_ok "valid artifact" "spec-sync/v1.2.3" "$head" "$(artifact good)"
expect_refuse "head mismatch" "spec-sync/v1.2.3" "ffffffffffffffffffffffffffffffffffffffff" "$(artifact good)"

git commit -q --allow-empty -m advanced
git update-ref refs/remotes/origin/main HEAD
expect_refuse "main advanced past base" "spec-sync/v1.2.3" "$head" "$(artifact good)"
git update-ref refs/remotes/origin/main "$base"

bad_path="$(artifact bad-path)"
printf 'README.md\n' >> "$bad_path/manifest.txt"
printf 'evil\n' > "$bad_path/README.md"
expect_refuse "path outside the allowlist" "spec-sync/v1.2.3" "$head" "$bad_path"

# A path that equals a comment line in the allowlist must not match.
comment_path="$(head -n1 "$here/spec-sync-paths.txt")"
comment="$(artifact comment)"
printf '%s\n' "$comment_path" >> "$comment/manifest.txt"
printf 'evil\n' > "$comment/$comment_path"
expect_refuse "path equal to an allowlist comment" "spec-sync/v1.2.3" "$head" "$comment"

symlink="$(artifact symlink)"
rm "$symlink/api/openapi.yaml"
ln -s README.md "$symlink/api/openapi.yaml"
expect_refuse "symlink in the artifact" "spec-sync/v1.2.3" "$head" "$symlink"

escape="$(artifact escape)"
printf '../outside\n' >> "$escape/manifest.txt"
printf 'evil\n' > "$tmp/outside"
expect_refuse "path escaping the tree" "spec-sync/v1.2.3" "$head" "$escape"

nested="$(artifact nested)"
printf '[sk[skip ci]ip ci]\n' > "$nested/commit-body.txt"
expect_refuse "nested skip-CI marker in the body" "spec-sync/v1.2.3" "$head" "$nested"

skipchecks="$(artifact skipchecks)"
printf 'skip-checks: true\n' > "$skipchecks/commit-body.txt"
expect_refuse "skip-checks directive in the body" "spec-sync/v1.2.3" "$head" "$skipchecks"

author="$(artifact author)"
printf '[skip ci] <x@example.com>\n' > "$author/commit-author.txt"
expect_refuse "skip-CI marker in the author" "spec-sync/v1.2.3" "$head" "$author"

expect_refuse "bad branch" "spec-sync/1.2.3" "$head" "$(artifact good)"

echo "spec-sync publish check: all cases pass"
