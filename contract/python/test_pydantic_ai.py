"""The pydantic-ai adapter, end to end against a real Gearbox and the stub."""

from __future__ import annotations

import asyncio
import hashlib
import os
import time
from contextlib import suppress
from dataclasses import dataclass
from typing import Any

import pytest
from gearbox import AsyncClient, CallRequest, CallRequestDelivery, CallState, SelectorRef
from gearbox.pydantic_ai import GearboxModel, make_agent
from pydantic_ai import NativeOutput
from pydantic_ai.messages import BinaryContent

from support import (
    MODEL_ALIAS,
    PDF_BYTES,
    PNG_BYTES,
    STREAM_FORMATS,
    STREAM_KEY_ENV,
    assert_attempt,
    assert_stub_route,
    async_transport,
    make_async_client,
    marker,
    release_holds,
    stub_calls_for,
    url,
)


def run(awaitable: Any) -> Any:
    return asyncio.run(awaitable)


@dataclass
class Answer:
    summary: str
    score: int


def test_text() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("pai-text")
            agent = make_agent(GearboxModel(client, MODEL_ALIAS))
            result = await agent.run(f"{mark} say hi")
            assert result.output == "stub answer"
            assert len(stub_calls_for(mark)) == 1, "one prompt is one model request"
        finally:
            await client.close()

    run(scenario())


def test_media_in_user_prompt() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("pai-media")
            agent = make_agent(GearboxModel(client, MODEL_ALIAS))
            result = await agent.run(
                [
                    f"{mark} describe",
                    BinaryContent(data=PNG_BYTES, media_type="image/png"),
                    BinaryContent(data=PDF_BYTES, media_type="application/pdf"),
                ]
            )
            assert result.output == "stub answer"
            records = stub_calls_for(mark)
            assert len(records) == 1, "one prompt is one model request"
            media = records[0]["media"]
            assert [descriptor["kind"] for descriptor in media] == ["image", "document"]
            assert media[0] == {
                "kind": "image",
                "media_type": "image/png",
                "size": len(PNG_BYTES),
                "sha256": hashlib.sha256(PNG_BYTES).hexdigest(),
            }
            assert media[1] == {
                "kind": "document",
                "media_type": "application/pdf",
                "size": len(PDF_BYTES),
                "sha256": hashlib.sha256(PDF_BYTES).hexdigest(),
            }
        finally:
            await client.close()

    run(scenario())


def test_structured_output_in_one_model_request() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("pai-schema")
            agent = make_agent(GearboxModel(client, MODEL_ALIAS), output_type=Answer)
            result = await agent.run(f"{mark} structured")
            assert result.output == Answer(summary="stub", score=1)

            records = stub_calls_for(mark)
            assert len(records) == 1, "Gearbox validates the schema, so one request suffices"
            assert records[0]["response_format_type"] == "json_schema"
        finally:
            await client.close()

    run(scenario())


def test_tool_round_trip() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("pai-tool")
            seen: list[str] = []

            def get_weather(city: str) -> str:
                """Return the weather for a city."""
                seen.append(city)
                return f"sunny-in-{city}"

            agent = make_agent(GearboxModel(client, MODEL_ALIAS), tools=[get_weather])
            result = await agent.run(f"TOOL {mark} weather in Paris")

            assert seen == ["stub"], "the stub's tool arguments reach the tool"
            assert result.output == "stub answer"

            records = stub_calls_for(mark)
            assert len(records) == 2, "a tool round trip is two model requests"
            assert records[0]["tool_names"] == ["get_weather"]
            assert records[1]["final_role"] == "tool"
            assert records[1]["tool_call_id"] == records[0]["issued_tool_call_ids"][0]
            assert records[1]["tool_result"] == "sunny-in-stub"
        finally:
            await client.close()

    run(scenario())


def test_tools_and_structured_output() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("pai-tools-schema")
            seen: list[str] = []

            def get_weather(city: str) -> str:
                """Return the weather for a city."""
                seen.append(city)
                return f"sunny-in-{city}"

            agent = make_agent(
                GearboxModel(client, MODEL_ALIAS),
                output_type=Answer,
                tools=[get_weather],
            )
            result = await agent.run(f"TOOL {mark} then answer")

            assert seen == ["stub"]
            assert result.output == Answer(summary="stub", score=1)

            records = stub_calls_for(mark)
            assert len(records) == 2
            assert records[0]["tool_names"] == ["get_weather"]
            assert records[1]["final_role"] == "tool"
            assert records[1]["tool_call_id"] == records[0]["issued_tool_call_ids"][0]
            assert records[1]["tool_result"] == "sunny-in-stub"
            assert records[1]["response_format_type"] == "json_schema"
        finally:
            await client.close()

    run(scenario())


