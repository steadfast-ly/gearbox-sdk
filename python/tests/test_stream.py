from __future__ import annotations

import asyncio
import json

import httpx
import pytest

import gearbox.client as client_module
from gearbox import (
    AsyncCallStream,
    Call,
    CallRequestDelivery,
    CallStream,
    RateLimitedError,
    ResponseCapError,
    ResponseError,
    StreamAttemptStartEvent,
    StreamBlockDeltaEvent,
    StreamBlockStartEvent,
    StreamBlockStopEvent,
    StreamCallDetachedEvent,
    StreamCallEndEvent,
    StreamCallStartEvent,
    StreamCallStateEvent,
    StreamEventUnknown,
    StreamGapEvent,
    StreamResetEvent,
    TransportError,
    UnavailableError,
    api_key,
)

from .conftest import (
    CALL_ID,
    call_payload,
    make_async_client,
    make_client,
    minimal_request,
    problem_response,
    run,
)


def sse(event: str, payload: dict[str, object], *, event_id: str | None = None) -> str:
    lines = [f"event: {event}"]
    if event_id is not None:
        lines.append(f"id: {event_id}")
    lines.append("data: " + json.dumps(payload, separators=(",", ":")))
    return "\n".join(lines) + "\n\n"


def payloads() -> dict[str, dict[str, object]]:
    resolved = call_payload()["resolved"]
    return {
        "call.start": {
            "type": "call.start",
            "id": CALL_ID,
            "state": "running",
            "resolved": resolved,
            "flags": [],
        },
        "call.state": {"type": "call.state", "state": "waiting"},
        "attempt.start": {
            "type": "attempt.start",
            "number": 1,
            "purpose": "initial",
            "rung": 0,
            "deployment": "d1",
        },
        "reset": {"type": "reset", "attempt": 2, "purpose": "repair", "rung": 0},
        "gap": {"type": "gap", "reason": "expired", "attempt": 1},
        "block.start": {"type": "block.start", "index": 0, "block": {"type": "text"}},
        "block.delta": {
            "type": "block.delta",
            "index": 0,
            "delta": {"type": "text", "text": "hi"},
        },
        "block.stop": {"type": "block.stop", "index": 0},
        "call.end": {**call_payload("succeeded"), "type": "call.end"},
        "call.detached": {**call_payload("running"), "type": "call.detached"},
    }


def full_stream() -> str:
    p = payloads()
    return "".join(
        [
            ": ping\n\n",
            sse("call.start", p["call.start"], event_id="0.0"),
            sse("call.state", p["call.state"]),
            sse("attempt.start", p["attempt.start"], event_id="1.0"),
            sse("reset", p["reset"]),
            sse("gap", p["gap"]),
            sse("block.start", p["block.start"], event_id="1.1"),
            sse("block.delta", p["block.delta"], event_id="1.2"),
            sse("block.stop", p["block.stop"], event_id="1.3"),
            sse("call.end", p["call.end"]),
        ]
    )


class TrackingSyncStream(httpx.SyncByteStream):
    def __init__(self, chunks: list[bytes], error: Exception | None = None) -> None:
        self._chunks = chunks
        self._error = error
        self.closed = False

    def __iter__(self):
        yield from self._chunks
        if self._error is not None:
            raise self._error

    def close(self) -> None:
        self.closed = True


class TrackingAsyncStream(httpx.AsyncByteStream):
    def __init__(self, chunks: list[bytes]) -> None:
        self._chunks = chunks
        self.closed = False

    async def __aiter__(self):
        for chunk in self._chunks:
            yield chunk

    async def aclose(self) -> None:
        self.closed = True


class BlockingAsyncStream(httpx.AsyncByteStream):
    def __init__(self, first: bytes) -> None:
        self.first = first
        self.closed = False
        self._release = asyncio.Event()

    async def __aiter__(self):
        yield self.first
        await self._release.wait()

    async def aclose(self) -> None:
        self.closed = True
        self._release.set()


