"""Shared helpers for the Python half of the live contract suite."""

from __future__ import annotations

import base64
import hashlib
import http.server
import json
import os
import re
import select
import ssl
import subprocess
import sys
import threading
import time
import uuid
from collections.abc import Iterator
from contextlib import contextmanager, suppress
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import httpx
from gearbox import (
    AliasRef,
    AsyncClient,
    Call,
    CallRequest,
    CallRequestDelivery,
    Client,
    ContentBlock,
    ContentBlockType,
    Credential,
    GearboxError,
    MediaSource,
    MediaSourceType,
    Message,
    MessageRole,
    SelectorRef,
    bedrock_short_term_key,
)

MODEL_ALIAS = "contract"
STREAM_KEY_ENV = "GEARBOX_KEY_STREAM"
BEDROCK_SECRET = "bedrock-api-key-stub!"
SYNC_KEY_ENV = "GEARBOX_KEY_SYNC"
BULK_KEY_ENV = "GEARBOX_KEY_BULK"
REPO_ROOT = Path(__file__).resolve().parents[2]
ACCEPT_EXAMPLE = REPO_ROOT / "docs/reference/api/examples/acceptCall.json"
_PLACEHOLDER = re.compile(r"<[^<>]+>")

PNG_BYTES = b"\x89PNG\r\n\x1a\ncontract-png"
PDF_BYTES = b"%PDF-1.7\ncontract-pdf\n"
GIF_BYTES = b"GIF89a-contract"
BMP_BYTES = b"BM-contract"


def url() -> str:
    return os.environ["GEARBOX_URL"]


def stub_url() -> str:
    return os.environ["GEARBOX_STUB_URL"].rstrip("/")


def ca_file() -> str | None:
    return os.environ.get("GEARBOX_CA_FILE") or None


def _verify() -> ssl.SSLContext | None:
    ca = ca_file()
    return ssl.create_default_context(cafile=ca) if ca else None


def make_sync_client(
    key_env: str = SYNC_KEY_ENV,
    *,
    base_url: str | None = None,
    transport: httpx.BaseTransport | None = None,
    **kwargs: Any,
) -> Client:
    if transport is None and (verify := _verify()) is not None:
        transport = httpx.HTTPTransport(verify=verify)
    return Client(base_url or url(), os.environ[key_env], transport=transport, **kwargs)


def make_async_client(
    key_env: str = SYNC_KEY_ENV,
    *,
    base_url: str | None = None,
    transport: httpx.AsyncBaseTransport | None = None,
    **kwargs: Any,
) -> AsyncClient:
    if transport is None and (verify := _verify()) is not None:
        transport = httpx.AsyncHTTPTransport(verify=verify)
    return AsyncClient(base_url or url(), os.environ[key_env], transport=transport, **kwargs)


def marker(name: str) -> str:
    return f"contract-{name}-{uuid.uuid4().hex[:16]}"


def text_request(text: str) -> CallRequest:
    return CallRequest(
        model=AliasRef(alias=MODEL_ALIAS),
        messages=[
            Message(
                role=MessageRole.USER,
                content=[ContentBlock(type=ContentBlockType.TEXT, text=text)],
            )
        ],
    )


@dataclass(frozen=True)
class StreamFormat:
    provider: str
    deployment: str
    route: str
    sync_route: str
    credentials: dict[str, Credential] | None = None
    tls: bool = False


STREAM_FORMATS: tuple[StreamFormat, ...] = (
    StreamFormat(
        "openai",
        "contract-stream-openai",
        "/v1/chat/completions",
        "/v1/chat/completions",
    ),
    StreamFormat(
        "anthropic",
        "contract-stream-anthropic",
        "/v1/messages",
        "/v1/messages",
    ),
    StreamFormat(
        "bedrock",
        "contract-stream-bedrock",
        "/model/contract-model/converse-stream",
        "/model/contract-model/converse",
        {"bedrock": bedrock_short_term_key(BEDROCK_SECRET)},
        True,
    ),
)


def stream_request(provider: str, text: str) -> CallRequest:
    return CallRequest(
        model=SelectorRef(family="stream-stub", version="1", provider=provider),
        messages=[
            Message(
                role=MessageRole.USER,
                content=[ContentBlock(type=ContentBlockType.TEXT, text=text)],
            )
        ],
    )


def alias_request(alias: str, text: str) -> CallRequest:
    return CallRequest(
        model=AliasRef(alias=alias),
        messages=[
            Message(
                role=MessageRole.USER,
                content=[ContentBlock(type=ContentBlockType.TEXT, text=text)],
            )
        ],
    )


