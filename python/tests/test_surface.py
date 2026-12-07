from __future__ import annotations

from datetime import UTC, datetime

import httpx
import pytest

from gearbox import (
    CallState,
    CredentialMissingError,
    GearboxError,
    ResponseError,
    api_key,
)
from gearbox.errors import CancelSessionIncompleteError

from .conftest import CALL_ID, call_payload, make_client, problem_response


def test_list_calls_sends_every_filter() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"calls": [call_payload()], "next": "cursor-2"})

    client = make_client(handler)
    page = client.list_calls(
        caller="caller-1",
        from_=datetime(2026, 1, 1, tzinfo=UTC),
        to="2026-01-02T00:00:00Z",
        alias="claude",
        family="claude",
        version="v1",
        provider="anthropic",
        state=CallState.RUNNING,
        tags=["team=search", "env=prod"],
        cursor="cursor-1",
        limit=5,
    )
    assert len(page.calls) == 1
    assert page.next == "cursor-2"
    params = seen[0].url.params
    assert params["caller"] == "caller-1"
    assert params["from"] == "2026-01-01T00:00:00+00:00"
    assert params["to"] == "2026-01-02T00:00:00Z"
    assert params["alias"] == "claude"
    assert params["family"] == "claude"
    assert params["version"] == "v1"
    assert params["provider"] == "anthropic"
    assert params["state"] == "running"
    assert params.get_list("tag") == ["team=search", "env=prod"]
    assert params["cursor"] == "cursor-1"
    assert params["limit"] == "5"


def test_iter_calls_follows_the_cursor() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            return httpx.Response(200, json={"calls": [call_payload()], "next": "cursor-2"})
        assert request.url.params["cursor"] == "cursor-2"
        return httpx.Response(200, json={"calls": [call_payload()], "next": None})

    client = make_client(handler)
    assert len(list(client.iter_calls())) == 2
    assert calls == 2


def test_iter_calls_refuses_a_repeated_cursor() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json={"calls": [], "next": "cursor-2"})

    client = make_client(handler)
    with pytest.raises(ResponseError):
        list(client.iter_calls(cursor="cursor-2"))


def test_usage_sends_every_filter() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(
            200,
            json={
                "caller": "caller-1",
                "from": "2026-01-01T00:00:00Z",
                "to": "2026-01-02T00:00:00Z",
                "days": [],
            },
        )

    client = make_client(handler)
    report = client.usage(
        caller="caller-1",
        from_=datetime(2026, 1, 1, tzinfo=UTC),
        to="2026-01-02T00:00:00Z",
        alias="claude",
        family="claude",
        version="v1",
        provider="anthropic",
        tags=["team=search"],
    )
    assert report.caller == "caller-1"
    params = seen[0].url.params
    assert params["caller"] == "caller-1"
    assert params["from"] == "2026-01-01T00:00:00+00:00"
    assert params["tag"] == "team=search"


def test_session_calls_pages() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"calls": [], "next": None})

    client = make_client(handler)
    page = client.session_calls("session-1", limit=10, after="cursor-1")
    assert page.calls == []
    assert seen[0].url.path == "/v1/sessions/session-1/calls"
    assert seen[0].url.params["limit"] == "10"
    assert seen[0].url.params["after"] == "cursor-1"


def test_aliases_returns_the_view() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        assert request.url.path == "/v1/aliases"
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

    client = make_client(handler)
    view = client.aliases()
    assert view.revision == "r1"
    assert view.structured_output.dialect == "json-schema-2020-12"


def test_refresh_credential_sends_one_credential() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(204)

    client = make_client(handler)
    client.refresh_credential("anthropic", {"anthropic": api_key("sk-ant")})
    assert seen[0].method == "PUT"
    assert seen[0].url.path == "/v1/credentials/anthropic"
    assert seen[0].headers["gearbox-credentials"] == 'anthropic="sk-ant";type="api-key"'


def test_refresh_credential_refuses_a_mismatched_set() -> None:
    client = make_client(lambda request: httpx.Response(204))
    with pytest.raises(ValueError):
        client.refresh_credential("anthropic", {"openai": api_key("sk")})
    with pytest.raises(ValueError):
        client.refresh_credential("anthropic", {})


def test_refresh_credential_raises_the_problem() -> None:
    client = make_client(lambda request: problem_response("credential_missing", 422))
    with pytest.raises(CredentialMissingError):
        client.refresh_credential("anthropic", {"anthropic": api_key("sk-ant")})


def test_get_session_returns_counts() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        assert request.url.path == "/v1/sessions/session-1"
        return httpx.Response(
            200, json={"id": "session-1", "count": 2, "charge": 10, "states": {"running": 2}}
        )

    client = make_client(handler)
    session = client.get_session("session-1")
    assert session.id == "session-1"
    assert session.states == {"running": 2}


def test_cancel_session_repeats_and_dedupes_by_id() -> None:
    pages = iter(
        [
            {"cancelled": 1, "calls": [call_payload("running")], "more": True},
            {"cancelled": 1, "calls": [call_payload("cancelled")], "more": False},
        ]
    )

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=next(pages))

    client = make_client(handler)
    result = client.cancel_session("session-1")
    assert result.cancelled == 2
    assert len(result.calls) == 1
    assert result.calls[0].id == CALL_ID
    assert result.calls[0].state == CallState.CANCELLED
    assert result.more is False


def test_cancel_session_reports_the_page_bound() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200, json={"cancelled": 1, "calls": [call_payload("running")], "more": True}
        )

    client = make_client(handler)
    with pytest.raises(CancelSessionIncompleteError) as raised:
        client.cancel_session("session-1", max_pages=1)
    assert raised.value.result.cancelled == 1
    assert isinstance(raised.value, GearboxError)


def test_list_calls_returns_unknown_states() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json={"calls": [call_payload("future_state")], "next": None})

    client = make_client(handler)
    page = client.list_calls()
    assert not page.calls[0].state.is_known()


def test_list_calls_problem_is_typed() -> None:
    client = make_client(lambda request: problem_response("forbidden", 403))
    with pytest.raises(Exception) as raised:
        client.list_calls()
    assert raised.value.problem_type == "forbidden"
