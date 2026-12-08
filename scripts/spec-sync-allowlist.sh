# Shared allowlist reader for the spec-sync scripts.
#
# Prints the publish allowlist, one path per line, with comment and blank lines
# removed -- so a manifest entry that happens to equal a comment line can never
# match. Sourced by spec-sync-prepare.sh and spec-sync-publish-check.sh.
allowlist() {
    grep -vE '^(#|$)' "$1"
}
