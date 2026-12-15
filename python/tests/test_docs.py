from __future__ import annotations

import asyncio
import http.server
import json
import os
import re
import shlex
import ssl
import subprocess
import sys
import threading
from datetime import UTC, datetime, timedelta
from ipaddress import IPv4Address
from pathlib import Path
from unittest import mock
from urllib.parse import urlsplit

import httpx
import jsonschema
import pytest
import yaml
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import rsa
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

import gearbox
import gearbox.client as gearbox_client_module

from .conftest import (
    PROBLEM_BASE,
    ROOT,
    call_payload,
    make_async_client,
    make_client,
    problem_response,
    run,
)

USAGE = {
    "input": 10,
    "uncached": 5,
    "cache_read": 5,
    "cache_write_5m": 0,
    "cache_write_1h": 0,
    "output": 2,
    "reasoning": 0,
}


def handler(request: httpx.Request) -> httpx.Response:
    path = request.url.path
    if request.method == "POST" and path == "/v1/calls":
        body = json.loads(request.content)
        if body.get("session") == "queue-full-demo":
            return problem_response("queue_full", 429, headers={"retry-after": "2"})
        if "output_schema" in body:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[],
                    output={"title": "Ticket", "points": ["one"]},
                    stop_reason="end_turn",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )
    if request.method == "GET" and path == "/v1/calls":
        return httpx.Response(200, json={"calls": [call_payload()], "next": None})
    if request.method == "DELETE" and path.startswith("/v1/calls/"):
        return httpx.Response(200, json=call_payload("cancelled"))
    if request.method == "GET" and path.startswith("/v1/calls/"):
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )
    if path == "/v1/usage":
        return httpx.Response(
            200,
            json={
                "caller": "caller",
                "from": "2026-01-01T00:00:00Z",
                "to": "2026-01-02T00:00:00Z",
                "days": [],
            },
        )
    if path == "/v1/aliases":
        return httpx.Response(
            200,
            json={
                "revision": "r1",
                "structured_output": {
                    "dialect": "json-schema-2020-12",
                    "repairs": {"min": 0, "max": 3, "default": 1},
                },
                "models": [],
            },
        )
    if path == "/v1/sessions/session-1":
        return httpx.Response(200, json={"id": "session-1", "count": 0, "charge": 0, "states": {}})
    if path == "/v1/sessions/session-1/calls" and request.method == "DELETE":
        return httpx.Response(200, json={"cancelled": 0, "calls": [], "more": False})
    if path == "/v1/credentials/anthropic" and request.method == "PUT":
        return httpx.Response(204)
    raise AssertionError(f"unexpected guide request: {request.method} {path}")


def _generate_ca_and_leaf(directory: Path) -> tuple[Path, Path, Path]:
    now = datetime.now(UTC)
    ca_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    ca_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "Gearbox test CA")])
    ca_cert = (
        x509.CertificateBuilder()
        .subject_name(ca_name)
        .issuer_name(ca_name)
        .public_key(ca_key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - timedelta(minutes=1))
        .not_valid_after(now + timedelta(days=1))
        .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
        .add_extension(
            x509.KeyUsage(
                digital_signature=True,
                content_commitment=False,
                key_encipherment=False,
                data_encipherment=False,
                key_agreement=False,
                key_cert_sign=True,
                crl_sign=True,
                encipher_only=False,
                decipher_only=False,
            ),
            critical=True,
        )
        .sign(ca_key, hashes.SHA256())
    )
    leaf_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    leaf_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "localhost")])
    leaf_cert = (
        x509.CertificateBuilder()
        .subject_name(leaf_name)
        .issuer_name(ca_name)
        .public_key(leaf_key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - timedelta(minutes=1))
        .not_valid_after(now + timedelta(days=1))
        .add_extension(x509.BasicConstraints(ca=False, path_length=None), critical=True)
        .add_extension(
            x509.SubjectAlternativeName(
                [x509.DNSName("localhost"), x509.IPAddress(IPv4Address("127.0.0.1"))]
            ),
            critical=False,
        )
        .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH]), critical=False)
        .sign(ca_key, hashes.SHA256())
    )
    ca_path = directory / "ca.pem"
    cert_path = directory / "cert.pem"
    key_path = directory / "key.pem"
    ca_path.write_bytes(ca_cert.public_bytes(serialization.Encoding.PEM))
    cert_path.write_bytes(leaf_cert.public_bytes(serialization.Encoding.PEM))
    key_path.write_bytes(
        leaf_key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.PKCS8,
            serialization.NoEncryption(),
        )
    )
    return ca_path, cert_path, key_path


