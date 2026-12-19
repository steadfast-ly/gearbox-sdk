"""A pydantic-ai ``Model`` backed by Gearbox.

Gearbox validates and repairs structured output itself, so the adapter always
sends pydantic-ai's requested ``output_schema`` and returns Gearbox's validated
``output``. Tool output returns a tool call; ``NativeOutput`` and
``PromptedOutput`` return the JSON in a text part, which is what those modes
parse. pydantic-ai's own output retries are disabled by :func:`make_agent`
(``retries={"output": 0}``); a second validation pass would ask the model twice
for one Call. Multiple output types are not expressible as one Gearbox
``output_schema`` and raise ``NotImplementedError``.

D-prime prototype: :meth:`GearboxModel.request_stream` streams a Call live, and the
capability :func:`make_agent` installs abandons the live stream on the first
``reset``, re-attaches by cursor, buffers to ``call.end`` and replays it as the
next attempt.
"""

from __future__ import annotations

import asyncio
import json
import time
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable, Iterator, Mapping, Sequence
from contextlib import asynccontextmanager, suppress
from dataclasses import dataclass, field, replace
from datetime import UTC, datetime
from typing import Any, ClassVar

try:
    from pydantic_ai import Agent
    from pydantic_ai._file_input import (
        KNOWN_DOCUMENT_MEDIA_TYPES,
        KNOWN_IMAGE_MEDIA_TYPES,
        FileInputKind,
    )
    from pydantic_ai.capabilities import AbstractCapability
    from pydantic_ai.messages import (
        AudioUrl,
        BinaryContent,
        DocumentUrl,
        FinishReason,
        ImageUrl,
        InstructionPart,
        ModelMessage,
        ModelRequest,
        ModelResponse,
        ModelResponsePart,
        ModelResponseStreamEvent,
        RetryPromptPart,
        SystemPromptPart,
        TextContent,
        TextPart,
        ThinkingPart,
        ToolCallPart,
        ToolReturnPart,
        UploadedFile,
        UserPromptPart,
        VideoUrl,
    )
    from pydantic_ai.models import (
        Model,
        ModelRequestContext,
        ModelRequestParameters,
        StreamedResponse,
    )
    from pydantic_ai.output import DEFAULT_OUTPUT_TOOL_NAME
    from pydantic_ai.profiles import DEFAULT_PROFILE, ModelProfileSpec
    from pydantic_ai.settings import ModelSettings, ToolOrOutput
    from pydantic_ai.tools import RunContext
    from pydantic_ai.usage import RequestUsage
except ImportError as exc:  # pragma: no cover - the extra is the supported install
    raise ImportError(
        "gearbox.pydantic_ai needs the pydantic-ai extra: "
        "pip install 'steadfast-gearbox[pydantic-ai]'"
    ) from exc

from gearbox._gen.models import (
    AliasRef,
    Call,
    CallRequest,
    ContentBlock,
    ContentBlockType,
    DeploymentRef,
    MediaSource,
    MediaSourceType,
    Message,
    MessageRole,
    ModelRef,
    NamedToolChoice,
    SelectorRef,
    StreamBlockDeltaEvent,
    StreamBlockStartEvent,
    StreamCallDetachedEvent,
    StreamCallEndEvent,
    StreamCallStartEvent,
    StreamResetEvent,
    ThinkingBudget,
    ThinkingEffort,
    ThinkingEffortLevel,
    Tool,
    ToolChoiceMode,
)
from gearbox.client import AsyncClient, Client, CreateResult, new_idempotency_key
from gearbox.errors import GearboxError, ResponseError, WaitTimeoutError
from gearbox.stream import AsyncCallStream, CallStream

_THINKING_LEVELS = {
    "minimal": "low",
    "low": "low",
    "medium": "medium",
    "high": "high",
    "xhigh": "high",
    "max": "high",
}
GEARBOX_PROFILE: ModelProfileSpec = {
    **DEFAULT_PROFILE,
    "supports_json_schema_output": True,
    "supports_thinking": True,
}
_DEFAULT_DEADLINE = 600.0
_ADAPTER_DEADLINE_MARGIN = 30.0
_CONTRACT_DEFAULT_MAX_DEADLINE: float | None = 3600.0
_CREATE_CLEANUP_TIMEOUT = 30.0
_FINISH_REASONS: dict[str, FinishReason] = {
    "tool_use": "tool_call",
    "max_tokens": "length",
    "context_window_exceeded": "length",
    "content_filter": "content_filter",
}
_IMAGE_MEDIA_TYPES = KNOWN_IMAGE_MEDIA_TYPES
_DOCUMENT_MEDIA_TYPES = KNOWN_DOCUMENT_MEDIA_TYPES
_STREAM_DONE = object()


def _next_sync(iterator: Iterator[Any]) -> Any:
    return next(iterator, _STREAM_DONE)


async def _aclose_async(iterator: AsyncIterator[Any]) -> None:
    aclose = getattr(iterator, "aclose", None)
    if aclose is not None:
        await aclose()


