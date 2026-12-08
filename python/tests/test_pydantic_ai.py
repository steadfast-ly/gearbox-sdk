from __future__ import annotations

import asyncio
import json
from typing import Any

import httpx
import pytest
from pydantic import BaseModel
from pydantic_ai import NativeOutput, PromptedOutput
from pydantic_ai.models import ModelRequestParameters
from pydantic_ai.settings import ModelSettings, ToolOrOutput
from pydantic_ai.tools import ToolDefinition

from gearbox import Call, NamedToolChoice, NotFoundError, PolicyDeniedError, WaitTimeoutError
from gearbox.pydantic_ai import GearboxModel, _output_schema, _tool_choice, make_agent

from .conftest import (
    CALL_ID,
    call_payload,
    make_client,
    minimal_request,
    problem_payload,
    problem_response,
    run,
)


class Fruit(BaseModel):
    name: str
    color: str


USAGE = {
    "input": 10,
    "uncached": 5,
    "cache_read": 5,
    "cache_write_5m": 0,
    "cache_write_1h": 0,
    "output": 2,
    "reasoning": 0,
}


def body_of(request: httpx.Request) -> dict[str, Any]:
    return json.loads(request.content)


def test_text_answer() -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model, system_prompt="be brief")
    result = agent.run_sync("hi")

    assert result.output == "hello"
    assert seen[0]["model"] == {"alias": "claude"}
    assert seen[0]["system"] == [{"type": "text", "text": "be brief"}]
    assert seen[0]["messages"] == [{"role": "user", "content": [{"type": "text", "text": "hi"}]}]
    assert "output_schema" not in seen[0]
    assert result.usage.input_tokens == 10
    assert result.usage.cache_read_tokens == 5
    assert result.usage.output_tokens == 2


def test_structured_output_always_sends_the_schema() -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[],
                output={"name": "apple", "color": "red"},
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model, output_type=Fruit)
    result = agent.run_sync("a fruit")

    assert result.output == Fruit(name="apple", color="red")
    request = seen[0]
    assert request["output_schema"]["properties"].keys() == {"name", "color"}
    assert all(tool["name"] != "final_result" for tool in request.get("tools", []))


def test_tool_call_round_trip() -> None:
    requests: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(body_of(request))
        if len(requests) == 1:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[
                        {
                            "type": "tool_use",
                            "id": "toolu_1",
                            "name": "lookup",
                            "input": {"city": "Paris"},
                        }
                    ],
                    stop_reason="tool_use",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "It is sunny."}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)

    @agent.tool_plain
    def lookup(city: str) -> str:
        """Look up the weather."""
        return f"sunny in {city}"

    result = agent.run_sync("weather?")

    assert result.output == "It is sunny."
    assert [tool["name"] for tool in requests[0]["tools"]] == ["lookup"]
    second_messages = requests[1]["messages"]
    tool_result = next(
        block
        for message in second_messages
        for block in message["content"]
        if block["type"] == "tool_result"
    )
    assert tool_result["tool_use_id"] == "toolu_1"
    assert tool_result["content"] == "sunny in Paris"


def test_failed_call_raises_the_mapped_error() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json=call_payload("failed", error=problem_payload("policy_denied", 403), usage=USAGE),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)
    with pytest.raises(PolicyDeniedError):
        agent.run_sync("hi")


def test_make_agent_disables_output_retries() -> None:
    model = GearboxModel(make_client(lambda request: httpx.Response(200)), "claude")
    agent = make_agent(model, output_type=Fruit)
    assert agent._max_output_retries == 0

    with_tool_retries = make_agent(model, retries={"tools": 2})
    assert with_tool_retries._max_output_retries == 0

    with_int_retries = make_agent(model, retries=3)
    assert with_int_retries._max_output_retries == 0