def test_stream_call_decodes_every_event_type_and_exposes_state() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, content=full_stream().encode())

    client = make_client(handler, credentials={"anthropic": api_key("sk-ant")})
    stream = client.stream_call(minimal_request())
    assert isinstance(stream, CallStream)
    assert stream.idempotency_key is not None
    assert stream.call_id is None
    assert stream.cursor is None
    assert stream.detached is False
    with pytest.raises(RuntimeError):
        _ = stream.result
    assert seen == []

    with stream as entered:
        assert entered is stream
        assert len(seen) == 1
        request = seen[0]
        assert request.method == "POST"
        assert request.url.path == "/v1/calls"
        assert request.headers["accept"] == "text/event-stream"
        assert request.headers["content-type"] == "application/json"
        assert request.headers["idempotency-key"] == stream.idempotency_key
        assert request.headers["gearbox-credentials"] == 'anthropic="sk-ant";type="api-key"'
        assert json.loads(request.content)["delivery"] == "stream"
        events = list(stream)

    assert [type(event) for event in events] == [
        StreamCallStartEvent,
        StreamCallStateEvent,
        StreamAttemptStartEvent,
        StreamResetEvent,
        StreamGapEvent,
        StreamBlockStartEvent,
        StreamBlockDeltaEvent,
        StreamBlockStopEvent,
        StreamCallEndEvent,
    ]
    assert stream.call_id == CALL_ID
    assert stream.cursor == "1.3"
    assert stream.detached is False
    assert isinstance(stream.result, StreamCallEndEvent)
    assert isinstance(stream.result, Call)
    assert stream.result.state == "succeeded"
    assert events[-1] is stream.result


def test_stream_call_passes_unknown_events_through() -> None:
    body = (
        sse("call.start", payloads()["call.start"], event_id="0.0")
        + sse(
            "future.event",
            {"type": "future.event", "payload": {"x": 1}},
            event_id="7.1",
        )
        + sse("call.end", payloads()["call.end"])
    )

    client = make_client(lambda request: httpx.Response(200, content=body.encode()))
    with client.stream_call(minimal_request()) as stream:
        events = list(stream)

    unknown = events[1]
    assert isinstance(unknown, StreamEventUnknown)
    assert unknown.id == "7.1"
    assert unknown.type == "future.event"
    assert unknown.data == {"type": "future.event", "payload": {"x": 1}}
    assert stream.cursor == "7.1"


def test_stream_call_rejects_malformed_known_event_with_context() -> None:
    body = sse("call.start", payloads()["call.start"], event_id="0.0")
    body += 'event: block.start\ndata: {"type":"block.start"}\n\n'

    client = make_client(lambda request: httpx.Response(200, content=body.encode()))
    stream = client.stream_call(minimal_request(), idempotency_key="key-1")
    with pytest.raises(ResponseError) as raised, stream as entered:
        list(entered)
    assert raised.value.idempotency_key == "key-1"
    assert raised.value.call_id == CALL_ID
    assert raised.value.cursor == "0.0"


def test_stream_call_skips_comments_and_joins_multiline_data() -> None:
    start = payloads()["call.start"]
    pretty = json.dumps(start, indent=2)
    data_lines = "".join(f"data: {line}\n" for line in pretty.splitlines())
    body = f": ping\n\nevent: call.start\nid: 0.0\n{data_lines}\n" + sse(
        "call.end", payloads()["call.end"]
    )

    client = make_client(lambda request: httpx.Response(200, content=body.encode()))
    with client.stream_call(minimal_request()) as stream:
        events = list(stream)
    assert isinstance(events[0], StreamCallStartEvent)
    assert stream.result.state == "succeeded"


def test_stream_call_strips_leading_bom_and_keeps_first_frame_type_and_cursor() -> None:
    p = payloads()
    body = (
        "\ufeff"
        + sse("future.event", {"x": 1}, event_id="0.0")
        + sse("call.start", p["call.start"])
        + sse("call.end", p["call.end"])
    )
    raw = body.encode()
    tracked = TrackingSyncStream([raw[:1], raw[1:]])
    client = make_client(lambda request: httpx.Response(200, stream=tracked))
    with client.stream_call(minimal_request()) as stream:
        events = list(stream)
    unknown = events[0]
    assert isinstance(unknown, StreamEventUnknown)
    assert unknown.type == "future.event"
    assert unknown.id == "0.0"
    assert unknown.data == {"x": 1}
    assert stream.cursor == "0.0"
    assert isinstance(events[-1], StreamCallEndEvent)
    assert stream.result.state == "succeeded"


