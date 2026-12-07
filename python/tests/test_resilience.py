from __future__ import annotations

import asyncio
import socket
import ssl

import httpx
import pytest

from gearbox import (
    AsyncClient,
    Client,
    GearboxError,
    InternalError,
    ResponseCapError,
    ResponseError,
    TransportError,
    UnavailableError,
    WaitTimeoutError,
)

from .conftest import (
    CALL_ID,
    call_json,
    call_payload,
    make_async_client,
    make_client,
    minimal_request,
    problem_response,
    run,
)

TRANSIENT = [
    httpx.ConnectTimeout("connect timeout"),
    httpx.ReadTimeout("read timeout"),
    httpx.RemoteProtocolError("protocol reset"),
    httpx.ReadError("truncated body"),
    httpx.ConnectError("connection reset"),
]


@pytest.mark.parametrize("error", TRANSIENT, ids=lambda error: type(error).__name__)
def test_request_retries_transient_transport_errors(error: Exception) -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            raise error
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, retries=1)
    assert client.create_call(minimal_request()).call.state == "succeeded"
    assert calls == 2


def test_request_does_not_retry_tls() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        raise httpx.ConnectError("certificate", request=request) from (
            ssl.SSLCertVerificationError("unable to verify the certificate")
        )

    client = make_client(handler, retries=2)
    with pytest.raises(TransportError):
        client.create_call(minimal_request())
    assert calls == 1


def test_request_does_not_retry_dns_not_found() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        raise httpx.ConnectError("dns", request=request) from socket.gaierror(
            socket.EAI_NONAME, "Name or service not known"
        )

    client = make_client(handler, retries=2)
    with pytest.raises(TransportError):
        client.create_call(minimal_request())
    assert calls == 1


@pytest.mark.parametrize(
    ("location", "call_id"),
    [
        ("/v1/calls/call-1", "call-1"),
        (None, "call-1"),
        ("/v1/calls/call-1", None),
    ],
    ids=["location and call_id", "call_id only", "location only"],
)
def test_request_does_not_retry_an_accepted_call(location: str | None, call_id: str | None) -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        headers = {"location": location} if location else None
        return problem_response(
            "unavailable", 503, headers=headers, **({"call_id": call_id} if call_id else {})
        )

    client = make_client(handler, retries=2)
    with pytest.raises(UnavailableError):
        client.create_call(minimal_request())
    assert calls == 1


def test_wait_call_returns_the_response_cap_at_once() -> None:
    calls = 0
    body = b" " * 64 + call_json().encode()

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(200, content=body)

    client = make_client(handler, max_response_bytes=32)
    with pytest.raises(ResponseCapError):
        client.wait_call(CALL_ID, max_attempts=5)
    assert calls == 1


def test_wait_call_returns_a_decode_error_at_once() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(200, content=b"not json")

    client = make_client(handler)
    with pytest.raises(ResponseError):
        client.wait_call(CALL_ID, max_attempts=5)
    assert calls == 1


def test_wait_call_does_not_retry_a_token_failure() -> None:
    calls = 0
    token_calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(200, json=call_payload("succeeded"))

    def token() -> str:
        nonlocal token_calls
        token_calls += 1
        raise ValueError("no token")

    client = make_client(handler, token=token)
    with pytest.raises(ValueError):
        client.wait_call(CALL_ID, max_attempts=5)
    assert calls == 0
    assert token_calls == 1


def test_wait_call_returns_a_3xx_at_once() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(302, headers={"location": "https://elsewhere"})

    client = make_client(handler)
    with pytest.raises(GearboxError) as raised:
        client.wait_call(CALL_ID, max_attempts=5)
    assert raised.value.status == 302
    assert calls == 1


def test_wait_call_does_not_retry_tls() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        raise httpx.ConnectError("certificate", request=request) from (
            ssl.SSLCertVerificationError("unable to verify the certificate")
        )

    client = make_client(handler)
    with pytest.raises(TransportError):
        client.wait_call(CALL_ID, max_attempts=5)
    assert calls == 1


def test_wait_call_does_not_retry_a_remote_tls_alert() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        raise httpx.ReadError("alert", request=request) from ssl.SSLError(40, "TLS alert")

    client = make_client(handler)
    with pytest.raises(TransportError):
        client.wait_call(CALL_ID, max_attempts=5)
    assert calls == 1


def test_wait_call_does_not_retry_dns_not_found() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        raise httpx.ConnectError("dns", request=request) from socket.gaierror(
            socket.EAI_NONAME, "Name or service not known"
        )

    client = make_client(handler)
    with pytest.raises(TransportError):
        client.wait_call(CALL_ID, max_attempts=5)
    assert calls == 1


def test_wait_call_max_attempts_bounds_the_poll() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(200, json=call_payload("running"))

    client = make_client(handler)
    with pytest.raises(WaitTimeoutError):
        client.wait_call(CALL_ID, max_attempts=2)
    assert calls == 2


