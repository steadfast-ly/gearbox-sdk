from __future__ import annotations

import asyncio
import json
import socket
import threading
import time
from contextlib import suppress
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

import httpx
import pytest
from pydantic import BaseModel
from pydantic_ai import AgentRunResultEvent, NativeOutput, PromptedOutput
from pydantic_ai.messages import (
    AudioUrl,
    BinaryContent,
    DocumentUrl,
    ImageUrl,
    ModelRequest,
    PartEndEvent,
    PartStartEvent,
    TextContent,
    TextPart,
    ToolReturnPart,
    UploadedFile,
    UserPromptPart,
    VideoUrl,
)
from pydantic_ai.models import ModelRequestParameters
from pydantic_ai.settings import ModelSettings, ToolOrOutput
from pydantic_ai.tools import ToolDefinition

from gearbox import (
    AsyncClient,
    Call,
    Client,
    ContentBlockType,
    NamedToolChoice,
    NotFoundError,
    PolicyDeniedError,
    WaitTimeoutError,
)
from gearbox.pydantic_ai import GearboxModel, _output_schema, _tool_choice, make_agent

from .conftest import (
    CALL_ID,
    Handler,
    call_payload,
    make_async_client,
    make_client,
    minimal_request,
    problem_payload,
    problem_response,
    run,
)


class Fruit(BaseModel):
    name: str
    color: str


USAGE = {
    "input": 10,
    "uncached": 5,
    "cache_read": 5,
    "cache_write_5m": 0,
    "cache_write_1h": 0,
    "output": 2,
    "reasoning": 0,
}


def body_of(request: httpx.Request) -> dict[str, Any]:
    return json.loads(request.content)


def sse(event: str, payload: dict[str, Any], *, event_id: str | None = None) -> str:
    lines = [f"event: {event}"]
    if event_id is not None:
        lines.append(f"id: {event_id}")
    lines.append("data: " + json.dumps(payload, separators=(",", ":")))
    return "\n".join(lines) + "\n\n"


def call_start(**overrides: Any) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "type": "call.start",
        "id": CALL_ID,
        "state": "running",
        "resolved": call_payload()["resolved"],
        "flags": [],
    }
    payload.update(overrides)
    return payload


def call_end(state: str = "succeeded", **overrides: Any) -> dict[str, Any]:
    return {**call_payload(state, **overrides), "type": "call.end"}


def succeeded_stream(text: str = "hello") -> str:
    return sse("call.start", call_start(), event_id="0.0") + sse(
        "call.end",
        call_end(
            content=[{"type": "text", "text": text}],
            stop_reason="end_turn",
            usage=USAGE,
        ),
    )


def failed_stream() -> str:
    return sse("call.start", call_start(), event_id="0.0") + sse(
        "call.end",
        call_end(
            "failed",
            error=problem_payload("policy_denied", 403),
            usage=USAGE,
        ),
    )


class BlockingSyncStream(httpx.SyncByteStream):
    def __init__(self, first: bytes) -> None:
        self._first = first
        self._release = threading.Event()
        self.blocked = threading.Event()
        self.closed = False

    def __iter__(self):
        if self._first:
            yield self._first
        self.blocked.set()
        self._release.wait(timeout=5)

    def close(self) -> None:
        self.closed = True
        self._release.set()


class StalledSyncStream(httpx.SyncByteStream):
    def __init__(self) -> None:
        self._release = threading.Event()
        self.started = threading.Event()
        self.closed = False

    def __iter__(self):
        self.started.set()
        self._release.wait(timeout=5)
        yield b""

    def close(self) -> None:
        self.closed = True
        self._release.set()


class BlockingAsyncStream(httpx.AsyncByteStream):
    def __init__(self, first: bytes) -> None:
        self._first = first
        self._release = asyncio.Event()
        self.blocked = asyncio.Event()
        self.closed = False

    async def __aiter__(self):
        if self._first:
            yield self._first
        self.blocked.set()
        await self._release.wait()

    async def aclose(self) -> None:
        self.closed = True
        self._release.set()


class StalledAsyncStream(httpx.AsyncByteStream):
    def __init__(self) -> None:
        self._release = asyncio.Event()
        self.started = asyncio.Event()
        self.closed = False

    async def __aiter__(self):
        self.started.set()
        await self._release.wait()
        yield b""

    async def aclose(self) -> None:
        self.closed = True
        self._release.set()


class DelayedSyncStream(httpx.SyncByteStream):
    def __init__(self, before: bytes, after: bytes, delay: float) -> None:
        self._before = before
        self._after = after
        self._delay = delay

    def __iter__(self):
        yield self._before
        time.sleep(self._delay)
        yield self._after


class DelayedAsyncStream(httpx.AsyncByteStream):
    def __init__(self, before: bytes, after: bytes, delay: float) -> None:
        self._before = before
        self._after = after
        self._delay = delay

    async def __aiter__(self):
        yield self._before
        await asyncio.sleep(self._delay)
        yield self._after


class StallingStreamServer:
    def __init__(self, first_event: bytes, *, stall_headers: bool = False) -> None:
        self._first_event = first_event
        self._stall_headers = stall_headers
        self._posts = 0
        self.closed = threading.Event()
        self.methods: list[str] = []
        self._connections: list[socket.socket] = []
        outer = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, _format: str, *args: Any) -> None:
                pass

            def setup(self) -> None:
                super().setup()
                outer._connections.append(self.connection)

            def do_POST(self) -> None:
                outer.methods.append("POST")
                outer._posts += 1
                length = int(self.headers.get("content-length", "0"))
                self.rfile.read(length)
                if outer._stall_headers:
                    if outer._posts == 1:
                        self.connection.settimeout(3.0)
                        try:
                            while self.connection.recv(1):
                                pass
                        except OSError:
                            pass
                        self.close_connection = True
                        outer.closed.set()
                        return
                    body = outer._first_event
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    self.wfile.flush()
                    return
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Transfer-Encoding", "chunked")
                self.end_headers()
                chunk = outer._first_event
                self.wfile.write(f"{len(chunk):x}\r\n".encode() + chunk + b"\r\n")
                self.wfile.flush()
                self.connection.settimeout(3.0)
                try:
                    while self.connection.recv(1):
                        pass
                except OSError:
                    pass
                self.close_connection = True
                outer.closed.set()

            def do_DELETE(self) -> None:
                outer.methods.append("DELETE")
                body = json.dumps(call_payload("cancelled")).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                self.wfile.flush()
                self.close_connection = True

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self._server.server_address[1]}"
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)

    def __enter__(self) -> StallingStreamServer:
        self._thread.start()
        return self

    def __exit__(self, *args: object) -> None:
        for connection in self._connections:
            with suppress(OSError):
                connection.shutdown(socket.SHUT_RDWR)
            with suppress(OSError):
                connection.close()
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=2)