def test_stream_call_handles_crlf_and_chunked_frames() -> None:
    p = payloads()
    content = (
        sse("call.start", p["call.start"], event_id="0.0") + sse("call.end", p["call.end"])
    ).replace("\n", "\r\n")
    raw = content.encode()
    chunks = [raw[index : index + 7] for index in range(0, len(raw), 7)]
    tracked = TrackingSyncStream(chunks)
    client = make_client(lambda request: httpx.Response(200, stream=tracked))
    with client.stream_call(minimal_request()) as stream:
        events = list(stream)
    assert len(events) == 2
    assert stream.result.state == "succeeded"
    assert tracked.closed


def test_stream_call_break_and_context_exit_close_without_delete() -> None:
    methods: list[str] = []
    p = payloads()
    raw = (
        sse("call.start", p["call.start"], event_id="0.0") + sse("call.end", p["call.end"])
    ).encode()
    tracked = TrackingSyncStream([raw])

    def handler(request: httpx.Request) -> httpx.Response:
        methods.append(request.method)
        return httpx.Response(200, stream=tracked)

    client = make_client(handler)
    with client.stream_call(minimal_request()) as stream:
        for _event in stream:
            break
        assert tracked.closed
    assert methods == ["POST"]

    # explicit close after entering
    tracked2 = TrackingSyncStream([raw])
    client2 = make_client(lambda request: httpx.Response(200, stream=tracked2))
    stream2 = client2.stream_call(minimal_request())
    with pytest.raises(RuntimeError), stream2:
        raise RuntimeError("boom")
    assert tracked2.closed
    assert stream2._closed


def test_stream_call_is_single_use() -> None:
    body = sse("call.start", payloads()["call.start"], event_id="0.0")
    body += sse("call.end", payloads()["call.end"])
    client = make_client(lambda request: httpx.Response(200, content=body.encode()))
    stream = client.stream_call(minimal_request())
    with stream:
        list(stream)
    with pytest.raises(RuntimeError) as raised, stream:
        pass
    assert raised.value.idempotency_key == stream.idempotency_key
    assert raised.value.call_id == CALL_ID
    assert raised.value.cursor == "0.0"


def test_stream_closed_errors_carry_context() -> None:
    p = payloads()
    body = sse("call.start", p["call.start"], event_id="0.0")
    body += sse("call.end", p["call.end"])
    client = make_client(lambda request: httpx.Response(200, content=body.encode()))

    closed_before_enter = client.attach_stream(CALL_ID, after="2.0")
    closed_before_enter.close()
    with (
        pytest.raises(RuntimeError, match="stream is closed") as raised_closed,
        closed_before_enter,
    ):
        pass
    assert raised_closed.value.idempotency_key is None
    assert raised_closed.value.call_id == CALL_ID
    assert raised_closed.value.cursor == "2.0"

    stream = client.stream_call(minimal_request(), idempotency_key="key-1")
    with stream:
        iterator = iter(stream)
        assert isinstance(next(iterator), StreamCallStartEvent)
        iterator.close()
        with pytest.raises(RuntimeError, match="stream is closed") as raised_iter:
            list(stream)
    assert raised_iter.value.idempotency_key == "key-1"
    assert raised_iter.value.call_id == CALL_ID
    assert raised_iter.value.cursor == "0.0"


def test_stream_call_read_timeout_is_45s_and_connect_follows_client() -> None:
    seen: list[dict[str, float | None]] = []
    body = sse("call.start", payloads()["call.start"], event_id="0.0")
    body += sse("call.end", payloads()["call.end"])

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.extensions["timeout"])
        return httpx.Response(200, content=body.encode())

    client = make_client(
        handler, timeout=httpx.Timeout(connect=2.0, read=10.0, write=3.0, pool=4.0)
    )
    with client.stream_call(minimal_request()) as stream:
        list(stream)
    assert seen[0]["read"] == 45.0
    assert seen[0]["connect"] == 2.0
    assert seen[0]["write"] == 3.0
    assert seen[0]["pool"] == 4.0


def test_stream_call_503_carries_key_call_id_location_and_cursor_without_retry() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return problem_response(
            "unavailable",
            503,
            headers={"location": f"/v1/calls/{CALL_ID}"},
            call_id=CALL_ID,
        )

    client = make_client(handler, retries=2)
    with (
        pytest.raises(UnavailableError) as raised,
        client.stream_call(minimal_request(), idempotency_key="key-1"),
    ):
        pass
    assert calls == 1
    assert raised.value.idempotency_key == "key-1"
    assert raised.value.call_id == CALL_ID
    assert raised.value.location == f"/v1/calls/{CALL_ID}"
    assert raised.value.cursor is None