class _WrappedMockTransport(httpx.BaseTransport):
    def __init__(self, inner: httpx.BaseTransport) -> None:
        self.inner = inner
        self.requests = 0

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        self.requests += 1
        return handler(request)

    def close(self) -> None:
        self.inner.close()


class _WrappedMockAsyncTransport(httpx.AsyncBaseTransport):
    def __init__(self, inner: httpx.AsyncBaseTransport) -> None:
        self.inner = inner
        self.requests = 0

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        self.requests += 1
        return handler(request)

    async def aclose(self) -> None:
        await self.inner.aclose()


class _InterceptHttpx:
    """Route gearbox.client through the mock while preserving a supplied transport."""

    def __init__(self, real: object) -> None:
        self._real = real
        self.supplied: list[httpx.BaseTransport] = []
        self.wrapped: list[_WrappedMockTransport] = []
        self.supplied_async: list[httpx.AsyncBaseTransport] = []
        self.wrapped_async: list[_WrappedMockAsyncTransport] = []

    def __getattr__(self, name: str) -> object:
        if name == "Client":
            return self._client
        if name == "AsyncClient":
            return self._async_client
        return getattr(self._real, name)

    def _client(self, *args: object, **kwargs: object) -> httpx.Client:
        kwargs.setdefault("follow_redirects", False)
        transport = kwargs.get("transport")
        if transport is None:
            kwargs["transport"] = httpx.MockTransport(handler)
        else:
            assert isinstance(transport, httpx.BaseTransport)
            self.supplied.append(transport)
            wrapped = _WrappedMockTransport(transport)
            self.wrapped.append(wrapped)
            kwargs["transport"] = wrapped
        return httpx.Client(*args, **kwargs)

    def _async_client(self, *args: object, **kwargs: object) -> httpx.AsyncClient:
        kwargs.setdefault("follow_redirects", False)
        transport = kwargs.get("transport")
        if transport is None:
            kwargs["transport"] = httpx.MockTransport(handler)
        else:
            assert isinstance(transport, httpx.AsyncBaseTransport)
            self.supplied_async.append(transport)
            wrapped = _WrappedMockAsyncTransport(transport)
            self.wrapped_async.append(wrapped)
            kwargs["transport"] = wrapped
        return httpx.AsyncClient(*args, **kwargs)


def run_guide(guide: Path, *, min_blocks: int = 1) -> _InterceptHttpx:
    """Execute every Python block of a guide, in order, against the mock API."""
    markdown = guide.read_text(encoding="utf-8")
    blocks = re.findall(r"```python\n(.*?)```", markdown, re.S)
    assert len(blocks) >= min_blocks, f"{guide.name} has no executable snippets"

    sync_client = make_client(handler)
    async_client = make_async_client(handler)
    interceptor = _InterceptHttpx(httpx)
    namespace: dict[str, object] = {
        "gearbox": gearbox,
        "asyncio": asyncio,
        "client": sync_client,
        "async_client": async_client,
    }
    try:
        with mock.patch.object(gearbox_client_module, "httpx", interceptor):
            for block in blocks:
                exec(compile(block, str(guide), "exec"), namespace)
                if "gearbox.AsyncClient(" in block:
                    real_async = namespace["async_client"]
                    assert isinstance(real_async, gearbox.AsyncClient)
                    namespace["async_client"] = async_client
                    run(real_async.close())
                elif "gearbox.Client(" in block:
                    real_sync = namespace["client"]
                    assert isinstance(real_sync, gearbox.Client)
                    namespace["client"] = sync_client
                    real_sync.close()
    finally:
        sync_client.close()
        run(async_client.close())
    return interceptor