def make_stream_client(kind: str, handler: Handler) -> Client | AsyncClient:
    return make_client(handler) if kind == "sync" else make_async_client(handler)


async def close_stream_client(client: Client | AsyncClient) -> None:
    if isinstance(client, AsyncClient):
        await client.close()


def blocking_stream(kind: str, first: bytes) -> BlockingSyncStream | BlockingAsyncStream:
    if kind == "sync":
        return BlockingSyncStream(first)
    return BlockingAsyncStream(first)


def stalled_stream(kind: str) -> StalledSyncStream | StalledAsyncStream:
    if kind == "sync":
        return StalledSyncStream()
    return StalledAsyncStream()


def delayed_stream(
    kind: str, before: bytes, after: bytes, delay: float
) -> DelayedSyncStream | DelayedAsyncStream:
    if kind == "sync":
        return DelayedSyncStream(before, after, delay)
    return DelayedAsyncStream(before, after, delay)


async def wait_for_event(event: Any, kind: str) -> None:
    if kind == "async":
        await asyncio.wait_for(event.wait(), timeout=2)
        return
    await asyncio.wait_for(asyncio.to_thread(event.wait, 2), timeout=3)


def test_text_answer() -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model, system_prompt="be brief")
    result = agent.run_sync("hi")

    assert result.output == "hello"
    assert seen[0]["model"] == {"alias": "claude"}
    assert seen[0]["system"] == [{"type": "text", "text": "be brief"}]
    assert seen[0]["messages"] == [{"role": "user", "content": [{"type": "text", "text": "hi"}]}]
    assert "output_schema" not in seen[0]
    assert result.usage.input_tokens == 10
    assert result.usage.cache_read_tokens == 5
    assert result.usage.output_tokens == 2


def test_structured_output_always_sends_the_schema() -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[],
                output={"name": "apple", "color": "red"},
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model, output_type=Fruit)
    result = agent.run_sync("a fruit")

    assert result.output == Fruit(name="apple", color="red")
    request = seen[0]
    assert request["output_schema"]["properties"].keys() == {"name", "color"}
    assert all(tool["name"] != "final_result" for tool in request.get("tools", []))


def test_tool_call_round_trip() -> None:
    requests: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(body_of(request))
        if len(requests) == 1:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[
                        {
                            "type": "tool_use",
                            "id": "toolu_1",
                            "name": "lookup",
                            "input": {"city": "Paris"},
                        }
                    ],
                    stop_reason="tool_use",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "It is sunny."}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)

    @agent.tool_plain
    def lookup(city: str) -> str:
        """Look up the weather."""
        return f"sunny in {city}"

    result = agent.run_sync("weather?")

    assert result.output == "It is sunny."
    assert [tool["name"] for tool in requests[0]["tools"]] == ["lookup"]
    second_messages = requests[1]["messages"]
    tool_result = next(
        block
        for message in second_messages
        for block in message["content"]
        if block["type"] == "tool_result"
    )
    assert tool_result["tool_use_id"] == "toolu_1"
    assert tool_result["content"] == "sunny in Paris"


def test_failed_call_raises_the_mapped_error() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json=call_payload("failed", error=problem_payload("policy_denied", 403), usage=USAGE),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)
    with pytest.raises(PolicyDeniedError):
        agent.run_sync("hi")