def test_request_stream_raises_a_clear_error() -> None:
    model = GearboxModel(make_client(lambda request: httpx.Response(200)), "claude")

    async def scenario() -> None:
        with pytest.raises(NotImplementedError, match="does not support streaming"):
            async with model.request_stream([], None, ModelRequestParameters()):
                pass

    run(scenario())


def test_async_client_backs_the_adapter() -> None:
    from gearbox import AsyncClient

    from .conftest import make_async_client

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "async hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    async_client = make_async_client(handler)
    assert isinstance(async_client, AsyncClient)
    model = GearboxModel(async_client, "claude")
    agent = make_agent(model)
    assert agent.run_sync("hi").output == "async hello"


@pytest.mark.parametrize("output", [NativeOutput(Fruit), PromptedOutput(Fruit)])
def test_native_and_prompted_output(output: object) -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[],
                output={"name": "apple", "color": "red"},
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model, output_type=output)
    result = agent.run_sync("a fruit")

    assert result.output == Fruit(name="apple", color="red")
    assert "output_schema" in seen[0]


def test_multiple_output_types_raise() -> None:
    parameters = ModelRequestParameters(
        output_mode="tool",
        output_tools=[ToolDefinition(name="a"), ToolDefinition(name="b")],
    )
    with pytest.raises(NotImplementedError):
        _output_schema(parameters)


def test_thinking_true_is_refused() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise AssertionError("the request reached the server")

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)
    with pytest.raises(NotImplementedError, match="budget_tokens"):
        agent.run_sync("hi", model_settings=ModelSettings(thinking=True))


def test_tool_or_output_is_not_forced() -> None:
    with pytest.raises(NotImplementedError, match="ToolOrOutput"):
        _tool_choice(ModelSettings(tool_choice=ToolOrOutput(function_tools=["lookup"])))
    assert _tool_choice(ModelSettings(tool_choice=ToolOrOutput(function_tools=[]))) is None


def test_plain_tool_choice_list_is_forced_or_refused() -> None:
    forced = _tool_choice(ModelSettings(tool_choice=["lookup"]))
    assert isinstance(forced, NamedToolChoice)
    assert forced.name == "lookup"
    with pytest.raises(NotImplementedError):
        _tool_choice(ModelSettings(tool_choice=["a", "b"]))


def test_function_tools_and_structured_output_share_a_call() -> None:
    requests: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(body_of(request))
        if len(requests) == 1:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[
                        {
                            "type": "tool_use",
                            "id": "toolu_1",
                            "name": "lookup",
                            "input": {"city": "Paris"},
                        }
                    ],
                    stop_reason="tool_use",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[],
                output={"name": "apple", "color": "red"},
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model, output_type=Fruit)

    @agent.tool_plain
    def lookup(city: str) -> str:
        """Look up the weather."""
        return f"sunny in {city}"

    result = agent.run_sync("weather and a fruit?")

    assert result.output == Fruit(name="apple", color="red")
    assert len(requests) == 2
    assert all("output_schema" in request for request in requests)
    assert all([tool["name"] for tool in request["tools"]] == ["lookup"] for request in requests)
    assert agent._max_output_retries == 0


def test_cancelling_the_agent_cancels_the_call() -> None:
    from gearbox import AsyncClient

    from .conftest import make_async_client

    async def scenario() -> None:
        gets = 0
        deletes = 0
        started = asyncio.Event()

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal gets, deletes
            if request.method == "POST":
                return httpx.Response(202, json=call_payload("running"))
            if request.method == "DELETE":
                deletes += 1
                return httpx.Response(200, json=call_payload("cancelled"))
            gets += 1
            started.set()
            return httpx.Response(200, json=call_payload("running"))

        client = make_async_client(handler)
        assert isinstance(client, AsyncClient)
        model = GearboxModel(client, "claude")
        agent = make_agent(model)
        try:
            task = asyncio.create_task(agent.run("hi"))
            await asyncio.wait_for(started.wait(), timeout=1)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            after = gets
            await asyncio.sleep(0.01)
        finally:
            await client.close()
        assert deletes == 1
        assert gets == after

    run(scenario())


