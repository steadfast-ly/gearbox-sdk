"""The live contract, exercised through the synchronous Client."""

from __future__ import annotations

import json
import logging
import traceback

import pytest
from gearbox import (
    CallState,
    CallStopReason,
    IdempotencyConflictError,
    QueueFullError,
    RequestInvalidError,
    WaitTimeoutError,
    api_key,
    new_idempotency_key,
)

from support import (
    BULK_KEY_ENV,
    async_request,
    call_text,
    cancel_and_wait,
    invalid_request,
    make_sync_client,
    marker,
    poll_counter,
    release_holds,
    rewriting_proxy,
    session_cancel_counter,
    sha256_hex,
    stub_call_for,
    stub_calls_for,
    text_request,
    wait_terminal,
)


def test_sync_create() -> None:
    client = make_sync_client()
    mark = marker("sync")
    result = client.create_call(text_request(f"{mark} hello"))

    assert result.status_code == 200
    assert result.call.state == CallState.SUCCEEDED
    assert call_text(result.call) == "stub answer"
    assert result.call.stop_reason == CallStopReason.END_TURN
    assert result.call.usage is not None
    assert result.call.usage.input > 0
    assert result.call.usage.output > 0
    assert result.call.charge > 0


def test_async_create_then_wait() -> None:
    client = make_sync_client()
    mark = marker("async")
    result = client.create_call(async_request(f"{mark} async"))

    assert result.status_code == 202
    assert not result.call.state.terminal()

    call = client.wait_call(result.call.id)
    assert call.state == CallState.SUCCEEDED
    assert call_text(call) == "stub answer"


def test_run() -> None:
    client = make_sync_client()
    mark = marker("run")
    result = client.run(text_request(f"{mark} run"))

    assert result.status_code == 200
    assert result.call.state == CallState.SUCCEEDED
    assert call_text(result.call) == "stub answer"


def test_run_follows_an_async_call() -> None:
    counter = poll_counter()
    client = make_sync_client(transport=counter)
    mark = marker("run-async")

    result = client.run(async_request(f"{mark} run async"))

    assert result.status_code == 200
    assert result.call.state == CallState.SUCCEEDED
    assert counter.count >= 1, "Run returned without polling an async Call"


def test_idempotent_replay_and_conflict() -> None:
    client = make_sync_client()
    mark = marker("replay")
    key = new_idempotency_key()
    request = text_request(f"{mark} replay")

    first = client.create_call(request, idempotency_key=key)
    second = client.create_call(request, idempotency_key=key)

    assert first.call.id == second.call.id
    assert first.status_code == 200
    assert second.status_code == 200
    assert len(stub_calls_for(mark)) == 1, "a replay must not re-dispatch"

    with pytest.raises(IdempotencyConflictError) as info:
        client.create_call(text_request(f"{mark} different body"), idempotency_key=key)

    error = info.value
    assert error.status == 409
    assert error.problem_type == "idempotency_conflict"
    assert len(stub_calls_for(mark)) == 1, "a conflict must not dispatch"


def test_output_schema() -> None:
    client = make_sync_client()
    mark = marker("schema")
    request = text_request(f"{mark} structured")
    request.output_schema = {
        "type": "object",
        "properties": {
            "summary": {"type": "string"},
            "score": {"type": "integer"},
        },
        "required": ["summary", "score"],
        "additionalProperties": False,
    }

    result = client.run(request)

    assert result.call.state == CallState.SUCCEEDED
    assert result.call.output == {"summary": "stub", "score": 1}
    assert result.call.validity is not None
    assert stub_call_for(mark)["response_format_type"] == "json_schema"


def test_supplied_credentials(caplog: pytest.LogCaptureFixture) -> None:
    caplog.set_level(logging.DEBUG)
    mark = marker("creds")
    secret = f"contract-supplied-{mark}"
    credentials = {"openai": api_key(secret)}
    client = make_sync_client(credentials=credentials)

    result = client.create_call(text_request(f"{mark} credentials"))
    assert result.call.state == CallState.SUCCEEDED

    record = stub_call_for(mark)
    assert record["authorization_sha256"] == sha256_hex("Bearer " + secret), (
        "the provider must see the supplied key, never the instance fallback"
    )

    with pytest.raises(RequestInvalidError) as info:
        client.create_call(invalid_request())
    error = info.value

    surfaces = {
        "error str": str(error),
        "error repr": repr(error),
        "error args": repr(error.args),
        "error vars": repr(vars(error)),
        "traceback": "".join(traceback.format_exception(error)),
        "credentials": f"{credentials!r} {credentials!s}",
        "credential": f"{credentials['openai']!r} {credentials['openai']!s}",
        "client": f"{client!r} {client!s}",
        "result": f"{result!r} {result!s}",
        "stub record": repr(record),
        "logs": caplog.text,
    }
    for name, surface in surfaces.items():
        assert secret not in surface, f"{name} prints the supplied key"

    encoded = json.dumps(record)
    assert secret not in encoded