@dataclass
class _StreamSession:
    model: GearboxModel
    request_context: ModelRequestContext
    reset_event: asyncio.Event = field(default_factory=asyncio.Event)
    abandoned: asyncio.Event = field(default_factory=asyncio.Event)
    call_id: str | None = None
    cursor: str | None = None
    key: str | None = None
    buffered: list[Any] = field(default_factory=list)

    def note_reset(self, call_id: str | None, cursor: str | None, key: str | None) -> None:
        self.call_id = call_id
        self.cursor = cursor
        self.key = key
        self.reset_event.set()

    async def buffer_to_end(self) -> Call:
        if self.call_id is None:
            raise ResponseError("the stream reset before call.start")
        cursor = self.cursor
        for _ in range(3):
            attach = self.model._client.attach_stream(self.call_id, after=cursor)
            if isinstance(attach, AsyncCallStream):
                async with attach as stream:
                    call = await self._consume_async(stream)
                    if call is not None:
                        return call
                    cursor = stream.cursor
            else:
                attach.__enter__()
                try:
                    call = await self._consume_sync(attach)
                    if call is not None:
                        return call
                    cursor = attach.cursor
                finally:
                    attach.__exit__(None, None, None)
        raise ResponseError("the re-attached stream detached before call.end")

    async def _consume_async(self, stream: AsyncCallStream) -> Call | None:
        iterator = stream.__aiter__()
        try:
            while True:
                try:
                    event = await anext(iterator)
                except StopAsyncIteration:
                    raise ResponseError("the re-attached stream ended before call.end") from None
                if isinstance(event, StreamCallEndEvent):
                    return _check_call_with_ids(event, self.key or "")
                if isinstance(event, StreamCallDetachedEvent):
                    return None
                self.buffered.append(event)
        finally:
            await _aclose_async(iterator)

    async def _consume_sync(self, stream: CallStream) -> Call | None:
        iterator = iter(stream)
        try:
            while True:
                event = await asyncio.to_thread(_next_sync, iterator)
                if event is _STREAM_DONE:
                    raise ResponseError("the re-attached stream ended before call.end")
                if isinstance(event, StreamCallEndEvent):
                    return _check_call_with_ids(event, self.key or "")
                if isinstance(event, StreamCallDetachedEvent):
                    return None
                self.buffered.append(event)
        finally:
            close = getattr(iterator, "close", None)
            if close is not None:
                close()


@dataclass
class _GearboxStreamedResponse(StreamedResponse):
    _model: GearboxModel
    _stream: AsyncCallStream | CallStream
    _session: _StreamSession | None
    _timestamp: datetime = field(default_factory=lambda: datetime.now(UTC))
    _call_id: str | None = field(default=None, init=False)
    _saw_part: bool = field(default=False, init=False)
    _reset_seen: bool = field(default=False, init=False)

    async def _get_event_iterator(self) -> AsyncIterator[ModelResponseStreamEvent]:
        if isinstance(self._stream, AsyncCallStream):
            iterator = self._stream.__aiter__()
            try:
                while True:
                    try:
                        event = await anext(iterator)
                    except StopAsyncIteration:
                        break
                    if isinstance(event, StreamResetEvent) and self._on_reset():
                        await _aclose_async(iterator)
                        await self._wait_abandoned()
                        return
                    if isinstance(event, StreamCallEndEvent):
                        for mapped in self._finish(event):
                            yield mapped
                        return
                    for mapped in self._map_event(event):
                        yield mapped
            finally:
                await _aclose_async(iterator)
        else:
            sync_iterator = iter(self._stream)
            try:
                while True:
                    event = await asyncio.to_thread(_next_sync, sync_iterator)
                    if event is _STREAM_DONE:
                        break
                    if isinstance(event, StreamResetEvent) and self._on_reset():
                        close = getattr(sync_iterator, "close", None)
                        if close is not None:
                            close()
                        self._stream.close()
                        await self._wait_abandoned()
                        return
                    if isinstance(event, StreamCallEndEvent):
                        for mapped in self._finish(event):
                            yield mapped
                        return
                    for mapped in self._map_event(event):
                        yield mapped
            finally:
                close = getattr(sync_iterator, "close", None)
                if close is not None:
                    close()

    def _on_reset(self) -> bool:
        if self._reset_seen:
            return False
        self._reset_seen = True
        session = self._session
        if session is None:
            return False
        session.note_reset(self._stream.call_id, self._stream.cursor, self._stream.idempotency_key)
        return True

    async def _wait_abandoned(self) -> None:
        session = self._session
        if session is not None:
            await session.abandoned.wait()

    def _finish(self, event: StreamCallEndEvent) -> Iterator[ModelResponseStreamEvent]:
        call = _check_call_with_ids(event, self._stream.idempotency_key or "")
        self.provider_details = _provider_details(call)
        self.finish_reason = _FINISH_REASONS.get(str(call.stop_reason), "stop")
        self._add_usage(_usage(call), reported=True, cumulative=True)
        if not self._saw_part:
            mapped = self._model._response(call, self.model_request_parameters)
            for part in mapped.parts:
                yield self._parts_manager.handle_part(vendor_part_id=None, part=part)

    def _map_event(self, event: Any) -> Iterator[ModelResponseStreamEvent]:
        if isinstance(event, StreamCallStartEvent):
            self._call_id = event.id
        elif isinstance(event, StreamBlockStartEvent):
            vendor = ("gbx", event.index)
            kind = str(event.block.type)
            if kind == "text":
                self._saw_part = True
                yield self._parts_manager.handle_part(
                    vendor_part_id=vendor, part=TextPart(content="")
                )
            elif kind == "tool_use":
                self._saw_part = True
                yield self._parts_manager.handle_tool_call_part(
                    vendor_part_id=vendor,
                    tool_name=event.block.name or "",
                    args="",
                    tool_call_id=event.block.id,
                )
        elif isinstance(event, StreamBlockDeltaEvent):
            vendor = ("gbx", event.index)
            kind = str(event.delta.type)
            if kind == "text":
                yield from self._parts_manager.handle_text_delta(
                    vendor_part_id=vendor, content=event.delta.text or ""
                )
            elif kind == "input_json":
                yield from self._parts_manager.handle_tool_call_delta_events(
                    vendor_part_id=vendor, args=event.delta.partial_json or ""
                )

    async def close_stream(self) -> None:
        stream = self._stream
        if isinstance(stream, AsyncCallStream):
            await stream.aclose()
        else:
            stream.close()

    @property
    def model_name(self) -> str:
        return self._model.model_name

    @property
    def provider_name(self) -> str:
        return "gearbox"

    @property
    def provider_url(self) -> None:
        return None

    @property
    def timestamp(self) -> datetime:
        return self._timestamp