def test_make_agent_disables_output_retries() -> None:
    model = GearboxModel(make_client(lambda request: httpx.Response(200)), "claude")
    agent = make_agent(model, output_type=Fruit)
    assert agent._max_output_retries == 0

    with_tool_retries = make_agent(model, retries={"tools": 2})
    assert with_tool_retries._max_output_retries == 0

    with_int_retries = make_agent(model, retries=3)
    assert with_int_retries._max_output_retries == 0


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_succeeded_counts_usage_once(kind: str) -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, content=succeeded_stream("hello").encode())

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            agent = make_agent(GearboxModel(client, "claude"))
            async with agent.run_stream("hi") as result:
                output = await result.get_output()
                usage = result.usage
            assert output == "hello"
            assert usage.input_tokens == 10, "usage must be counted once from call.end"
            assert usage.cache_read_tokens == 5
            assert usage.output_tokens == 2
            assert usage.requests == 1
        finally:
            await close_stream_client(client)

    run(scenario())
    assert len(seen) == 1
    assert seen[0].method == "POST"
    assert body_of(seen[0])["delivery"] == "stream"


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_failed_call_raises_the_mapped_error(kind: str) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, content=failed_stream().encode())

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            agent = make_agent(GearboxModel(client, "claude"))
            with pytest.raises(PolicyDeniedError) as raised:
                async with agent.run_stream("hi") as result:
                    await result.get_output()
            assert raised.value.call_id == CALL_ID
            assert raised.value.idempotency_key
        finally:
            await close_stream_client(client)

    run(scenario())


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_detached_reattaches_with_cursor(kind: str) -> None:
    seen: list[httpx.Request] = []
    detached = (
        sse("call.start", call_start(), event_id="0.0")
        + sse(
            "attempt.start",
            {
                "type": "attempt.start",
                "number": 1,
                "purpose": "initial",
                "rung": 0,
                "deployment": "d1",
            },
            event_id="1.0",
        )
        + sse("call.detached", {**call_payload("running"), "type": "call.detached"})
    )
    attached = sse("call.start", call_start()) + sse(
        "call.end",
        call_end(
            content=[{"type": "text", "text": "reattached"}],
            stop_reason="end_turn",
            usage=USAGE,
        ),
    )

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "POST":
            return httpx.Response(200, content=detached.encode())
        return httpx.Response(200, content=attached.encode())

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            agent = make_agent(GearboxModel(client, "claude"))
            async with agent.run_stream("hi") as result:
                assert await result.get_output() == "reattached"
        finally:
            await close_stream_client(client)

    run(scenario())
    assert [request.method for request in seen] == ["POST", "GET"]
    assert seen[1].url.path == f"/v1/calls/{CALL_ID}/events"
    assert seen[1].headers["last-event-id"] == "1.0"


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_deadline_across_reattach_uses_original_deadline(kind: str) -> None:
    seen: list[httpx.Request] = []
    detached = delayed_stream(
        kind,
        sse("call.start", call_start(), event_id="0.0").encode(),
        sse("call.detached", {**call_payload("running"), "type": "call.detached"}).encode(),
        0.4,
    )
    stalled = blocking_stream(kind, sse("call.start", call_start()).encode())

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "POST":
            return httpx.Response(200, stream=detached)
        if request.method == "GET":
            return httpx.Response(200, stream=stalled)
        return httpx.Response(200, json=call_payload("cancelled"))

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            agent = make_agent(GearboxModel(client, "claude", deadline=0.6))
            started = time.monotonic()
            with pytest.raises(WaitTimeoutError) as raised:
                async with agent.run_stream("hi") as result:
                    await result.get_output()
            elapsed = time.monotonic() - started
            assert raised.value.call_id == CALL_ID
            assert raised.value.idempotency_key
            assert stalled.closed
            assert 0.5 <= elapsed < 0.85, "the re-attach must keep the original deadline"
        finally:
            await close_stream_client(client)

    run(scenario())
    assert [request.method for request in seen] == ["POST", "GET", "DELETE"]
    assert seen[2].url.path == f"/v1/calls/{CALL_ID}"


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_open_token_timeout_before_deadline_propagates(kind: str) -> None:
    seen: list[httpx.Request] = []
    token_calls = 0

    def token() -> str:
        nonlocal token_calls
        token_calls += 1
        if token_calls == 1:
            raise TimeoutError("token source timed out")
        return "test-token"

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "POST":
            return httpx.Response(200, content=sse("call.start", call_start()).encode())
        return httpx.Response(200, json=call_payload("cancelled"))

    async def scenario() -> None:
        client = (
            make_client(handler, token=token)
            if kind == "sync"
            else make_async_client(handler, token=token)
        )
        try:
            agent = make_agent(GearboxModel(client, "claude", deadline=10.0))
            with pytest.raises(TimeoutError, match="token source timed out"):
                async with agent.run_stream("hi") as result:
                    await result.get_output()
        finally:
            await close_stream_client(client)

    run(scenario())
    assert seen == [], "a token TimeoutError before the deadline must not re-POST or DELETE"
    assert token_calls == 1


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_events_replay_the_terminal_answer(kind: str) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, content=succeeded_stream("hello").encode())

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            agent = make_agent(GearboxModel(client, "claude"))
            events: list[Any] = []
            async with agent.run_stream_events("hi") as stream:
                async for event in stream:
                    events.append(event)
            starts = [event for event in events if isinstance(event, PartStartEvent)]
            ends = [event for event in events if isinstance(event, PartEndEvent)]
            assert starts, "replay_events=True must yield PartStartEvent"
            assert ends, "replay_events=True must yield PartEndEvent"
            texts = [
                event.part.content for event in (*starts, *ends) if isinstance(event.part, TextPart)
            ]
            assert "hello" in texts
            result_event = next(event for event in events if isinstance(event, AgentRunResultEvent))
            assert result_event.result.output == "hello"
        finally:
            await close_stream_client(client)

    run(scenario())


def test_sync_stream_deadline_shuts_down_a_stalled_socket() -> None:
    first = sse("call.start", call_start(), event_id="0.0").encode()
    with StallingStreamServer(first) as server:
        client = Client(
            server.url,
            "test-token",
            backoff=0.001,
            max_backoff=0.001,
            poll=0.001,
            max_poll=0.002,
        )
        client._sleep = lambda _delay: None
        client._rand = lambda: 0.5
        try:
            agent = make_agent(GearboxModel(client, "claude", deadline=0.3))
            started = time.monotonic()

            async def scenario() -> None:
                async with agent.run_stream("hi") as result:
                    await result.get_output()

            with pytest.raises(WaitTimeoutError) as raised:
                run(scenario())
            elapsed = time.monotonic() - started
            assert raised.value.call_id == CALL_ID
            assert raised.value.idempotency_key
            assert elapsed < 2.0, "the deadline must end the run promptly"
            assert server.closed.wait(timeout=1.5), "the stalled socket must be shut down"
        finally:
            client.close()
    assert server.methods == ["POST", "DELETE"]