def assert_stub_route(record: dict[str, Any], fmt: StreamFormat, stream: bool) -> None:
    want_route = fmt.route if stream else fmt.sync_route
    assert record["route"] == want_route, record
    assert record["stream"] is stream, record
    assert record["tls"] is fmt.tls, record


def assert_attempt(
    call: Call,
    index: int,
    deployment: str,
    rung: int,
    state: str,
    outcome: str | None = None,
) -> None:
    assert index < len(call.attempts), f"call has {len(call.attempts)} Attempts"
    attempt = call.attempts[index]
    assert attempt.deployment == deployment, attempt
    assert attempt.rung == rung, attempt
    assert str(attempt.state) == state, attempt
    if outcome is None:
        assert attempt.outcome is None, attempt
    else:
        assert attempt.outcome is not None and str(attempt.outcome) == outcome, attempt


def assert_held_delete_settled(end: Call, readback: Call, deployment: str) -> None:
    """A held in-flight DELETE ends cancelled unless the provider responds first."""
    assert str(end.state) in {"cancelled", "succeeded", "failed"}, end
    assert end.state == readback.state, (end.state, readback.state)
    assert len(end.attempts) == 1 and len(readback.attempts) == 1, (
        end.attempts,
        readback.attempts,
    )
    attempt, read_attempt = end.attempts[0], readback.attempts[0]
    assert attempt.deployment == deployment and attempt.rung == 0, attempt
    assert (
        read_attempt.deployment,
        read_attempt.rung,
        str(read_attempt.state),
        str(read_attempt.outcome),
    ) == (
        attempt.deployment,
        attempt.rung,
        str(attempt.state),
        str(attempt.outcome),
    ), (attempt, read_attempt)
    if str(end.state) == "cancelled":
        assert str(attempt.state) == "failed" and str(attempt.outcome) == "cancelled", attempt
    elif str(end.state) == "succeeded":
        assert str(attempt.state) == "succeeded" and attempt.outcome is None, attempt
    else:
        assert str(attempt.state) == "failed", attempt


def delta_text(events: list[Any]) -> str:
    return "".join(
        str(delta.text or "")
        for event in events
        if str(getattr(event, "type", "")) == "block.delta"
        for delta in [event.delta]
        if str(delta.type) == "text"
    )


def input_json(events: list[Any]) -> str:
    return "".join(
        str(delta.partial_json or "")
        for event in events
        if str(getattr(event, "type", "")) == "block.delta"
        for delta in [event.delta]
        if str(delta.type) == "input_json"
    )


def event_types(events: list[Any]) -> list[str]:
    return [str(getattr(event, "type", "")) for event in events]


def base64_source(media_type: str, data: bytes) -> MediaSource:
    return MediaSource(
        type=MediaSourceType.BASE64,
        media_type=media_type,
        data=base64.b64encode(data).decode("ascii"),
    )


def image_block(data: bytes = PNG_BYTES, media_type: str = "image/png") -> ContentBlock:
    return ContentBlock(type=ContentBlockType.IMAGE, source=base64_source(media_type, data))


def document_block(data: bytes = PDF_BYTES, media_type: str = "application/pdf") -> ContentBlock:
    return ContentBlock(type=ContentBlockType.DOCUMENT, source=base64_source(media_type, data))


def media_request(text: str, *blocks: ContentBlock) -> CallRequest:
    return CallRequest(
        model=AliasRef(alias=MODEL_ALIAS),
        messages=[
            Message(
                role=MessageRole.USER,
                content=[ContentBlock(type=ContentBlockType.TEXT, text=text), *blocks],
            )
        ],
    )


def raw_http_client() -> httpx.Client:
    """A plain HTTP client, for the published curl examples."""
    return httpx.Client(verify=_verify() or True, timeout=30.0)


def published_accept_example(text: str) -> dict[str, Any]:
    """Load the published accept example and replace only its documented placeholders."""
    if not ACCEPT_EXAMPLE.is_file():
        raise AssertionError(
            f"{ACCEPT_EXAMPLE} is missing; run just contract-test, which generates it"
        )
    example: dict[str, Any] = json.loads(ACCEPT_EXAMPLE.read_text(encoding="utf-8"))
    replacements = {
        "/messages/0/content/0/text": text,
        "/model/alias": MODEL_ALIAS,
    }
    for pointer, value in replacements.items():
        _set_pointer(example, pointer, value)
    leftover = _find_placeholder(example, "")
    if leftover is not None:
        pointer, token = leftover
        raise AssertionError(
            f"the published example still carries placeholder {token!r} at {pointer}; "
            "update the substitution map"
        )
    return example