def test_wait_call_deadline_bounds_the_poll() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(200, json=call_payload("running"))

    client = make_client(handler)
    with pytest.raises(WaitTimeoutError):
        client.wait_call(CALL_ID, deadline=0)
    assert calls == 0


def test_async_wait_call_bounds_and_cancellation() -> None:
    async def scenario() -> None:
        calls = 0

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            return httpx.Response(200, json=call_payload("running"))

        client = make_async_client(handler)
        client._async_sleep = asyncio.sleep
        try:
            with pytest.raises(WaitTimeoutError):
                await client.wait_call(CALL_ID, max_attempts=2)
            assert calls == 2

            task = asyncio.create_task(client.wait_call(CALL_ID, max_attempts=1000))
            await asyncio.sleep(0)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
        finally:
            await client.close()

    run(scenario())


def test_async_wait_call_returns_the_cap_at_once() -> None:
    async def scenario() -> None:
        calls = 0
        body = b" " * 64 + call_json().encode()

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            return httpx.Response(200, content=body)

        client = make_async_client(handler, max_response_bytes=32)
        try:
            with pytest.raises(ResponseCapError):
                await client.wait_call(CALL_ID, max_attempts=5)
        finally:
            await client.close()
        assert calls == 1

    run(scenario())


def test_run_reports_200_after_polling_a_202() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST":
            return httpx.Response(202, json=call_payload("running"))
        return httpx.Response(200, json=call_payload("succeeded"))

    result = make_client(handler).run(minimal_request())
    assert result.status_code == 200
    assert result.call.state == "succeeded"


def test_run_reports_200_after_a_failed_sync_wait() -> None:
    gets = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal gets
        if request.method == "POST":
            return problem_response(
                "unavailable",
                503,
                headers={"location": f"/v1/calls/{CALL_ID}"},
                call_id=CALL_ID,
            )
        gets += 1
        return httpx.Response(200, json=call_payload("succeeded"))

    result = make_client(handler, retries=0).run(minimal_request())
    assert result.status_code == 200
    assert gets == 1


def test_run_does_not_follow_a_503_without_location() -> None:
    gets = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal gets
        if request.method == "POST":
            return problem_response("unavailable", 503, call_id=CALL_ID)
        gets += 1
        return httpx.Response(200, json=call_payload("succeeded"))

    client = make_client(handler, retries=0)
    with pytest.raises(UnavailableError):
        client.run(minimal_request())
    assert gets == 0


def test_run_does_not_follow_a_non_unavailable_503() -> None:
    gets = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal gets
        if request.method == "POST":
            return problem_response(
                "internal",
                503,
                headers={"location": f"/v1/calls/{CALL_ID}"},
                call_id=CALL_ID,
            )
        gets += 1
        return httpx.Response(200, json=call_payload("succeeded"))

    client = make_client(handler, retries=0)
    with pytest.raises(InternalError):
        client.run(minimal_request())
    assert gets == 0


def test_invalid_default_credentials_are_refused_at_construction() -> None:
    from gearbox import api_key

    for client_type in (Client, AsyncClient):
        with pytest.raises(ValueError):
            client_type("https://gearbox", "token", credentials={"Anthropic": api_key("v")})


def test_default_credentials_are_cloned_at_construction() -> None:
    from gearbox import api_key

    seen: list[str] = []
    credentials = {"anthropic": api_key("first")}

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.headers["gearbox-credentials"])
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, credentials=credentials)
    credentials["anthropic"] = api_key("second")
    client.create_call(minimal_request())
    assert seen == ['anthropic="first";type="api-key"']


class FailingSyncStream(httpx.SyncByteStream):
    def __iter__(self):
        yield b'{"type":'
        raise httpx.ReadError("truncated body")


class FailingAsyncStream(httpx.AsyncByteStream):
    async def __aiter__(self):
        yield b'{"type":'
        raise httpx.ReadError("truncated body")


def test_a_probe_read_error_is_returned() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(503, stream=FailingSyncStream())

    client = make_client(handler, retries=2)
    with pytest.raises(ResponseError):
        client.create_call(minimal_request())
    assert calls == 1


def test_an_over_cap_probe_is_not_retried() -> None:
    calls = 0
    body = b" " * 64 + call_json().encode()

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(503, content=body)

    client = make_client(handler, retries=2, max_response_bytes=32)
    with pytest.raises(ResponseCapError):
        client.create_call(minimal_request())
    assert calls == 1


def test_a_truncated_success_body_is_transient() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            return httpx.Response(200, stream=FailingSyncStream())
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, retries=1)
    assert client.create_call(minimal_request()).call.state == "succeeded"
    assert calls == 2


