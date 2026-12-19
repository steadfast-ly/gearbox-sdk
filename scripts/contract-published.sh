#!/usr/bin/env bash
# Run a published SDK tag's contract suite unchanged against the pinned Gearbox
# build, with the current reference stub and an Instance whose contract-stub
# Deployment declares streaming: true. The released clients come from the Go
# module proxy and PyPI, never from this checkout. Raw-HTTP probes then check
# webhook delivery and /v1/aliases on that Instance.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PYTHON="${PYTHON:-python3}"

if [[ $# -ne 1 ]]; then
    echo "usage: contract-published.sh <sdk-tag>" >&2
    exit 2
fi
SDK_TAG="$1"
if ! git -C "$ROOT" rev-parse -q --verify "refs/tags/${SDK_TAG}^{commit}" >/dev/null 2>&1; then
    echo "contract-published: $SDK_TAG is not a git tag in $ROOT" >&2
    exit 1
fi
if [[ -z "${GEARBOX_BIN:-}" ]]; then
    echo "contract-published: set GEARBOX_BIN to a built gearbox binary" >&2
    exit 1
fi
GEARBOX_BIN="$(command -v "$GEARBOX_BIN" || true)"
if [[ -z "$GEARBOX_BIN" ]]; then
    echo "contract-published: GEARBOX_BIN does not name an executable" >&2
    exit 1
fi

SDK_VERSION="$(git -C "$ROOT" show "$SDK_TAG:python/pyproject.toml" |
    "$PYTHON" -c 'import sys, tomllib; print(tomllib.load(sys.stdin.buffer)["project"]["version"])')"

PG_PORT="${CONTRACT_PG_PORT:-55433}"
API_PORT="${CONTRACT_API_PORT:-18453}"
CLUSTER_PORT="${CONTRACT_CLUSTER_PORT:-18454}"
HEALTH_PORT="${CONTRACT_HEALTH_PORT:-18455}"
STUB_PORT="${CONTRACT_STUB_PORT:-8109}"
TLS_STUB_PORT="${CONTRACT_STUB_TLS_PORT:-8108}"
WEBHOOK_PORT="${CONTRACT_WEBHOOK_PORT:-18456}"

WORK="$(mktemp -d /tmp/gearbox-contract-published.XXXXXX)"
PG_NAME="gearbox-contract-published-pg-$$"
PIDS=()
HOLDING=0

cleanup() {
    local code=$?
    trap - EXIT INT TERM
    for pid in ${PIDS[@]+"${PIDS[@]}"}; do
        kill "$pid" 2>/dev/null || true
    done
    wait 2>/dev/null || true
    docker rm -f "$PG_NAME" >/dev/null 2>&1 || true
    if (( code == 0 )) || (( HOLDING == 1 )); then
        rm -rf "$WORK"
    else
        echo "contract-published: kept $WORK for inspection" >&2
    fi
    exit "$code"
}
trap cleanup EXIT INT TERM

echo "==> published SDK $SDK_TAG (version $SDK_VERSION), work directory: $WORK"
mkdir -p "$WORK/certs" "$WORK/sdk"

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
    echo "contract-published: no system CA bundle found" >&2
    exit 1
fi
cat "$SYSTEM_ROOTS" "$WORK/certs/ca.pem" > "$WORK/certs/worker-roots.pem"

echo "==> instance config and keys"
printf 'contract-instance-openai-key\n' > "$WORK/openai-key"
printf 'contract-instance-anthropic-key\n' > "$WORK/anthropic-key"
WEBHOOK_SECRET="contract-webhook-secret-$$"
awk -v url="https://127.0.0.1:$WEBHOOK_PORT/hook" -v secret="$WEBHOOK_SECRET" '
    { print }
    /^  - name: contract\.sync$/ { in_sync = 1 }
    in_sync && /^    priority: interactive$/ {
        print "    webhooks:"
        print "      - url: " url
        print "        secret: \"" secret "\""
        print "        events: [call.succeeded, call.failed, call.cancelled]"
        in_sync = 0
    }
' "$ROOT/contract/instance.yaml" |
    sed -e "s|/tmp/gearbox-contract/openai-key|$WORK/openai-key|" \
        -e "s|/tmp/gearbox-contract/anthropic-key|$WORK/anthropic-key|" \
        -e "s|127.0.0.1:8099|127.0.0.1:$STUB_PORT|g" \
        -e "s|127.0.0.1:8098|127.0.0.1:$TLS_STUB_PORT|g" \
        -e '0,/streaming: false/s//streaming: true/' > "$WORK/instance.yaml"
if ! awk '
    /^[[:space:]]*- name: contract-stub[[:space:]]*$/ { in_stub = 1; next }
    /^[[:space:]]*- name: / { in_stub = 0 }
    in_stub && /^[[:space:]]*streaming: true[[:space:]]*$/ { found = 1 }
    END { exit !found }
' "$WORK/instance.yaml"; then
    echo "contract-published: could not set contract-stub streaming: true" >&2
    exit 1
fi

KEY_SYNC="$(openssl rand -hex 24)"
KEY_BULK="$(openssl rand -hex 24)"
KEY_STREAM="$(openssl rand -hex 24)"
API_KEYS="{\"$KEY_SYNC\":\"contract.sync\",\"$KEY_BULK\":\"contract.bulk\",\"$KEY_STREAM\":\"contract.stream\"}"

echo "==> webhook receiver"
cat > "$WORK/webhook_server.py" <<'PY'
import http.server
import json
import ssl
import sys

port, cert, key, out = int(sys.argv[1]), sys.argv[2], sys.argv[3], sys.argv[4]


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.send_header("Content-Length", "2")
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_error(404)

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length).decode("utf-8")
        record = {
            "timestamp": self.headers.get("X-Gearbox-Timestamp", ""),
            "signature": self.headers.get("X-Gearbox-Signature", ""),
            "body": body,
        }
        with open(out, "a", encoding="utf-8") as handle:
            handle.write(json.dumps(record) + "\n")
        self.send_response(204)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def log_message(self, *args):
        pass


