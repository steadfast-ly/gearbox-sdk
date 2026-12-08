#!/usr/bin/env bash
# The local contract stack's certificate chain must verify under Python's ssl,
# which enforces the RFC 5280 extensions Go's crypto/x509 does not.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIR="$(mktemp -d)"
SERVER_PID=""

cleanup() {
    local code=$?
    trap - EXIT INT TERM
    if [[ -n "$SERVER_PID" ]]; then
        kill "$SERVER_PID" 2>/dev/null || true
    fi
    wait 2>/dev/null || true
    rm -rf "$DIR"
    exit "$code"
}
trap cleanup EXIT INT TERM

"$ROOT/scripts/contract-certs.sh" "$DIR"
python="$(command -v python3)"

attempt=0
while (( attempt < 5 )); do
    attempt=$((attempt + 1))
    port=$((20000 + RANDOM % 20000))
    openssl s_server -quiet -accept "127.0.0.1:$port" \
        -cert "$DIR/server.pem" -key "$DIR/server.key" -naccept 1 \
        >"$DIR/s_server.log" 2>&1 &
    SERVER_PID=$!
    sleep 0.3
    if "$python" - "$port" "$DIR/ca.pem" <<'PY'
import socket
import ssl
import sys

port = int(sys.argv[1])
context = ssl.create_default_context(cafile=sys.argv[2])
with socket.create_connection(("127.0.0.1", port), timeout=5) as raw:
    with context.wrap_socket(raw, server_hostname="127.0.0.1"):
        pass
PY
    then
        echo "contract certs: the chain verifies under Python ssl"
        exit 0
    fi
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
    SERVER_PID=""
done

echo "contract certs: the generated chain did not verify under Python ssl" >&2
exit 1