def test_async_a_probe_read_error_is_returned() -> None:
    async def scenario() -> None:
        calls = 0

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            return httpx.Response(503, stream=FailingAsyncStream())

        client = make_async_client(handler, retries=2)
        try:
            with pytest.raises(ResponseError):
                await client.create_call(minimal_request())
        finally:
            await client.close()
        assert calls == 1

    run(scenario())


def test_async_a_truncated_success_body_is_transient() -> None:
    async def scenario() -> None:
        calls = 0

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            if calls == 1:
                return httpx.Response(200, stream=FailingAsyncStream())
            return httpx.Response(200, json=call_payload())

        client = make_async_client(handler, retries=1)
        try:
            result = await client.create_call(minimal_request())
        finally:
            await client.close()
        assert result.call.state == "succeeded"
        assert calls == 2

    run(scenario())


def test_clients_have_finite_default_timeouts() -> None:
    client = make_client(lambda request: httpx.Response(200))
    timeout = client._http.timeout
    assert isinstance(timeout, httpx.Timeout)
    assert timeout.connect is not None and timeout.connect > 0
    assert timeout.read is not None and timeout.read >= 25
    assert timeout.write is not None and timeout.write > 0
    assert timeout.pool is not None and timeout.pool > 0


def test_wait_call_caps_the_get_timeout_to_the_deadline() -> None:
    seen: list[dict[str, float | None]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.extensions["timeout"])
        return httpx.Response(200, json=call_payload("succeeded"))

    client = make_client(handler)
    client.wait_call(CALL_ID, deadline=5)
    assert seen[0]["read"] is not None and seen[0]["read"] <= 5


def test_wait_call_attempt_budget_bounds_internal_retries() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return problem_response("internal", 500)

    client = make_client(handler, retries=2)
    with pytest.raises(WaitTimeoutError):
        client.wait_call(CALL_ID, max_attempts=1, deadline=0.5)
    assert calls == 1


def test_a_stuck_get_cannot_outlive_the_deadline() -> None:
    import time

    def handler(request: httpx.Request) -> httpx.Response:
        timeout = request.extensions["timeout"]["read"]
        time.sleep(timeout)
        raise httpx.ReadTimeout("stuck", request=request)

    client = make_client(handler, retries=0)
    started = time.monotonic()
    with pytest.raises(WaitTimeoutError):
        client.wait_call(CALL_ID, deadline=0.05)
    assert time.monotonic() - started < 0.3


def test_async_clients_have_finite_default_timeouts() -> None:
    client = make_async_client(lambda request: httpx.Response(200))
    timeout = client._http.timeout
    assert isinstance(timeout, httpx.Timeout)
    assert timeout.connect is not None and timeout.connect > 0
    assert timeout.read is not None and timeout.read >= 25
    assert timeout.write is not None and timeout.write > 0
    assert timeout.pool is not None and timeout.pool > 0


def test_async_a_stuck_get_cannot_outlive_the_deadline() -> None:
    import time

    async def scenario() -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            timeout = request.extensions["timeout"]["read"]
            time.sleep(timeout)
            raise httpx.ReadTimeout("stuck", request=request)

        client = make_async_client(handler, retries=0)
        try:
            started = time.monotonic()
            with pytest.raises(WaitTimeoutError):
                await client.wait_call(CALL_ID, deadline=0.05)
            assert time.monotonic() - started < 0.3
        finally:
            await client.close()

    run(scenario())


def test_async_wait_call_attempt_budget_bounds_internal_retries() -> None:
    async def scenario() -> None:
        calls = 0

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            return problem_response("internal", 500)

        client = make_async_client(handler, retries=2)
        try:
            with pytest.raises(WaitTimeoutError):
                await client.wait_call(CALL_ID, max_attempts=1, deadline=0.5)
        finally:
            await client.close()
        assert calls == 1

    run(scenario())


class SlowSyncStream(httpx.SyncByteStream):
    def __iter__(self):
        yield b'{"id":'
        import time

        time.sleep(0.1)
        yield b'"x"}'


class SlowAsyncStream(httpx.AsyncByteStream):
    async def __aiter__(self):
        yield b'{"id":'
        await asyncio.sleep(0.1)
        yield b'"x"}'


def test_a_deadline_is_enforced_while_reading_the_body() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(200, stream=SlowSyncStream())

    client = make_client(handler, retries=0)
    with pytest.raises(WaitTimeoutError):
        client.wait_call(CALL_ID, deadline=0.02)
    assert calls == 1


def test_async_a_deadline_is_enforced_while_reading_the_body() -> None:
    async def scenario() -> None:
        calls = 0

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            return httpx.Response(200, stream=SlowAsyncStream())

        client = make_async_client(handler, retries=0)
        try:
            with pytest.raises(WaitTimeoutError):
                await client.wait_call(CALL_ID, deadline=0.02)
        finally:
            await client.close()
        assert calls == 1

    run(scenario())