def _set_pointer(root: Any, pointer: str, value: str) -> None:
    parts = pointer.strip("/").split("/")
    current = root
    for index, part in enumerate(parts):
        last = index == len(parts) - 1
        if isinstance(current, dict):
            if part not in current:
                raise AssertionError(f"the published example has no value at {pointer}")
            if last:
                _require_placeholder(current[part], pointer)
                current[part] = value
                return
            current = current[part]
        elif isinstance(current, list):
            try:
                position = int(part)
            except ValueError:
                raise AssertionError(f"the published example has no value at {pointer}") from None
            if position < 0 or position >= len(current):
                raise AssertionError(f"the published example has no value at {pointer}")
            if last:
                _require_placeholder(current[position], pointer)
                current[position] = value
                return
            current = current[position]
        else:
            raise AssertionError(f"the published example has no value at {pointer}")


def _require_placeholder(existing: Any, pointer: str) -> None:
    if not isinstance(existing, str) or _PLACEHOLDER.search(existing) is None:
        raise AssertionError(
            f"{pointer} is {existing!r}, not a placeholder; the published example changed"
        )


def _find_placeholder(root: Any, pointer: str) -> tuple[str, str] | None:
    if isinstance(root, dict):
        for key, value in root.items():
            found = _find_placeholder(value, f"{pointer}/{key}")
            if found is not None:
                return found
    elif isinstance(root, list):
        for index, value in enumerate(root):
            found = _find_placeholder(value, f"{pointer}/{index}")
            if found is not None:
                return found
    elif isinstance(root, str):
        match = _PLACEHOLDER.search(root)
        if match is not None:
            return pointer, match.group(0)
    return None


def async_transport() -> httpx.AsyncBaseTransport | None:
    verify = _verify()
    return httpx.AsyncHTTPTransport(verify=verify) if verify else None


def sync_transport() -> httpx.BaseTransport:
    return httpx.HTTPTransport(verify=_verify() or True)


def async_http_transport() -> httpx.AsyncBaseTransport:
    return httpx.AsyncHTTPTransport(verify=_verify() or True)


class MethodRecorder(httpx.BaseTransport):
    def __init__(self, inner: httpx.BaseTransport) -> None:
        self._inner = inner
        self.methods: list[str] = []

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        self.methods.append(request.method)
        return self._inner.handle_request(request)

    def close(self) -> None:
        self._inner.close()


class AsyncMethodRecorder(httpx.AsyncBaseTransport):
    def __init__(self, inner: httpx.AsyncBaseTransport) -> None:
        self._inner = inner
        self.methods: list[str] = []

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        self.methods.append(request.method)
        return await self._inner.handle_async_request(request)

    async def aclose(self) -> None:
        await self._inner.aclose()


class CutBeforeFrame(httpx.BaseTransport):
    def __init__(self, inner: httpx.BaseTransport) -> None:
        self._inner = inner
        self.cut = False

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        response = self._inner.handle_request(request)
        if not self.cut and request.method == "POST" and request.url.path == "/v1/calls":
            self.cut = True
            response.close()
            raise httpx.ReadError("contract: cut before the first frame")
        return response

    def close(self) -> None:
        self._inner.close()


class AsyncCutBeforeFrame(httpx.AsyncBaseTransport):
    def __init__(self, inner: httpx.AsyncBaseTransport) -> None:
        self._inner = inner
        self.cut = False

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        response = await self._inner.handle_async_request(request)
        if not self.cut and request.method == "POST" and request.url.path == "/v1/calls":
            self.cut = True
            await response.aclose()
            raise httpx.ReadError("contract: cut before the first frame")
        return response

    async def aclose(self) -> None:
        await self._inner.aclose()


