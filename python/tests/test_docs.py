from __future__ import annotations

import asyncio
import json
import re
from pathlib import Path

import httpx

import gearbox

from .conftest import (
    ROOT,
    call_payload,
    make_async_client,
    make_client,
    problem_response,
    run,
)

USAGE = {
    "input": 10,
    "uncached": 5,
    "cache_read": 5,
    "cache_write_5m": 0,
    "cache_write_1h": 0,
    "output": 2,
    "reasoning": 0,
}


def handler(request: httpx.Request) -> httpx.Response:
    path = request.url.path
    if request.method == "POST" and path == "/v1/calls":
        body = json.loads(request.content)
        if body.get("session") == "queue-full-demo":
            return problem_response("queue_full", 429, headers={"retry-after": "2"})
        if "output_schema" in body:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[],
                    output={"title": "Ticket", "points": ["one"]},
                    stop_reason="end_turn",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )
    if request.method == "GET" and path == "/v1/calls":
        return httpx.Response(200, json={"calls": [call_payload()], "next": None})
    if request.method == "DELETE" and path.startswith("/v1/calls/"):
        return httpx.Response(200, json=call_payload("cancelled"))
    if request.method == "GET" and path.startswith("/v1/calls/"):
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )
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
    if path == "/v1/sessions/session-1":
        return httpx.Response(200, json={"id": "session-1", "count": 0, "charge": 0, "states": {}})
    if path == "/v1/sessions/session-1/calls" and request.method == "DELETE":
        return httpx.Response(200, json={"cancelled": 0, "calls": [], "more": False})
    if path == "/v1/credentials/anthropic" and request.method == "PUT":
        return httpx.Response(204)
    raise AssertionError(f"unexpected guide request: {request.method} {path}")


def run_guide(guide: Path) -> None:
    """Execute every Python block of a guide, in order, against the mock API."""
    markdown = guide.read_text(encoding="utf-8")
    blocks = re.findall(r"```python\n(.*?)```", markdown, re.S)
    assert blocks, f"{guide.name} has no executable snippets"

    sync_client = make_client(handler)
    async_client = make_async_client(handler)
    namespace: dict[str, object] = {
        "gearbox": gearbox,
        "asyncio": asyncio,
        "client": sync_client,
        "async_client": async_client,
    }
    try:
        for block in blocks:
            exec(compile(block, str(guide), "exec"), namespace)
            if "gearbox.AsyncClient(" in block:
                real_async = namespace["async_client"]
                assert isinstance(real_async, gearbox.AsyncClient)
                namespace["async_client"] = async_client
                run(real_async.close())
            elif "gearbox.Client(" in block:
                real_sync = namespace["client"]
                assert isinstance(real_sync, gearbox.Client)
                namespace["client"] = sync_client
                real_sync.close()
    finally:
        sync_client.close()
        run(async_client.close())


def test_python_guide_snippets_run() -> None:
    run_guide(ROOT / "docs" / "guides" / "python.md")


def test_adopting_guide_snippets_run() -> None:
    run_guide(ROOT / "docs" / "guides" / "adopting.md")