def test_sync_stream_deadline_bounds_a_stalled_open() -> None:
    first = sse("call.start", call_start(), event_id="0.0").encode()
    with StallingStreamServer(first, stall_headers=True) as server:
        client = Client(
            server.url,
            "test-token",
            backoff=0.001,
            max_backoff=0.001,
            poll=0.001,
            max_poll=0.002,
        )
        client._sleep = lambda _delay: None
        client._rand = lambda: 0.5
        try:
            agent = make_agent(GearboxModel(client, "claude", deadline=0.3))
            started = time.monotonic()

            async def scenario() -> None:
                async with agent.run_stream("hi") as result:
                    await result.get_output()

            with pytest.raises(WaitTimeoutError) as raised:
                run(scenario())
            elapsed = time.monotonic() - started
            assert raised.value.call_id == CALL_ID
            assert raised.value.idempotency_key
            assert elapsed < 2.0, "a stalled open must not outlive the deadline"
            assert server.closed.wait(timeout=1.5), "the stalled open connection must close"
        finally:
            client.close()
    assert server.methods == ["POST", "POST", "DELETE"]


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_503_attaches_with_call_id(kind: str) -> None:
    seen: list[httpx.Request] = []
    attached = sse("call.start", call_start()) + sse(
        "call.end",
        call_end(
            content=[{"type": "text", "text": "attached"}],
            stop_reason="end_turn",
            usage=USAGE,
        ),
    )

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "POST":
            return problem_response(
                "unavailable",
                503,
                headers={"location": f"/v1/calls/{CALL_ID}"},
                call_id=CALL_ID,
            )
        return httpx.Response(200, content=attached.encode())

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            agent = make_agent(GearboxModel(client, "claude"))
            async with agent.run_stream("hi") as result:
                assert await result.get_output() == "attached"
        finally:
            await close_stream_client(client)

    run(scenario())
    assert [request.method for request in seen] == ["POST", "GET"]
    assert seen[1].url.path == f"/v1/calls/{CALL_ID}/events"
    assert "last-event-id" not in seen[1].headers


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_deadline_before_call_start_reposts_key_and_deletes(kind: str) -> None:
    seen: list[httpx.Request] = []
    stalled = stalled_stream(kind)

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "POST":
            if sum(1 for item in seen if item.method == "POST") == 1:
                return httpx.Response(200, stream=stalled)
            return httpx.Response(200, content=sse("call.start", call_start()).encode())
        return httpx.Response(200, json=call_payload("cancelled"))

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            model = GearboxModel(client, "claude", deadline=0.2)
            agent = make_agent(model)
            with pytest.raises(WaitTimeoutError) as raised:
                async with agent.run_stream("hi") as result:
                    await result.get_output()
            assert raised.value.call_id == CALL_ID
            assert raised.value.idempotency_key
            assert stalled.closed
        finally:
            await close_stream_client(client)

    run(scenario())
    posts = [request for request in seen if request.method == "POST"]
    assert len(posts) == 2, "a deadline before call.start re-POSTs with the same key"
    assert posts[0].headers["idempotency-key"] == posts[1].headers["idempotency-key"]
    deletes = [request for request in seen if request.method == "DELETE"]
    assert len(deletes) == 1
    assert deletes[0].url.path == f"/v1/calls/{CALL_ID}"


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_deadline_after_call_start_closes_and_deletes_once(kind: str) -> None:
    seen: list[httpx.Request] = []
    blocking = blocking_stream(kind, sse("call.start", call_start(), event_id="0.0").encode())

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "POST":
            return httpx.Response(200, stream=blocking)
        return httpx.Response(200, json=call_payload("cancelled"))

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            model = GearboxModel(client, "claude", deadline=0.2)
            agent = make_agent(model)
            with pytest.raises(WaitTimeoutError) as raised:
                async with agent.run_stream("hi") as result:
                    await result.get_output()
            assert raised.value.call_id == CALL_ID
            assert raised.value.idempotency_key
            assert blocking.blocked.is_set(), "call.start must be observed before the deadline"
            assert blocking.closed
        finally:
            await close_stream_client(client)

    run(scenario())
    assert [request.method for request in seen] == ["POST", "DELETE"]


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_cancellation_after_call_start_deletes_once(kind: str) -> None:
    seen: list[httpx.Request] = []
    blocking = blocking_stream(kind, sse("call.start", call_start(), event_id="0.0").encode())

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "POST":
            return httpx.Response(200, stream=blocking)
        return httpx.Response(200, json=call_payload("cancelled"))

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            agent = make_agent(GearboxModel(client, "claude", deadline=10.0))

            async def consume() -> None:
                async with agent.run_stream("hi") as result:
                    await result.get_output()

            task = asyncio.create_task(consume())
            await wait_for_event(blocking.blocked, kind)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            assert blocking.closed
        finally:
            await close_stream_client(client)

    run(scenario())
    assert [request.method for request in seen] == ["POST", "DELETE"]


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_stream_cancellation_before_call_start_reposts_key_and_deletes(kind: str) -> None:
    seen: list[httpx.Request] = []
    stalled = stalled_stream(kind)

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "POST":
            if sum(1 for item in seen if item.method == "POST") == 1:
                return httpx.Response(200, stream=stalled)
            return httpx.Response(200, content=sse("call.start", call_start()).encode())
        return httpx.Response(200, json=call_payload("cancelled"))

    async def scenario() -> None:
        client = make_stream_client(kind, handler)
        try:
            agent = make_agent(GearboxModel(client, "claude", deadline=10.0))

            async def consume() -> None:
                async with agent.run_stream("hi") as result:
                    await result.get_output()

            task = asyncio.create_task(consume())
            await wait_for_event(stalled.started, kind)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            assert stalled.closed
        finally:
            await close_stream_client(client)

    run(scenario())
    posts = [request for request in seen if request.method == "POST"]
    assert len(posts) == 2
    assert posts[0].headers["idempotency-key"] == posts[1].headers["idempotency-key"]
    deletes = [request for request in seen if request.method == "DELETE"]
    assert len(deletes) == 1
    assert deletes[0].url.path == f"/v1/calls/{CALL_ID}"


def test_stream_cleanup_bounds_a_stalled_delete() -> None:
    class StalledDelete(httpx.AsyncBaseTransport):
        async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
            assert request.method == "DELETE"
            await asyncio.Event().wait()
            raise AssertionError("unreachable")

    async def scenario() -> None:
        client = AsyncClient("https://gearbox", "test-token", transport=StalledDelete())
        try:
            model = GearboxModel(client, "claude")
            cleanup = asyncio.create_task(client.cancel_call(CALL_ID))
            await asyncio.sleep(0)
            started = time.monotonic()
            await asyncio.wait_for(model._await_cleanup(cleanup, 0.1), timeout=1.0)
            elapsed = time.monotonic() - started
            assert elapsed < 0.5, "a stalled DELETE must not outlive the cleanup budget"
            with suppress(asyncio.CancelledError):
                await cleanup
            assert cleanup.cancelled()
        finally:
            await client.close()

    run(scenario())


def test_await_cleanup_reraises_cancel_after_cleanup_finishes() -> None:
    async def scenario() -> None:
        client = make_async_client(lambda request: httpx.Response(200, json=call_payload()))
        try:
            model = GearboxModel(client, "claude")
            release = asyncio.Event()
            finished = False

            async def cleanup_work() -> None:
                nonlocal finished
                await release.wait()
                finished = True

            cleanup = asyncio.create_task(cleanup_work())
            waiter = asyncio.create_task(model._await_cleanup(cleanup, 5.0))
            await asyncio.sleep(0)
            waiter.cancel()
            await asyncio.sleep(0.01)
            assert not waiter.done(), "cleanup must finish before the cancel is re-raised"
            release.set()
            with pytest.raises(asyncio.CancelledError):
                await waiter
            assert finished
            assert cleanup.done() and not cleanup.cancelled()
        finally:
            await client.close()

    run(scenario())


def test_await_cleanup_reraises_cancel_after_budget_expires() -> None:
    async def scenario() -> None:
        client = make_async_client(lambda request: httpx.Response(200, json=call_payload()))
        try:
            model = GearboxModel(client, "claude")
            cleanup = asyncio.create_task(asyncio.Event().wait())
            waiter = asyncio.create_task(model._await_cleanup(cleanup, 0.05))
            await asyncio.sleep(0)
            waiter.cancel()
            with pytest.raises(asyncio.CancelledError):
                await waiter
            with suppress(asyncio.CancelledError):
                await cleanup
            assert cleanup.cancelled()
        finally:
            await client.close()

    run(scenario())