def test_attach_stream_uses_cursor_header_and_keeps_it_until_numbered_frame() -> None:
    seen: list[httpx.Request] = []
    p = payloads()
    body = (
        sse("call.start", p["call.start"])  # unnumbered on a cursor attach
        + sse("attempt.start", p["attempt.start"], event_id="2.1")
        + sse("call.end", p["call.end"])
    )

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, content=body.encode())

    client = make_client(handler)
    stream = client.attach_stream(CALL_ID, after="2.0")
    assert stream.call_id == CALL_ID
    assert stream.cursor == "2.0"
    assert stream.idempotency_key is None
    with stream as entered:
        assert entered is stream
        assert len(seen) == 1
        request = seen[0]
        assert request.method == "GET"
        assert request.url.path == f"/v1/calls/{CALL_ID}/events"
        assert request.headers["last-event-id"] == "2.0"
        assert request.headers["accept"] == "text/event-stream"
        assert "idempotency-key" not in request.headers
        events = []
        for event in stream:
            events.append(event)
            if isinstance(event, StreamCallStartEvent):
                assert stream.cursor == "2.0"
    assert isinstance(events[0], StreamCallStartEvent)
    assert isinstance(events[1], StreamAttemptStartEvent)
    assert stream.cursor == "2.1"
    assert stream.result.state == "succeeded"


def test_attach_stream_429_raises_rate_limit_with_retry_after() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return problem_response("rate_limited", 429, headers={"retry-after": "2"})

    client = make_client(handler, retries=2)
    with pytest.raises(RateLimitedError) as raised, client.attach_stream(CALL_ID, after="2.0"):
        pass
    assert calls == 1
    assert raised.value.retry_after == 2.0
    assert raised.value.call_id == CALL_ID
    assert raised.value.cursor == "2.0"
    assert raised.value.idempotency_key is None


def test_stream_call_errors_carry_context_over_cap_eof_and_transport() -> None:
    p = payloads()
    start = sse("call.start", p["call.start"], event_id="0.0")
    limit = len(json.dumps(p["call.start"], separators=(",", ":"))) + 5
    big = sse(
        "block.delta",
        {"type": "block.delta", "index": 0, "delta": {"type": "text", "text": "x" * 200}},
        event_id="1.2",
    )
    client = make_client(
        lambda request: httpx.Response(200, content=(start + big).encode()),
        max_response_bytes=limit,
    )
    with (
        pytest.raises(ResponseCapError) as raised,
        client.stream_call(minimal_request(), idempotency_key="key-1") as stream,
    ):
        list(stream)
    assert raised.value.idempotency_key == "key-1"
    assert raised.value.call_id == CALL_ID
    assert raised.value.cursor == "0.0"

    client_eof = make_client(lambda request: httpx.Response(200, content=start.encode()))
    with (
        pytest.raises(ResponseError) as raised_eof,
        client_eof.stream_call(minimal_request(), idempotency_key="key-1") as stream,
    ):
        list(stream)
    assert raised_eof.value.idempotency_key == "key-1"
    assert raised_eof.value.call_id == CALL_ID
    assert raised_eof.value.cursor == "0.0"

    tracked = TrackingSyncStream([start.encode()], error=httpx.ReadTimeout("stalled"))
    client_transport = make_client(lambda request: httpx.Response(200, stream=tracked), retries=2)
    with (
        pytest.raises(TransportError) as raised_transport,
        client_transport.stream_call(minimal_request(), idempotency_key="key-1") as stream,
    ):
        list(stream)
    assert isinstance(raised_transport.value.cause, httpx.ReadTimeout)
    assert raised_transport.value.idempotency_key == "key-1"
    assert raised_transport.value.call_id == CALL_ID
    assert raised_transport.value.cursor == "0.0"
    assert tracked.closed


