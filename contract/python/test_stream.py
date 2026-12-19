"""The live contract, exercised through synchronous Call streams."""

from __future__ import annotations

import json
import threading
import time
from pathlib import Path
from typing import Any

import pytest
from gearbox import (
    CallRequestDelivery,
    CallRequestOnAmbiguous,
    CallState,
    CallStopReason,
    StreamAttemptStartEvent,
    StreamBlockDeltaEvent,
    StreamBlockStartEvent,
    StreamCallEndEvent,
    StreamCallStartEvent,
    StreamResetEvent,
    Tool,
    TransportError,
)

from support import (
    STREAM_FORMATS,
    STREAM_KEY_ENV,
    CutBeforeFrame,
    MethodRecorder,
    StreamFormat,
    alias_request,
    assert_attempt,
    assert_held_delete_settled,
    assert_stub_route,
    call_text,
    delta_text,
    event_types,
    input_json,
    make_sync_client,
    marker,
    release_holds,
    spawn_stream_child,
    stream_request,
    stub_call_for,
    stub_calls_for,
    sync_transport,
)

FORMAT_PARAMS = pytest.mark.parametrize("fmt", STREAM_FORMATS, ids=lambda fmt: fmt.provider)


def _client(**kwargs: Any) -> Any:
    return make_sync_client(STREAM_KEY_ENV, **kwargs)


@FORMAT_PARAMS
def test_stream_text_matches_sync_twin(fmt: StreamFormat) -> None:
    client = _client()
    try:
        mark = marker("stream-text")
        with client.stream_call(
            stream_request(fmt.provider, f"{mark} hello"), credentials=fmt.credentials
        ) as stream:
            events = list(stream)
            end = stream.result
        assert isinstance(events[0], StreamCallStartEvent)
        assert events[0].resolved.chain[0].name == fmt.deployment
        assert end.state == CallState.SUCCEEDED
        assert_attempt(end, 0, fmt.deployment, 0, "succeeded")
        assert call_text(end) == "stub answer"
        assert delta_text(events) == "stub answer"

        sync_result = client.run(
            stream_request(fmt.provider, f"{mark} hello"), credentials=fmt.credentials
        )
        sync_call = sync_result.call
        assert end.usage is not None and sync_call.usage is not None
        assert end.usage == sync_call.usage, "streamed usage must equal the sync twin"
        assert end.charge == sync_call.charge
        assert end.stop_reason == sync_call.stop_reason
        assert end.content == sync_call.content
        assert sync_call.usage.input > 0 and sync_call.usage.output > 0

        records = stub_calls_for(mark)
        assert len(records) == 2, records
        streamed = [record for record in records if record["stream"]]
        synced = [record for record in records if not record["stream"]]
        assert len(streamed) == 1 and len(synced) == 1, records
        assert_stub_route(streamed[0], fmt, True)
        assert_stub_route(synced[0], fmt, False)
    finally:
        client.close()


@FORMAT_PARAMS
def test_stream_tool_deltas_assemble(fmt: StreamFormat) -> None:
    client = _client()
    try:
        mark = marker("stream-tool")
        request = stream_request(fmt.provider, f"STREAM_TOOL {mark}")
        request.tools = [
            Tool(
                name="lookup",
                description="look up a value",
                input_schema={
                    "type": "object",
                    "properties": {
                        "query": {"type": "string"},
                        "count": {"type": "integer"},
                    },
                },
            )
        ]
        with client.stream_call(request, credentials=fmt.credentials) as stream:
            events = list(stream)
            end = stream.result
        assert end.state == CallState.SUCCEEDED
        assert_attempt(end, 0, fmt.deployment, 0, "succeeded")
        assert end.stop_reason == CallStopReason.TOOL_USE
        starts = [
            event
            for event in events
            if isinstance(event, StreamBlockStartEvent) and str(event.block.type) == "tool_use"
        ]
        assert len(starts) == 1, events
        block_id = starts[0].block.id
        block_name = starts[0].block.name
        assert block_id and block_name == "lookup"
        assembled = json.loads(input_json(events))
        content = end.content or []
        assert len(content) == 1 and str(content[0].type) == "tool_use", content
        block = content[0]
        assert block.id == block_id and block.name == block_name
        assert block.input == assembled, (block.input, assembled)
        record = stub_call_for(mark)
        assert_stub_route(record, fmt, True)
        assert record["reply"] == "tool_call" and record["tool_names"] == ["lookup"]
    finally:
        client.close()