def test_python_guide_snippets_run() -> None:
    run_guide(ROOT / "docs" / "guides" / "python.md")


def test_adopting_guide_snippets_run() -> None:
    run_guide(ROOT / "docs" / "guides" / "adopting.md")


@pytest.mark.parametrize(
    ("page", "min_blocks"),
    [
        ("docs/guides/quickstart.md", 1),
        ("docs/guides/environments.md", 1),
        ("docs/guides/static-keys.md", 1),
        ("docs/guides/agents.md", 0),
        ("skills/gearbox/SKILL.md", 1),
    ],
)
def test_integration_guide_snippets_run(
    page: str,
    min_blocks: int,
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    token_file = tmp_path / "token"
    token_file.write_text("projected-token", encoding="utf-8")
    monkeypatch.setenv("GBX_URL", "https://gearbox.example.com")
    monkeypatch.setenv("GBX_API_KEY", "api-key")
    monkeypatch.setenv("GBX_TOKEN_FILE", str(token_file))
    if page.endswith("environments.md"):
        ca_file, _, _ = _generate_ca_and_leaf(tmp_path)
        monkeypatch.setenv("GBX_CA_FILE", str(ca_file))
    else:
        monkeypatch.delenv("GBX_CA_FILE", raising=False)
    interceptor = run_guide(ROOT / page, min_blocks=min_blocks)
    if page.endswith("environments.md"):
        assert len(interceptor.supplied) == 1
        assert isinstance(interceptor.supplied[0], httpx.HTTPTransport)
        assert len(interceptor.wrapped) == 1
        assert interceptor.wrapped[0].requests == 1
    else:
        assert interceptor.supplied == []


def test_kubernetes_guide_setup_uses_ca_and_rotates_token(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    ca_file, cert_file, key_file = _generate_ca_and_leaf(tmp_path)
    seen: list[str] = []
    calls: list[str] = []

    class Handler(http.server.BaseHTTPRequestHandler):
        def _respond(self, payload: dict[str, object]) -> None:
            body = json.dumps(payload).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self) -> None:
            seen.append(self.headers.get("Authorization", ""))
            self._respond(
                {
                    "revision": "r1",
                    "structured_output": {
                        "dialect": "json-schema-2020-12",
                        "repairs": {"min": 0, "max": 3, "default": 1},
                    },
                    "models": [],
                }
            )

        def do_POST(self) -> None:
            assert self.path == "/v1/calls"
            calls.append(self.headers.get("Authorization", ""))
            self._respond(
                call_payload(
                    "succeeded",
                    content=[{"type": "text", "text": "hello"}],
                    stop_reason="end_turn",
                    usage=USAGE,
                )
            )

        def log_message(self, format: str, *args: object) -> None:
            return None

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certfile=str(cert_file), keyfile=str(key_file))
    server.socket = context.wrap_socket(server.socket, server_side=True)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        token_file = tmp_path / "token"
        token_file.write_text("token-1\n", encoding="utf-8")
        monkeypatch.setenv("GBX_URL", f"https://127.0.0.1:{server.server_port}")
        monkeypatch.setenv("GBX_TOKEN_FILE", str(token_file))
        monkeypatch.setenv("GBX_CA_FILE", str(ca_file))

        markdown = (ROOT / "docs" / "guides" / "kubernetes.md").read_text(encoding="utf-8")
        blocks = re.findall(r"```python\n(.*?)```", markdown, re.S)
        assert len(blocks) == 1
        namespace: dict[str, object] = {}
        exec(compile(blocks[0], "kubernetes.md", "exec"), namespace)
        client = namespace["client"]
        assert isinstance(client, gearbox.Client)
        try:
            client.aliases()
            token_file.write_text("token-2\n", encoding="utf-8")
            client.aliases()
        finally:
            client.close()

        assert seen == ["Bearer token-1", "Bearer token-2"]

        untrusted = gearbox.Client(
            f"https://127.0.0.1:{server.server_port}",
            token=gearbox.token_file(str(token_file)),
            transport=httpx.HTTPTransport(verify=ssl.create_default_context()),
            retries=0,
        )
        try:
            with pytest.raises(gearbox.TransportError):
                untrusted.aliases()
        finally:
            untrusted.close()

        token_file.write_text("token-3\n", encoding="utf-8")
        completed = subprocess.run(
            [sys.executable, str(ROOT / "docs" / "examples" / "kubernetes" / "client.py")],
            env={
                **os.environ,
                "GBX_URL": f"https://127.0.0.1:{server.server_port}",
                "GBX_TOKEN_FILE": str(token_file),
                "GBX_CA_FILE": str(ca_file),
            },
            capture_output=True,
            text=True,
            check=False,
        )
        assert completed.returncode == 0, completed.stderr
        assert "hello" in completed.stdout
        assert "charge: 0 micro-USD" in completed.stdout
        assert calls == ["Bearer token-3"]
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


