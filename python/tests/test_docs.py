from __future__ import annotations

import asyncio
import http.server
import json
import os
import re
import shlex
import shutil
import ssl
import subprocess
import sys
import tempfile
import threading
import time
from collections.abc import Callable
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
    CALL_ID,
    PROBLEM_BASE,
    ROOT,
    Handler,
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


def _stream_body(*, numbered_start: bool = True) -> str:
    start = {
        "type": "call.start",
        "id": CALL_ID,
        "state": "running",
        "resolved": {"chain": [], "catalog_revision": "r1", "price_revision": "p1"},
        "flags": [],
    }
    delta = {"type": "block.delta", "index": 0, "delta": {"type": "text", "text": "hello"}}
    end = {
        **call_payload(
            "succeeded",
            content=[{"type": "text", "text": "hello"}],
            stop_reason="end_turn",
            usage=USAGE,
        ),
        "type": "call.end",
    }
    start_frame = (
        f"event: call.start\nid: 0.0\ndata: {json.dumps(start)}\n\n"
        if numbered_start
        else f"event: call.start\ndata: {json.dumps(start)}\n\n"
    )
    return (
        start_frame
        + f"event: block.delta\nid: 1.2\ndata: {json.dumps(delta)}\n\n"
        + f"event: call.end\ndata: {json.dumps(end)}\n\n"
    )


def _sse(content: str) -> httpx.Response:
    return httpx.Response(
        200, headers={"content-type": "text/event-stream"}, content=content.encode()
    )


def handler(request: httpx.Request) -> httpx.Response:
    path = request.url.path
    if request.method == "GET" and path == f"/v1/calls/{CALL_ID}/events":
        return _sse(_stream_body(numbered_start=False))
    if request.method == "POST" and path == "/v1/calls":
        body = json.loads(request.content)
        if body.get("delivery") == "stream":
            return _sse(_stream_body())
        if body.get("session") == "queue-full-demo":
            return problem_response("queue_full", 429, headers={"retry-after": "2"})
        tools = body.get("tools") or []
        if any(tool.get("name") == "diagram" for tool in tools):
            returned = any(
                block.get("type") == "tool_result"
                for message in body.get("messages", [])
                for block in message.get("content", [])
            )
            if not returned:
                return httpx.Response(
                    200,
                    json=call_payload(
                        "succeeded",
                        content=[
                            {"type": "tool_use", "id": "toolu_1", "name": "diagram", "input": {}}
                        ],
                        stop_reason="tool_use",
                        usage=USAGE,
                    ),
                )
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
    ca_ski = x509.SubjectKeyIdentifier.from_public_key(ca_key.public_key())
    ca_cert = (
        x509.CertificateBuilder()
        .subject_name(ca_name)
        .issuer_name(ca_name)
        .public_key(ca_key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - timedelta(minutes=1))
        .not_valid_after(now + timedelta(days=1))
        .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
        .add_extension(ca_ski, critical=False)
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
    leaf_ski = x509.SubjectKeyIdentifier.from_public_key(leaf_key.public_key())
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
            x509.AuthorityKeyIdentifier.from_issuer_subject_key_identifier(ca_ski),
            critical=False,
        )
        .add_extension(leaf_ski, critical=False)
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


class _TLSServer:
    def __init__(
        self,
        handler: type[http.server.BaseHTTPRequestHandler],
        cert_file: Path,
        key_file: Path,
    ) -> None:
        self._server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(certfile=str(cert_file), keyfile=str(key_file))
        self._server.socket = context.wrap_socket(self._server.socket, server_side=True)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    @property
    def url(self) -> str:
        return f"https://127.0.0.1:{self._server.server_port}"

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        self._thread.join()


class _WrappedMockTransport(httpx.BaseTransport):
    def __init__(self, inner: httpx.BaseTransport, request_handler: Handler = handler) -> None:
        self.inner = inner
        self._request_handler = request_handler
        self.requests = 0

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        self.requests += 1
        return self._request_handler(request)

    def close(self) -> None:
        self.inner.close()


class _WrappedMockAsyncTransport(httpx.AsyncBaseTransport):
    def __init__(self, inner: httpx.AsyncBaseTransport, request_handler: Handler = handler) -> None:
        self.inner = inner
        self._request_handler = request_handler
        self.requests = 0

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        self.requests += 1
        return self._request_handler(request)

    async def aclose(self) -> None:
        await self.inner.aclose()


class _InterceptHttpx:
    """Route gearbox.client through the mock while preserving a supplied transport."""

    def __init__(self, real: object, request_handler: Handler = handler) -> None:
        self._real = real
        self._request_handler = request_handler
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
            kwargs["transport"] = httpx.MockTransport(self._request_handler)
        else:
            assert isinstance(transport, httpx.BaseTransport)
            self.supplied.append(transport)
            wrapped = _WrappedMockTransport(transport, self._request_handler)
            self.wrapped.append(wrapped)
            kwargs["transport"] = wrapped
        return httpx.Client(*args, **kwargs)

    def _async_client(self, *args: object, **kwargs: object) -> httpx.AsyncClient:
        kwargs.setdefault("follow_redirects", False)
        transport = kwargs.get("transport")
        if transport is None:
            kwargs["transport"] = httpx.MockTransport(self._request_handler)
        else:
            assert isinstance(transport, httpx.AsyncBaseTransport)
            self.supplied_async.append(transport)
            wrapped = _WrappedMockAsyncTransport(transport, self._request_handler)
            self.wrapped_async.append(wrapped)
            kwargs["transport"] = wrapped
        return httpx.AsyncClient(*args, **kwargs)