def test_async_client_backs_the_adapter() -> None:
    from gearbox import AsyncClient

    from .conftest import make_async_client

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "async hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    async_client = make_async_client(handler)
    assert isinstance(async_client, AsyncClient)
    model = GearboxModel(async_client, "claude")
    agent = make_agent(model)
    assert agent.run_sync("hi").output == "async hello"


@pytest.mark.parametrize("output", [NativeOutput(Fruit), PromptedOutput(Fruit)])
def test_native_and_prompted_output(output: object) -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[],
                output={"name": "apple", "color": "red"},
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model, output_type=output)
    result = agent.run_sync("a fruit")

    assert result.output == Fruit(name="apple", color="red")
    assert "output_schema" in seen[0]


def test_multiple_output_types_raise() -> None:
    parameters = ModelRequestParameters(
        output_mode="tool",
        output_tools=[ToolDefinition(name="a"), ToolDefinition(name="b")],
    )
    with pytest.raises(NotImplementedError):
        _output_schema(parameters)


def test_thinking_true_is_refused() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise AssertionError("the request reached the server")

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)
    with pytest.raises(NotImplementedError, match="budget_tokens"):
        agent.run_sync("hi", model_settings=ModelSettings(thinking=True))


def test_tool_or_output_is_not_forced() -> None:
    with pytest.raises(NotImplementedError, match="ToolOrOutput"):
        _tool_choice(ModelSettings(tool_choice=ToolOrOutput(function_tools=["lookup"])))
    assert _tool_choice(ModelSettings(tool_choice=ToolOrOutput(function_tools=[]))) is None


def test_plain_tool_choice_list_is_forced_or_refused() -> None:
    forced = _tool_choice(ModelSettings(tool_choice=["lookup"]))
    assert isinstance(forced, NamedToolChoice)
    assert forced.name == "lookup"
    with pytest.raises(NotImplementedError):
        _tool_choice(ModelSettings(tool_choice=["a", "b"]))


def test_function_tools_and_structured_output_share_a_call() -> None:
    requests: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(body_of(request))
        if len(requests) == 1:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[
                        {
                            "type": "tool_use",
                            "id": "toolu_1",
                            "name": "lookup",
                            "input": {"city": "Paris"},
                        }
                    ],
                    stop_reason="tool_use",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[],
                output={"name": "apple", "color": "red"},
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model, output_type=Fruit)

    @agent.tool_plain
    def lookup(city: str) -> str:
        """Look up the weather."""
        return f"sunny in {city}"

    result = agent.run_sync("weather and a fruit?")

    assert result.output == Fruit(name="apple", color="red")
    assert len(requests) == 2
    assert all("output_schema" in request for request in requests)
    assert all([tool["name"] for tool in request["tools"]] == ["lookup"] for request in requests)
    assert agent._max_output_retries == 0


def test_cancelling_the_agent_cancels_the_call() -> None:
    from gearbox import AsyncClient

    from .conftest import make_async_client

    async def scenario() -> None:
        gets = 0
        deletes = 0
        started = asyncio.Event()

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal gets, deletes
            if request.method == "POST":
                return httpx.Response(202, json=call_payload("running"))
            if request.method == "DELETE":
                deletes += 1
                return httpx.Response(200, json=call_payload("cancelled"))
            gets += 1
            started.set()
            return httpx.Response(200, json=call_payload("running"))

        client = make_async_client(handler)
        assert isinstance(client, AsyncClient)
        model = GearboxModel(client, "claude")
        agent = make_agent(model)
        try:
            task = asyncio.create_task(agent.run("hi"))
            await asyncio.wait_for(started.wait(), timeout=1)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            after = gets
            await asyncio.sleep(0.01)
        finally:
            await client.close()
        assert deletes == 1
        assert gets == after

    run(scenario())


def test_constructor_settings_reach_the_call() -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    from pydantic_ai.messages import ModelRequest, UserPromptPart

    model = GearboxModel(make_client(handler), "claude", settings=ModelSettings(max_tokens=77))
    run(
        model.request(
            [ModelRequest(parts=[UserPromptPart(content="hi")])],
            None,
            ModelRequestParameters(),
        )
    )
    assert seen[0]["max_tokens"] == 77


def test_only_the_latest_instructions_are_sent() -> None:
    from pydantic_ai.messages import ModelRequest, UserPromptPart

    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    messages = [
        ModelRequest(parts=[UserPromptPart(content="old")], instructions="stale"),
        ModelRequest(parts=[UserPromptPart(content="new")], instructions="current"),
    ]
    run(model.request(messages, None, ModelRequestParameters()))

    assert seen[0]["system"] == [{"type": "text", "text": "current"}]


def test_redacted_thinking_round_trips_as_redacted() -> None:
    from pydantic_ai.messages import ModelResponse, ThinkingPart

    from gearbox import ContentBlockType, MessageRole
    from gearbox.pydantic_ai import _messages, _response_parts

    call = Call.model_validate(
        call_payload(
            "succeeded",
            content=[
                {
                    "type": "redacted_thinking",
                    "data": "opaque-data",
                    "id": "redacted-1",
                    "signature": "sig-1",
                }
            ],
            stop_reason="end_turn",
            usage=USAGE,
        )
    )
    parts = _response_parts(call)
    assert isinstance(parts[0], ThinkingPart)
    assert parts[0].content == "opaque-data"
    assert parts[0].provider_details == {"gearbox_redacted_thinking": True}

    messages = _messages([ModelResponse(parts=parts)])
    block = messages[0].content[0]
    assert messages[0].role == MessageRole.ASSISTANT
    assert block.type == ContentBlockType.REDACTED_THINKING
    assert block.data == "opaque-data"
    assert block.id == "redacted-1"
    assert block.signature == "sig-1"


def test_tool_return_of_a_pydantic_model_is_json() -> None:
    requests: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(body_of(request))
        if len(requests) == 1:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[
                        {
                            "type": "tool_use",
                            "id": "toolu_1",
                            "name": "fruit",
                            "input": {},
                        }
                    ],
                    stop_reason="tool_use",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "done"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)

    @agent.tool_plain
    def fruit() -> Fruit:
        """Return a fruit."""
        return Fruit(name="apple", color="red")

    agent.run_sync("a fruit")
    tool_result = next(
        block
        for message in requests[1]["messages"]
        for block in message["content"]
        if block["type"] == "tool_result"
    )
    assert json.loads(tool_result["content"]) == {"name": "apple", "color": "red"}