def test_constructor_settings_reach_the_call() -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    from pydantic_ai.messages import ModelRequest, UserPromptPart

    model = GearboxModel(make_client(handler), "claude", settings=ModelSettings(max_tokens=77))
    run(
        model.request(
            [ModelRequest(parts=[UserPromptPart(content="hi")])],
            None,
            ModelRequestParameters(),
        )
    )
    assert seen[0]["max_tokens"] == 77


def test_only_the_latest_instructions_are_sent() -> None:
    from pydantic_ai.messages import ModelRequest, UserPromptPart

    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    messages = [
        ModelRequest(parts=[UserPromptPart(content="old")], instructions="stale"),
        ModelRequest(parts=[UserPromptPart(content="new")], instructions="current"),
    ]
    run(model.request(messages, None, ModelRequestParameters()))

    assert seen[0]["system"] == [{"type": "text", "text": "current"}]


def test_redacted_thinking_round_trips_as_redacted() -> None:
    from pydantic_ai.messages import ModelResponse, ThinkingPart

    from gearbox import ContentBlockType, MessageRole
    from gearbox.pydantic_ai import _messages, _response_parts

    call = Call.model_validate(
        call_payload(
            "succeeded",
            content=[
                {
                    "type": "redacted_thinking",
                    "data": "opaque-data",
                    "id": "redacted-1",
                    "signature": "sig-1",
                }
            ],
            stop_reason="end_turn",
            usage=USAGE,
        )
    )
    parts = _response_parts(call)
    assert isinstance(parts[0], ThinkingPart)
    assert parts[0].content == "opaque-data"
    assert parts[0].provider_details == {"gearbox_redacted_thinking": True}

    messages = _messages([ModelResponse(parts=parts)])
    block = messages[0].content[0]
    assert messages[0].role == MessageRole.ASSISTANT
    assert block.type == ContentBlockType.REDACTED_THINKING
    assert block.data == "opaque-data"
    assert block.id == "redacted-1"
    assert block.signature == "sig-1"


def test_tool_return_of_a_pydantic_model_is_json() -> None:
    requests: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(body_of(request))
        if len(requests) == 1:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[
                        {
                            "type": "tool_use",
                            "id": "toolu_1",
                            "name": "fruit",
                            "input": {},
                        }
                    ],
                    stop_reason="tool_use",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "done"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude")
    agent = make_agent(model)

    @agent.tool_plain
    def fruit() -> Fruit:
        """Return a fruit."""
        return Fruit(name="apple", color="red")

    agent.run_sync("a fruit")
    tool_result = next(
        block
        for message in requests[1]["messages"]
        for block in message["content"]
        if block["type"] == "tool_result"
    )
    assert json.loads(tool_result["content"]) == {"name": "apple", "color": "red"}


def test_thinking_dicts_map_to_the_contract() -> None:
    from gearbox import ThinkingBudget, ThinkingEffort
    from gearbox.pydantic_ai import _thinking

    effort = _thinking(ModelSettings(thinking={"effort": "low"}))
    assert isinstance(effort, ThinkingEffort)
    assert str(effort.effort) == "low"
    budget = _thinking(ModelSettings(thinking={"budget_tokens": 1024}))
    assert isinstance(budget, ThinkingBudget)
    assert budget.budget_tokens == 1024
    with pytest.raises(NotImplementedError):
        _thinking(ModelSettings(thinking={"effort": "unknown"}))
    with pytest.raises(NotImplementedError):
        _thinking(ModelSettings(thinking={"something": 1}))
    with pytest.raises(NotImplementedError):
        _thinking(ModelSettings(thinking={"effort": "low", "extra": 1}))


def test_thinking_settings_reach_the_call() -> None:
    seen: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(body_of(request))
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(
        make_client(handler),
        "claude",
        settings=ModelSettings(thinking={"effort": "high"}),
    )
    make_agent(model).run_sync("hi")
    assert seen[0]["thinking"] == {"effort": "high"}