@FORMAT_PARAMS
def test_stream_error_retries_same_rung(fmt: StreamFormat) -> None:
    client = _client()
    try:
        mark = marker("stream-error")
        request = stream_request(fmt.provider, f"STREAM_ERROR:{mark} {mark}")
        request.on_ambiguous = CallRequestOnAmbiguous.NEVER
        with client.stream_call(request, credentials=fmt.credentials) as stream:
            events = list(stream)
            end = stream.result
        assert end.state == CallState.SUCCEEDED
        assert len(end.attempts) == 2
        assert_attempt(end, 0, fmt.deployment, 0, "failed", "provider_error")
        assert_attempt(end, 1, fmt.deployment, 0, "succeeded")
        types = event_types(events)
        assert "block.delta" in types and "reset" in types
        assert types.index("block.delta") < types.index("reset")
        reset = events[types.index("reset")]
        assert isinstance(reset, StreamResetEvent)
        assert reset.attempt == 2 and reset.rung == 0 and str(reset.purpose) == "initial"
        attempt_two = next(
            event
            for event in events[types.index("reset") + 1 :]
            if isinstance(event, StreamAttemptStartEvent) and event.number == 2
        )
        assert attempt_two.deployment == fmt.deployment and attempt_two.rung == 0
        readback = client.get_call(end.id)
        assert readback.state == CallState.SUCCEEDED and len(readback.attempts) == 2
        assert_attempt(readback, 0, fmt.deployment, 0, "failed", "provider_error")
        assert_attempt(readback, 1, fmt.deployment, 0, "succeeded")
        records = stub_calls_for(mark)
        assert len(records) == 2, records
        for record in records:
            assert_stub_route(record, fmt, True)
    finally:
        client.close()


@FORMAT_PARAMS
def test_stream_cut_ambiguous_policies(fmt: StreamFormat) -> None:
    client = _client()
    try:
        retry_mark = marker("stream-cut-retry")
        request = stream_request(fmt.provider, f"STREAM_CUT:{retry_mark} {retry_mark}")
        request.on_ambiguous = CallRequestOnAmbiguous.RETRY_ONCE
        with client.stream_call(request, credentials=fmt.credentials) as stream:
            events = list(stream)
            end = stream.result
        assert end.state == CallState.SUCCEEDED and len(end.attempts) == 2
        assert_attempt(end, 0, fmt.deployment, 0, "failed", "ambiguous")
        assert_attempt(end, 1, fmt.deployment, 0, "succeeded")
        types = event_types(events)
        assert types.index("block.delta") < types.index("reset")
        reset = events[types.index("reset")]
        assert isinstance(reset, StreamResetEvent) and reset.attempt == 2 and reset.rung == 0
        records = stub_calls_for(retry_mark)
        assert len(records) == 2, records
        for record in records:
            assert_stub_route(record, fmt, True)

        never_mark = marker("stream-cut-never")
        request = stream_request(fmt.provider, f"STREAM_CUT:{never_mark} {never_mark}")
        request.on_ambiguous = CallRequestOnAmbiguous.NEVER
        with client.stream_call(request, credentials=fmt.credentials) as stream:
            events = list(stream)
            end = stream.result
        types = event_types(events)
        assert "reset" not in types and "block.delta" in types, types
        assert end.state == CallState.FAILED and end.ambiguous is True
        assert end.error is not None and end.error.problem_type == "ambiguous"
        assert len(end.attempts) == 1
        assert_attempt(end, 0, fmt.deployment, 0, "failed", "ambiguous")
        readback = client.get_call(end.id)
        assert readback.state == CallState.FAILED and len(readback.attempts) == 1
        assert_attempt(readback, 0, fmt.deployment, 0, "failed", "ambiguous")
        records = stub_calls_for(never_mark)
        assert len(records) == 1, records
        assert_stub_route(records[0], fmt, True)
    finally:
        client.close()