server = http.server.HTTPServer(("127.0.0.1", port), Handler)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(cert, key)
server.socket = context.wrap_socket(server.socket, server_side=True)
server.serve_forever()
PY
"$PYTHON" "$WORK/webhook_server.py" "$WEBHOOK_PORT" \
    "$WORK/certs/server.pem" "$WORK/certs/server.key" "$WORK/webhooks.jsonl" > "$WORK/webhook.log" 2>&1 &
PIDS+=("$!")
ready=0
for _ in $(seq 1 40); do
    if curl -fsS --cacert "$WORK/certs/ca.pem" "https://127.0.0.1:$WEBHOOK_PORT/healthz" >/dev/null 2>&1; then
        ready=1
        break
    fi
    sleep 0.25
done
if (( ready == 0 )); then
    echo "contract-published: the webhook receiver did not answer" >&2
    tail -20 "$WORK/webhook.log" >&2 || true
    exit 1
fi

echo "==> postgres"
if ! docker run -d --name "$PG_NAME" \
    -e POSTGRES_USER=gearbox -e POSTGRES_PASSWORD=gearbox -e POSTGRES_DB=gearbox \
    -p "127.0.0.1:$PG_PORT:5432" postgres:17-alpine >/dev/null; then
    echo "contract-published: could not start Postgres" >&2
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
    echo "contract-published: Postgres did not become ready" >&2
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
status=0
for _ in 1 2 3 4 5; do
    if "$GEARBOX_BIN" migrate > "$WORK/migrate.log" 2>&1; then
        status=0
        break
    else
        status=$?
    fi
    sleep 1