def test_native_output() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("pai-native")
            agent = make_agent(GearboxModel(client, MODEL_ALIAS), output_type=NativeOutput(Answer))
            result = await agent.run(f"{mark} native")

            assert result.output == Answer(summary="stub", score=1)
            records = stub_calls_for(mark)
            assert len(records) == 1
            assert records[0]["response_format_type"] == "json_schema"
        finally:
            await client.close()

    run(scenario())


class _AsyncDeliveryClient(AsyncClient):
    """Force the adapter onto its poll path, so a cancel lands mid-wait."""

    async def create_call(self, request: Any, **kwargs: Any) -> Any:
        if isinstance(request, CallRequest):
            request = request.model_copy(update={"delivery": CallRequestDelivery.ASYNC})
        return await super().create_call(request, **kwargs)


class _CancelSpy(_AsyncDeliveryClient):
    def __init__(self, *args: Any, **kwargs: Any) -> None:
        super().__init__(*args, **kwargs)
        self.accepted: list[str] = []
        self.cancelled: list[str] = []

    async def create_call(self, request: Any, **kwargs: Any) -> Any:
        result = await super().create_call(request, **kwargs)
        self.accepted.append(result.call.id)
        return result

    async def cancel_call(self, call_id: str) -> Any:
        self.cancelled.append(call_id)
        return await super().cancel_call(call_id)


async def _accepted_call(client: _CancelSpy, *, timeout: float = 10.0) -> str:
    deadline = time.monotonic() + timeout
    while not client.accepted:
        if time.monotonic() >= deadline:
            raise TimeoutError("the adapter never accepted a Call to cancel")
        await asyncio.sleep(0.05)
    return client.accepted[0]


def test_stream_run_stream_matches_sync_twin() -> None:
    async def scenario() -> None:
        client = make_async_client(STREAM_KEY_ENV)
        try:
            mark = marker("pai-stream")
            model = SelectorRef(family="stream-stub", version="1", provider="openai")
            agent = make_agent(GearboxModel(client, model))
            async with agent.run_stream(f"{mark} hello") as streamed:
                text = await streamed.get_output()
                usage = streamed.usage
            calls = (await client.list_calls(family="stream-stub", limit=1)).calls
            assert calls, "the streamed Call is missing from list_calls"
            readback = await client.get_call(calls[0].id)
            assert readback.state == CallState.SUCCEEDED
            assert str(readback.delivery) == "stream"
            assert readback.resolved.chain[0].name == STREAM_FORMATS[0].deployment
            assert_attempt(readback, 0, STREAM_FORMATS[0].deployment, 0, "succeeded")
            sync_result = await agent.run(f"{mark} hello")
            assert text == sync_result.output == "stub answer"
            assert usage.requests == 1, "usage must be counted once from call.end"
            assert usage.input_tokens == 10 and usage.output_tokens == 5
            records = stub_calls_for(mark)
            assert len(records) == 2, records
            streamed_records = [record for record in records if record["stream"]]
            synced_records = [record for record in records if not record["stream"]]
            assert len(streamed_records) == 1 and len(synced_records) == 1, records
            assert_stub_route(streamed_records[0], STREAM_FORMATS[0], True)
            assert_stub_route(synced_records[0], STREAM_FORMATS[0], False)
        finally:
            await client.close()

    run(scenario())


def test_cancellation_sends_cancel_call() -> None:
    async def scenario() -> None:
        client = _CancelSpy(url(), os.environ["GEARBOX_KEY_SYNC"], transport=async_transport())
        try:
            mark = marker("pai-cancel")
            agent = make_agent(GearboxModel(client, MODEL_ALIAS))
            task = asyncio.create_task(agent.run(f"HOLD {mark}"))
            try:
                call_id = await _accepted_call(client)
                task.cancel()
                with pytest.raises(asyncio.CancelledError):
                    await task
            finally:
                if not task.done():
                    task.cancel()
                    with suppress(asyncio.CancelledError):
                        await task
                release_holds(mark)

            release_holds(mark)
            assert call_id in client.cancelled, "cancelling the agent must send cancel_call"
            call = await client.wait_call(call_id, deadline=15.0)
            assert call.state == CallState.CANCELLED
        finally:
            await client.close()

    run(scenario())
