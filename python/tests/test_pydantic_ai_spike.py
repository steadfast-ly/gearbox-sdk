from __future__ import annotations

import json
from typing import Any

import httpx
import pytest
from ag_ui.core import RunAgentInput, UserMessage
from pydantic_ai.capabilities import Hooks
from pydantic_ai.messages import TextPart
from pydantic_ai.ui.ag_ui import AGUIAdapter
from pydantic_ai.ui.vercel_ai import VercelAIAdapter

from gearbox import AsyncClient
from gearbox.pydantic_ai import GearboxModel, make_agent

from .conftest import CALL_ID, call_payload, make_async_client, run

USAGE = {
    "input": 10,
    "uncached": 5,
    "cache_read": 5,
    "cache_write_5m": 0,
    "cache_write_1h": 0,
    "output": 2,
    "reasoning": 0,
}


def _sse(event_type: str, payload: dict[str, Any], event_id: str | None = None) -> str:
    lines = [f"event: {event_type}"]
    if event_id is not None:
        lines.append(f"id: {event_id}")
    lines.append("data: " + json.dumps(payload, separators=(",", ":")))
    return "\n".join(lines) + "\n\n"


def _call_start() -> dict[str, Any]:
    return {
        "type": "call.start",
        "id": CALL_ID,
        "state": "running",
        "resolved": call_payload()["resolved"],
        "flags": [],
    }


def _attempt_start(number: int, purpose: str = "initial") -> dict[str, Any]:
    return {
        "type": "attempt.start",
        "number": number,
        "purpose": purpose,
        "rung": 0,
        "deployment": "d1",
    }


def _text_events(number: int, text: str) -> list[tuple[dict[str, Any], str | None]]:
    return [
        (_attempt_start(number), f"{number}.0"),
        ({"type": "block.start", "index": 0, "block": {"type": "text"}}, f"{number}.1"),
        (
            {"type": "block.delta", "index": 0, "delta": {"type": "text", "text": text}},
            f"{number}.2",
        ),
        ({"type": "block.stop", "index": 0}, f"{number}.3"),
    ]


def _tool_events(
    number: int, tool_id: str, name: str, args_json: str
) -> list[tuple[dict[str, Any], str | None]]:
    return [
        (_attempt_start(number), f"{number}.0"),
        (
            {
                "type": "block.start",
                "index": 0,
                "block": {"type": "tool_use", "id": tool_id, "name": name},
            },
            f"{number}.1",
        ),
        (
            {
                "type": "block.delta",
                "index": 0,
                "delta": {"type": "input_json", "partial_json": args_json},
            },
            f"{number}.2",
        ),
        ({"type": "block.stop", "index": 0}, f"{number}.3"),
    ]


def _reset() -> tuple[dict[str, Any], str | None]:
    return ({"type": "reset", "attempt": 2, "purpose": "repair", "rung": 0}, None)


def _call_end(
    content: list[dict[str, Any]],
    stop_reason: str,
    *,
    attempts: list[dict[str, Any]] | None = None,
) -> dict[str, Any]:
    payload = call_payload(
        "succeeded",
        content=content,
        stop_reason=stop_reason,
        usage=USAGE,
        attempts=attempts
        if attempts is not None
        else [
            {
                "number": 1,
                "purpose": "initial",
                "rung": 0,
                "deployment": "d1",
                "state": "failed",
                "charge": 0,
            },
            {
                "number": 2,
                "purpose": "repair",
                "rung": 0,
                "deployment": "d1",
                "state": "succeeded",
                "charge": 0,
            },
        ],
    )
    payload["type"] = "call.end"
    return payload


def _body(events: list[tuple[dict[str, Any], str | None]]) -> bytes:
    return "".join(
        _sse(payload["type"], payload, event_id) for payload, event_id in events
    ).encode()


def _reset_bodies(
    first: list[tuple[dict[str, Any], str | None]],
    second: list[tuple[dict[str, Any], str | None]],
    end: dict[str, Any],
) -> tuple[bytes, bytes]:
    post = [(_call_start(), "0.0"), *first, _reset(), *second, (end, None)]
    attach = [(_call_start(), None), _reset(), *second, (end, None)]
    return _body(post), _body(attach)