done
if (( status != 0 )); then
    echo "contract-published: migrate failed" >&2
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
curl -fsS --cacert "$WORK/certs/ca.pem" "https://127.0.0.1:$HEALTH_PORT/healthz" >/dev/null

echo "==> stub"
(cd "$ROOT/contract/stub" && go build -o "$WORK/stub" .)
if (exec 3<>"/dev/tcp/127.0.0.1/$STUB_PORT") 2>/dev/null; then
    echo "contract-published: port $STUB_PORT is already in use; set CONTRACT_STUB_PORT" >&2
    exit 1
fi
if (exec 3<>"/dev/tcp/127.0.0.1/$TLS_STUB_PORT") 2>/dev/null; then
    echo "contract-published: port $TLS_STUB_PORT is already in use; set CONTRACT_STUB_TLS_PORT" >&2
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
    echo "contract-published: the launched stub did not answer on ports $STUB_PORT and $TLS_STUB_PORT" >&2
    tail -20 "$WORK/stub.log" >&2 || true
    exit 1
fi

export GEARBOX_URL="https://127.0.0.1:$API_PORT"
export GEARBOX_CA_FILE="$WORK/certs/ca.pem"
export GEARBOX_KEY_SYNC="$KEY_SYNC"
export GEARBOX_KEY_BULK="$KEY_BULK"
export GEARBOX_KEY_STREAM="$KEY_STREAM"
export GEARBOX_STUB_URL="http://127.0.0.1:$STUB_PORT"

echo "==> checkout $SDK_TAG"
git -C "$ROOT" archive "$SDK_TAG" | tar -x -C "$WORK/sdk"
(cd "$WORK/sdk" && go run ./tools/docsgen -spec api/openapi.yaml \
    -out docs/reference/api -problems-out docs/problems > "$WORK/docsgen.log" 2>&1)

echo "==> go suite from the released module"
(
    cd "$WORK/sdk/contract/go"
    go mod edit -dropreplace github.com/steadfast-ly/gearbox-sdk \
        -require="github.com/steadfast-ly/gearbox-sdk@$SDK_TAG"
    go mod tidy > "$WORK/go-tidy.log" 2>&1
    resolved="$(go list -m -f '{{if .Replace}}REPLACED{{else}}{{.Version}}{{end}}' github.com/steadfast-ly/gearbox-sdk)"
    if [[ "$resolved" != "$SDK_TAG" ]]; then
        echo "contract-published: go resolved gearbox-sdk to $resolved, want $SDK_TAG" >&2
        exit 1
    fi
    go test -count=1 ./...
)

echo "==> python suite from the released wheel"
uv venv --quiet "$WORK/venv"
uv pip install --quiet --python "$WORK/venv/bin/python" \
    "steadfast-gearbox[pydantic-ai]==$SDK_VERSION" "pytest==9.2.0"
probe="$(env -u PYTHONPATH -u PYTHONHOME "$WORK/venv/bin/python" -I -c '
import gearbox
print(gearbox.__version__)
print(gearbox.__file__)
')"
installed="$(printf '%s\n' "$probe" | sed -n '1p')"
location="$(printf '%s\n' "$probe" | sed -n '2p')"
site_packages="$(realpath "$(env -u PYTHONPATH -u PYTHONHOME "$WORK/venv/bin/python" -I -c 'import sysconfig; print(sysconfig.get_path("purelib"))')")"
if [[ "$installed" != "$SDK_VERSION" ]]; then
    echo "contract-published: installed gearbox $installed, want $SDK_VERSION" >&2
    exit 1