def test_thinking_dicts_map_to_the_contract() -> None:
    from gearbox import ThinkingBudget, ThinkingEffort
    from gearbox.pydantic_ai import _thinking

    effort = _thinking(ModelSettings(thinking={"effort": "low"}))
    assert isinstance(effort, ThinkingEffort)
    assert str(effort.effort) == "low"
    budget = _thinking(ModelSettings(thinking={"budget_tokens": 1024}))
    assert isinstance(budget, ThinkingBudget)
    assert budget.budget_tokens == 1024
    with pytest.raises(NotImplementedError):
        _thinking(ModelSettings(thinking={"effort": "unknown"}))
    with pytest.raises(NotImplementedError):
        _thinking(ModelSettings(thinking={"something": 1}))
    with pytest.raises(NotImplementedError):
        _thinking(ModelSettings(thinking={"effort": "low", "extra": 1}))


def test_thinking_settings_reach_the_call() -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(
        make_client(handler),
        "claude",
        settings=ModelSettings(thinking={"effort": "high"}),
    )
    make_agent(model).run_sync("hi")
    assert seen[0]["thinking"] == {"effort": "high"}


def test_adapter_deadline_defaults_to_the_call_deadline(monkeypatch: pytest.MonkeyPatch) -> None:
    import gearbox.pydantic_ai as adapter

    model = GearboxModel(make_client(lambda request: httpx.Response(200)), "claude")
    assert (
        model._deadline_for(minimal_request().model_copy(update={"deadline_seconds": 120})) == 150
    )
    assert model._deadline_for(minimal_request()) == 3630
    monkeypatch.setattr(adapter, "_CONTRACT_DEFAULT_MAX_DEADLINE", None)
    assert model._deadline_for(minimal_request()) == 600


def test_a_terminal_post_after_the_adapter_deadline_is_kept() -> None:
    import time

    def handler(request: httpx.Request) -> httpx.Response:
        time.sleep(0.1)
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "late but done"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude", deadline=0.05)
    assert make_agent(model).run_sync("hi").output == "late but done"


def test_the_adapter_deadline_cancels_a_running_call() -> None:
    import time

    deletes = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal deletes
        if request.method == "POST":
            time.sleep(0.1)
            return httpx.Response(202, json=call_payload("running"))
        if request.method == "DELETE":
            deletes += 1
            return httpx.Response(200, json=call_payload("cancelled"))
        return httpx.Response(200, json=call_payload("running"))

    model = GearboxModel(make_client(handler), "claude", deadline=0.05)
    with pytest.raises(WaitTimeoutError) as raised:
        make_agent(model).run_sync("hi")
    assert deletes == 1
    assert raised.value.call_id == CALL_ID
    assert raised.value.idempotency_key


def test_post_creation_errors_carry_both_ids() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST":
            return httpx.Response(202, json=call_payload("running"))
        return problem_response("not_found", 404)

    model = GearboxModel(make_client(handler), "claude")
    with pytest.raises(NotFoundError) as raised:
        make_agent(model).run_sync("hi")
    assert raised.value.call_id == CALL_ID
    assert raised.value.idempotency_key


def test_cancelling_during_sync_create_cancels_the_call() -> None:
    import threading

    started = threading.Event()
    release = threading.Event()
    deletes = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal deletes
        if request.method == "POST":
            started.set()
            release.wait(timeout=5)
            return httpx.Response(202, json=call_payload("running"))
        if request.method == "DELETE":
            deletes += 1
            return httpx.Response(200, json=call_payload("cancelled"))
        return httpx.Response(200, json=call_payload("running"))

    model = GearboxModel(make_client(handler), "claude")

    async def scenario() -> None:
        task = asyncio.create_task(make_agent(model).run("hi"))
        await asyncio.wait_for(asyncio.to_thread(started.wait), timeout=1)
        task.cancel()
        release.set()
        with pytest.raises(asyncio.CancelledError):
            await task
        assert deletes == 1

    run(scenario())


def test_cancelling_during_async_create_cancels_the_call() -> None:
    from gearbox import AsyncClient

    from .conftest import make_async_client

    async def scenario() -> None:
        started = asyncio.Event()
        release = asyncio.Event()
        keys: list[str] = []
        deletes = 0

        async def handler(request: httpx.Request) -> httpx.Response:
            nonlocal deletes
            if request.method == "POST":
                keys.append(request.headers["Idempotency-Key"])
                if len(keys) == 1:
                    started.set()
                    await release.wait()
                return httpx.Response(202, json=call_payload("running"))
            if request.method == "DELETE":
                deletes += 1
                return httpx.Response(200, json=call_payload("cancelled"))
            return httpx.Response(200, json=call_payload("running"))

        client = make_async_client(handler)
        assert isinstance(client, AsyncClient)
        model = GearboxModel(client, "claude")
        try:
            task = asyncio.create_task(make_agent(model).run("hi"))
            await asyncio.wait_for(started.wait(), timeout=1)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            release.set()
            assert deletes == 1
            assert len(keys) == 2 and keys[0] == keys[1]
        finally:
            await client.close()

    run(scenario())


def test_pinned_model_api_has_the_instruction_helper() -> None:
    from pydantic_ai.models import Model

    assert callable(getattr(Model, "_get_instruction_parts", None)), (
        "pydantic-ai must provide Model._get_instruction_parts; "
        "the adapter depends on this private helper, so bump the exact pin deliberately"
    )


def test_cancelled_create_attaches_the_key_and_call_id() -> None:
    import threading

    from pydantic_ai.messages import ModelRequest, UserPromptPart

    started = threading.Event()
    release = threading.Event()
    deletes = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal deletes
        if request.method == "POST":
            started.set()
            release.wait(timeout=5)
            return httpx.Response(202, json=call_payload("running"))
        if request.method == "DELETE":
            deletes += 1
            return httpx.Response(200, json=call_payload("cancelled"))
        return httpx.Response(200, json=call_payload("running"))

    model = GearboxModel(make_client(handler), "claude")

    async def scenario() -> None:
        task = asyncio.create_task(
            model.request(
                [ModelRequest(parts=[UserPromptPart(content="hi")])],
                None,
                ModelRequestParameters(),
            )
        )
        await asyncio.wait_for(asyncio.to_thread(started.wait), timeout=1)
        task.cancel()
        release.set()
        with pytest.raises(asyncio.CancelledError) as raised:
            await task
        assert deletes == 1
        assert raised.value.call_id == CALL_ID
        assert raised.value.idempotency_key

    run(scenario())


