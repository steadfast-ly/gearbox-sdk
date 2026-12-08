#!/usr/bin/env bash
# Fail when the built site renders the theme's source component, whose script
# fetches release and counter data from api.github.com. The site's claim is
# that every runtime asset is local; this checks the HTML the build produced.
set -euo pipefail

site="${1:-site}"
status=0

if grep -RIn --include='*.html' 'data-md-component="source"' "$site"; then
    echo "ERROR: the built site renders the source component" >&2
    status=1
fi

if grep -RIn --include='*.html' 'api.github.com' "$site"; then
    echo "ERROR: the built site names api.github.com in its HTML" >&2
    status=1
fi

if [[ "$status" -eq 0 ]]; then
    echo "docs assets: no third-party source component in $site"
fi
exit "$status"