@pytest.fixture(autouse=True)
def _clean_gbx_env(monkeypatch: pytest.MonkeyPatch) -> None:
    for key in list(os.environ):
        if key.startswith("GBX_"):
            monkeypatch.delenv(key)


def _subprocess_env(overrides: dict[str, str] | None = None, **extra: str) -> dict[str, str]:
    env = {key: value for key, value in os.environ.items() if not key.startswith("GBX_")}
    env.update(overrides or {})
    env.update(extra)
    return env


def run_guide(
    guide: Path,
    *,
    min_blocks: int = 1,
    request_handler: Handler = handler,
) -> _InterceptHttpx:
    """Execute every Python block of a guide, in order, against the mock API."""
    markdown = guide.read_text(encoding="utf-8")
    blocks = re.findall(r"```python\n(.*?)```", markdown, re.S)
    assert len(blocks) >= min_blocks, f"{guide.name} has no executable snippets"

    sync_client = make_client(request_handler)
    async_client = make_async_client(request_handler)
    interceptor = _InterceptHttpx(httpx, request_handler)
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
        ("docs/guides/static-keys.md", 1),
        ("docs/guides/agents.md", 0),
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
    monkeypatch.setenv("GBX_ALIAS", "chat")
    monkeypatch.setenv("GBX_IDEMPOTENCY_KEY", "idempotency-key")
    monkeypatch.setenv("GBX_TOKEN_FILE", str(token_file))
    monkeypatch.delenv("GBX_CA_FILE", raising=False)
    interceptor = run_guide(ROOT / page, min_blocks=min_blocks)
    assert interceptor.supplied == []