def test_adapter_deadline_defaults_to_the_call_deadline(monkeypatch: pytest.MonkeyPatch) -> None:
    import gearbox.pydantic_ai as adapter

    model = GearboxModel(make_client(lambda request: httpx.Response(200)), "claude")
    assert (
        model._deadline_for(minimal_request().model_copy(update={"deadline_seconds": 120})) == 150
    )
    assert model._deadline_for(minimal_request()) == 3630
    monkeypatch.setattr(adapter, "_CONTRACT_DEFAULT_MAX_DEADLINE", None)
    assert model._deadline_for(minimal_request()) == 600


def test_a_terminal_post_after_the_adapter_deadline_is_kept() -> None:
    import time

    def handler(request: httpx.Request) -> httpx.Response:
        time.sleep(0.1)
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "late but done"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    model = GearboxModel(make_client(handler), "claude", deadline=0.05)
    assert make_agent(model).run_sync("hi").output == "late but done"


def test_the_adapter_deadline_cancels_a_running_call() -> None:
    import time

    deletes = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal deletes
        if request.method == "POST":
            time.sleep(0.1)
            return httpx.Response(202, json=call_payload("running"))
        if request.method == "DELETE":
            deletes += 1
            return httpx.Response(200, json=call_payload("cancelled"))
        return httpx.Response(200, json=call_payload("running"))

    model = GearboxModel(make_client(handler), "claude", deadline=0.05)
    with pytest.raises(WaitTimeoutError) as raised:
        make_agent(model).run_sync("hi")
    assert deletes == 1
    assert raised.value.call_id == CALL_ID
    assert raised.value.idempotency_key


def test_post_creation_errors_carry_both_ids() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST":
            return httpx.Response(202, json=call_payload("running"))
        return problem_response("not_found", 404)

    model = GearboxModel(make_client(handler), "claude")
    with pytest.raises(NotFoundError) as raised:
        make_agent(model).run_sync("hi")
    assert raised.value.call_id == CALL_ID
    assert raised.value.idempotency_key


def test_cancelling_during_sync_create_cancels_the_call() -> None:
    import threading

    started = threading.Event()
    release = threading.Event()
    deletes = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal deletes
        if request.method == "POST":
            started.set()
            release.wait(timeout=5)
            return httpx.Response(202, json=call_payload("running"))
        if request.method == "DELETE":
            deletes += 1
            return httpx.Response(200, json=call_payload("cancelled"))
        return httpx.Response(200, json=call_payload("running"))

    model = GearboxModel(make_client(handler), "claude")

    async def scenario() -> None:
        task = asyncio.create_task(make_agent(model).run("hi"))
        await asyncio.wait_for(asyncio.to_thread(started.wait), timeout=1)
        task.cancel()
        release.set()
        with pytest.raises(asyncio.CancelledError):
            await task
        assert deletes == 1

    run(scenario())


def test_cancelling_during_async_create_cancels_the_call() -> None:
    from gearbox import AsyncClient

    from .conftest import make_async_client

    async def scenario() -> None:
        started = asyncio.Event()
        release = asyncio.Event()
        keys: list[str] = []
        deletes = 0

        async def handler(request: httpx.Request) -> httpx.Response:
            nonlocal deletes
            if request.method == "POST":
                keys.append(request.headers["Idempotency-Key"])
                if len(keys) == 1:
                    started.set()
                    await release.wait()
                return httpx.Response(202, json=call_payload("running"))
            if request.method == "DELETE":
                deletes += 1
                return httpx.Response(200, json=call_payload("cancelled"))
            return httpx.Response(200, json=call_payload("running"))

        client = make_async_client(handler)
        assert isinstance(client, AsyncClient)
        model = GearboxModel(client, "claude")
        try:
            task = asyncio.create_task(make_agent(model).run("hi"))
            await asyncio.wait_for(started.wait(), timeout=1)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            release.set()
            assert deletes == 1
            assert len(keys) == 2 and keys[0] == keys[1]
        finally:
            await client.close()

    run(scenario())