def test_session_cancel_loop() -> None:
    counter = session_cancel_counter()
    client = make_sync_client(transport=counter)
    mark = marker("session")
    session = f"contract-session-{mark}"
    try:
        ids: list[str] = []
        for index in range(3):
            request = async_request(f"HOLD {mark} call {index}")
            request.session = session
            result = client.create_call(request)
            assert result.status_code == 202
            ids.append(result.call.id)

        cancel = client.cancel_session(session)
        assert counter.count > 1, (
            f"CancelSession sent {counter.count} request(s) for 3 Calls; "
            "the server must run with a Session-cancel batch of 1 (see contract/README.md)"
        )
        release_holds(mark)
        assert cancel.cancelled == 3
        assert cancel.more is False
        assert len(cancel.calls) == 3

        for call_id in ids:
            assert client.wait_call(call_id).state == CallState.CANCELLED

        summary = client.get_session(session)
        assert summary.count == 3
        assert summary.states["cancelled"] == 3
    finally:
        release_holds(mark)


def test_request_invalid() -> None:
    client = make_sync_client()
    with pytest.raises(RequestInvalidError) as info:
        client.create_call(invalid_request())

    error = info.value
    assert error.status == 400
    assert error.problem_type == "request_invalid"


def test_bulk_queue_full() -> None:
    bulk = make_sync_client(BULK_KEY_ENV, retries=0)
    mark = marker("bulk")

    first = bulk.create_call(async_request(f"SLOW {mark}"))
    try:
        assert first.status_code == 202
        with pytest.raises(QueueFullError) as info:
            bulk.create_call(async_request(f"{mark} second"))
        error = info.value
        assert error.status == 429
        assert error.retry_after is not None and error.retry_after > 0
        assert error.extensions["queue_depth"] == 1
    finally:
        wait_terminal(bulk, first.call.id)


def test_unknown_enum() -> None:
    client = make_sync_client()
    mark = marker("enum")
    result = client.create_call(text_request(f"{mark} enum"))

    with rewriting_proxy(b'"state":"succeeded"', b'"state":"future_state"') as proxy:
        proxied = make_sync_client(base_url=proxy.url, poll=0.05, max_poll=0.1)
        call = proxied.get_call(result.call.id)
        before = proxy.gets
        with pytest.raises(WaitTimeoutError):
            proxied.wait_call(result.call.id, deadline=0.5)

    assert proxy.gets - before > 1, "WaitCall returned without polling through the unknown state"
    assert str(call.state) == "future_state"
    assert call.state.is_known() is False
    assert call.state.terminal() is False

    control = client.get_call(result.call.id)
    assert control.state == CallState.SUCCEEDED
    assert control.state.is_known() is True


def test_failed_call() -> None:
    client = make_sync_client()
    mark = marker("fail")
    async_mark = marker("fail-async")

    result = client.run(text_request(f"FAIL {mark}"))
    assert result.call.state == CallState.FAILED
    assert result.call.error is not None
    assert result.call.error.problem_type == "request_error"
    assert result.call.error.status == 422
    assert result.call.stop_reason is None
    records = stub_calls_for(mark)
    assert len(records) == 1 and records[0]["reply"] == "error", (
        f"provider dispatches for {mark} = {records}, want one error reply"
    )

    created = client.create_call(async_request(f"FAIL {async_mark}"))
    call = client.wait_call(created.call.id)
    assert call.state == CallState.FAILED
    assert call.error is not None
    assert call.error.problem_type == "request_error"
    records = stub_calls_for(async_mark)
    assert len(records) == 1 and records[0]["reply"] == "error", (
        f"provider dispatches for {async_mark} = {records}, want one error reply"
    )


def test_length_stop() -> None:
    client = make_sync_client()
    mark = marker("length")

    result = client.run(text_request(f"LENGTH {mark}"))
    assert result.call.state == CallState.SUCCEEDED
    assert result.call.stop_reason == CallStopReason.MAX_TOKENS
    assert call_text(result.call) == "stub answer"


def test_wait_deadline_mid_wait() -> None:
    client = make_sync_client()
    mark = marker("deadline")
    result = client.create_call(async_request(f"SLOW {mark}"))
    try:
        with pytest.raises(WaitTimeoutError):
            client.wait_call(result.call.id, deadline=0.4)
    finally:
        cancel_and_wait(client, result.call.id)