class _GearboxStreamingCapability(AbstractCapability[Any]):
    async def wrap_model_request(
        self,
        ctx: RunContext[Any],
        *,
        request_context: ModelRequestContext,
        handler: Callable[[ModelRequestContext], Awaitable[ModelResponse]],
    ) -> ModelResponse:
        model = request_context.model
        if not request_context.streaming or not isinstance(model, GearboxModel):
            return await handler(request_context)
        session = _StreamSession(model=model, request_context=request_context)
        key = (ctx.run_id, ctx.run_step)
        model._stream_sessions[key] = session

        async def run_handler() -> ModelResponse:
            return await handler(request_context)

        handler_task: asyncio.Task[ModelResponse] = asyncio.create_task(run_handler())
        reset_task = asyncio.create_task(session.reset_event.wait())
        try:
            done, _ = await asyncio.wait(
                {handler_task, reset_task}, return_when=asyncio.FIRST_COMPLETED
            )
            if handler_task in done or not session.reset_event.is_set():
                return await handler_task
            handler_task.cancel()
            with suppress(asyncio.CancelledError):
                await handler_task
            call = await session.buffer_to_end()
            response = model._response(call, request_context.model_request_parameters)
            return replace(response, provider_details=_provider_details(call))
        finally:
            reset_task.cancel()
            with suppress(asyncio.CancelledError):
                await reset_task
            model._stream_sessions.pop(key, None)


def _provider_details(call: Call) -> dict[str, Any]:
    return {
        "gearbox_call_id": call.id,
        "gearbox_attempts": [attempt.number for attempt in call.attempts],
    }