def test_stream_call_credentials_override_client_default() -> None:
    seen: list[httpx.Request] = []
    body = sse("call.start", payloads()["call.start"], event_id="0.0")
    body += sse("call.end", payloads()["call.end"])

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, content=body.encode())

    client = make_client(handler, credentials={"anthropic": api_key("default")})
    with client.stream_call(
        minimal_request(), credentials={"anthropic": api_key("override")}
    ) as stream:
        list(stream)
    assert seen[0].headers["gearbox-credentials"] == 'anthropic="override";type="api-key"'


def test_stream_call_detached_sets_detached_and_result_raises() -> None:
    body = sse("call.start", payloads()["call.start"], event_id="0.0")
    body += sse("call.detached", payloads()["call.detached"])
    client = make_client(lambda request: httpx.Response(200, content=body.encode()))
    with client.stream_call(minimal_request()) as stream:
        events = list(stream)
    assert isinstance(events[1], StreamCallDetachedEvent)
    assert stream.detached is True
    with pytest.raises(RuntimeError):
        _ = stream.result


def test_r8_create_call_and_run_refuse_stream_before_key_or_network(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json=call_payload())

    def fail_key() -> str:
        raise AssertionError("new_idempotency_key must not be called")

    monkeypatch.setattr(client_module, "new_idempotency_key", fail_key)
    client = make_client(handler)
    request = minimal_request().model_copy(update={"delivery": CallRequestDelivery.STREAM})
    for call in (client.create_call, client.run):
        with pytest.raises(ValueError, match="delivery 'stream' needs stream_call"):
            call(request)
    with pytest.raises(ValueError, match="delivery 'stream' needs stream_call"):
        client.create_call({**request.model_dump(mode="json"), "delivery": "stream"})
    assert seen == []