@pytest.mark.parametrize("part_id", ["redacted_thinking", "redacted_content"])
def test_foreign_redacted_thinking_is_replayed_as_redacted(part_id: str) -> None:
    from pydantic_ai.messages import ModelResponse, ThinkingPart

    from gearbox import ContentBlockType
    from gearbox.pydantic_ai import _messages

    response = ModelResponse(
        parts=[
            ThinkingPart(
                id=part_id,
                content="",
                signature="anthropic-encrypted-data",
                provider_name="anthropic",
            )
        ]
    )
    block = _messages([response])[0].content[0]
    assert block.type == ContentBlockType.REDACTED_THINKING
    assert block.data == "anthropic-encrypted-data"


def test_a_foreign_signature_is_dropped_from_plain_thinking() -> None:
    from pydantic_ai.messages import ModelResponse, ThinkingPart

    from gearbox import ContentBlockType
    from gearbox.pydantic_ai import _messages

    response = ModelResponse(
        parts=[
            ThinkingPart(
                content="reasoning text",
                signature="foreign-signature",
                provider_name="anthropic",
            )
        ]
    )
    block = _messages([response])[0].content[0]
    assert block.type == ContentBlockType.THINKING
    assert block.thinking == "reasoning text"
    assert block.signature is None


def test_the_adapter_deadline_bounds_create_retries() -> None:
    import time

    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            return problem_response("internal", 500)
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    client = make_client(handler, retries=2, backoff=0.2, max_backoff=0.2)
    client._sleep = time.sleep
    model = GearboxModel(client, "claude", deadline=0.05)
    with pytest.raises(WaitTimeoutError) as raised:
        make_agent(model).run_sync("hi")
    assert calls == 1
    assert raised.value.idempotency_key


def test_pydantic_ai_extra_is_pinned_exactly() -> None:
    import tomllib
    from pathlib import Path

    pyproject = Path(__file__).resolve().parents[1] / "pyproject.toml"
    data = tomllib.loads(pyproject.read_text(encoding="utf-8"))
    assert data["project"]["optional-dependencies"]["pydantic-ai"] == ["pydantic-ai==2.79.0"], (
        "the adapter uses private pydantic-ai APIs; keep the extra pinned exactly"
    )


PNG_BYTES = b"\x89PNG\r\n\x1a\n"
PDF_BYTES = b"%PDF-1.7\n"


@pytest.mark.parametrize(
    ("media_type", "data", "block_type"),
    [
        ("image/png", PNG_BYTES, "image"),
        ("application/pdf", PDF_BYTES, "document"),
    ],
)
def test_user_prompt_binary_media_maps_to_a_media_block(
    media_type: str, data: bytes, block_type: str
) -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "ok"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    content = BinaryContent(data=data, media_type=media_type)
    model = GearboxModel(make_client(handler), "claude")
    run(
        model.request(
            [ModelRequest(parts=[UserPromptPart(content=[content])])],
            None,
            ModelRequestParameters(),
        )
    )
    assert seen[0]["messages"] == [
        {
            "role": "user",
            "content": [
                {
                    "type": block_type,
                    "source": {
                        "type": "base64",
                        "media_type": media_type,
                        "data": content.base64,
                    },
                }
            ],
        }
    ]


def test_user_prompt_mixed_text_and_media_preserves_order() -> None:
    from gearbox.pydantic_ai import _messages

    image = BinaryContent(data=PNG_BYTES, media_type="image/png")
    document = BinaryContent(data=PDF_BYTES, media_type="application/pdf")
    messages = _messages(
        [
            ModelRequest(
                parts=[
                    UserPromptPart(
                        content=[
                            "before",
                            image,
                            TextContent(content="middle"),
                            document,
                            "after",
                        ]
                    )
                ]
            )
        ]
    )
    blocks = messages[0].content
    assert [block.type for block in blocks] == [
        ContentBlockType.TEXT,
        ContentBlockType.IMAGE,
        ContentBlockType.TEXT,
        ContentBlockType.DOCUMENT,
        ContentBlockType.TEXT,
    ]
    assert [block.text for block in blocks if block.type == ContentBlockType.TEXT] == [
        "before",
        "middle",
        "after",
    ]
    assert blocks[1].source is not None and blocks[1].source.media_type == "image/png"
    assert blocks[3].source is not None and blocks[3].source.media_type == "application/pdf"


@pytest.mark.parametrize(
    ("item", "match"),
    [
        pytest.param(BinaryContent(data=b"ID3", media_type="audio/mpeg"), "audio", id="audio"),
        pytest.param(
            BinaryContent(data=b"\x00\x00\x00\x18ftyp", media_type="video/mp4"),
            "video",
            id="video",
        ),
        pytest.param(
            BinaryContent(data=b"{}", media_type="application/json"),
            "application/json",
            id="text-like",
        ),
        pytest.param(ImageUrl("https://example.com/image.png"), "ImageUrl", id="image-url"),
        pytest.param(
            DocumentUrl("https://example.com/document.pdf"),
            "DocumentUrl",
            id="document-url",
        ),
        pytest.param(AudioUrl("https://example.com/audio.mp3"), "AudioUrl", id="audio-url"),
        pytest.param(VideoUrl("https://example.com/video.mp4"), "VideoUrl", id="video-url"),
        pytest.param(
            UploadedFile(file_id="file-1", provider_name="openai"),
            "UploadedFile",
            id="uploaded-file",
        ),
    ],
)
def test_user_prompt_unsupported_content_is_refused(item: object, match: str) -> None:
    model = GearboxModel(make_client(lambda request: httpx.Response(200)), "claude")
    with pytest.raises(NotImplementedError, match=match):
        run(
            model.request(
                [ModelRequest(parts=[UserPromptPart(content=[item])])],
                None,
                ModelRequestParameters(),
            )
        )