class GearboxModel(Model[Any]):
    """A pydantic-ai model that sends each request as one Gearbox Call."""

    _unsupported_file_inputs: ClassVar[frozenset[FileInputKind]] = frozenset({"audio", "video"})
    _supported_media_types: ClassVar[Mapping[FileInputKind, frozenset[str]]] = {
        "image": _IMAGE_MEDIA_TYPES,
        "document": _DOCUMENT_MEDIA_TYPES,
    }
    _relocates_tool_files: ClassVar[bool] = True

    def __init__(
        self,
        client: Client | AsyncClient,
        model: str | ModelRef,
        *,
        settings: ModelSettings | None = None,
        profile: ModelProfileSpec | None = None,
        deadline: float | None = None,
    ) -> None:
        if deadline is not None and deadline <= 0:
            raise ValueError("gearbox: the adapter deadline must be positive")
        super().__init__(settings=settings, profile=profile or GEARBOX_PROFILE)
        self._client = client
        self._deadline = deadline
        self._model: ModelRef = AliasRef(alias=model) if isinstance(model, str) else model
        self._model_name = _model_name(self._model)
        self._stream_sessions: dict[tuple[str | None, int], _StreamSession] = {}

    @property
    def model_name(self) -> str:
        """The Alias, Selector family or Deployment the Call names."""
        return self._model_name

    @property
    def system(self) -> str:
        """The provider name pydantic-ai records for this model."""
        return "gearbox"

    def prepare_messages(
        self,
        messages: list[ModelMessage],
        model_request_parameters: ModelRequestParameters | None = None,
    ) -> list[ModelMessage]:
        """Refuse prohibited tool-return files before pydantic-ai replaces them with a note."""
        _check_tool_return_files(messages)
        return super().prepare_messages(messages, model_request_parameters)

    async def request(
        self,
        messages: list[ModelMessage],
        model_settings: ModelSettings | None,
        model_request_parameters: ModelRequestParameters,
    ) -> ModelResponse:
        """Send one Call and map its answer to a pydantic-ai response."""
        model_settings, model_request_parameters = self.prepare_request(
            model_settings, model_request_parameters
        )
        call_request = self._build_request(messages, model_settings, model_request_parameters)
        result = await self._run(call_request)
        return self._response(result, model_request_parameters)

    @asynccontextmanager
    async def request_stream(
        self,
        messages: list[ModelMessage],
        model_settings: ModelSettings | None,
        model_request_parameters: ModelRequestParameters,
        run_context: Any = None,
    ) -> AsyncIterator[StreamedResponse]:
        """Open one streamed Call and yield its live response."""
        model_settings, model_request_parameters = self.prepare_request(
            model_settings, model_request_parameters
        )
        call_request = self._build_request(messages, model_settings, model_request_parameters)
        key = new_idempotency_key()
        if isinstance(run_context, RunContext):
            session = self._stream_sessions.get((run_context.run_id, run_context.run_step))
        else:
            session = next(iter(self._stream_sessions.values()), None)
        stream = self._client.stream_call(call_request, idempotency_key=key)
        if isinstance(stream, AsyncCallStream):
            async with stream:
                yield _GearboxStreamedResponse(
                    model_request_parameters=model_request_parameters,
                    _model=self,
                    _stream=stream,
                    _session=session,
                )
            return
        stream.__enter__()
        try:
            yield _GearboxStreamedResponse(
                model_request_parameters=model_request_parameters,
                _model=self,
                _stream=stream,
                _session=session,
            )
        finally:
            stream.__exit__(None, None, None)

    async def _run(self, request: CallRequest) -> Call:
        key = new_idempotency_key()
        deadline_at = time.monotonic() + self._deadline_for(request)
        if isinstance(self._client, AsyncClient):
            create = asyncio.create_task(
                self._client.create_call(request, idempotency_key=key, deadline_at=deadline_at)
            )
        else:
            create = asyncio.create_task(
                asyncio.to_thread(
                    self._client.create_call,
                    request,
                    idempotency_key=key,
                    deadline_at=deadline_at,
                )
            )
        try:
            result = await asyncio.shield(create)
        except asyncio.CancelledError as exc:
            vars(exc)["idempotency_key"] = key
            await self._cancel_create(create, request, key, exc)
            raise
        except GearboxError as exc:
            if (
                exc.status == 503
                and exc.problem_type == "unavailable"
                and exc.call_id
                and exc.location
            ):
                return _check_call_with_ids(
                    await self._poll_or_cancel(exc.call_id, deadline_at, key), key
                )
            raise

        call = result.call
        if call.state.terminal():
            return _check_call_with_ids(call, key)
        if time.monotonic() >= deadline_at:
            await self._cancel_best_effort(call.id)
            raise _deadline_error(call.id, key)
        return _check_call_with_ids(await self._poll_or_cancel(call.id, deadline_at, key), key)

    def _deadline_for(self, request: CallRequest) -> float:
        if self._deadline is not None:
            return self._deadline
        if request.deadline_seconds is not None:
            return float(request.deadline_seconds) + _ADAPTER_DEADLINE_MARGIN
        if _CONTRACT_DEFAULT_MAX_DEADLINE is not None:
            return _CONTRACT_DEFAULT_MAX_DEADLINE + _ADAPTER_DEADLINE_MARGIN
        return _DEFAULT_DEADLINE

    async def _cancel_create(
        self,
        create: asyncio.Task[CreateResult],
        request: CallRequest,
        key: str,
        cancelled: asyncio.CancelledError,
    ) -> None:
        cleanup = asyncio.create_task(self._finish_create(create, request, key, cancelled))
        await self._await_cleanup(cleanup, _CREATE_CLEANUP_TIMEOUT + 5.0)

    async def _finish_create(
        self,
        create: asyncio.Task[CreateResult],
        request: CallRequest,
        key: str,
        cancelled: asyncio.CancelledError,
    ) -> None:
        call_id: str | None = None
        if create.done():
            with suppress(BaseException):
                call_id = create.result().call.id
        if call_id is None and isinstance(self._client, AsyncClient):
            try:
                result = await asyncio.wait_for(
                    self._client.create_call(
                        request,
                        idempotency_key=key,
                        deadline_at=time.monotonic() + _CREATE_CLEANUP_TIMEOUT,
                    ),
                    timeout=_CREATE_CLEANUP_TIMEOUT,
                )
            except BaseException:
                return
            call_id = result.call.id
        elif call_id is None:
            try:
                result = await asyncio.wait_for(
                    asyncio.shield(create), timeout=_CREATE_CLEANUP_TIMEOUT
                )
            except BaseException:
                return
            call_id = result.call.id
        vars(cancelled)["call_id"] = call_id
        await self._cancel_best_effort(call_id)

    async def _poll_or_cancel(self, call_id: str, deadline_at: float, key: str) -> Call:
        try:
            return await self._poll(call_id, deadline_at)
        except asyncio.CancelledError as exc:
            vars(exc)["call_id"] = call_id
            vars(exc)["idempotency_key"] = key
            await self._cancel_best_effort(call_id)
            raise
        except WaitTimeoutError as exc:
            await self._cancel_best_effort(call_id)
            _attach_ids(exc, call_id, key)
            raise
        except GearboxError as exc:
            _attach_ids(exc, call_id, key)
            raise

    async def _poll(self, call_id: str, deadline_at: float) -> Call:
        delay = self._client._poll
        while True:
            remaining = deadline_at - time.monotonic()
            if remaining <= 0:
                raise WaitTimeoutError("the adapter reached its deadline")
            try:
                if isinstance(self._client, AsyncClient):
                    call = await self._client._get_call(call_id, deadline_at=deadline_at)
                else:
                    call = await asyncio.to_thread(
                        self._client._get_call, call_id, deadline_at=deadline_at
                    )
            except GearboxError as exc:
                if not self._client._retryable_error(exc):
                    raise
                await asyncio.sleep(
                    self._client._bounded_delay(self._client._retry_delay(exc, delay), deadline_at)
                )
                delay = min(delay * 2, self._client._max_poll)
                continue
            if call.state.terminal():
                return call
            remaining = deadline_at - time.monotonic()
            if remaining <= 0:
                raise WaitTimeoutError("the adapter reached its deadline")
            await asyncio.sleep(min(self._client._jitter(delay), remaining))
            delay = min(delay * 2, self._client._max_poll)

    async def _await_cleanup(self, cleanup: asyncio.Task[Any], timeout: float) -> None:
        if cleanup.done():
            with suppress(BaseException):
                cleanup.result()
            return
        deadline = time.monotonic() + timeout
        while not cleanup.done() and time.monotonic() < deadline:
            try:
                await asyncio.shield(cleanup)
            except asyncio.CancelledError:
                continue
            except BaseException:
                return
        if not cleanup.done():
            cleanup.cancel()

    async def _cancel_best_effort(self, call_id: str) -> None:
        async def cancel() -> None:
            if isinstance(self._client, AsyncClient):
                await self._client.cancel_call(call_id)
            else:
                await asyncio.to_thread(self._client.cancel_call, call_id)

        cleanup = asyncio.create_task(cancel())
        await self._await_cleanup(cleanup, 5.0)

    def _build_request(
        self,
        messages: list[ModelMessage],
        model_settings: ModelSettings | None,
        model_request_parameters: ModelRequestParameters,
    ) -> CallRequest:
        output_schema = _output_schema(model_request_parameters)
        tool_choice = _tool_choice(model_settings)
        thinking = _thinking(model_settings, model_request_parameters.thinking)
        request = CallRequest(
            model=self._model,
            system=_system(messages, model_request_parameters, self) or None,
            messages=_messages(messages),
            tools=_tools(model_request_parameters) or None,
            tool_choice=tool_choice,
            output_schema=output_schema,
            max_tokens=_setting(model_settings, "max_tokens"),
            temperature=_setting(model_settings, "temperature"),
            top_p=_setting(model_settings, "top_p"),
            stop=_setting(model_settings, "stop_sequences"),
            thinking=thinking,
        )
        if not request.messages:
            raise ResponseError("pydantic-ai sent no messages for the Call")
        return request

    def _response(
        self, call: Call, model_request_parameters: ModelRequestParameters
    ) -> ModelResponse:
        parts: list[ModelResponsePart] = _response_parts(call)
        if any(isinstance(part, ToolCallPart) for part in parts):
            pass
        elif _wants_structured_output(model_request_parameters):
            if call.output is None:
                raise ResponseError("Gearbox succeeded without the requested output")
            if model_request_parameters.output_mode in ("native", "prompted"):
                parts = [TextPart(content=json.dumps(call.output, ensure_ascii=False))]
            else:
                name = _output_tool_name(model_request_parameters)
                args: str | dict[str, Any] = (
                    call.output if isinstance(call.output, dict) else json.dumps(call.output)
                )
                parts = [ToolCallPart(tool_name=name, args=args)]
        elif not parts:
            raise ResponseError("Gearbox succeeded without content or output")
        return ModelResponse(
            parts=parts,
            usage=_usage(call),
            model_name=self._model_name,
            model_id=self.model_id,
            provider_name="gearbox",
            finish_reason=_FINISH_REASONS.get(str(call.stop_reason), "stop"),
        )


