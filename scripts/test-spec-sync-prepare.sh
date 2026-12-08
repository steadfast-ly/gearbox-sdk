#!/usr/bin/env bash
# Replays scripts/spec-sync-prepare.sh's decisions against a throwaway repo.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
check="$here/spec-sync-prepare.sh"
tmp="$(mktemp -d)"
outdir="$(mktemp -d)"
trap 'rm -rf "$tmp" "$outdir"' EXIT
cd "$tmp"

git init -q
git config user.email test@example.com
git config user.name test
git checkout -q -b main
mkdir -p api
printf 'openapi: 3.1.0\n' > api/openapi.yaml
git add -A
git commit -qm base
git update-ref refs/remotes/origin/main HEAD
base="$(git rev-parse HEAD)"

outfile="$outdir/github-output"
rc=0
out=""

run() { # ref, sha
    : > "$outfile"
    if GITHUB_OUTPUT="$outfile" "$check" "$1" "$2" >/dev/null 2>&1; then
        rc=0
    else
        rc=$?
    fi
    out="$(cat "$outfile")"
}

fail() { echo "FAIL: $1" >&2; exit 1; }

expect_skip() { # name, ref, sha
    run "$2" "$3"
    [[ "$rc" == "0" ]] || fail "$1: exit ${rc}, want 0"
    grep -qxF 'proceed=false' <<<"$out" || fail "$1: did not skip: ${out}"
    grep -q '^reason=' <<<"$out" || fail "$1: no reason"
    echo "ok: $1 (skipped)"
}

expect_go() { # name, ref, sha
    run "$2" "$3"
    [[ "$rc" == "0" ]] || fail "$1: exit ${rc}, want 0"
    grep -qxF 'proceed=true' <<<"$out" || fail "$1: did not proceed: ${out}"
    grep -qxF "base_sha=${base}" <<<"$out" || fail "$1: wrong base: ${out}"
    grep -qxF 'version=v1.2.3' <<<"$out" || fail "$1: wrong version: ${out}"
    [[ "$(git rev-parse HEAD)" == "$base" ]] || fail "$1: worktree is not at the recorded base"
    echo "ok: $1"
}

bot_commit() { # message
    git checkout -q -B work "$base"
    printf 'openapi: 3.1.0\n# %s\n' "${1//[^a-z]/}" > api/openapi.yaml
    git add -A
    git -c user.name="gearbox-release[bot]" \
        -c user.email=gearbox-release@users.noreply.github.com \
        commit -qm "$1"
    git rev-parse HEAD
}

expect_skip "bad ref shape" "spec-sync/1.2.3" "$(bot_commit a)"
expect_go "one commit touching the spec" "spec-sync/v1.2.3" "$(bot_commit b)"

git checkout -q -B work "$base"
printf 'openapi: 3.1.0\n# c1\n' > api/openapi.yaml
git -c user.name="gearbox-release[bot]" -c user.email=gearbox-release@users.noreply.github.com \
    commit -qam one
printf 'openapi: 3.1.0\n# c2\n' > api/openapi.yaml
git -c user.name="gearbox-release[bot]" -c user.email=gearbox-release@users.noreply.github.com \
    commit -qam two
expect_skip "two commits" "spec-sync/v1.2.3" "$(git rev-parse HEAD)"

git checkout -q -B work "$base"
printf 'openapi: 3.1.0\n# d\n' > api/openapi.yaml
printf 'evil\n' > README.md
git add -A
git -c user.name="gearbox-release[bot]" -c user.email=gearbox-release@users.noreply.github.com \
    commit -qm extra
expect_skip "unlisted extra path" "spec-sync/v1.2.3" "$(git rev-parse HEAD)"

# A path that equals a comment line in the allowlist must not match.
comment_path="$(head -n1 "$here/spec-sync-paths.txt")"
git checkout -q -B work "$base"
printf 'openapi: 3.1.0\n# e\n' > api/openapi.yaml
printf 'evil\n' > "$comment_path"
git add -A
git -c user.name="gearbox-release[bot]" -c user.email=gearbox-release@users.noreply.github.com \
    commit -qm comment-path
expect_skip "path equal to an allowlist comment" "spec-sync/v1.2.3" "$(git rev-parse HEAD)"

git checkout -q -B work "$base"
printf 'provenance\n' > api/README.md
git add -A
git -c user.name="gearbox-release[bot]" -c user.email=gearbox-release@users.noreply.github.com \
    commit -qm nospec
expect_skip "no spec change" "spec-sync/v1.2.3" "$(git rev-parse HEAD)"

git checkout -q -B work "$base"
printf 'openapi: 3.1.0\n# f\n' > api/openapi.yaml
git add -A
git -c user.name="Maintainer" -c user.email=maintainer@example.com commit -qm maintainer
expect_skip "maintainer-authored tip" "spec-sync/v1.2.3" "$(git rev-parse HEAD)"

git checkout -q -B work "$base"
printf 'openapi: 3.1.0\n# empty\n' > api/openapi.yaml
git add -A
git -c user.name="gearbox-release[bot]" -c user.email=gearbox-release@users.noreply.github.com \
    commit -q --allow-empty-message -m ""
expect_skip "empty commit message" "spec-sync/v1.2.3" "$(git rev-parse HEAD)"

# A nested marker would survive a single strip pass and become `[skip ci]`.
expect_skip "nested skip-CI marker" "spec-sync/v1.2.3" \
    "$(bot_commit $'chore(spec): sync\n\n[sk[skip ci]ip ci]')"
expect_skip "skip-checks directive" "spec-sync/v1.2.3" \
    "$(bot_commit $'chore(spec): sync\n\nskip-checks: true')"

# The bot's own commit (the re-trigger) must proceed.
expect_go "bot-authored tip" "spec-sync/v1.2.3" "$(bot_commit bot)"

# A branch based on an older main is regenerated on the current one: the
# recorded base is origin/main, and the worktree is left exactly there.
git checkout -q -B advanced "$base"
git -c user.name=test -c user.email=test@example.com commit -q --allow-empty -m "main advanced"
git update-ref refs/remotes/origin/main HEAD
advanced="$(git rev-parse HEAD)"
old_sha="$(bot_commit old-base)"
run "spec-sync/v1.2.3" "$old_sha"
[[ "$rc" == "0" ]] || fail "old base: exit ${rc}, want 0"
grep -qxF 'proceed=true' <<<"$out" || fail "old base: did not proceed: ${out}"
grep -qxF "base_sha=${advanced}" <<<"$out" || fail "old base: base is not current main: ${out}"
[[ "$(git rev-parse HEAD)" == "$advanced" ]] || fail "old base: worktree is not at current main"
echo "ok: old base (regenerated on current main)"

echo "spec-sync prepare: all cases pass"
