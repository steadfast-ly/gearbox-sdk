from __future__ import annotations

import httpx
import pytest

from gearbox import AsyncClient, CallState, Client, ResponseError, api_key

from .conftest import (
    CALL_ID,
    call_payload,
    make_async_client,
    minimal_request,
    problem_response,
    run,
)


def test_async_client_has_the_same_public_surface() -> None:
    def public(cls: type[object]) -> set[str]:
        return {
            name for name in dir(cls) if not name.startswith("_") and callable(getattr(cls, name))
        }

    assert public(Client) == public(AsyncClient)


def test_async_create_get_and_cancel() -> None:
    async def scenario() -> None:
        seen: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(request)
            if request.method == "DELETE":
                return httpx.Response(200, json=call_payload("cancelled"))
            if request.method == "GET":
                return httpx.Response(200, json=call_payload("succeeded"))
            return httpx.Response(202, json=call_payload("running"))

        client = make_async_client(handler)
        try:
            result = await client.create_call(minimal_request())
            assert result.status_code == 202
            assert result.call.state == CallState.RUNNING
            call = await client.get_call(CALL_ID, content=True, on_behalf_of="user-1")
            assert call.state == CallState.SUCCEEDED
            cancelled = await client.cancel_call(CALL_ID)
            assert cancelled.state == CallState.CANCELLED
        finally:
            await client.close()

        assert seen[1].url.params["content"] == "true"
        assert seen[1].headers["on-behalf-of"] == "user-1"

    run(scenario())


def test_async_wait_and_run() -> None:
    async def scenario() -> None:
        states = iter(["running", "succeeded", "running", "succeeded"])

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json=call_payload(next(states)))

        client = make_async_client(handler)
        try:
            assert (await client.wait_call(CALL_ID)).state == CallState.SUCCEEDED
            assert (await client.run(minimal_request())).call.state == CallState.SUCCEEDED
        finally:
            await client.close()

    run(scenario())


def test_async_run_follows_a_failed_sync_wait() -> None:
    async def scenario() -> None:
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

        client = make_async_client(handler, retries=0)
        try:
            result = await client.run(minimal_request())
        finally:
            await client.close()
        assert result.call.state == CallState.SUCCEEDED
        assert gets == 1

    run(scenario())


def test_async_list_usage_session_and_aliases() -> None:
    async def scenario() -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            path = request.url.path
            if path == "/v1/calls":
                return httpx.Response(200, json={"calls": [call_payload()], "next": None})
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
            if path == "/v1/sessions/session-1/calls":
                return httpx.Response(200, json={"calls": [], "next": None})
            if path == "/v1/sessions/session-1":
                return httpx.Response(
                    200, json={"id": "session-1", "count": 0, "charge": 0, "states": {}}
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
            raise AssertionError(path)

        client = make_async_client(handler)
        try:
            assert len((await client.list_calls()).calls) == 1
            assert (await client.usage()).caller == "caller"
            assert (await client.session_calls("session-1")).calls == []
            assert (await client.get_session("session-1")).id == "session-1"
            assert (await client.aliases()).revision == "r1"
        finally:
            await client.close()

    run(scenario())


def test_async_iter_calls_follows_the_cursor() -> None:
    async def scenario() -> None:
        pages = iter(
            [
                {"calls": [call_payload()], "next": "cursor-2"},
                {"calls": [call_payload()], "next": None},
            ]
        )

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json=next(pages))

        client = make_async_client(handler)
        try:
            calls = [call async for call in client.iter_calls()]
        finally:
            await client.close()
        assert len(calls) == 2

    run(scenario())


def test_async_refresh_credential() -> None:
    async def scenario() -> None:
        seen: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(request)
            return httpx.Response(204)

        client = make_async_client(handler)
        try:
            await client.refresh_credential("anthropic", {"anthropic": api_key("sk-ant")})
        finally:
            await client.close()
        assert seen[0].method == "PUT"
        assert seen[0].headers["gearbox-credentials"] == 'anthropic="sk-ant";type="api-key"'

    run(scenario())


def test_async_cancel_session_dedupes() -> None:
    async def scenario() -> None:
        pages = iter(
            [
                {"cancelled": 1, "calls": [call_payload("running")], "more": True},
                {"cancelled": 1, "calls": [call_payload("cancelled")], "more": False},
            ]
        )

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json=next(pages))

        client = make_async_client(handler)
        try:
            result = await client.cancel_session("session-1")
        finally:
            await client.close()
        assert result.cancelled == 2
        assert len(result.calls) == 1
        assert result.calls[0].state == CallState.CANCELLED

    run(scenario())


def test_async_token_source_is_awaited_per_request() -> None:
    async def scenario() -> None:
        seen: list[str] = []
        tokens = iter(["first", "second"])

        async def token() -> str:
            return next(tokens)

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(request.headers["authorization"])
            return httpx.Response(200, json=call_payload())

        client = make_async_client(handler, token=token)
        try:
            await client.get_call(CALL_ID)
            await client.get_call(CALL_ID)
        finally:
            await client.close()
        assert seen == ["Bearer first", "Bearer second"]

    run(scenario())


def test_async_retries_and_budget_exceeded() -> None:
    async def scenario() -> None:
        calls = 0
        sleeps: list[float] = []

        async def sleep(delay: float) -> None:
            sleeps.append(delay)

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            if calls == 1:
                return problem_response("queue_full", 429, headers={"retry-after": "2"})
            return httpx.Response(200, json=call_payload())

        client = make_async_client(handler, retries=1)
        client._async_sleep = sleep
        try:
            assert (await client.create_call(minimal_request())).call.state == CallState.SUCCEEDED
        finally:
            await client.close()
        assert calls == 2
        assert sleeps == [2.0]

    run(scenario())


def test_async_budget_exceeded_is_not_retried() -> None:
    async def scenario() -> None:
        calls = 0

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            return problem_response("budget_exceeded", 429)

        client = make_async_client(handler, retries=2)
        try:
            with pytest.raises(Exception) as raised:
                await client.create_call(minimal_request())
        finally:
            await client.close()
        assert raised.value.problem_type == "budget_exceeded"
        assert calls == 1

    run(scenario())


def test_async_response_cap() -> None:
    async def scenario() -> None:
        body = b" " * 64 + b"{}"
        client = make_async_client(
            lambda request: httpx.Response(200, content=body), max_response_bytes=32
        )
        try:
            with pytest.raises(ResponseError):
                await client.get_call(CALL_ID)
        finally:
            await client.close()

    run(scenario())