def _load_spec() -> dict[str, object]:
    with (ROOT / "api" / "openapi.yaml").open(encoding="utf-8") as handle:
        return yaml.safe_load(handle)


def _header_parameters(spec: dict[str, object], template: str, method: str) -> set[str]:
    path_item = spec["paths"][template]
    operation = path_item[method.lower()]
    raw = list(path_item.get("parameters", [])) + list(operation.get("parameters", []))
    headers: set[str] = set()
    for parameter in raw:
        if "$ref" in parameter:
            name = parameter["$ref"].rsplit("/", 1)[-1]
            parameter = spec["components"]["parameters"][name]
        if parameter.get("in") == "header":
            headers.add(parameter["name"].lower())
    return headers


def _match_path(spec: dict[str, object], used: str) -> tuple[str, str]:
    normalized = re.sub(r"\$\{[^}]+\}", "x", used)
    normalized = re.sub(r"\$[A-Za-z_][A-Za-z0-9_]*", "x", normalized)
    normalized = normalized.split("?", 1)[0]
    for template in spec["paths"]:
        pattern = (
            "^" + "[^/]+".join(re.escape(part) for part in re.split(r"\{[^}]+\}", template)) + "$"
        )
        if re.match(pattern, normalized):
            return template, normalized
    raise AssertionError(f"path {used!r} is not in api/openapi.yaml")


def _url_path(raw: str) -> str:
    raw = re.sub(r"^\$\{?[A-Za-z_][A-Za-z0-9_]*\}?", "", raw)
    if raw.startswith("http://") or raw.startswith("https://"):
        raw = urlsplit(raw).path
    return raw


def _resolve_schema(
    spec: dict[str, object], node: object, seen: frozenset[str] = frozenset()
) -> object:
    if isinstance(node, dict):
        ref = node.get("$ref")
        if isinstance(ref, str):
            assert ref.startswith("#/components/schemas/")
            name = ref.rsplit("/", 1)[-1]
            if name in seen:
                raise AssertionError(f"recursive schema reference: {name}")
            return _resolve_schema(spec, spec["components"]["schemas"][name], seen | {name})
        return {key: _resolve_schema(spec, value, seen) for key, value in node.items()}
    if isinstance(node, list):
        return [_resolve_schema(spec, item, seen) for item in node]
    return node


def _call_request_schema(spec: dict[str, object]) -> dict[str, object]:
    schema = _resolve_schema(spec, {"$ref": "#/components/schemas/CallRequest"})
    assert isinstance(schema, dict)
    return schema


def _validate_call_request(schema: dict[str, object], body: object, where: str) -> None:
    try:
        jsonschema.validate(instance=body, schema=schema)
    except jsonschema.ValidationError as exc:
        raise AssertionError(f"{where}: body does not match CallRequest: {exc.message}") from exc


def _ts_body_to_json(text: str) -> object:
    quoted = re.sub(r"([{,]\s*)([A-Za-z_][A-Za-z0-9_]*)(\s*:)", r'\1"\2"\3', text)
    quoted = re.sub(r'("delivery"\s*:\s*)delivery\b', r'\1"sync"', quoted)
    quoted = re.sub(r",(\s*[}\]])", r"\1", quoted)
    return json.loads(quoted)