def make_agent(model: GearboxModel, *args: Any, **kwargs: Any) -> Agent[Any, Any]:
    """Build an ``Agent`` whose own output retries are disabled.

    Gearbox repairs structured output inside the Call, so pydantic-ai must not
    spend a second model request on a validation error. The ``output`` retry
    budget is forced to zero; other retry budgets the caller passes are kept.
    """
    kwargs["retries"] = _zero_output_retries(kwargs.get("retries"))
    capabilities = kwargs.get("capabilities")
    streaming = _GearboxStreamingCapability()
    if capabilities is None:
        kwargs["capabilities"] = [streaming]
    else:
        kwargs["capabilities"] = [*capabilities, streaming]
    return Agent(model, *args, **kwargs)


def _zero_output_retries(retries: Any) -> dict[str, int]:
    if retries is None:
        return {"output": 0}
    if isinstance(retries, int):
        return {"tools": retries, "output": 0}
    if isinstance(retries, dict):
        return {**retries, "output": 0}
    return {"output": 0}


def _model_name(model: ModelRef) -> str:
    if isinstance(model, AliasRef):
        return model.alias
    if isinstance(model, SelectorRef):
        return model.family
    if isinstance(model, DeploymentRef):
        return model.deployment
    raise TypeError(f"unsupported model reference {model!r}")