def test_pinned_model_api_has_the_instruction_helper() -> None:
    from pydantic_ai.models import Model

    assert callable(getattr(Model, "_get_instruction_parts", None)), (
        "pydantic-ai must provide Model._get_instruction_parts; "
        "the adapter depends on this private helper, so bump the exact pin deliberately"
    )


def test_cancelled_create_attaches_the_key_and_call_id() -> None:
    import threading

    from pydantic_ai.messages import ModelRequest, UserPromptPart

    started = threading.Event()
    release = threading.Event()
    deletes = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal deletes
        if request.method == "POST":
            started.set()
            release.wait(timeout=5)
            return httpx.Response(202, json=call_payload("running"))
        if request.method == "DELETE":
            deletes += 1
            return httpx.Response(200, json=call_payload("cancelled"))
        return httpx.Response(200, json=call_payload("running"))

    model = GearboxModel(make_client(handler), "claude")

    async def scenario() -> None:
        task = asyncio.create_task(
            model.request(
                [ModelRequest(parts=[UserPromptPart(content="hi")])],
                None,
                ModelRequestParameters(),
            )
        )
        await asyncio.wait_for(asyncio.to_thread(started.wait), timeout=1)
        task.cancel()
        release.set()
        with pytest.raises(asyncio.CancelledError) as raised:
            await task
        assert deletes == 1
        assert raised.value.call_id == CALL_ID
        assert raised.value.idempotency_key

    run(scenario())


@pytest.mark.parametrize("part_id", ["redacted_thinking", "redacted_content"])
def test_foreign_redacted_thinking_is_replayed_as_redacted(part_id: str) -> None:
    from pydantic_ai.messages import ModelResponse, ThinkingPart

    from gearbox import ContentBlockType
    from gearbox.pydantic_ai import _messages

    response = ModelResponse(
        parts=[
            ThinkingPart(
                id=part_id,
                content="",
                signature="anthropic-encrypted-data",
                provider_name="anthropic",
            )
        ]
    )
    block = _messages([response])[0].content[0]
    assert block.type == ContentBlockType.REDACTED_THINKING
    assert block.data == "anthropic-encrypted-data"


def test_a_foreign_signature_is_dropped_from_plain_thinking() -> None:
    from pydantic_ai.messages import ModelResponse, ThinkingPart

    from gearbox import ContentBlockType
    from gearbox.pydantic_ai import _messages

    response = ModelResponse(
        parts=[
            ThinkingPart(
                content="reasoning text",
                signature="foreign-signature",
                provider_name="anthropic",
            )
        ]
    )
    block = _messages([response])[0].content[0]
    assert block.type == ContentBlockType.THINKING
    assert block.thinking == "reasoning text"
    assert block.signature is None


def test_the_adapter_deadline_bounds_create_retries() -> None:
    import time

    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            return problem_response("internal", 500)
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )

    client = make_client(handler, retries=2, backoff=0.2, max_backoff=0.2)
    client._sleep = time.sleep
    model = GearboxModel(client, "claude", deadline=0.05)
    with pytest.raises(WaitTimeoutError) as raised:
        make_agent(model).run_sync("hi")
    assert calls == 1
    assert raised.value.idempotency_key


def test_pydantic_ai_extra_is_pinned_exactly() -> None:
    import tomllib
    from pathlib import Path

    pyproject = Path(__file__).resolve().parents[1] / "pyproject.toml"
    data = tomllib.loads(pyproject.read_text(encoding="utf-8"))
    assert data["project"]["optional-dependencies"]["pydantic-ai"] == ["pydantic-ai==2.79.0"], (
        "the adapter uses private pydantic-ai APIs; keep the extra pinned exactly"
    )
