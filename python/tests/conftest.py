from __future__ import annotations

import asyncio
import json
from collections.abc import Awaitable, Callable
from pathlib import Path
from typing import Any, TypeVar

import httpx

from gearbox import AsyncClient, CallRequest, Client

ROOT = Path(__file__).resolve().parents[2]
TESTDATA = ROOT / "testdata"
CALL_ID = "11111111-1111-4111-8111-111111111111"
PROBLEM_BASE = "https://steadfast-ly.github.io/gearbox-sdk/problems"

Handler = Callable[[httpx.Request], httpx.Response]
T = TypeVar("T")


def run(awaitable: Awaitable[T]) -> T:
    return asyncio.run(awaitable)


def call_payload(state: str = "succeeded", **overrides: Any) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "id": CALL_ID,
        "state": state,
        "charge": 0,
        "ambiguous": False,
        "flags": [],
        "resolved": {"chain": [], "catalog_revision": "r1", "price_revision": "p1"},
        "attempts": [],
    }
    payload.update(overrides)
    return payload


def call_json(state: str = "succeeded", **overrides: Any) -> str:
    return json.dumps(call_payload(state, **overrides))


def problem_payload(problem_type: str, status: int, **extensions: Any) -> dict[str, Any]:
    payload = {
        "type": f"{PROBLEM_BASE}/{problem_type}",
        "title": problem_type.replace("_", " ").title(),
        "status": status,
    }
    payload.update(extensions)
    return payload


def problem_response(
    problem_type: str, status: int, *, headers: dict[str, str] | None = None, **extensions: Any
) -> httpx.Response:
    return httpx.Response(
        status,
        json=problem_payload(problem_type, status, **extensions),
        headers={"content-type": "application/problem+json", **(headers or {})},
    )


def minimal_request() -> CallRequest:
    return CallRequest(
        model={"alias": "claude"},
        messages=[{"role": "user", "content": [{"type": "text", "text": "hello"}]}],
    )


def make_client(handler: Handler, *, token: Any = "test-token", **kwargs: Any) -> Client:
    kwargs.setdefault("backoff", 0.001)
    kwargs.setdefault("max_backoff", 0.001)
    kwargs.setdefault("poll", 0.001)
    kwargs.setdefault("max_poll", 0.002)
    client = Client("https://gearbox", token, transport=httpx.MockTransport(handler), **kwargs)
    client._sleep = lambda _delay: None
    client._rand = lambda: 0.5
    return client


def make_async_client(handler: Handler, *, token: Any = "test-token", **kwargs: Any) -> AsyncClient:
    kwargs.setdefault("backoff", 0.001)
    kwargs.setdefault("max_backoff", 0.001)
    kwargs.setdefault("poll", 0.001)
    kwargs.setdefault("max_poll", 0.002)
    client = AsyncClient("https://gearbox", token, transport=httpx.MockTransport(handler), **kwargs)

    async def no_sleep(_delay: float) -> None:
        return None

    client._async_sleep = no_sleep
    client._rand = lambda: 0.5
    return client
