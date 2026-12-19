#!/usr/bin/env bash
# Start a throwaway Gearbox (Postgres + GEARBOX_BIN + the reference stub) and
# run the live contract suite against it. Maintainer helper: the CI path starts
# its own server (contract/README.md).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ -z "${GEARBOX_BIN:-}" ]]; then
    echo "contract-local: set GEARBOX_BIN to a built gearbox binary" >&2
    exit 1
fi
GEARBOX_BIN="$(command -v "$GEARBOX_BIN" || true)"
if [[ -z "$GEARBOX_BIN" ]]; then
    echo "contract-local: GEARBOX_BIN does not name an executable" >&2
    exit 1
fi

PG_PORT="${CONTRACT_PG_PORT:-55432}"
API_PORT="${CONTRACT_API_PORT:-18443}"
CLUSTER_PORT="${CONTRACT_CLUSTER_PORT:-18444}"
HEALTH_PORT="${CONTRACT_HEALTH_PORT:-18445}"
STUB_PORT="${CONTRACT_STUB_PORT:-8099}"
TLS_STUB_PORT="${CONTRACT_STUB_TLS_PORT:-8098}"

WORK="$(mktemp -d /tmp/gearbox-contract.XXXXXX)"
PG_NAME="gearbox-contract-pg-$$"
PIDS=()
HOLDING=0

cleanup() {
    local code=$?
    trap - EXIT INT TERM
    # Stop the processes first so their logs end with the failure, not with
    # database-connection errors from teardown. The guarded expansion keeps an
    # empty PIDS safe under `set -u` on bash < 4.4.
    for pid in ${PIDS[@]+"${PIDS[@]}"}; do
        kill "$pid" 2>/dev/null || true
    done
    wait 2>/dev/null || true
    docker rm -f "$PG_NAME" >/dev/null 2>&1 || true
    if (( code == 0 )) || (( HOLDING == 1 )); then
        rm -rf "$WORK"
    else
        echo "contract-local: kept $WORK for inspection" >&2
    fi
    exit "$code"
}
trap cleanup EXIT INT TERM

echo "==> work directory: $WORK"
mkdir -p "$WORK/certs"

echo "==> certificates"
"$ROOT/scripts/contract-certs.sh" "$WORK/certs"
SYSTEM_ROOTS=""
for candidate in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
    if [[ -f "$candidate" ]]; then
        SYSTEM_ROOTS="$candidate"
        break
    fi
done
if [[ -z "$SYSTEM_ROOTS" ]]; then
    echo "contract-local: no system CA bundle found" >&2
    exit 1
fi
cat "$SYSTEM_ROOTS" "$WORK/certs/ca.pem" > "$WORK/certs/worker-roots.pem"

echo "==> instance config and keys"
printf 'contract-instance-openai-key\n' > "$WORK/openai-key"
printf 'contract-instance-anthropic-key\n' > "$WORK/anthropic-key"
sed -e "s|/tmp/gearbox-contract/openai-key|$WORK/openai-key|" \
    -e "s|/tmp/gearbox-contract/anthropic-key|$WORK/anthropic-key|" \
    -e "s|127.0.0.1:8099|127.0.0.1:$STUB_PORT|" \
    -e "s|127.0.0.1:8098|127.0.0.1:$TLS_STUB_PORT|" \
    "$ROOT/contract/instance.yaml" > "$WORK/instance.yaml"

KEY_SYNC="$(openssl rand -hex 24)"
KEY_BULK="$(openssl rand -hex 24)"
KEY_STREAM="$(openssl rand -hex 24)"
API_KEYS="{\"$KEY_SYNC\":\"contract.sync\",\"$KEY_BULK\":\"contract.bulk\",\"$KEY_STREAM\":\"contract.stream\"}"