fi
if [[ "$(realpath "$location")" != "$site_packages"/gearbox/* ]]; then
    echo "contract-published: gearbox imported from $location, want $site_packages" >&2
    exit 1
fi
(cd "$WORK/sdk/contract/python" && env -u PYTHONPATH -u PYTHONHOME "$WORK/venv/bin/python" -P -m pytest)

if [[ -f "$WORK/sdk/contract/ts/run.mjs" ]]; then
    echo "==> typescript suite from the released tree"
    node "$WORK/sdk/contract/ts/run.mjs"
fi

echo "==> raw-HTTP probes"
WEBHOOK_FILE="$WORK/webhooks.jsonl" WEBHOOK_SECRET="$WEBHOOK_SECRET" "$PYTHON" - <<'PY'
import hashlib
import hmac
import json
import os
import ssl
import time
import urllib.request
import uuid

base = os.environ["GEARBOX_URL"].rstrip("/")
ca = os.environ["GEARBOX_CA_FILE"]
key = os.environ["GEARBOX_KEY_SYNC"]
webhook_file = os.environ["WEBHOOK_FILE"]
secret = os.environ["WEBHOOK_SECRET"]
context = ssl.create_default_context(cafile=ca)


def call(method, path, payload=None):
    data = None if payload is None else json.dumps(payload).encode()
    headers = {"Authorization": f"Bearer {key}"}
    if data is not None:
        headers["Content-Type"] = "application/json"
    if method == "POST" and path == "/v1/calls":
        headers["Idempotency-Key"] = uuid.uuid4().hex
    request = urllib.request.Request(base + path, data=data, headers=headers, method=method)
    with urllib.request.urlopen(request, context=context, timeout=30) as response:
        return response.status, json.loads(response.read() or b"{}")


status, aliases = call("GET", "/v1/aliases")
assert status == 200, status
models = aliases.get("models", [])
contract = next((m for m in models if m.get("alias") == "contract"), None)
assert contract is not None, f"/v1/aliases has no contract alias: {models}"
assert contract["capabilities"]["streaming"] is True, (
    "contract alias does not report streaming: true on the published-lane Instance"
)

marker = f"published-probe-{uuid.uuid4().hex[:12]}"
status, result = call(
    "POST",
    "/v1/calls",
    {
        "model": {"alias": "contract"},
        "messages": [{"role": "user", "content": [{"type": "text", "text": marker}]}],
    },
)
assert status == 200 and result["state"] == "succeeded", (status, result)
call_id = result["id"]

deadline = time.monotonic() + 20.0
delivery = None
while time.monotonic() < deadline:
    if os.path.exists(webhook_file):
        with open(webhook_file, encoding="utf-8") as handle:
            for line in handle:
                record = json.loads(line)
                body = json.loads(record["body"])
                if body.get("call", {}).get("id") == call_id:
                    delivery = (record, body)
                    break
    if delivery is not None:
        break
    time.sleep(0.1)
assert delivery is not None, f"no webhook delivery for Call {call_id}"
record, body = delivery
assert body["type"] == "call.succeeded", body
assert body["call"]["state"] == "succeeded", body
assert "content" not in body["call"], "webhook payload carried Call content"
expected = "sha256=" + hmac.new(
    secret.encode(), f"{record['timestamp']}.".encode() + record["body"].encode(), hashlib.sha256
).hexdigest()
assert hmac.compare_digest(record["signature"], expected), "webhook signature mismatch"
print(f"probes: /v1/aliases streaming=true and webhook call.succeeded for {call_id}")
PY

echo "==> contract-published: $SDK_TAG passed"
if [[ "${CONTRACT_HOLD:-0}" == "1" ]]; then
    HOLDING=1
    cat >&2 <<EOF
==> holding the published stack; press Ctrl-C to stop
    export GEARBOX_URL='$GEARBOX_URL'
    export GEARBOX_CA_FILE='$GEARBOX_CA_FILE'
    export GEARBOX_KEY_SYNC='$GEARBOX_KEY_SYNC'
    export GEARBOX_KEY_BULK='$GEARBOX_KEY_BULK'
    export GEARBOX_KEY_STREAM='$GEARBOX_KEY_STREAM'
    export GEARBOX_STUB_URL='$GEARBOX_STUB_URL'
EOF
    while :; do sleep 1; done
fi