def _setting(model_settings: ModelSettings | None, key: str) -> Any:
    if model_settings is None:
        return None
    return model_settings.get(key)


def _system(
    messages: Sequence[ModelMessage],
    parameters: ModelRequestParameters,
    model: GearboxModel,
) -> list[ContentBlock]:
    texts: list[str] = []
    for instruction in model._get_instruction_parts(messages, parameters) or ():
        if instruction.content not in texts:
            texts.append(instruction.content)
    for message in messages:
        if isinstance(message, ModelRequest):
            for part in message.parts:
                if isinstance(part, SystemPromptPart) and part.content not in texts:
                    texts.append(part.content)
    return [ContentBlock(type=ContentBlockType.TEXT, text=text) for text in texts]


def _messages(messages: Sequence[ModelMessage]) -> list[Message]:
    result: list[Message] = []
    for message in messages:
        if isinstance(message, ModelRequest):
            request_blocks: list[ContentBlock] = []
            relocated: list[ContentBlock] = []
            for request_part in message.parts:
                if isinstance(request_part, (SystemPromptPart, InstructionPart)):
                    continue
                if isinstance(request_part, UserPromptPart):
                    request_blocks.extend(_user_blocks(request_part.content))
                elif isinstance(request_part, ToolReturnPart):
                    tool_text, file_content = request_part.model_response_str_and_user_content()
                    request_blocks.append(
                        ContentBlock(
                            type=ContentBlockType.TOOL_RESULT,
                            tool_use_id=request_part.tool_call_id,
                            content=tool_text,
                            is_error=request_part.outcome != "success",
                        )
                    )
                    if file_content:
                        relocated.extend(_user_blocks(file_content))
                elif isinstance(request_part, RetryPromptPart):
                    request_blocks.append(
                        ContentBlock(
                            type=ContentBlockType.TOOL_RESULT,
                            tool_use_id=request_part.tool_call_id,
                            content=_stringify(request_part.content),
                            is_error=True,
                        )
                    )
                else:
                    raise NotImplementedError(
                        f"GearboxModel cannot send a {type(request_part).__name__} request part"
                    )
            if relocated:
                after = len(request_blocks)
                for index in range(len(request_blocks) - 1, -1, -1):
                    if request_blocks[index].type == ContentBlockType.TOOL_RESULT:
                        after = index + 1
                        break
                request_blocks[after:after] = relocated
            if request_blocks:
                result.append(Message(role=MessageRole.USER, content=request_blocks))
        elif isinstance(message, ModelResponse):
            response_blocks: list[ContentBlock] = []
            for response_part in message.parts:
                if isinstance(response_part, TextPart):
                    response_blocks.append(
                        ContentBlock(type=ContentBlockType.TEXT, text=response_part.content)
                    )
                elif isinstance(response_part, ToolCallPart):
                    response_blocks.append(
                        ContentBlock(
                            type=ContentBlockType.TOOL_USE,
                            id=response_part.tool_call_id,
                            name=response_part.tool_name,
                            input=response_part.args_as_dict(),
                        )
                    )
                elif isinstance(response_part, ThinkingPart):
                    redacted = _redacted_data(response_part)
                    if redacted is not None:
                        response_blocks.append(
                            ContentBlock(
                                type=ContentBlockType.REDACTED_THINKING,
                                data=redacted,
                                id=response_part.id
                                if _is_gearbox_redacted(response_part)
                                else None,
                                signature=(
                                    response_part.signature
                                    if _is_gearbox_redacted(response_part)
                                    else None
                                ),
                            )
                        )
                    else:
                        # A signature is provider-specific. Only a signature this
                        # adapter produced is replayed; a foreign one would be
                        # rejected or misread as a Gearbox signature.
                        response_blocks.append(
                            ContentBlock(
                                type=ContentBlockType.THINKING,
                                thinking=response_part.content,
                                signature=(
                                    response_part.signature
                                    if response_part.provider_name == "gearbox"
                                    else None
                                ),
                            )
                        )
                else:
                    raise NotImplementedError(
                        f"GearboxModel cannot send a {type(response_part).__name__} response part"
                    )
            if response_blocks:
                result.append(Message(role=MessageRole.ASSISTANT, content=response_blocks))
        else:
            raise NotImplementedError(
                f"GearboxModel cannot send a {type(message).__name__} message"
            )
    return result