echo "==> postgres"
if ! docker run -d --name "$PG_NAME" \
    -e POSTGRES_USER=gearbox -e POSTGRES_PASSWORD=gearbox -e POSTGRES_DB=gearbox \
    -p "127.0.0.1:$PG_PORT:5432" postgres:17-alpine >/dev/null; then
    echo "contract-local: could not start Postgres" >&2
    exit 1
fi
ready=0
for _ in $(seq 1 120); do
    if docker exec "$PG_NAME" pg_isready -U gearbox -d gearbox >/dev/null 2>&1; then
        ready=1
        break
    fi
    if [[ "$(docker inspect -f '{{.State.Running}}' "$PG_NAME" 2>/dev/null || echo false)" != "true" ]]; then
        break
    fi
    sleep 0.5
done
if (( ready == 0 )); then
    echo "contract-local: Postgres did not become ready" >&2
    docker logs "$PG_NAME" 2>&1 | tail -20 >&2 || true
    exit 1
fi

export GEARBOX_ENVIRONMENT=development
export GEARBOX_CRYPTO_LOCAL=true
export GEARBOX_DB_URL="postgres://gearbox:gearbox@127.0.0.1:$PG_PORT/gearbox?sslmode=disable"
export GEARBOX_INSTANCE_FILE="$WORK/instance.yaml"
export GEARBOX_AUTH_ENABLED=true
export GEARBOX_AUTH_IN_CLUSTER=false
export GEARBOX_AUTH_API_KEYS_JSON="$API_KEYS"
export GEARBOX_HTTP_INGRESS_ADDR="127.0.0.1:$API_PORT"
export GEARBOX_HTTP_INGRESS_TLS_CERT_FILE="$WORK/certs/server.pem"
export GEARBOX_HTTP_INGRESS_TLS_KEY_FILE="$WORK/certs/server.key"
export GEARBOX_HTTP_IN_CLUSTER_ADDR="127.0.0.1:$CLUSTER_PORT"
export GEARBOX_HTTP_IN_CLUSTER_TLS_CERT_FILE="$WORK/certs/server.pem"
export GEARBOX_HTTP_IN_CLUSTER_TLS_KEY_FILE="$WORK/certs/server.key"
export GEARBOX_HTTP_HEALTH_ADDR="127.0.0.1:$HEALTH_PORT"
export GEARBOX_API_SESSION_CANCEL_BATCH=1
export GEARBOX_MAINTENANCE_SETTLEMENT_INTERVAL=2s
export GEARBOX_ENABLE_MEDIA=true
export GEARBOX_ENABLE_STREAMING=true
export GEARBOX_RETRY_CALLER_CAP=1000
export GEARBOX_LOG_FORMAT=text

echo "==> migrate"
# The official image starts a temporary server for initdb and then restarts it,
# so an in-container pg_isready can answer before the final server accepts
# connections. Retrying the connection-only failure is deterministic; a
# migration that fails for a real reason fails every attempt and its log is
# printed.
status=0
for _ in 1 2 3 4 5; do
    if "$GEARBOX_BIN" migrate > "$WORK/migrate.log" 2>&1; then
        status=0
        break
    else
        # The status must be read here: after a failed `if` with no `else`,
        # `$?` is zero and the failure handler below would never run.
        status=$?
    fi
    sleep 1
done
if (( status != 0 )); then
    echo "contract-local: migrate failed" >&2
    tail -20 "$WORK/migrate.log" >&2
    exit 1
fi

echo "==> api and worker"
"$GEARBOX_BIN" api > "$WORK/api.log" 2>&1 &
PIDS+=("$!")
SSL_CERT_FILE="$WORK/certs/worker-roots.pem" "$GEARBOX_BIN" worker > "$WORK/worker.log" 2>&1 &
PIDS+=("$!")

for _ in $(seq 1 120); do
    if curl -fsS --cacert "$WORK/certs/ca.pem" \
        "https://127.0.0.1:$HEALTH_PORT/healthz" >/dev/null 2>&1; then
        break
    fi
    sleep 0.5