def _ts_problem_code(type_uri: str) -> str:
    return type_uri.rstrip("/").rsplit("/", 1)[-1]


def _ts_retryable_create(status: int, problem: dict[str, object]) -> bool:
    if status == 429:
        return _ts_problem_code(str(problem["type"])) != "budget_exceeded"
    if status == 503 and "call_id" in problem:
        return False
    return status >= 500


def _curl_commands(block: str) -> list[list[str]]:
    joined = block.replace("\\\n", " ")
    commands: list[str] = []
    current: list[str] = []
    for line in joined.splitlines():
        stripped = line.strip()
        if stripped.startswith("curl "):
            if current:
                commands.append(" ".join(current))
            current = [stripped]
        elif current:
            current.append(stripped)
    if current:
        commands.append(" ".join(current))
    return [shlex.split(command) for command in commands]


def _curl_request(args: list[str]) -> tuple[str, str, dict[str, str], str | None]:
    method = None
    headers: dict[str, str] = {}
    body = None
    url = None
    index = 1
    while index < len(args):
        arg = args[index]
        if arg in ("-X", "--request"):
            method = args[index + 1]
            index += 2
        elif arg in ("-H", "--header"):
            name, _, value = args[index + 1].partition(":")
            headers[name.strip()] = value.strip()
            index += 2
        elif arg in ("-d", "--data", "--data-raw"):
            body = args[index + 1]
            index += 2
        elif arg.startswith("-"):
            index += 1
        else:
            if url is None:
                url = arg
            index += 1
    if url is None:
        raise AssertionError(f"curl command has no URL: {args!r}")
    if method is None:
        method = "POST" if body is not None else "GET"
    return method, _url_path(url), headers, body


def _balanced(text: str, start: int, opening: str, closing: str) -> str:
    depth = 0
    for index in range(start, len(text)):
        char = text[index]
        if char == opening:
            depth += 1
        elif char == closing:
            depth -= 1
            if depth == 0:
                return text[start + 1 : index]
    raise AssertionError("unbalanced snippet")


def _ts_fetch_calls(block: str) -> list[tuple[str, str, set[str], str | None]]:
    calls: list[tuple[str, str, set[str], str | None]] = []
    for match in re.finditer(r"\bfetch\(", block):
        content = _balanced(block, match.end() - 1, "(", ")")
        path_match = re.search(r"/v1/[A-Za-z0-9_/{}.$-]+", content)
        if path_match is None:
            raise AssertionError(f"TypeScript fetch call has no /v1 path: {content!r}")
        method_match = re.search(r'method:\s*"([A-Z]+)"', content)
        method = method_match.group(1) if method_match else "GET"
        headers: set[str] = set()
        headers_match = re.search(r"headers:\s*\{", content)
        if headers_match is not None:
            headers_body = _balanced(content, headers_match.end() - 1, "{", "}")
            for key in re.findall(
                r'(?:^|[,{])\s*(?:"([^"]+)"|([A-Za-z][A-Za-z0-9-]*))\s*:',
                headers_body,
            ):
                headers.add((key[0] or key[1]).lower())
        body_match = re.search(r"JSON\.stringify\(", content)
        body = (
            _balanced(content, body_match.end() - 1, "(", ")") if body_match is not None else None
        )
        calls.append((method, path_match.group(0), headers, body))
    return calls