class _Server:
    def __init__(self, post_bodies: list[bytes], attach_body: bytes) -> None:
        self.post_bodies = post_bodies
        self.attach_body = attach_body
        self.requests: list[httpx.Request] = []

    def handler(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if request.method == "POST":
            body = self.post_bodies[
                min(sum(r.method == "POST" for r in self.requests) - 1, len(self.post_bodies) - 1)
            ]
            return httpx.Response(200, content=body)
        if request.method == "GET":
            return httpx.Response(200, content=self.attach_body)
        raise AssertionError(f"unexpected method {request.method}")

    @property
    def methods(self) -> list[str]:
        return [request.method for request in self.requests]


def _text_answer(text: str, number: int = 2, purpose: str = "repair") -> tuple[bytes, bytes]:
    first = _text_events(1, "superseded")
    second = _text_events(number, text)
    end = _call_end([{"type": "text", "text": text}], "end_turn")
    post, attach = _reset_bodies(first, second, end)
    return post, attach


def test_prototype_abandons_on_reset_reattaches_by_cursor_and_replays() -> None:
    post, attach = _text_answer("replacement")
    server = _Server([post], attach)

    async def scenario() -> None:
        client = make_async_client(server.handler)
        assert isinstance(client, AsyncClient)
        model = GearboxModel(client, "claude")
        agent = make_agent(model)
        try:
            async with agent.run_stream_events("hi") as events:
                async for _event in events:
                    pass
            result = events.result
        finally:
            await client.close()
        assert result is not None
        assert result.output == "replacement"
        assert result.usage.input_tokens == USAGE["input"]
        assert result.usage.output_tokens == USAGE["output"]
        message = result.new_messages()[-1]
        assert message.provider_details == {
            "gearbox_call_id": CALL_ID,
            "gearbox_attempts": [1, 2],
        }

    run(scenario())
    assert server.methods == ["POST", "GET"]
    assert server.requests[1].headers["last-event-id"] == "1.3"
    assert "DELETE" not in server.methods


@pytest.mark.xfail(
    strict=True,
    reason=(
        "pydantic-ai 2.79 skips after_model_request when wrap_model_request abandons "
        "the streamed handler; observed seen=[]"
    ),
)
def test_check1_after_model_request_sees_replacement() -> None:
    post, attach = _text_answer("replacement")
    server = _Server([post], attach)
    seen: list[list[str]] = []

    async def after_model_request(ctx: Any, *, request_context: Any, response: Any) -> Any:
        seen.append([part.content for part in response.parts if isinstance(part, TextPart)])
        return response

    async def scenario() -> None:
        client = make_async_client(server.handler)
        model = GearboxModel(client, "claude")
        agent = make_agent(model, capabilities=[Hooks(after_model_request=after_model_request)])
        try:
            async with agent.run_stream_events("hi") as events:
                async for _event in events:
                    pass
        finally:
            await client.close()

    run(scenario())
    assert seen == [["replacement"]], (
        "another capability's after_model_request must see the replacement response, "
        f"observed {seen!r}"
    )


@pytest.mark.xfail(
    strict=True,
    reason=(
        "pydantic-ai 2.79 cuts run_stream at the superseded attempt's FinalResultEvent; "
        "observed UnexpectedModelBehavior: Invalid response, unable to find output "
        "(tool calls [])"
    ),
)
def test_check2_run_stream_does_not_finalise_on_superseded_text_when_call_ends_in_tool_call() -> (
    None
):
    first = _text_events(1, "superseded")
    second = _tool_events(2, "toolu_1", "lookup", '{"city":"Paris"}')
    end = _call_end(
        [{"type": "tool_use", "id": "toolu_1", "name": "lookup", "input": {"city": "Paris"}}],
        "tool_use",
    )
    post, attach = _reset_bodies(first, second, end)
    final = _body(
        [
            (_call_start(), "0.0"),
            *_text_events(1, "final"),
            (
                _call_end(
                    [{"type": "text", "text": "final"}],
                    "end_turn",
                    attempts=[
                        {
                            "number": 1,
                            "purpose": "initial",
                            "rung": 0,
                            "deployment": "d1",
                            "state": "succeeded",
                            "charge": 0,
                        }
                    ],
                ),
                None,
            ),
        ]
    )
    server = _Server([post, final], attach)
    calls: list[str] = []

    async def scenario() -> tuple[str, list[str]]:
        client = make_async_client(server.handler)
        model = GearboxModel(client, "claude")
        agent = make_agent(model)

        @agent.tool_plain
        def lookup(city: str) -> str:
            """Look up a city."""
            calls.append(city)
            return f"sunny in {city}"

        try:
            async with agent.run_stream("hi") as result:
                output = await result.get_output()
        finally:
            await client.close()
        return output, calls

    output, tool_calls = run(scenario())
    assert output == "final", (
        "run_stream must not finalise on the superseded text answer when the Call ends "
        f"in a tool call; observed output {output!r}, tool calls {tool_calls!r}"
    )
    assert tool_calls == ["Paris"]


@pytest.mark.xfail(
    strict=True,
    reason=(
        "pydantic-ai 2.79 stream_text(delta=True) emits both attempts' deltas; "
        "observed ['supersededreplacement']"
    ),
)
def test_check3_stream_text_delta_across_reset_matches_documented_replacement() -> None:
    post, attach = _text_answer("replacement")
    server = _Server([post], attach)

    async def scenario() -> list[str]:
        client = make_async_client(server.handler)
        model = GearboxModel(client, "claude")
        agent = make_agent(model)
        try:
            async with agent.run_stream("hi") as result:
                return [chunk async for chunk in result.stream_text(delta=True)]
        finally:
            await client.close()

    chunks = run(scenario())
    assert "".join(chunks) == "replacement", (
        "stream_text(delta=True) across a reset must yield the replacement, not the "
        f"superseded answer; observed chunks {chunks!r}"
    )


@pytest.mark.xfail(
    strict=True,
    reason=(
        "pydantic-ai 2.79 VercelAIEventStream does not drop superseded origins; "
        "observed text deltas ['superseded', 'replacement']"
    ),
)
def test_check4_vercel_ai_adapter_drops_superseded_events() -> None:
    post, attach = _text_answer("replacement")
    server = _Server([post], attach)

    async def scenario() -> list[str]:
        client = make_async_client(server.handler)
        model = GearboxModel(client, "claude")
        agent = make_agent(model)
        body = json.dumps(
            {
                "trigger": "submit-message",
                "id": "chat-1",
                "messages": [
                    {
                        "id": "m1",
                        "role": "user",
                        "parts": [{"type": "text", "text": "hi"}],
                    }
                ],
            }
        ).encode()
        adapter = VercelAIAdapter(agent=agent, run_input=VercelAIAdapter.build_run_input(body))
        try:
            return [
                chunk.delta
                async for chunk in adapter.run_stream()
                if getattr(chunk, "type", None) == "text-delta"
            ]
        finally:
            await client.close()

    deltas = run(scenario())
    assert "superseded" not in "".join(deltas), (
        f"the Vercel AI adapter must drop superseded events; observed text deltas {deltas!r}"
    )
    assert "".join(deltas) == "replacement"


@pytest.mark.xfail(
    strict=True,
    reason=(
        "pydantic-ai 2.79 AGUIEventStream does not drop superseded origins; "
        "observed text deltas ['superseded', 'replacement']"
    ),
)
def test_check5_ag_ui_adapter_drops_superseded_events() -> None:
    post, attach = _text_answer("replacement")
    server = _Server([post], attach)

    async def scenario() -> list[str]:
        client = make_async_client(server.handler)
        model = GearboxModel(client, "claude")
        agent = make_agent(model)
        run_input = RunAgentInput(
            thread_id="t1",
            run_id="r1",
            state={},
            messages=[UserMessage(id="m1", role="user", content="hi")],
            tools=[],
            context=[],
            forwarded_props={},
        )
        adapter = AGUIAdapter(agent=agent, run_input=run_input)
        try:
            return [
                event.delta
                async for event in adapter.run_stream()
                if getattr(event, "type", None) == "TEXT_MESSAGE_CONTENT"
            ]
        finally:
            await client.close()

    deltas = run(scenario())
    assert "superseded" not in "".join(deltas), (
        f"the AG-UI adapter must drop superseded events; observed text deltas {deltas!r}"
    )
    assert "".join(deltas) == "replacement"


def test_check6_discarded_tool_call_followed_by_shorter_text_never_runs_the_tool() -> None:
    first = _tool_events(1, "toolu_1", "lookup", '{"city":"Paris"}')
    second = _text_events(2, "ok")
    end = _call_end([{"type": "text", "text": "ok"}], "end_turn")
    post, attach = _reset_bodies(first, second, end)
    server = _Server([post], attach)
    calls: list[str] = []

    async def scenario() -> tuple[str, list[str]]:
        client = make_async_client(server.handler)
        model = GearboxModel(client, "claude")
        agent = make_agent(model)

        @agent.tool_plain
        def lookup(city: str) -> str:
            """Look up a city."""
            calls.append(city)
            return f"sunny in {city}"

        try:
            async with agent.run_stream_events("hi") as events:
                async for _event in events:
                    pass
            result = events.result
        finally:
            await client.close()
        assert result is not None
        return result.output, calls

    output, tool_calls = run(scenario())
    assert output == "ok", (
        "a discarded tool call followed by a shorter text answer must end on the text "
        f"answer; observed output {output!r}"
    )
    assert tool_calls == [], (
        f"the discarded tool call must never run; observed tool calls {tool_calls!r}"
    )