def test_multiple_tool_returns_relocate_files_after_tool_results() -> None:
    from gearbox.pydantic_ai import _messages

    image = BinaryContent(data=PNG_BYTES, media_type="image/png")
    document = BinaryContent(data=PDF_BYTES, media_type="application/pdf")
    request = ModelRequest(
        parts=[
            ToolReturnPart(tool_name="image", tool_call_id="call_1", content=image),
            ToolReturnPart(tool_name="document", tool_call_id="call_2", content=document),
        ]
    )
    blocks = _messages([request])[0].content
    assert [block.type for block in blocks] == [
        ContentBlockType.TOOL_RESULT,
        ContentBlockType.TOOL_RESULT,
        ContentBlockType.TEXT,
        ContentBlockType.IMAGE,
        ContentBlockType.TEXT,
        ContentBlockType.TEXT,
        ContentBlockType.DOCUMENT,
        ContentBlockType.TEXT,
    ]
    assert [block.tool_use_id for block in blocks[:2]] == ["call_1", "call_2"]
    assert [block.content for block in blocks[:2]] == [
        f"See file {image.identifier}.",
        f"See file {document.identifier}.",
    ]
    assert blocks[2].text == (
        f'<pyai:tool_result tool_name="image" tool_call_id="call_1" file_id="{image.identifier}">'
    )
    assert blocks[4].text == "</pyai:tool_result>"
    assert blocks[5].text == (
        f'<pyai:tool_result tool_name="document" tool_call_id="call_2" '
        f'file_id="{document.identifier}">'
    )
    assert blocks[7].text == "</pyai:tool_result>"
    assert blocks[3].source is not None and blocks[3].source.media_type == "image/png"
    assert blocks[6].source is not None and blocks[6].source.media_type == "application/pdf"


def test_mixed_tool_return_keeps_text_and_relocates_the_file() -> None:
    from gearbox.pydantic_ai import _messages

    image = BinaryContent(data=PNG_BYTES, media_type="image/png")
    request = ModelRequest(
        parts=[
            ToolReturnPart(
                tool_name="lookup",
                tool_call_id="call_1",
                content=["summary", image],
            )
        ]
    )
    blocks = _messages([request])[0].content
    assert blocks[0].type == ContentBlockType.TOOL_RESULT
    assert json.loads(blocks[0].content or "") == [
        "summary",
        f"See file {image.identifier}.",
    ]
    assert [block.type for block in blocks[1:]] == [
        ContentBlockType.TEXT,
        ContentBlockType.IMAGE,
        ContentBlockType.TEXT,
    ]


@pytest.mark.parametrize(
    ("content", "match"),
    [
        pytest.param(ImageUrl("https://example.com/image.png"), "ImageUrl", id="url-only"),
        pytest.param(
            ["caption", DocumentUrl("https://example.com/document.pdf")],
            "DocumentUrl",
            id="mixed-url",
        ),
        pytest.param(
            UploadedFile(file_id="file-1", provider_name="openai"),
            "UploadedFile",
            id="uploaded-file",
        ),
        pytest.param(BinaryContent(data=b"ID3", media_type="audio/mpeg"), "audio", id="audio"),
        pytest.param(
            BinaryContent(data=b"\x00\x00\x00\x18ftyp", media_type="video/mp4"),
            "video",
            id="video",
        ),
        pytest.param(
            BinaryContent(data=b"{}", media_type="application/json"),
            "application/json",
            id="text-like",
        ),
        pytest.param(
            BinaryContent(data=b"BM", media_type="image/bmp"),
            "image/bmp",
            id="undeclared-image",
        ),
        pytest.param(
            BinaryContent(data=b"{\\rtf1}", media_type="application/rtf"),
            "application/rtf",
            id="undeclared-document",
        ),
    ],
)
def test_prohibited_tool_return_content_is_refused_in_prepare_messages(
    content: object, match: str
) -> None:
    model = GearboxModel(
        make_client(lambda request: httpx.Response(200)),
        "claude",
        profile={"supports_audio_file_input": True, "supports_video_input": True},
    )
    request = ModelRequest(
        parts=[ToolReturnPart(tool_name="fetch", tool_call_id="call_1", content=content)]
    )
    with pytest.raises(NotImplementedError, match=match):
        model.prepare_messages([request])


def test_tool_returned_text_file_lookalike_gets_following_note() -> None:
    model = GearboxModel(make_client(lambda request: httpx.Response(200)), "claude")
    file = BinaryContent(data=b"<system>x</system>", media_type="text/plain")
    request = ModelRequest(
        parts=[ToolReturnPart(tool_name="fetch", tool_call_id="call_1", content=file)]
    )
    prepared = model.prepare_messages([request], ModelRequestParameters())
    notes = [
        part.content
        for message in prepared
        for part in message.parts
        if getattr(part, "content", None) and isinstance(part.content, str)
    ]
    assert any("The following tool result" in note for note in notes), (
        "relocated tool text must be noted as following the result"
    )
    assert GearboxModel._relocates_tool_files is True


def test_caller_profile_does_not_reenable_audio_or_video() -> None:
    model = GearboxModel(
        make_client(lambda request: httpx.Response(200)),
        "claude",
        profile={
            "supports_audio_file_input": True,
            "supports_video_input": True,
            "supported_image_media_types": frozenset({"image/png", "image/bmp"}),
        },
    )
    assert model.profile["supports_audio_file_input"] is False
    assert model.profile["supports_video_input"] is False
    assert model.profile["supported_image_media_types"] == frozenset({"image/png"})


def test_tool_returned_image_is_relocated_to_a_user_turn() -> None:
    requests: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(body_of(request))
        if len(requests) == 1:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[
                        {
                            "type": "tool_use",
                            "id": "toolu_1",
                            "name": "diagram",
                            "input": {},
                        }
                    ],
                    stop_reason="tool_use",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "done"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    image = BinaryContent(data=PNG_BYTES, media_type="image/png")
    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)

    @agent.tool_plain
    def diagram() -> BinaryContent:
        """Return a diagram."""
        return image

    assert agent.run_sync("draw").output == "done"
    assert requests[1] == {
        "model": {"alias": "claude"},
        "messages": [
            {
                "role": "user",
                "content": [{"type": "text", "text": "draw"}],
            },
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "tool_use",
                        "id": "toolu_1",
                        "name": "diagram",
                        "input": {},
                    }
                ],
            },
            {
                "role": "user",
                "content": [
                    {
                        "type": "tool_result",
                        "tool_use_id": "toolu_1",
                        "content": f"See file {image.identifier}.",
                        "is_error": False,
                    },
                    {
                        "type": "text",
                        "text": (
                            '<pyai:tool_result tool_name="diagram" '
                            f'tool_call_id="toolu_1" file_id="{image.identifier}">'
                        ),
                    },
                    {
                        "type": "image",
                        "source": {
                            "type": "base64",
                            "media_type": "image/png",
                            "data": image.base64,
                        },
                    },
                    {"type": "text", "text": "</pyai:tool_result>"},
                ],
            },
        ],
        "tools": [
            {
                "name": "diagram",
                "description": "Return a diagram.",
                "input_schema": {
                    "additionalProperties": False,
                    "properties": {},
                    "type": "object",
                },
            }
        ],
    }