def test_stream_detach_leaves_call_running() -> None:
    recorder = MethodRecorder(sync_transport())
    client = _client(transport=recorder)
    mark = marker("stream-detach")
    try:
        request = stream_request("openai", f"STREAM_HOLD:{mark} {mark}")
        call_id = ""
        got_delta = False
        with client.stream_call(request) as stream:
            for event in stream:
                if isinstance(event, StreamCallStartEvent):
                    call_id = event.id
                if isinstance(event, StreamBlockDeltaEvent):
                    got_delta = True
                    break
        assert got_delta and call_id
        assert "DELETE" not in recorder.methods
        call = client.get_call(call_id)
        assert call.state == CallState.RUNNING
        release_holds(mark)
        call = client.wait_call(call_id, deadline=30.0)
        assert call.state == CallState.SUCCEEDED and call_text(call) == "stub answer"
        assert_attempt(call, 0, STREAM_FORMATS[0].deployment, 0, "succeeded")
        assert "DELETE" not in recorder.methods
        records = stub_calls_for(mark)
        assert len(records) == 1
        assert_stub_route(records[0], STREAM_FORMATS[0], True)
    finally:
        release_holds(mark)
        client.close()


def test_stream_delete_before_dispatch() -> None:
    client = _client()
    bedrock = STREAM_FORMATS[2]
    mark_a = marker("stream-delete-a")
    mark_b = marker("stream-delete-b")
    try:
        request_a = stream_request("bedrock", f"STREAM_HOLD:{mark_a} {mark_a}")
        call_a = ""
        with client.stream_call(request_a, credentials=bedrock.credentials) as stream_a:
            for event in stream_a:
                if isinstance(event, StreamCallStartEvent):
                    call_a = event.id
                if isinstance(event, StreamBlockDeltaEvent):
                    break
        assert call_a

        started = threading.Event()
        done = threading.Event()
        holder: dict[str, Any] = {"call_id": "", "events": [], "error": None}
        request_b = stream_request("bedrock", f"{mark_b} queued")

        def read_b() -> None:
            bclient = _client()
            try:
                with bclient.stream_call(request_b, credentials=bedrock.credentials) as stream_b:
                    for event in stream_b:
                        holder["events"].append(event)
                        if isinstance(event, StreamCallStartEvent):
                            holder["call_id"] = event.id
                            started.set()
                    holder["end"] = stream_b.result
            except BaseException as exc:
                holder["error"] = exc
            finally:
                bclient.close()
                done.set()

        thread = threading.Thread(target=read_b)
        thread.start()
        assert started.wait(15.0)
        call_b = holder["call_id"]
        deadline = time.monotonic() + 5.0
        while True:
            queued = client.get_call(call_b)
            if str(queued.state) == "waiting" and not queued.attempts:
                break
            assert time.monotonic() < deadline, (queued.state, queued.attempts)
            time.sleep(0.02)
        deleted = client.cancel_call(call_b)
        assert str(deleted.state) in {"cancelled", "waiting", "running"}
        assert done.wait(90.0)
        thread.join(timeout=10.0)
        assert holder["error"] is None, holder["error"]
        end_b = holder["end"]
        assert isinstance(end_b, StreamCallEndEvent) and end_b.state == CallState.CANCELLED
        queued_after = client.get_call(call_b)
        assert queued_after.state == CallState.CANCELLED and queued_after.attempts == []
        assert stub_calls_for(mark_b) == []

        release_holds(mark_a)
        read_a = client.wait_call(call_a, deadline=30.0)
        assert read_a.state == CallState.SUCCEEDED
        assert_attempt(read_a, 0, bedrock.deployment, 0, "succeeded")
        records_a = stub_calls_for(mark_a)
        assert len(records_a) == 1
        assert_stub_route(records_a[0], bedrock, True)
    finally:
        release_holds(mark_a)
        release_holds(mark_b)
        client.close()