def test_quickstart_guide_snippets_use_ca(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    ca_file, _, _ = _generate_ca_and_leaf(tmp_path)
    monkeypatch.setenv("GBX_URL", "https://gearbox.example.com")
    monkeypatch.setenv("GBX_API_KEY", "api-key")
    monkeypatch.setenv("GBX_ALIAS", "chat")
    monkeypatch.setenv("GBX_CA_FILE", str(ca_file))
    interceptor = run_guide(ROOT / "docs" / "guides" / "quickstart.md")
    assert len(interceptor.supplied) == 1
    assert isinstance(interceptor.supplied[0], httpx.HTTPTransport)
    assert len(interceptor.wrapped) == 1
    assert interceptor.wrapped[0].requests == 1
    output = capsys.readouterr().out
    assert f"call: {CALL_ID}" in output
    assert "charge: 0 micro-USD" in output


@pytest.mark.parametrize("with_ca", [False, True])
@pytest.mark.parametrize("with_key", [False, True])
def test_skill_guide_snippets_run_with_and_without_ca_and_key(
    with_ca: bool,
    with_key: bool,
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    keys: list[str] = []

    def recording_handler(request: httpx.Request) -> httpx.Response:
        keys.append(request.headers.get("Idempotency-Key", ""))
        return handler(request)

    monkeypatch.setenv("GBX_URL", "https://gearbox.example.com")
    monkeypatch.setenv("GBX_API_KEY", "api-key")
    monkeypatch.setenv("GBX_ALIAS", "chat")
    if with_ca:
        ca_file, _, _ = _generate_ca_and_leaf(tmp_path)
        monkeypatch.setenv("GBX_CA_FILE", str(ca_file))
    else:
        monkeypatch.delenv("GBX_CA_FILE", raising=False)
    if with_key:
        monkeypatch.setenv("GBX_IDEMPOTENCY_KEY", "idempotency-key")
    else:
        monkeypatch.delenv("GBX_IDEMPOTENCY_KEY", raising=False)
    interceptor = run_guide(
        ROOT / "skills" / "gearbox" / "SKILL.md",
        request_handler=recording_handler,
    )
    assert len(interceptor.supplied) == 1
    assert isinstance(interceptor.supplied[0], httpx.HTTPTransport)
    assert len(keys) == 1
    if with_key:
        assert keys[0] == "idempotency-key"
    else:
        assert keys[0] != ""


def test_skill_python_snippet_reports_failed_call(
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
) -> None:
    def failed_handler(request: httpx.Request) -> httpx.Response:
        assert request.method == "POST"
        assert request.url.path == "/v1/calls"
        return httpx.Response(
            200,
            json=call_payload(
                "failed",
                charge=7,
                error={
                    "type": f"{PROBLEM_BASE}/policy_denied",
                    "title": "Policy denied",
                    "status": 403,
                },
            ),
        )

    monkeypatch.setenv("GBX_URL", "https://gearbox.example.com")
    monkeypatch.setenv("GBX_API_KEY", "api-key")
    monkeypatch.setenv("GBX_ALIAS", "chat")
    monkeypatch.setenv("GBX_IDEMPOTENCY_KEY", "idempotency-key")
    with pytest.raises(SystemExit) as exited:
        run_guide(
            ROOT / "skills" / "gearbox" / "SKILL.md",
            request_handler=failed_handler,
        )
    assert exited.value.code == 1
    output = capsys.readouterr().out
    assert f"call: {CALL_ID}" in output
    assert "charge: 7 micro-USD" in output
    assert "policy_denied: check the alias and policy" in output


def test_environments_guide_python_uses_ca(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    ca_file, cert_file, key_file = _generate_ca_and_leaf(tmp_path)
    unrelated_dir = tmp_path / "unrelated"
    unrelated_dir.mkdir()
    unrelated_ca, _, _ = _generate_ca_and_leaf(unrelated_dir)
    seen: list[tuple[str, str]] = []

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self) -> None:
            seen.append((self.path, self.headers.get("Authorization", "")))
            body = json.dumps(
                {
                    "revision": "r1",
                    "structured_output": {
                        "dialect": "json-schema-2020-12",
                        "repairs": {"min": 0, "max": 3, "default": 1},
                    },
                    "models": [],
                }
            ).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format: str, *args: object) -> None:
            return None

    server = _TLSServer(Handler, cert_file, key_file)
    try:
        token_file = tmp_path / "token"
        token_file.write_text("env-token\n", encoding="utf-8")
        monkeypatch.setenv("GBX_URL", server.url)
        monkeypatch.setenv("GBX_TOKEN_FILE", str(token_file))
        monkeypatch.setenv("GBX_CA_FILE", str(ca_file))

        markdown = (ROOT / "docs" / "guides" / "environments.md").read_text(encoding="utf-8")
        blocks = re.findall(r"```python\n(.*?)```", markdown, re.S)
        assert len(blocks) == 1
        namespace: dict[str, object] = {}
        exec(compile(blocks[0], "environments.md", "exec"), namespace)
        client = namespace["client"]
        assert isinstance(client, gearbox.Client)
        client.close()
        assert seen == [("/v1/aliases", "Bearer env-token")]

        monkeypatch.setenv("GBX_CA_FILE", str(unrelated_ca))
        bad_namespace: dict[str, object] = {}
        try:
            with pytest.raises(gearbox.TransportError):
                exec(compile(blocks[0], "environments.md", "exec"), bad_namespace)
        finally:
            bad_client = bad_namespace.get("client")
            if isinstance(bad_client, gearbox.Client):
                bad_client.close()
        assert seen == [("/v1/aliases", "Bearer env-token")]
    finally:
        server.close()


def test_kubernetes_guide_setup_uses_ca_and_rotates_token(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    ca_file, cert_file, key_file = _generate_ca_and_leaf(tmp_path)
    unrelated_dir = tmp_path / "unrelated"
    unrelated_dir.mkdir()
    unrelated_ca, _, _ = _generate_ca_and_leaf(unrelated_dir)
    seen: list[str] = []
    calls: list[str] = []
    call_keys: list[str] = []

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
            call_keys.append(self.headers.get("Idempotency-Key", ""))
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

    server = _TLSServer(Handler, cert_file, key_file)
    try:
        token_file = tmp_path / "token"
        token_file.write_text("token-1\n", encoding="utf-8")
        monkeypatch.setenv("GBX_URL", server.url)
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

        monkeypatch.setenv("GBX_CA_FILE", str(unrelated_ca))
        bad_namespace: dict[str, object] = {}
        exec(compile(blocks[0], "kubernetes.md", "exec"), bad_namespace)
        bad_client = bad_namespace["client"]
        assert isinstance(bad_client, gearbox.Client)
        try:
            with pytest.raises(gearbox.TransportError):
                bad_client.aliases()
        finally:
            bad_client.close()
        assert seen == ["Bearer token-1", "Bearer token-2"]
        assert calls == []

        monkeypatch.setenv("GBX_CA_FILE", str(ca_file))
        token_file.write_text("token-3\n", encoding="utf-8")
        completed = subprocess.run(
            [sys.executable, str(ROOT / "docs" / "examples" / "kubernetes" / "client.py")],
            env=_subprocess_env(
                GBX_URL=server.url,
                GBX_ALIAS="chat",
                GBX_TOKEN_FILE=str(token_file),
                GBX_CA_FILE=str(ca_file),
            ),
            capture_output=True,
            text=True,
            check=False,
        )
        assert completed.returncode == 0, completed.stderr
        assert "hello" in completed.stdout
        assert "charge: 0 micro-USD" in completed.stdout
        assert calls == ["Bearer token-3"]
        assert len(call_keys) == 1 and call_keys[0] != ""

        token_file.write_text("token-4\n", encoding="utf-8")
        failed = subprocess.run(
            [sys.executable, str(ROOT / "docs" / "examples" / "kubernetes" / "client.py")],
            env=_subprocess_env(
                GBX_URL=server.url,
                GBX_ALIAS="chat",
                GBX_TOKEN_FILE=str(token_file),
                GBX_CA_FILE=str(unrelated_ca),
            ),
            capture_output=True,
            text=True,
            check=False,
        )
        assert failed.returncode == 1
        output = (failed.stdout + failed.stderr).lower()
        assert "transport_error" in output
        assert "certificate verify failed" in output or "certificate_verify_failed" in output
        assert calls == ["Bearer token-3"]
        assert len(call_keys) == 1
    finally:
        server.close()


def test_private_ca_guide_python_uses_bundle(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    ca_file, cert_file, key_file = _generate_ca_and_leaf(tmp_path)
    seen: list[tuple[str, str]] = []

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self) -> None:
            seen.append((self.path, self.headers.get("Authorization", "")))
            body = json.dumps(
                {
                    "revision": "r1",
                    "structured_output": {
                        "dialect": "json-schema-2020-12",
                        "repairs": {"min": 0, "max": 3, "default": 1},
                    },
                    "models": [],
                }
            ).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format: str, *args: object) -> None:
            return None

    server = _TLSServer(Handler, cert_file, key_file)
    try:
        monkeypatch.setenv("GBX_URL", server.url)
        monkeypatch.setenv("GBX_CA_FILE", str(ca_file))
        monkeypatch.setenv("GBX_API_KEY", "api-key")
        markdown = (ROOT / "docs" / "guides" / "private-ca.md").read_text(encoding="utf-8")
        blocks = re.findall(r"```python\n(.*?)```", markdown, re.S)
        assert len(blocks) == 1
        namespace: dict[str, object] = {}
        exec(compile(blocks[0], "private-ca.md", "exec"), namespace)
        client = namespace["client"]
        assert isinstance(client, gearbox.Client)
        client.close()
        assert seen == [("/v1/aliases", "Bearer api-key")]
    finally:
        server.close()


def test_private_ca_guide_curl_uses_cacert() -> None:
    markdown = (ROOT / "docs" / "guides" / "private-ca.md").read_text(encoding="utf-8")
    blocks = re.findall(r"```bash\n(.*?)```", markdown, re.S)
    assert blocks
    commands = [args for block in blocks for args in _curl_commands(block)]
    assert commands
    for args in commands:
        assert "--cacert" in args
        cacert = args.index("--cacert")
        assert args[cacert + 1] == "$GBX_CA_FILE"
        method, used_path, headers, _body = _curl_request(args)
        assert method == "GET"
        assert used_path == "/v1/aliases"
        assert "authorization" in {name.lower() for name in headers}


_NO_STREAMING = re.compile(
    r"\b(?:no\s+streaming|does\s+not\s+stream|doesn't\s+stream|not\s+stream(?:ing|s|ed)?)\b",
    re.IGNORECASE,
)
_NO_STREAMING_ALLOWED = re.compile(r"\breasoning\s+is\s+not\s+streamed\b", re.IGNORECASE)


def _docstring_text(path: Path) -> str:
    text = path.read_text(encoding="utf-8")
    if path.suffix == ".py":
        return text.split('"""', 2)[1] if '"""' in text else ""
    return "\n".join(line for line in text.splitlines() if line.lstrip().startswith("//"))


def test_docs_do_not_claim_no_streaming() -> None:
    paths: list[Path] = []
    paths.extend(sorted((ROOT / "docs").rglob("*.md")))
    paths.extend(sorted((ROOT / "skills").rglob("*.md")))
    paths.extend(
        ROOT / name
        for name in ("README.md", "python/README.md", "api/README.md", "contract/README.md")
    )
    paths.extend(
        sorted(p for p in (ROOT / "gearbox").glob("*.go") if not p.name.endswith("_test.go"))
    )
    paths.extend(
        sorted(
            p for p in (ROOT / "python" / "src" / "gearbox").rglob("*.py") if "_gen" not in p.parts
        )
    )
    failures: list[str] = []
    for path in paths:
        if path.suffix in {".go", ".py"}:
            text = _docstring_text(path)
        else:
            text = path.read_text(encoding="utf-8")
        scrubbed = _NO_STREAMING_ALLOWED.sub("", text)
        match = _NO_STREAMING.search(scrubbed)
        if match is not None:
            line = text[: match.start()].count("\n") + 1
            failures.append(f"{path.relative_to(ROOT)}:{line}: {match.group(0)!r}")
    assert not failures, "docs still claim streaming is absent:\n" + "\n".join(failures)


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
                return {"$ref": ref}
            return _resolve_schema(spec, spec["components"]["schemas"][name], seen | {name})
        return {key: _resolve_schema(spec, value, seen) for key, value in node.items()}
    if isinstance(node, list):
        return [_resolve_schema(spec, item, seen) for item in node]
    return node


def _call_request_schema(spec: dict[str, object]) -> dict[str, object]:
    schema = _resolve_schema(spec, {"$ref": "#/components/schemas/CallRequest"})
    assert isinstance(schema, dict)
    components = spec["components"]
    assert isinstance(components, dict)
    return {**schema, "components": components}


def _validate_call_request(schema: dict[str, object], body: object, where: str) -> None:
    try:
        jsonschema.validate(instance=body, schema=schema)
    except jsonschema.ValidationError as exc:
        raise AssertionError(f"{where}: body does not match CallRequest: {exc.message}") from exc


def _ts_body_to_json(text: str) -> object:
    quoted = re.sub(r"([{,]\s*)([A-Za-z_][A-Za-z0-9_]*)(\s*:)", r'\1"\2"\3', text)
    quoted = re.sub(r'("delivery"\s*:\s*)delivery\b', r'\1"sync"', quoted)
    quoted = re.sub(r'("alias"\s*:\s*)alias\b', r'\1"chat"', quoted)
    quoted = re.sub(r'("text"\s*:\s*)prompt\b', r'\1"contract"', quoted)
    quoted = re.sub(r",(\s*[}\]])", r"\1", quoted)
    return json.loads(quoted)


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
        elif arg == "--cacert":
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
    standard_headers = {"accept", "authorization", "content-type"}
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

    assert (
        "budget_exceeded" in spec["components"]["responses"]["TooManyRequests"]["x-problem-types"]
    )


ResponseTuple = tuple[int, dict[str, str], bytes]


class _MockServer:
    def __init__(
        self,
        respond: Callable[[str, str, dict[str, str], bytes], ResponseTuple],
    ) -> None:
        self.requests: list[dict[str, object]] = []
        self._respond = respond
        outer = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def _handle(self, method: str) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                body = self.rfile.read(length) if length else b""
                headers = {key.lower(): value for key, value in self.headers.items()}
                outer.requests.append(
                    {"method": method, "path": self.path, "headers": headers, "body": body}
                )
                status, response_headers, response_body = outer._respond(
                    method, self.path, headers, body
                )
                self.send_response(status)
                for key, value in response_headers.items():
                    self.send_header(key, value)
                self.send_header("Content-Length", str(len(response_body)))
                self.send_header("Connection", "close")
                self.end_headers()
                self.wfile.write(response_body)
                self.close_connection = True

            def do_GET(self) -> None:
                self._handle("GET")

            def do_POST(self) -> None:
                self._handle("POST")

            def log_message(self, format: str, *args: object) -> None:
                return None

        self._server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    @property
    def url(self) -> str:
        return f"http://127.0.0.1:{self._server.server_port}"

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        self._thread.join()


def _json_response(
    status: int,
    payload: dict[str, object],
    headers: dict[str, str] | None = None,
) -> ResponseTuple:
    return (
        status,
        {"Content-Type": "application/json", **(headers or {})},
        json.dumps(payload).encode(),
    )


def _problem(status: int, code: str, **extra: object) -> dict[str, object]:
    return {
        "type": f"{PROBLEM_BASE}/{code}",
        "title": code.replace("_", " ").title(),
        "status": status,
        **extra,
    }


def _succeeded_call() -> dict[str, object]:
    return call_payload(
        "succeeded",
        content=[{"type": "text", "text": "hello"}],
        stop_reason="end_turn",
        usage=USAGE,
    )


def _node_command(tmp_path: Path) -> list[str]:
    node = shutil.which("node")
    if node is None:
        pytest.fail("node >= 22.6 with TypeScript type stripping is required; node was not found")
    try:
        version = subprocess.run(
            [node, "--version"],
            capture_output=True,
            text=True,
            check=False,
            timeout=10,
        )
    except subprocess.TimeoutExpired as exc:
        pytest.fail(f"node --version timed out: {exc.stdout!r} {exc.stderr!r}")
    if version.returncode != 0:
        pytest.fail(f"node --version failed: {version.stderr.strip()}")
    match = re.fullmatch(r"v(\d+)\.(\d+)\.(\d+)\s*", version.stdout)
    if match is None:
        pytest.fail(f"cannot parse node version: {version.stdout.strip()!r}")
    major, minor = int(match.group(1)), int(match.group(2))
    if (major, minor) < (22, 6):
        pytest.fail(
            f"node >= 22.6 is required for TypeScript type stripping; found {version.stdout.strip()}"
        )
    flags = ["--experimental-strip-types"] if (major, minor) < (23, 6) else []
    probe = tmp_path / "probe.mts"
    probe.write_text("const value: number = 1;\nconsole.log(value);\n", encoding="utf-8")
    try:
        result = subprocess.run(
            [node, *flags, str(probe)],
            capture_output=True,
            text=True,
            check=False,
            timeout=30,
        )
    except subprocess.TimeoutExpired as exc:
        pytest.fail(f"node type-stripping probe timed out: {exc.stdout!r} {exc.stderr!r}")
    if result.returncode != 0 or result.stdout.strip() != "1":
        pytest.fail(
            f"node {version.stdout.strip()} cannot run TypeScript type stripping: "
            f"{result.stderr.strip() or result.stdout.strip()}"
        )
    return [node, *flags]


def _ensure_ts_deps() -> None:
    ts_dir = ROOT / "contract" / "ts"
    npm = shutil.which("npm")
    if npm is None:
        pytest.fail("npm is required to install contract/ts dependencies; npm was not found")
    result = subprocess.run(
        [npm, "ci", "--ignore-scripts", "--no-audit", "--no-fund"],
        cwd=ts_dir,
        capture_output=True,
        text=True,
        check=False,
        timeout=180,
    )
    if result.returncode != 0:
        pytest.fail(f"npm ci in contract/ts failed: {result.stderr.strip()}")


def _run_ts_program(
    tmp_path: Path,
    respond: Callable[[str, str, dict[str, str], bytes], ResponseTuple],
    env: dict[str, str] | None = None,
) -> tuple[subprocess.CompletedProcess[str], list[dict[str, object]]]:
    runner = _node_command(tmp_path)
    _ensure_ts_deps()
    markdown = (ROOT / "docs" / "guides" / "http.md").read_text(encoding="utf-8")
    blocks = re.findall(r"```ts\n(.*?)```", markdown, re.S)
    assert len(blocks) == 1
    fd, script_name = tempfile.mkstemp(prefix=".call-", suffix=".mts", dir=ROOT / "contract" / "ts")
    os.close(fd)
    script = Path(script_name)
    script.write_text(blocks[0], encoding="utf-8")
    server = _MockServer(respond)
    try:
        run_env = _subprocess_env(
            {
                "GBX_URL": server.url,
                "GBX_API_KEY": "test-key",
                "GBX_ALIAS": "chat",
                "GBX_WAIT_SECONDS": "30",
                "GBX_DELIVERY": "sync",
                "GBX_IDEMPOTENCY_KEY": "",
                **(env or {}),
            }
        )
        try:
            completed = subprocess.run(
                [*runner, str(script)],
                env=run_env,
                capture_output=True,
                text=True,
                check=False,
                timeout=30,
            )
        except subprocess.TimeoutExpired as exc:
            stdout = exc.stdout.decode() if isinstance(exc.stdout, bytes) else (exc.stdout or "")
            stderr = exc.stderr.decode() if isinstance(exc.stderr, bytes) else (exc.stderr or "")
            pytest.fail(
                f"TypeScript scenario timed out after 30s\nstdout:\n{stdout}\nstderr:\n{stderr}"
            )
        requests = list(server.requests)
    finally:
        script.unlink(missing_ok=True)
        server.close()
    return completed, requests


def _sse_response(body: str) -> ResponseTuple:
    return 200, {"Content-Type": "text/event-stream"}, body.encode()


def test_http_guide_typescript_streams_to_call_end(tmp_path: Path) -> None:
    start = {
        "type": "call.start",
        "id": CALL_ID,
        "state": "running",
        "resolved": {"chain": [], "catalog_revision": "r1", "price_revision": "p1"},
        "flags": [],
    }
    delta = {"type": "block.delta", "index": 0, "delta": {"type": "text", "text": "hello"}}
    end = {
        **call_payload("succeeded", content=[{"type": "text", "text": "hello"}]),
        "type": "call.end",
    }
    stream_body = (
        f"event: call.start\nid: 0.0\ndata: {json.dumps(start)}\n\n"
        f"event: block.delta\nid: 1.2\ndata: {json.dumps(delta)}\n\n"
        f"event: call.end\ndata: {json.dumps(end)}\n\n"
    )

    def respond(
        method: str, path: str, headers: dict[str, str], request_body: bytes
    ) -> ResponseTuple:
        assert method == "POST"
        assert path == "/v1/calls"
        assert headers["accept"] == "text/event-stream"
        payload = json.loads(request_body)
        assert payload["delivery"] == "stream"
        assert payload["model"] == {"alias": "chat"}
        assert payload["messages"][0]["content"][0]["text"] == "stream prompt"
        return _sse_response(stream_body)

    completed, requests = _run_ts_program(
        tmp_path,
        respond,
        {
            "GBX_DELIVERY": "stream",
            "GBX_PROMPT": "stream prompt",
            "GBX_IDEMPOTENCY_KEY": "stream-key",
        },
    )
    assert completed.returncode == 0, completed.stderr
    assert completed.stdout == "hello\ncall.end: succeeded (charge 0 micro-USD)\n"
    assert f"call id: {CALL_ID}" in completed.stderr
    assert len(requests) == 1
    assert requests[0]["headers"]["authorization"] == "Bearer test-key"
    assert requests[0]["headers"]["idempotency-key"] == "stream-key"


@pytest.mark.parametrize(
    ("event_type", "payload"),
    [
        ("reset", {"attempt": 2, "purpose": "initial", "rung": 0}),
        ("gap", {"reason": "relay_stopped", "attempt": 1}),
    ],
)
def test_http_guide_typescript_stream_discards_provisional(
    tmp_path: Path, event_type: str, payload: dict[str, object]
) -> None:
    start = {
        "type": "call.start",
        "id": CALL_ID,
        "state": "running",
        "resolved": {"chain": [], "catalog_revision": "r1", "price_revision": "p1"},
        "flags": [],
    }
    discarded = {
        "type": "block.delta",
        "index": 0,
        "delta": {"type": "text", "text": "discarded "},
    }
    kept = {"type": "block.delta", "index": 0, "delta": {"type": "text", "text": "kept"}}
    marker_event = {"type": event_type, **payload}
    end = {
        **call_payload("succeeded", content=[{"type": "text", "text": "kept"}]),
        "type": "call.end",
    }
    stream_body = (
        f"event: call.start\nid: 0.0\ndata: {json.dumps(start)}\n\n"
        f"event: block.delta\nid: 1.1\ndata: {json.dumps(discarded)}\n\n"
        f"event: {event_type}\ndata: {json.dumps(marker_event)}\n\n"
        f"event: block.delta\nid: 2.1\ndata: {json.dumps(kept)}\n\n"
        f"event: call.end\ndata: {json.dumps(end)}\n\n"
    )

    def respond(
        method: str, path: str, headers: dict[str, str], request_body: bytes
    ) -> ResponseTuple:
        return _sse_response(stream_body)

    completed, requests = _run_ts_program(
        tmp_path,
        respond,
        {"GBX_DELIVERY": "stream", "GBX_IDEMPOTENCY_KEY": "stream-key"},
    )
    assert completed.returncode == 0, completed.stderr
    assert completed.stdout == "kept\ncall.end: succeeded (charge 0 micro-USD)\n"
    assert f"{event_type}: attempt " in completed.stderr
    assert f"call id: {CALL_ID}" in completed.stderr
    assert len(requests) == 1


def test_http_guide_typescript_stream_without_call_end_fails(tmp_path: Path) -> None:
    start = {
        "type": "call.start",
        "id": CALL_ID,
        "state": "running",
        "resolved": {"chain": [], "catalog_revision": "r1", "price_revision": "p1"},
        "flags": [],
    }
    stream_body = f"event: call.start\nid: 0.0\ndata: {json.dumps(start)}\n\n"

    def respond(
        method: str, path: str, headers: dict[str, str], request_body: bytes
    ) -> ResponseTuple:
        return _sse_response(stream_body)

    completed, requests = _run_ts_program(tmp_path, respond, {"GBX_DELIVERY": "stream"})
    assert completed.returncode != 0
    assert "call.end" in completed.stderr
    assert len(requests) == 1


def test_http_guide_typescript_stream_unknown_event_name_wins(tmp_path: Path) -> None:
    start = {
        "type": "call.start",
        "id": CALL_ID,
        "state": "running",
        "resolved": {"chain": [], "catalog_revision": "r1", "price_revision": "p1"},
        "flags": [],
    }
    unknown_end = {
        **call_payload("succeeded", content=[{"type": "text", "text": "must not end"}]),
        "type": "call.end",
    }
    stream_body = (
        f"event: call.start\nid: 0.0\ndata: {json.dumps(start)}\n\n"
        f"event: x\ndata: {json.dumps(unknown_end)}\n\n"
    )

    def respond(
        method: str, path: str, headers: dict[str, str], request_body: bytes
    ) -> ResponseTuple:
        return _sse_response(stream_body)

    completed, requests = _run_ts_program(tmp_path, respond, {"GBX_DELIVERY": "stream"})
    assert completed.returncode != 0, (
        "unknown event: x with data type call.end must not terminate the stream"
    )
    assert "the stream ended before call.end" in completed.stderr
    assert "call.end:" not in completed.stdout
    assert len(requests) == 1


def test_http_guide_typescript_terminal_200(tmp_path: Path) -> None:
    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        assert method == "POST"
        assert path == "/v1/calls"
        return _json_response(200, _succeeded_call())

    completed, requests = _run_ts_program(
        tmp_path, respond, {"GBX_IDEMPOTENCY_KEY": "persisted-key"}
    )
    assert completed.returncode == 0, completed.stderr
    assert "hello" in completed.stdout
    assert "charge: 0 micro-USD" in completed.stdout
    assert len(requests) == 1
    assert requests[0]["method"] == "POST"
    assert requests[0]["headers"]["authorization"] == "Bearer test-key"
    assert requests[0]["headers"]["idempotency-key"] == "persisted-key"


def test_http_guide_typescript_polls_after_202(tmp_path: Path) -> None:
    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        if method == "POST":
            assert path == "/v1/calls"
            return _json_response(202, call_payload("running"))
        assert method == "GET"
        assert path == f"/v1/calls/{CALL_ID}"
        return _json_response(200, _succeeded_call())

    completed, requests = _run_ts_program(tmp_path, respond)
    assert completed.returncode == 0, completed.stderr
    assert [request["method"] for request in requests] == ["POST", "GET"]
    assert requests[1]["path"] == f"/v1/calls/{CALL_ID}"


def test_http_guide_typescript_503_location_polls_without_resending(tmp_path: Path) -> None:
    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        if method == "POST":
            return (
                503,
                {
                    "Content-Type": "application/problem+json",
                    "Location": f"/v1/calls/{CALL_ID}",
                },
                json.dumps(_problem(503, "unavailable")).encode(),
            )
        assert method == "GET"
        assert path == f"/v1/calls/{CALL_ID}"
        return _json_response(200, _succeeded_call())

    completed, requests = _run_ts_program(tmp_path, respond)
    assert completed.returncode == 0, completed.stderr
    assert [request["method"] for request in requests] == ["POST", "GET"]
    assert sum(1 for request in requests if request["method"] == "POST") == 1
    assert requests[1]["path"] == f"/v1/calls/{CALL_ID}"


def test_http_guide_typescript_503_call_id_polls_without_resending(tmp_path: Path) -> None:
    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        if method == "POST":
            return _json_response(503, _problem(503, "unavailable", call_id=CALL_ID))
        assert method == "GET"
        assert path == f"/v1/calls/{CALL_ID}"
        return _json_response(200, _succeeded_call())

    completed, requests = _run_ts_program(tmp_path, respond)
    assert completed.returncode == 0, completed.stderr
    assert [request["method"] for request in requests] == ["POST", "GET"]
    assert sum(1 for request in requests if request["method"] == "POST") == 1
    assert requests[1]["path"] == f"/v1/calls/{CALL_ID}"


def test_http_guide_typescript_budget_exceeded_stops(tmp_path: Path) -> None:
    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        return _json_response(429, _problem(429, "budget_exceeded"), {"Retry-After": "3600"})

    completed, requests = _run_ts_program(tmp_path, respond)
    assert completed.returncode != 0
    assert len(requests) == 1
    assert requests[0]["method"] == "POST"
    assert "budget_exceeded" in completed.stderr
    assert "wait for the day cap to reset" in completed.stderr


def test_http_guide_typescript_retries_create_with_same_key(tmp_path: Path) -> None:
    posts = 0

    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        nonlocal posts
        if method == "POST":
            posts += 1
            if posts == 1:
                return _json_response(503, _problem(503, "unavailable"), {"Retry-After": "0"})
            return _json_response(202, call_payload("running"))
        assert method == "GET"
        assert path == f"/v1/calls/{CALL_ID}"
        return _json_response(200, _succeeded_call())

    completed, requests = _run_ts_program(tmp_path, respond, {"GBX_IDEMPOTENCY_KEY": "   "})
    assert completed.returncode == 0, completed.stderr
    posts_seen = [request for request in requests if request["method"] == "POST"]
    assert len(posts_seen) == 2
    keys = [request["headers"]["idempotency-key"] for request in posts_seen]
    assert keys[0] == keys[1]
    assert keys[0] == keys[0].strip() and keys[0] != ""
    assert re.fullmatch(r"[0-9a-f-]{36}", keys[0]) is not None
    assert [request["method"] for request in requests] == ["POST", "POST", "GET"]


def test_http_guide_typescript_poll_errors_keep_resume_hint(tmp_path: Path) -> None:
    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        if method == "POST":
            return _json_response(202, call_payload("running"))
        assert method == "GET"
        assert path == f"/v1/calls/{CALL_ID}"
        return _json_response(503, _problem(503, "unavailable"), {"Retry-After": "0"})

    completed, requests = _run_ts_program(tmp_path, respond, {"GBX_WAIT_SECONDS": "30"})
    assert completed.returncode != 0
    assert (
        f"gave up waiting for Call {CALL_ID}; resume with GET /v1/calls/{CALL_ID}"
        in completed.stderr
    )
    assert sum(1 for request in requests if request["method"] == "POST") == 1
    gets = [request for request in requests if request["method"] == "GET"]
    assert len(gets) == 5
    assert all(request["path"] == f"/v1/calls/{CALL_ID}" for request in gets)


def test_http_guide_typescript_poll_body_read_failure_is_retried(tmp_path: Path) -> None:
    gets = 0

    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        nonlocal gets
        if method == "POST":
            return _json_response(202, call_payload("running"))
        gets += 1
        if gets == 1:
            return 200, {"Content-Type": "application/json"}, b"not json"
        return _json_response(200, _succeeded_call())

    completed, requests = _run_ts_program(tmp_path, respond)
    assert completed.returncode == 0, completed.stderr
    assert [request["method"] for request in requests] == ["POST", "GET", "GET"]
    assert requests[1]["path"] == f"/v1/calls/{CALL_ID}"


def test_http_guide_typescript_poll_error_keeps_resume_hint(tmp_path: Path) -> None:
    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        if method == "POST":
            return _json_response(202, call_payload("running"))
        return _json_response(403, _problem(403, "forbidden"))

    completed, requests = _run_ts_program(tmp_path, respond)
    assert completed.returncode != 0
    assert (
        f"gave up waiting for Call {CALL_ID}; resume with GET /v1/calls/{CALL_ID}"
        in completed.stderr
    )
    assert [request["method"] for request in requests] == ["POST", "GET"]


def test_http_guide_typescript_poll_deadline_starts_after_create(tmp_path: Path) -> None:
    def respond(method: str, path: str, headers: dict[str, str], body: bytes) -> ResponseTuple:
        if method == "POST":
            time.sleep(1.2)
            return _json_response(202, call_payload("running"))
        assert method == "GET"
        assert path == f"/v1/calls/{CALL_ID}"
        return _json_response(200, _succeeded_call())

    completed, requests = _run_ts_program(tmp_path, respond, {"GBX_WAIT_SECONDS": "1"})
    assert completed.returncode == 0, completed.stderr
    assert [request["method"] for request in requests] == ["POST", "GET"]