done
curl -fsS --cacert "$WORK/certs/ca.pem" \
    "https://127.0.0.1:$HEALTH_PORT/healthz" >/dev/null

echo "==> stub"
(cd "$ROOT/contract/stub" && go build -o "$WORK/stub" .)
# A healthy stub already on the port would satisfy the readiness check while the
# launched process exits, silently testing against the wrong version.
if (exec 3<>"/dev/tcp/127.0.0.1/$STUB_PORT") 2>/dev/null; then
    echo "contract-local: port $STUB_PORT is already in use; set CONTRACT_STUB_PORT" >&2
    exit 1
fi
if (exec 3<>"/dev/tcp/127.0.0.1/$TLS_STUB_PORT") 2>/dev/null; then
    echo "contract-local: port $TLS_STUB_PORT is already in use; set CONTRACT_STUB_TLS_PORT" >&2
    exit 1
fi
"$WORK/stub" -addr "127.0.0.1:$STUB_PORT" \
    -tls-addr "127.0.0.1:$TLS_STUB_PORT" \
    -tls-cert "$WORK/certs/server.pem" \
    -tls-key "$WORK/certs/server.key" > "$WORK/stub.log" 2>&1 &
stub_pid=$!
PIDS+=("$stub_pid")
ready=0
for _ in $(seq 1 40); do
    if body="$(curl -fsS "http://127.0.0.1:$STUB_PORT/healthz" 2>/dev/null)" \
        && [[ "$body" == *"\"pid\":$stub_pid}"* ]] \
        && curl -fsS --cacert "$WORK/certs/ca.pem" "https://127.0.0.1:$TLS_STUB_PORT/healthz" >/dev/null 2>&1; then
        ready=1
        break
    fi
    sleep 0.25
done
if (( ready == 0 )); then
    echo "contract-local: the launched stub did not answer on ports $STUB_PORT and $TLS_STUB_PORT" >&2
    tail -20 "$WORK/stub.log" >&2 || true
    exit 1
fi

if [[ -z "${CONTRACT_SMOKE_FORMAT:-}" ]]; then
    echo "==> contract-test"
fi
export GEARBOX_URL="https://127.0.0.1:$API_PORT"
export GEARBOX_CA_FILE="$WORK/certs/ca.pem"
export GEARBOX_KEY_SYNC="$KEY_SYNC"
export GEARBOX_KEY_BULK="$KEY_BULK"
export GEARBOX_KEY_STREAM="$KEY_STREAM"
export GEARBOX_STUB_URL="http://127.0.0.1:$STUB_PORT"
status=0
if [[ -n "${CONTRACT_SMOKE_FORMAT:-}" ]]; then
    echo "==> contract-smoke $CONTRACT_SMOKE_FORMAT"
    (cd "$ROOT/contract/stub" && go run ./cmd/smoke -format "$CONTRACT_SMOKE_FORMAT") || status=$?
else
    just --justfile "$ROOT/justfile" contract-test || status=$?
fi

if (( status == 0 )) && [[ "${CONTRACT_HOLD:-0}" == "1" ]]; then
    HOLDING=1
    cat >&2 <<EOF

==> holding the stack (CONTRACT_HOLD=1); press Ctrl-C to stop
    export GEARBOX_URL='$GEARBOX_URL'
    export GEARBOX_CA_FILE='$GEARBOX_CA_FILE'
    export GEARBOX_KEY_SYNC='$GEARBOX_KEY_SYNC'
    export GEARBOX_KEY_BULK='$GEARBOX_KEY_BULK'
    export GEARBOX_KEY_STREAM='$GEARBOX_KEY_STREAM'
    export GEARBOX_STUB_URL='$GEARBOX_STUB_URL'
    re-run the suite: just contract-test
    logs: $WORK/api.log $WORK/worker.log $WORK/stub.log
EOF
    while :; do
        sleep 1
    done
fi

exit "$status"