def test_stream_delete_held_attempt() -> None:
    client = _client()
    mark = marker("stream-delete-held")
    try:
        request = stream_request("openai", f"STREAM_HOLD:{mark} {mark}")
        started = threading.Event()
        delta = threading.Event()
        holder: dict[str, Any] = {"call_id": "", "events": [], "error": None}

        def read_stream() -> None:
            reader = _client()
            try:
                with reader.stream_call(request) as stream:
                    for event in stream:
                        holder["events"].append(event)
                        if isinstance(event, StreamCallStartEvent):
                            holder["call_id"] = event.id
                            started.set()
                        if isinstance(event, StreamBlockDeltaEvent):
                            delta.set()
                    holder["end"] = stream.result
            except BaseException as exc:
                holder["error"] = exc
            finally:
                reader.close()

        thread = threading.Thread(target=read_stream)
        thread.start()
        assert started.wait(15.0)
        assert delta.wait(15.0)
        call_id = holder["call_id"]
        client.cancel_call(call_id)
        thread.join(timeout=30.0)
        assert not thread.is_alive()
        assert holder["error"] is None, holder["error"]
        end = holder["end"]
        assert isinstance(end, StreamCallEndEvent)
        readback = client.get_call(call_id)
        assert_held_delete_settled(end, readback, STREAM_FORMATS[0].deployment)
        records = stub_calls_for(mark)
        assert len(records) == 1, records
        assert_stub_route(records[0], STREAM_FORMATS[0], True)
    finally:
        release_holds(mark)
        client.close()


def test_stream_process_shutdown_child(tmp_path: Path) -> None:
    client = _client()
    mark = marker("stream-child")
    log_path = tmp_path / "methods.log"
    try:
        call_id = spawn_stream_child("sync", mark, log_path)
        call = client.get_call(call_id)
        assert not call.state.terminal(), call
        methods = log_path.read_text(encoding="utf-8")
        assert "POST" in methods and "DELETE" not in methods
        release_holds(mark)
        call = client.wait_call(call_id, deadline=30.0)
        assert call.state == CallState.SUCCEEDED
        assert_attempt(call, 0, STREAM_FORMATS[0].deployment, 0, "succeeded")
        records = stub_calls_for(mark)
        assert len(records) == 1
        assert_stub_route(records[0], STREAM_FORMATS[0], True)
    finally:
        release_holds(mark)
        client.close()


def _cursor_parts(value: str) -> tuple[int, int]:
    attempt, seq = value.split(".", 1)
    return int(attempt), int(seq)


def test_stream_cursor_replays_strictly_later_events() -> None:
    client = _client()
    mark = marker("stream-cursor-later")
    try:
        request = stream_request("openai", f"STREAM_HOLD:{mark} {mark}")
        call_id = ""
        cursor = ""
        with client.stream_call(request) as stream:
            for event in stream:
                if isinstance(event, StreamCallStartEvent):
                    assert event.resolved.chain[0].name == STREAM_FORMATS[0].deployment
                    call_id = event.id
                if isinstance(event, StreamBlockDeltaEvent):
                    cursor = stream.cursor or ""
                    break
        assert call_id and cursor

        with client.attach_stream(call_id, after=cursor) as first:
            event = next(iter(first))
            assert isinstance(event, StreamCallStartEvent)
            assert first.cursor == cursor

        released = False
        events: list[Any] = []
        last_cursor = cursor
        seen_cursors: set[str] = set()
        with client.attach_stream(call_id, after=cursor) as second:
            for event in second:
                events.append(event)
                current = second.cursor or ""
                if isinstance(event, StreamCallStartEvent):
                    assert current == cursor
                    release_holds(mark)
                    released = True
                elif isinstance(event, StreamCallEndEvent):
                    pass
                else:
                    assert current != last_cursor, (event, current, last_cursor)
                    assert _cursor_parts(current) > _cursor_parts(last_cursor), (
                        current,
                        last_cursor,
                    )
                    assert current not in seen_cursors, f"duplicate cursor {current}"
                    seen_cursors.add(current)
                    last_cursor = current
        assert released
        assert second.result.state == CallState.SUCCEEDED
        assert_attempt(second.result, 0, STREAM_FORMATS[0].deployment, 0, "succeeded")
        assert _cursor_parts(last_cursor) > _cursor_parts(cursor)
        deltas = [event for event in events if isinstance(event, StreamBlockDeltaEvent)]
        assert len(deltas) == 1 and delta_text(events) == "answer", delta_text(events)
        assert not any(event.delta.text == "stub " for event in deltas)
        records = stub_calls_for(mark)
        assert len(records) == 1, records
        assert_stub_route(records[0], STREAM_FORMATS[0], True)
    finally:
        release_holds(mark)
        client.close()