_STREAM_CHILD_SCRIPT = r"""
import asyncio
import os
import sys

import httpx
from gearbox import AsyncClient, Client

mode, mark, log_path = sys.argv[1], sys.argv[2], sys.argv[3]


def log_method(method):
    with open(log_path, "a", encoding="utf-8") as handle:
        handle.write(method + "\n")


class SyncLog(httpx.BaseTransport):
    def __init__(self):
        self.inner = httpx.HTTPTransport(verify=os.environ.get("GEARBOX_CA_FILE") or True)

    def handle_request(self, request):
        log_method(request.method)
        return self.inner.handle_request(request)

    def close(self):
        self.inner.close()


class AsyncLog(httpx.AsyncBaseTransport):
    def __init__(self):
        self.inner = httpx.AsyncHTTPTransport(verify=os.environ.get("GEARBOX_CA_FILE") or True)

    async def handle_async_request(self, request):
        log_method(request.method)
        return await self.inner.handle_async_request(request)

    async def aclose(self):
        await self.inner.aclose()


request = {
    "model": {"family": "stream-stub", "version": "1", "provider": "openai"},
    "messages": [
        {"role": "user", "content": [{"type": "text", "text": f"STREAM_HOLD:{mark} {mark}"}]}
    ],
}
state = {"call_id": ""}


def observe(event):
    if type(event).__name__ == "StreamCallStartEvent":
        state["call_id"] = event.id
    if type(event).__name__ == "StreamBlockDeltaEvent":
        print(f"READY {state['call_id']}", flush=True)


if mode == "sync":
    client = Client(os.environ["GEARBOX_URL"], os.environ["GEARBOX_KEY_STREAM"], transport=SyncLog())
    try:
        with client.stream_call(request) as stream:
            for event in stream:
                observe(event)
    finally:
        client.close()
else:
    async def main():
        client = AsyncClient(
            os.environ["GEARBOX_URL"], os.environ["GEARBOX_KEY_STREAM"], transport=AsyncLog()
        )
        try:
            async with client.stream_call(request) as stream:
                async for event in stream:
                    observe(event)
        finally:
            await client.close()

    asyncio.run(main())
"""


def spawn_stream_child(mode: str, mark: str, log_path: Path) -> str:
    env = os.environ.copy()
    env["PYTHONUNBUFFERED"] = "1"
    proc = subprocess.Popen(
        [sys.executable, "-c", _STREAM_CHILD_SCRIPT, mode, mark, str(log_path)],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        env=env,
    )
    try:
        assert proc.stdout is not None
        deadline = time.monotonic() + 20.0
        line = ""
        while time.monotonic() < deadline:
            ready, _, _ = select.select([proc.stdout], [], [], 0.2)
            if not ready:
                continue
            line = proc.stdout.readline()
            if not line:
                break
            if line.startswith("READY "):
                break
        if not line.startswith("READY "):
            proc.kill()
            _, stderr = proc.communicate(timeout=10)
            raise AssertionError(f"child process never reported READY: {stderr}")
        call_id = line.strip().split()[1]
        proc.kill()
        proc.wait(timeout=10)
        return call_id
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=10)


def invalid_request() -> CallRequest:
    """A Call the server refuses: the contract requires at least one message."""
    return CallRequest(model=AliasRef(alias=MODEL_ALIAS), messages=[])


def async_request(text: str) -> CallRequest:
    request = text_request(text)
    request.delivery = CallRequestDelivery.ASYNC
    return request


def call_text(call: Call) -> str:
    return "".join(block.text or "" for block in call.content or [] if str(block.type) == "text")


def sha256_hex(value: str) -> str:
    return hashlib.sha256(value.encode()).hexdigest()


def stub_calls() -> list[dict[str, Any]]:
    response = httpx.get(stub_url() + "/calls", timeout=10.0)
    response.raise_for_status()
    calls: list[dict[str, Any]] = response.json()["calls"]
    return calls


def stub_calls_for(marker: str) -> list[dict[str, Any]]:
    return [call for call in stub_calls() if marker in call.get("last_user_text", "")]


def stub_call_for(marker: str) -> dict[str, Any]:
    found = stub_calls_for(marker)
    assert len(found) == 1, f"provider saw {len(found)} requests for {marker}, want 1"
    return found[0]


class PollCounter(httpx.BaseTransport):
    """Counts the GETs a client sends to one Call."""

    def __init__(self, transport: httpx.BaseTransport | None = None) -> None:
        self._transport = transport or httpx.HTTPTransport()
        self.count = 0

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        if _is_call_poll(request):
            self.count += 1
        return self._transport.handle_request(request)

    def close(self) -> None:
        self._transport.close()


class AsyncPollCounter(httpx.AsyncBaseTransport):
    """Counts the GETs an async client sends to one Call."""

    def __init__(self, transport: httpx.AsyncBaseTransport) -> None:
        self._transport = transport
        self.count = 0

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        if _is_call_poll(request):
            self.count += 1
        return await self._transport.handle_async_request(request)

    async def aclose(self) -> None:
        await self._transport.aclose()