def test_http_guide_curl_and_typescript_match_openapi() -> None:
    spec = _load_spec()
    markdown = (ROOT / "docs" / "guides" / "http.md").read_text(encoding="utf-8")
    bash_blocks = re.findall(r"```bash\n(.*?)```", markdown, re.S)
    ts_blocks = re.findall(r"```ts\n(.*?)```", markdown, re.S)
    assert bash_blocks, "http.md has no curl examples"
    assert ts_blocks, "http.md has no TypeScript example"

    call_request_schema = _call_request_schema(spec)
    standard_headers = {"authorization", "content-type"}
    curl_requests: list[tuple[str, str, set[str], object | None]] = []
    for block in bash_blocks:
        for args in _curl_commands(block):
            method, used_path, headers, body = _curl_request(args)
            template, _ = _match_path(spec, used_path)
            header_names = {name.lower() for name in headers}
            assert "authorization" in header_names, (
                f"curl request to {template} has no Authorization header"
            )
            assert method.lower() in spec["paths"][template], (
                f"curl method {method} is not declared for {template}"
            )
            declared = _header_parameters(spec, template, method)
            for name in header_names:
                assert name in standard_headers | declared, (
                    f"curl header {name!r} is not declared on {method} {template}"
                )
            parsed_body = json.loads(body) if body is not None else None
            if parsed_body is not None:
                _validate_call_request(
                    call_request_schema, parsed_body, f"curl {method} {template}"
                )
            curl_requests.append((method.upper(), template, header_names, parsed_body))

    curl_creates = [
        (headers, body)
        for method, template, headers, body in curl_requests
        if method == "POST" and template == "/v1/calls"
    ]
    assert curl_creates, "http.md has no curl create request"
    for headers, body in curl_creates:
        assert "authorization" in headers
        assert "idempotency-key" in headers
        assert body is not None, "curl create request has no body"
    assert "idempotency-key" in _header_parameters(spec, "/v1/calls", "POST")

    ts_requests: list[tuple[str, str, set[str], object | None]] = []
    for block in ts_blocks:
        for method, used_path, headers, body in _ts_fetch_calls(block):
            template, _ = _match_path(spec, used_path)
            assert "authorization" in headers, (
                f"TypeScript request to {template} has no Authorization header"
            )
            assert method.lower() in spec["paths"][template], (
                f"TypeScript method {method} is not declared for {template}"
            )
            declared = _header_parameters(spec, template, method)
            for name in headers:
                assert name in standard_headers | declared, (
                    f"TypeScript header {name!r} is not declared on {method} {template}"
                )
            parsed_body = _ts_body_to_json(body) if body is not None else None
            if parsed_body is not None:
                _validate_call_request(
                    call_request_schema, parsed_body, f"TypeScript {method} {template}"
                )
            ts_requests.append((method.upper(), template, headers, parsed_body))

    ts_creates = [
        (headers, body)
        for method, template, headers, body in ts_requests
        if method == "POST" and template == "/v1/calls"
    ]
    assert ts_creates, "TypeScript example has no create request"
    for headers, body in ts_creates:
        assert "authorization" in headers
        assert "idempotency-key" in headers
        assert body is not None, "TypeScript create request has no body"
    assert any(
        method == "GET" and template == "/v1/calls/{id}" for method, template, _, _ in ts_requests
    ), "TypeScript poll call must be GET /v1/calls/{id}"

    problem_schema = spec["components"]["schemas"]["Problem"]
    call_schema = spec["components"]["schemas"]["Call"]
    unavailable = spec["components"]["responses"]["Unavailable"]
    assert "type" in problem_schema["properties"]
    assert "charge" in call_schema["properties"]
    assert {"succeeded", "failed", "cancelled"} <= set(
        call_schema["properties"]["state"]["x-open-enum"]
    )
    assert "Location" in unavailable["headers"]
    assert "call_id" in unavailable["description"]
    assert "call_id" in spec["paths"]["/v1/calls"]["post"]["description"]

    ts_source = "\n".join(ts_blocks)
    assert re.search(r'problemCode\(problem\.type\)\s*===\s*"budget_exceeded"', ts_source)
    assert 'problem.type !== "budget_exceeded"' not in ts_source
    assert "GBX_IDEMPOTENCY_KEY" in ts_source
    assert "GBX_WAIT_SECONDS" in ts_source
    assert 'response.headers.get("Location")' in ts_source
    assert (
        "budget_exceeded" in spec["components"]["responses"]["TooManyRequests"]["x-problem-types"]
    )
    budget_problem = {
        "type": f"{PROBLEM_BASE}/budget_exceeded",
        "title": "Budget Exceeded",
        "status": 429,
    }
    assert not _ts_retryable_create(429, budget_problem)
    assert _ts_retryable_create(429, {**budget_problem, "type": f"{PROBLEM_BASE}/queue_full"})