def test_stream_recovery_by_key() -> None:
    cutter = CutBeforeFrame(sync_transport())
    client = _client(transport=cutter)
    try:
        mark = marker("stream-recovery")
        request = stream_request("openai", f"{mark} recovery")
        request.tags = {"contract_recovery": mark}
        stream = client.stream_call(request)
        with pytest.raises(TransportError) as info, stream:
            list(stream)
        error = info.value
        assert stream.idempotency_key is not None
        assert error.idempotency_key == stream.idempotency_key
        assert error.call_id is None

        calls = client.list_calls(tags=[f"contract_recovery={mark}"]).calls
        assert len(calls) == 1
        first_id = calls[0].id
        replay = client.stream_call(request, idempotency_key=stream.idempotency_key)
        with replay as entered:
            events = list(entered)
        assert isinstance(events[0], StreamCallStartEvent) and events[0].id == first_id
        assert replay.result.state == CallState.SUCCEEDED
        assert_attempt(replay.result, 0, STREAM_FORMATS[0].deployment, 0, "succeeded")
        records = stub_calls_for(mark)
        assert len(records) == 1, "the replay must not re-dispatch"
        assert_stub_route(records[0], STREAM_FORMATS[0], True)
    finally:
        client.close()


def test_stream_json_methods_refuse_stream() -> None:
    recorder = MethodRecorder(sync_transport())
    client = _client(transport=recorder)
    try:
        request = stream_request("openai", "refused")
        request.delivery = CallRequestDelivery.STREAM
        for method in (client.create_call, client.run):
            with pytest.raises(ValueError, match="delivery 'stream' needs stream_call"):
                method(request)
        assert recorder.methods == []
    finally:
        client.close()


def test_stream_degraded_rung() -> None:
    client = _client()
    try:
        mark = marker("stream-degraded")
        with client.stream_call(alias_request("contract-degraded", f"hello {mark}")) as stream:
            events = list(stream)
            end = stream.result
        start = events[0]
        assert isinstance(start, StreamCallStartEvent)
        assert [rung.name for rung in start.resolved.chain] == [
            "contract-stub-unstreamed",
            "contract-stream-anthropic",
        ]
        assert end.state == CallState.SUCCEEDED
        assert "degraded_rung" in [str(flag) for flag in end.flags]
        assert_attempt(end, 0, "contract-stub-unstreamed", 0, "succeeded")
        assert call_text(end) == "stub answer"
        deltas = [event for event in events if isinstance(event, StreamBlockDeltaEvent)]
        assert len(deltas) == 1 and deltas[0].delta.text == "stub answer"
        record = stub_call_for(mark)
        assert record["route"] == "/v1/chat/completions"
        assert record["stream"] is False and record["tls"] is False
    finally:
        client.close()


def test_stream_context_manager_result() -> None:
    client = _client()
    try:
        mark = marker("stream-context")
        stream = client.stream_call(stream_request("openai", f"{mark} context"))
        with stream as entered:
            events = list(entered)
        assert stream.result is events[-1]
        assert isinstance(stream.result, StreamCallEndEvent)
        assert stream.result.state == CallState.SUCCEEDED
        assert isinstance(events[0], StreamCallStartEvent)
        assert events[0].resolved.chain[0].name == STREAM_FORMATS[0].deployment
        assert_attempt(stream.result, 0, STREAM_FORMATS[0].deployment, 0, "succeeded")
        assert stream.detached is False
        assert stream.call_id == stream.result.id
        assert stream.cursor is not None
        assert call_text(stream.result) == "stub answer"
        assert stream.result.usage is not None and stream.result.usage.output > 0
        records = stub_calls_for(mark)
        assert len(records) == 1, records
        assert_stub_route(records[0], STREAM_FORMATS[0], True)
    finally:
        client.close()