def _user_blocks(content: Any) -> list[ContentBlock]:
    if isinstance(content, str):
        return [ContentBlock(type=ContentBlockType.TEXT, text=content)]
    blocks: list[ContentBlock] = []
    for item in content:
        if isinstance(item, str):
            blocks.append(ContentBlock(type=ContentBlockType.TEXT, text=item))
        elif isinstance(item, TextContent):
            blocks.append(ContentBlock(type=ContentBlockType.TEXT, text=item.content))
        elif isinstance(item, BinaryContent):
            blocks.append(_binary_block(item))
        else:
            raise _unsupported_content(item)
    return blocks


def _binary_kind(item: BinaryContent) -> ContentBlockType:
    if item.is_image:
        return ContentBlockType.IMAGE
    if item.is_document:
        return ContentBlockType.DOCUMENT
    if item.is_audio:
        raise NotImplementedError(
            f"GearboxModel does not support audio BinaryContent ({item.media_type})"
        )
    if item.is_video:
        raise NotImplementedError(
            f"GearboxModel does not support video BinaryContent ({item.media_type})"
        )
    raise NotImplementedError(
        f"GearboxModel does not support BinaryContent with media type {item.media_type!r}: "
        "Gearbox accepts image types and its nine document types only"
    )


def _binary_block(item: BinaryContent) -> ContentBlock:
    return ContentBlock(
        type=_binary_kind(item),
        source=MediaSource(
            type=MediaSourceType.BASE64,
            media_type=item.media_type,
            data=item.base64,
        ),
    )


def _unsupported_content(item: object) -> NotImplementedError:
    if isinstance(item, (ImageUrl, DocumentUrl, AudioUrl, VideoUrl)):
        return NotImplementedError(
            f"GearboxModel does not accept {type(item).__name__}: Gearbox never fetches "
            "caller-supplied URLs; send the bytes as BinaryContent"
        )
    if isinstance(item, UploadedFile):
        return NotImplementedError(
            "GearboxModel does not accept UploadedFile: Gearbox does not support provider "
            "file references; send the bytes as BinaryContent"
        )
    return NotImplementedError(f"GearboxModel does not support {type(item).__name__} content")


def _check_tool_return_files(messages: Sequence[ModelMessage]) -> None:
    for message in messages:
        if not isinstance(message, ModelRequest):
            continue
        for part in message.parts:
            if not isinstance(part, ToolReturnPart):
                continue
            for item in part.files:
                if not isinstance(item, BinaryContent):
                    raise _unsupported_content(item)
                kind = _binary_kind(item)
                allowed = (
                    _IMAGE_MEDIA_TYPES if kind is ContentBlockType.IMAGE else _DOCUMENT_MEDIA_TYPES
                )
                if item.media_type not in allowed:
                    label = "image" if kind is ContentBlockType.IMAGE else "document"
                    raise NotImplementedError(
                        f"GearboxModel does not accept the tool-returned {label} media type "
                        f"{item.media_type!r}: Gearbox sends only {label} types "
                        f"{sorted(allowed)}; return one of those or omit the file"
                    )


def _stringify(value: Any) -> str:
    if isinstance(value, str):
        return value
    try:
        return json.dumps(value, ensure_ascii=False)
    except TypeError:
        return str(value)


def _tools(parameters: ModelRequestParameters) -> list[Tool]:
    return [
        Tool(
            name=tool.name,
            description=tool.description,
            input_schema=tool.parameters_json_schema,
            strict=tool.strict,
        )
        for tool in parameters.function_tools
    ]


def _wants_structured_output(parameters: ModelRequestParameters) -> bool:
    return parameters.output_mode in ("tool", "native", "prompted", "auto") and (
        parameters.output_object is not None or bool(parameters.output_tools)
    )


def _output_schema(parameters: ModelRequestParameters) -> dict[str, Any] | None:
    if parameters.output_mode == "image":
        raise NotImplementedError("Gearbox v1 does not return images")
    if len(parameters.output_tools) > 1:
        raise NotImplementedError("GearboxModel supports one structured output type per Call")
    if parameters.output_object is not None:
        return parameters.output_object.json_schema
    if parameters.output_tools:
        return parameters.output_tools[0].parameters_json_schema
    return None


def _output_tool_name(parameters: ModelRequestParameters) -> str:
    if parameters.output_tools:
        return parameters.output_tools[0].name
    return DEFAULT_OUTPUT_TOOL_NAME


def _tool_choice(model_settings: ModelSettings | None) -> Any:
    choice = _setting(model_settings, "tool_choice")
    if choice is None:
        return None
    if isinstance(choice, str):
        if choice == "required":
            return ToolChoiceMode.ANY
        if choice in ("auto", "none"):
            return ToolChoiceMode(choice)
        return NamedToolChoice(name=choice)
    if isinstance(choice, list):
        if len(choice) == 1:
            return NamedToolChoice(name=choice[0])
        if choice:
            raise NotImplementedError(
                "Gearbox can force exactly one tool; pydantic-ai's tool_choice list "
                f"names {len(choice)}"
            )
        return None
    if isinstance(choice, ToolOrOutput):
        if choice.function_tools:
            raise NotImplementedError(
                "Gearbox cannot restrict the function-tool list without forcing a tool; "
                "pydantic-ai's ToolOrOutput restriction has no Gearbox equivalent"
            )
        return None
    return None