def test_async_r8_create_call_and_run_refuse_stream_before_key_or_network(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    async def scenario() -> None:
        seen: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(request)
            return httpx.Response(200, json=call_payload())

        def fail_key() -> str:
            raise AssertionError("new_idempotency_key must not be called")

        monkeypatch.setattr(client_module, "new_idempotency_key", fail_key)
        client = make_async_client(handler)
        request = minimal_request().model_copy(update={"delivery": CallRequestDelivery.STREAM})
        try:
            for method in (client.create_call, client.run):
                with pytest.raises(ValueError, match="delivery 'stream' needs stream_call"):
                    await method(request)
            with pytest.raises(ValueError, match="delivery 'stream' needs stream_call"):
                await client.create_call({**request.model_dump(mode="json"), "delivery": "stream"})
        finally:
            await client.close()
        assert seen == []

    run(scenario())


def test_async_stream_call_decodes_events_result_and_closes_without_delete() -> None:
    async def scenario() -> None:
        seen: list[httpx.Request] = []
        tracked = TrackingAsyncStream([full_stream().encode()])

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(request)
            return httpx.Response(200, stream=tracked)

        client = make_async_client(handler)
        try:
            stream = client.stream_call(minimal_request())
            assert isinstance(stream, AsyncCallStream)
            assert stream.idempotency_key is not None
            assert seen == []
            async with stream as entered:
                assert entered is stream
                assert len(seen) == 1
                request = seen[0]
                assert request.method == "POST"
                assert request.headers["accept"] == "text/event-stream"
                assert request.headers["idempotency-key"] == stream.idempotency_key
                assert json.loads(request.content)["delivery"] == "stream"
                events = [event async for event in stream]
            assert tracked.closed
            assert [type(event) for event in events] == [
                StreamCallStartEvent,
                StreamCallStateEvent,
                StreamAttemptStartEvent,
                StreamResetEvent,
                StreamGapEvent,
                StreamBlockStartEvent,
                StreamBlockDeltaEvent,
                StreamBlockStopEvent,
                StreamCallEndEvent,
            ]
            assert stream.call_id == CALL_ID
            assert stream.cursor == "1.3"
            assert stream.result.state == "succeeded"
            assert [request.method for request in seen] == ["POST"]
        finally:
            await client.close()

    run(scenario())


def test_async_stream_call_unknown_and_malformed_events() -> None:
    async def scenario() -> None:
        p = payloads()
        unknown_body = (
            sse("call.start", p["call.start"], event_id="0.0")
            + sse("future.event", {"type": "future.event", "x": 1}, event_id="7.1")
            + sse("call.end", p["call.end"])
        )
        client = make_async_client(
            lambda request: httpx.Response(200, content=unknown_body.encode())
        )
        try:
            async with (stream := client.stream_call(minimal_request())) as entered:
                events = [event async for event in entered]
            assert isinstance(events[1], StreamEventUnknown)
            assert events[1].id == "7.1"
            assert events[1].type == "future.event"
            assert events[1].data == {"type": "future.event", "x": 1}
            assert stream.cursor == "7.1"

            bad = sse("call.start", p["call.start"], event_id="0.0")
            bad += 'event: block.start\ndata: {"type":"block.start"}\n\n'
            client_bad = make_async_client(
                lambda request: httpx.Response(200, content=bad.encode())
            )
            try:
                stream_bad = client_bad.stream_call(minimal_request(), idempotency_key="key-1")
                with pytest.raises(ResponseError) as raised:
                    async with stream_bad as entered_bad:
                        _ = [event async for event in entered_bad]
                assert raised.value.idempotency_key == "key-1"
                assert raised.value.call_id == CALL_ID
                assert raised.value.cursor == "0.0"
            finally:
                await client_bad.close()
        finally:
            await client.close()

    run(scenario())


def test_async_attach_stream_cursor_and_429() -> None:
    async def scenario() -> None:
        seen: list[httpx.Request] = []
        p = payloads()
        body = (
            sse("call.start", p["call.start"])
            + sse("attempt.start", p["attempt.start"], event_id="2.1")
            + sse("call.end", p["call.end"])
        )

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(request)
            return httpx.Response(200, content=body.encode())

        client = make_async_client(handler)
        try:
            stream = client.attach_stream(CALL_ID, after="2.0")
            assert stream.cursor == "2.0"
            assert stream.call_id == CALL_ID
            async with stream as entered:
                events = [event async for event in entered]
            assert seen[0].method == "GET"
            assert seen[0].url.path == f"/v1/calls/{CALL_ID}/events"
            assert seen[0].headers["last-event-id"] == "2.0"
            assert events[0].type == "call.start"
            assert stream.cursor == "2.1"
            assert stream.result.state == "succeeded"
        finally:
            await client.close()

        def limited(request: httpx.Request) -> httpx.Response:
            return problem_response("rate_limited", 429, headers={"retry-after": "3"})

        client_limited = make_async_client(limited, retries=2)
        try:
            with pytest.raises(RateLimitedError) as raised:
                async with client_limited.attach_stream(CALL_ID, after="2.0"):
                    pass
            assert raised.value.retry_after == 3.0
            assert raised.value.call_id == CALL_ID
            assert raised.value.cursor == "2.0"
        finally:
            await client_limited.close()

    run(scenario())


def test_async_stream_call_503_and_timeout_setting() -> None:
    async def scenario() -> None:
        seen: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(request)
            return problem_response(
                "unavailable",
                503,
                headers={"location": f"/v1/calls/{CALL_ID}"},
                call_id=CALL_ID,
            )

        client = make_async_client(handler, retries=2)
        try:
            with pytest.raises(UnavailableError) as raised:
                async with client.stream_call(minimal_request(), idempotency_key="key-1"):
                    pass
            assert len(seen) == 1
            assert seen[0].extensions["timeout"]["read"] == 45.0
            assert raised.value.idempotency_key == "key-1"
            assert raised.value.call_id == CALL_ID
            assert raised.value.location == f"/v1/calls/{CALL_ID}"
            assert raised.value.cursor is None
        finally:
            await client.close()

    run(scenario())


def test_async_stream_call_task_cancellation_detaches_without_delete() -> None:
    async def scenario() -> None:
        methods: list[str] = []
        p = payloads()
        first = sse("call.start", p["call.start"], event_id="0.0").encode()
        tracked = BlockingAsyncStream(first)

        def handler(request: httpx.Request) -> httpx.Response:
            methods.append(request.method)
            return httpx.Response(200, stream=tracked)

        client = make_async_client(handler)
        got_start = asyncio.Event()

        async def consume() -> None:
            async with client.stream_call(minimal_request()) as stream:
                async for event in stream:
                    if isinstance(event, StreamCallStartEvent):
                        got_start.set()
                        await asyncio.Event().wait()

        try:
            task = asyncio.create_task(consume())
            await asyncio.wait_for(got_start.wait(), timeout=5)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            assert tracked.closed
            assert methods == ["POST"]
        finally:
            await client.close()

    run(scenario())
