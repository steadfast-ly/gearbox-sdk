"""The same live contract, exercised through the asynchronous AsyncClient."""

from __future__ import annotations

import asyncio
import logging
import traceback
from typing import Any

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
    async_poll_counter,
    async_request,
    async_session_cancel_counter,
    call_text,
    cancel_and_wait_async,
    invalid_request,
    make_async_client,
    marker,
    release_holds,
    rewriting_proxy,
    sha256_hex,
    stub_call_for,
    stub_calls_for,
    text_request,
    wait_terminal_async,
)


def run(awaitable: Any) -> Any:
    return asyncio.run(awaitable)


def test_async_sync_create() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-sync")
            result = await client.create_call(text_request(f"{mark} hello"))
            assert result.status_code == 200
            assert result.call.state == CallState.SUCCEEDED
            assert call_text(result.call) == "stub answer"
        finally:
            await client.close()

    run(scenario())


def test_async_create_then_wait() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-wait")
            result = await client.create_call(async_request(f"{mark} async"))
            assert result.status_code == 202
            assert not result.call.state.terminal()

            call = await client.wait_call(result.call.id)
            assert call.state == CallState.SUCCEEDED
            assert call_text(call) == "stub answer"
        finally:
            await client.close()

    run(scenario())


def test_async_run() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-run")
            result = await client.run(text_request(f"{mark} run"))
            assert result.status_code == 200
            assert result.call.state == CallState.SUCCEEDED
            assert call_text(result.call) == "stub answer"
        finally:
            await client.close()

    run(scenario())


def test_async_run_follows_an_async_call() -> None:
    async def scenario() -> None:
        counter = async_poll_counter()
        client = make_async_client(transport=counter)
        try:
            mark = marker("async-run-async")
            result = await client.run(async_request(f"{mark} run async"))
            assert result.status_code == 200
            assert result.call.state == CallState.SUCCEEDED
            assert counter.count >= 1, "run returned without polling an async Call"
        finally:
            await client.close()

    run(scenario())


def test_async_idempotent_replay_and_conflict() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-replay")
            key = new_idempotency_key()
            request = text_request(f"{mark} replay")

            first = await client.create_call(request, idempotency_key=key)
            second = await client.create_call(request, idempotency_key=key)
            assert first.call.id == second.call.id
            assert first.status_code == 200
            assert second.status_code == 200
            assert len(stub_calls_for(mark)) == 1, "a replay must not re-dispatch"

            with pytest.raises(IdempotencyConflictError) as info:
                await client.create_call(
                    text_request(f"{mark} different body"), idempotency_key=key
                )
            assert info.value.status == 409
            assert info.value.problem_type == "idempotency_conflict"
            assert len(stub_calls_for(mark)) == 1, "a conflict must not dispatch"
        finally:
            await client.close()

    run(scenario())


def test_async_output_schema() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-schema")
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

            result = await client.run(request)
            assert result.call.state == CallState.SUCCEEDED
            assert result.call.output == {"summary": "stub", "score": 1}
            assert result.call.validity is not None
            assert stub_call_for(mark)["response_format_type"] == "json_schema"
        finally:
            await client.close()

    run(scenario())


def test_async_supplied_credentials(caplog: pytest.LogCaptureFixture) -> None:
    caplog.set_level(logging.DEBUG)

    async def scenario() -> None:
        mark = marker("async-creds")
        secret = f"contract-supplied-{mark}"
        credentials = {"openai": api_key(secret)}
        client = make_async_client(credentials=credentials)
        try:
            result = await client.create_call(text_request(f"{mark} credentials"))
            assert result.call.state == CallState.SUCCEEDED

            record = stub_call_for(mark)
            assert record["authorization_sha256"] == sha256_hex("Bearer " + secret)

            with pytest.raises(RequestInvalidError) as info:
                await client.create_call(invalid_request())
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
        finally:
            await client.close()

    run(scenario())


