#!/usr/bin/env bash
# Boot the contract stack (scripts/contract-local.sh) and send one streamed
# Call for <format>, asserting the relayed events and the stub's record.
set -euo pipefail

format="${1:-}"
case "$format" in
    anthropic | bedrock | openai) ;;
    "") echo "usage: contract-smoke.sh <format>" >&2; exit 2 ;;
    *) echo "contract-smoke: unknown format '$format' (supported: anthropic, bedrock, openai)" >&2; exit 2 ;;
esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONTRACT_SMOKE_FORMAT="$format" exec "$ROOT/scripts/contract-local.sh"