def _thinking(
    model_settings: ModelSettings | None, level: Any = None
) -> ThinkingBudget | ThinkingEffort | None:
    thinking = level if level is not None else _setting(model_settings, "thinking")
    if thinking is None or thinking is False:
        return None
    if thinking is True:
        raise NotImplementedError(
            "Gearbox needs an explicit reasoning shape, not pydantic-ai's "
            "provider-default thinking=True: send {'effort': 'low'|'medium'|'high'} "
            "or {'budget_tokens': N}"
        )
    if isinstance(thinking, dict):
        if set(thinking) - {"effort", "budget_tokens"}:
            raise NotImplementedError(
                "Gearbox thinking takes {'effort': ...} or {'budget_tokens': N}"
            )
        if "effort" in thinking and "budget_tokens" in thinking:
            raise NotImplementedError(
                "Gearbox thinking takes one shape: {'effort': ...} or {'budget_tokens': N}"
            )
        if "effort" in thinking:
            effort = thinking["effort"]
            mapped = _THINKING_LEVELS.get(effort) if isinstance(effort, str) else None
            if mapped is not None:
                return ThinkingEffort(effort=ThinkingEffortLevel(mapped))
            raise NotImplementedError(f"unknown Gearbox thinking effort {effort!r}")
        if "budget_tokens" in thinking:
            tokens = thinking["budget_tokens"]
            if isinstance(tokens, int) and not isinstance(tokens, bool):
                return ThinkingBudget(budget_tokens=tokens)
            raise NotImplementedError("Gearbox thinking budget_tokens must be an integer")
        raise NotImplementedError("Gearbox thinking takes {'effort': ...} or {'budget_tokens': N}")
    if isinstance(thinking, str):
        mapped = _THINKING_LEVELS.get(thinking)
        if mapped is not None:
            return ThinkingEffort(effort=ThinkingEffortLevel(mapped))
    raise NotImplementedError(f"unknown Gearbox thinking setting {thinking!r}")


def _usage(call: Call) -> RequestUsage:
    usage = call.usage
    if usage is None:
        return RequestUsage()
    return RequestUsage(
        input_tokens=usage.input,
        cache_read_tokens=usage.cache_read,
        cache_write_tokens=usage.cache_write_5m + usage.cache_write_1h,
        cache_write_1h_tokens=usage.cache_write_1h,
        output_tokens=usage.output,
        output_reasoning_tokens=usage.reasoning,
    )


def _response_parts(call: Call) -> list[ModelResponsePart]:
    parts: list[ModelResponsePart] = []
    for block in call.content or ():
        kind = str(block.type)
        if kind == "text":
            parts.append(TextPart(content=block.text or ""))
        elif kind == "tool_use":
            parts.append(
                ToolCallPart(
                    tool_name=block.name or "",
                    args=block.input or {},
                    tool_call_id=block.id or f"gbx_{uuid.uuid4().hex}",
                )
            )
        elif kind == "thinking":
            parts.append(
                ThinkingPart(
                    content=block.thinking or "",
                    signature=block.signature,
                    provider_name="gearbox",
                )
            )
        elif kind == "redacted_thinking":
            parts.append(
                ThinkingPart(
                    content=block.data or "",
                    id=block.id,
                    signature=block.signature,
                    provider_name="gearbox",
                    provider_details={"gearbox_redacted_thinking": True},
                )
            )
    return parts


def _is_gearbox_redacted(part: ThinkingPart) -> bool:
    details = part.provider_details or {}
    return bool(details.get("gearbox_redacted_thinking"))


def _redacted_data(part: ThinkingPart) -> str | None:
    if _is_gearbox_redacted(part):
        return part.content
    if part.id in {"redacted_thinking", "redacted_content"}:
        return part.signature
    return None


def _attach_ids(error: GearboxError, call_id: str, key: str) -> None:
    vars(error)["call_id"] = call_id
    vars(error)["idempotency_key"] = key


def _deadline_error(call_id: str, key: str) -> WaitTimeoutError:
    error = WaitTimeoutError("the adapter reached its deadline")
    _attach_ids(error, call_id, key)
    return error


def _check_call_with_ids(call: Call, key: str) -> Call:
    try:
        return _check_call(call)
    except GearboxError as exc:
        _attach_ids(exc, call.id, key)
        raise


def _check_call(call: Call) -> Call:
    if call.state == "failed":
        if call.error is not None:
            raise call.error
        raise GearboxError(
            type="call_failed", title="Call failed", detail="the Call failed without a problem"
        )
    if call.state != "succeeded":
        raise GearboxError(
            type="call_not_succeeded",
            title="Call did not succeed",
            detail=f"the Call ended {call.state}",
        )
    return call