def test_async_session_cancel_loop() -> None:
    async def scenario() -> None:
        counter = async_session_cancel_counter()
        client = make_async_client(transport=counter)
        try:
            mark = marker("async-session")
            session = f"contract-session-{mark}"

            try:
                ids: list[str] = []
                for index in range(3):
                    request = async_request(f"HOLD {mark} call {index}")
                    request.session = session
                    result = await client.create_call(request)
                    assert result.status_code == 202
                    ids.append(result.call.id)

                cancel = await client.cancel_session(session)
                assert counter.count > 1, (
                    f"CancelSession sent {counter.count} request(s) for 3 Calls; "
                    "the server must run with a Session-cancel batch of 1 "
                    "(see contract/README.md)"
                )
                release_holds(mark)
                assert cancel.cancelled == 3
                assert cancel.more is False
                assert len(cancel.calls) == 3

                for call_id in ids:
                    call = await client.wait_call(call_id)
                    assert call.state == CallState.CANCELLED

                summary = await client.get_session(session)
                assert summary.count == 3
                assert summary.states["cancelled"] == 3
            finally:
                release_holds(mark)
        finally:
            await client.close()

    run(scenario())


def test_async_request_invalid() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            with pytest.raises(RequestInvalidError) as info:
                await client.create_call(invalid_request())
            assert info.value.status == 400
            assert info.value.problem_type == "request_invalid"
        finally:
            await client.close()

    run(scenario())


def test_async_bulk_queue_full() -> None:
    async def scenario() -> None:
        bulk = make_async_client(BULK_KEY_ENV, retries=0)
        mark = marker("async-bulk")
        try:
            first = await bulk.create_call(async_request(f"SLOW {mark}"))
            try:
                assert first.status_code == 202
                with pytest.raises(QueueFullError) as info:
                    await bulk.create_call(async_request(f"{mark} second"))
                error = info.value
                assert error.status == 429
                assert error.retry_after is not None and error.retry_after > 0
                assert error.extensions["queue_depth"] == 1
            finally:
                await wait_terminal_async(bulk, first.call.id)
        finally:
            await bulk.close()

    run(scenario())


def test_async_unknown_enum() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-enum")
            result = await client.create_call(text_request(f"{mark} enum"))

            with rewriting_proxy(b'"state":"succeeded"', b'"state":"future_state"') as proxy:
                proxied = make_async_client(base_url=proxy.url, poll=0.05, max_poll=0.1)
                try:
                    call = await proxied.get_call(result.call.id)
                    before = proxy.gets
                    with pytest.raises(WaitTimeoutError):
                        await proxied.wait_call(result.call.id, deadline=0.5)
                finally:
                    await proxied.close()

            assert proxy.gets - before > 1, (
                "wait_call returned without polling through the unknown state"
            )
            assert str(call.state) == "future_state"
            assert call.state.is_known() is False
            assert call.state.terminal() is False

            control = await client.get_call(result.call.id)
            assert control.state == CallState.SUCCEEDED
            assert control.state.is_known() is True
        finally:
            await client.close()

    run(scenario())


def test_async_failed_call() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-fail")
            result = await client.run(text_request(f"FAIL {mark}"))
            assert result.call.state == CallState.FAILED
            assert result.call.error is not None
            assert result.call.error.problem_type == "request_error"
            assert result.call.error.status == 422
            assert result.call.stop_reason is None
            records = stub_calls_for(mark)
            assert len(records) == 1 and records[0]["reply"] == "error", (
                f"provider dispatches for {mark} = {records}, want one error reply"
            )

            async_mark = marker("async-fail-2")
            created = await client.create_call(async_request(f"FAIL {async_mark}"))
            call = await client.wait_call(created.call.id)
            assert call.state == CallState.FAILED
            assert call.error is not None
            assert call.error.problem_type == "request_error"
            records = stub_calls_for(async_mark)
            assert len(records) == 1 and records[0]["reply"] == "error", (
                f"provider dispatches for {async_mark} = {records}, want one error reply"
            )
        finally:
            await client.close()

    run(scenario())


def test_async_length_stop() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-length")
            result = await client.run(text_request(f"LENGTH {mark}"))
            assert result.call.state == CallState.SUCCEEDED
            assert result.call.stop_reason == CallStopReason.MAX_TOKENS
            assert call_text(result.call) == "stub answer"
        finally:
            await client.close()

    run(scenario())


def test_async_cancel_mid_wait() -> None:
    async def scenario() -> None:
        client = make_async_client()
        mark = marker("async-cancel")
        result = await client.create_call(async_request(f"SLOW {mark}"))
        try:
            task = asyncio.create_task(client.wait_call(result.call.id))
            await asyncio.sleep(0.3)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
        finally:
            await cancel_and_wait_async(client, result.call.id)
            await client.close()

    run(scenario())