def _is_call_poll(request: httpx.Request) -> bool:
    return request.method == "GET" and request.url.path.startswith("/v1/calls/")


def poll_counter() -> PollCounter:
    return PollCounter(httpx.HTTPTransport(verify=_verify() or True))


def async_poll_counter() -> AsyncPollCounter:
    return AsyncPollCounter(httpx.AsyncHTTPTransport(verify=_verify() or True))


def release_holds(marker: str) -> None:
    """Release the HOLD turns carrying marker; releases are sticky per marker."""
    with suppress(httpx.HTTPError):
        httpx.post(
            stub_url() + "/release", params={"marker": marker}, timeout=10.0
        ).raise_for_status()


class SessionCancelCounter(httpx.BaseTransport):
    """Counts the Session-cancel requests the client actually sends."""

    def __init__(self, transport: httpx.BaseTransport | None = None) -> None:
        self._transport = transport or httpx.HTTPTransport()
        self.count = 0

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        if _is_session_cancel(request):
            self.count += 1
        return self._transport.handle_request(request)

    def close(self) -> None:
        self._transport.close()


class AsyncSessionCancelCounter(httpx.AsyncBaseTransport):
    """Counts the Session-cancel requests an async client actually sends."""

    def __init__(self, transport: httpx.AsyncBaseTransport) -> None:
        self._transport = transport
        self.count = 0

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        if _is_session_cancel(request):
            self.count += 1
        return await self._transport.handle_async_request(request)

    async def aclose(self) -> None:
        await self._transport.aclose()


def _is_session_cancel(request: httpx.Request) -> bool:
    path = request.url.path
    return (
        request.method == "DELETE" and path.startswith("/v1/sessions/") and path.endswith("/calls")
    )


def session_cancel_counter() -> SessionCancelCounter:
    return SessionCancelCounter(httpx.HTTPTransport(verify=_verify() or True))


def async_session_cancel_counter() -> AsyncSessionCancelCounter:
    return AsyncSessionCancelCounter(httpx.AsyncHTTPTransport(verify=_verify() or True))


def wait_terminal(client: Client, call_id: str) -> None:
    with suppress(GearboxError):
        client.wait_call(call_id, deadline=30.0)


async def wait_terminal_async(client: AsyncClient, call_id: str) -> None:
    with suppress(GearboxError):
        await client.wait_call(call_id, deadline=30.0)


def cancel_and_wait(client: Client, call_id: str) -> None:
    with suppress(GearboxError):
        client.cancel_call(call_id)
        client.wait_call(call_id, deadline=15.0)


async def cancel_and_wait_async(client: AsyncClient, call_id: str) -> None:
    with suppress(GearboxError):
        await client.cancel_call(call_id)
        await client.wait_call(call_id, deadline=15.0)


class Proxy:
    """A running rewriting proxy and the GETs it has seen."""

    def __init__(self, url: str) -> None:
        self.url = url
        self.gets = 0


class _ProxyHandler(http.server.BaseHTTPRequestHandler):
    target = ""
    old = b""
    new = b""
    upstream: httpx.Client
    proxy: Proxy

    def _forward(self) -> None:
        if self.command == "GET" and self.path.startswith("/v1/calls/"):
            self.proxy.gets += 1
        length = int(self.headers.get("content-length") or 0)
        body = self.rfile.read(length) if length else None
        headers = {
            key: value
            for key, value in self.headers.items()
            if key.lower() not in ("host", "content-length", "accept-encoding")
        }
        headers["accept-encoding"] = "identity"
        response = self.upstream.request(
            self.command, self.target + self.path, content=body, headers=headers
        )
        payload = response.content.replace(self.old, self.new)
        self.send_response(response.status_code)
        for key, value in response.headers.items():
            if key.lower() in ("content-length", "transfer-encoding", "connection"):
                continue
            self.send_header(key, value)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    do_GET = _forward
    do_POST = _forward
    do_DELETE = _forward

    def log_message(self, *args: Any) -> None:
        pass


@contextmanager
def rewriting_proxy(old: bytes, new: bytes) -> Iterator[Proxy]:
    """Serve a plain-HTTP proxy that rewrites the server's response bodies."""
    upstream = httpx.Client(verify=_verify() or True)
    proxy = Proxy("")
    handler = type(
        "ProxyHandler",
        (_ProxyHandler,),
        {"target": url().rstrip("/"), "old": old, "new": new, "upstream": upstream, "proxy": proxy},
    )
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
    proxy.url = f"http://127.0.0.1:{server.server_port}"
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield proxy
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
        upstream.close()
