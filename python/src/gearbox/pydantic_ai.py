"""A pydantic-ai ``Model`` backed by Gearbox.

Gearbox validates and repairs structured output itself, so the adapter always
sends pydantic-ai's requested ``output_schema`` and returns Gearbox's validated
``output``. Tool output returns a tool call; ``NativeOutput`` and
``PromptedOutput`` return the JSON in a text part, which is what those modes
parse. pydantic-ai's own output retries are disabled by :func:`make_agent`
(``retries={"output": 0}``); a second validation pass would ask the model twice
for one Call. Multiple output types are not expressible as one Gearbox
``output_schema`` and raise ``NotImplementedError``.

Streaming buffers the Call to ``call.end`` and replays the terminal answer as
one completed response; usage is counted once, from ``call.end``.
"""

from __future__ import annotations

import asyncio
import json
import threading
import time
import uuid
from collections.abc import AsyncIterator, Iterator, Mapping, Sequence
from contextlib import asynccontextmanager, suppress
from typing import Any, ClassVar

import httpx

try:
    from pydantic_ai import Agent
    from pydantic_ai._file_input import (
        KNOWN_DOCUMENT_MEDIA_TYPES,
        KNOWN_IMAGE_MEDIA_TYPES,
        FileInputKind,
    )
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
    from pydantic_ai.models import CompletedStreamedResponse, Model, ModelRequestParameters
    from pydantic_ai.output import DEFAULT_OUTPUT_TOOL_NAME
    from pydantic_ai.profiles import DEFAULT_PROFILE, ModelProfileSpec
    from pydantic_ai.settings import ModelSettings, ToolOrOutput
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
    ThinkingBudget,
    ThinkingEffort,
    ThinkingEffortLevel,
    Tool,
    ToolChoiceMode,
)
from gearbox.client import AsyncClient, Client, CreateResult, new_idempotency_key
from gearbox.errors import (
    GearboxError,
    ResponseError,
    StreamInterruptedError,
    TransportError,
    WaitTimeoutError,
)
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
_CANCEL_CLEANUP_TIMEOUT = 5.0
_STREAM_END = object()
_FINISH_REASONS: dict[str, FinishReason] = {
    "tool_use": "tool_call",
    "max_tokens": "length",
    "context_window_exceeded": "length",
    "content_filter": "content_filter",
}
_IMAGE_MEDIA_TYPES = KNOWN_IMAGE_MEDIA_TYPES
_DOCUMENT_MEDIA_TYPES = KNOWN_DOCUMENT_MEDIA_TYPES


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
    ) -> AsyncIterator[Any]:
        """Buffer one streamed Call and replay its terminal answer."""
        model_settings, model_request_parameters = self.prepare_request(
            model_settings, model_request_parameters
        )
        call_request = self._build_request(messages, model_settings, model_request_parameters)
        call = await self._run_stream(call_request)
        response = self._response(call, model_request_parameters)
        yield CompletedStreamedResponse(
            response,
            model_request_parameters=model_request_parameters,
            replay_events=True,
        )

    async def _run_stream(self, request: CallRequest) -> Call:
        key = new_idempotency_key()
        deadline_at = time.monotonic() + self._deadline_for(request)
        call_id: str | None = None
        cursor: str | None = None
        attaching = False
        while True:
            stream: CallStream | AsyncCallStream
            if attaching and call_id is not None:
                stream = self._client.attach_stream(call_id, after=cursor, deadline_at=deadline_at)
            else:
                stream = self._client.stream_call(
                    request, idempotency_key=key, deadline_at=deadline_at
                )
            opened = False
            try:
                await self._open_stream(stream, deadline_at)
                opened = True
                await self._read_stream(stream, deadline_at)
            except _StreamDeadline as exc:
                await self._close_stream(stream)
                call_id = exc.call_id or call_id
                cursor = exc.cursor or cursor
                if call_id is not None:
                    await self._cancel_best_effort(call_id)
                    raise _deadline_error(call_id, key) from None
                if not exc.started:
                    raise _deadline_error_for(None, key) from None
                learned = await self._finish_stream_create(request, key)
                raise _deadline_error_for(learned, key) from None
            except asyncio.CancelledError as exc:
                await self._close_stream(stream)
                await self._cancel_stream(exc, request, key, call_id or stream.call_id)
                raise
            except GearboxError as exc:
                await self._close_stream(stream)
                if not opened:
                    if attaching:
                        if call_id is None:
                            raise
                        call = await self._poll_or_cancel(call_id, deadline_at, key)
                        return _check_call_with_ids(call, key)
                    if exc.status == 503 and exc.call_id:
                        call_id = exc.call_id
                        cursor = getattr(exc, "cursor", None) or cursor
                        attaching = True
                        continue
                    _ensure_ids(exc, call_id, key)
                    raise
                if _stream_interrupted(exc):
                    interrupted_id = getattr(exc, "call_id", None) or stream.call_id or call_id
                    interrupted_cursor = getattr(exc, "cursor", None)
                    if interrupted_cursor is None:
                        interrupted_cursor = stream.cursor
                    if interrupted_id is not None:
                        call_id = interrupted_id
                        cursor = interrupted_cursor
                        attaching = True
                        continue
                _ensure_ids(exc, call_id or stream.call_id, key)
                raise
            else:
                if stream.detached:
                    detached_id = stream.call_id or call_id
                    if detached_id is None:
                        error = ResponseError("the stream detached before call.start")
                        _ensure_ids(error, None, key)
                        raise error
                    call_id = detached_id
                    cursor = stream.cursor
                    attaching = True
                    continue
                return _check_call_with_ids(stream.result, key)

    async def _open_stream(self, stream: CallStream | AsyncCallStream, deadline_at: float) -> None:
        remaining = deadline_at - time.monotonic()
        if remaining <= 0:
            raise _StreamDeadline(stream.call_id, stream.cursor, started=False)
        if isinstance(stream, AsyncCallStream):
            timeout = asyncio.timeout(remaining)
            try:
                async with timeout:
                    await stream.__aenter__()
            except TimeoutError:
                if not timeout.expired():
                    raise
                await self._close_stream(stream)
                raise _StreamDeadline(stream.call_id, stream.cursor, started=True) from None
            except TransportError as exc:
                if not _deadline_timed_out(exc, deadline_at):
                    raise
                await self._close_stream(stream)
                raise _StreamDeadline(stream.call_id, stream.cursor, started=True) from None
            return
        aborted = threading.Event()

        def enter() -> None:
            stream.__enter__()
            if aborted.is_set():
                stream.abort()

        try:
            await asyncio.wait_for(asyncio.to_thread(enter), timeout=remaining)
        except TimeoutError:
            if time.monotonic() < deadline_at:
                raise
            aborted.set()
            stream.abort()
            raise _StreamDeadline(stream.call_id, stream.cursor, started=True) from None
        except TransportError as exc:
            if not _deadline_timed_out(exc, deadline_at):
                raise
            aborted.set()
            stream.abort()
            raise _StreamDeadline(stream.call_id, stream.cursor, started=True) from None
        except asyncio.CancelledError:
            aborted.set()
            raise

    async def _read_stream(self, stream: CallStream | AsyncCallStream, deadline_at: float) -> None:
        if isinstance(stream, AsyncCallStream):
            async_iterator = stream.__aiter__()
            while True:
                remaining = deadline_at - time.monotonic()
                if remaining <= 0:
                    await self._close_stream(stream)
                    raise _StreamDeadline(stream.call_id, stream.cursor, started=True)
                try:
                    async with asyncio.timeout(remaining):
                        await anext(async_iterator)
                except StopAsyncIteration:
                    return
                except TimeoutError:
                    await self._close_stream(stream)
                    raise _StreamDeadline(stream.call_id, stream.cursor, started=True) from None
                except TransportError as exc:
                    if not _deadline_timed_out(exc, deadline_at):
                        raise
                    await self._close_stream(stream)
                    raise _StreamDeadline(stream.call_id, stream.cursor, started=True) from None
        sync_iterator = iter(stream)
        while True:
            remaining = deadline_at - time.monotonic()
            if remaining <= 0:
                stream.abort()
                raise _StreamDeadline(stream.call_id, stream.cursor, started=True)
            try:
                event = await asyncio.wait_for(
                    asyncio.to_thread(_next_stream_event, sync_iterator), timeout=remaining
                )
            except TimeoutError:
                stream.abort()
                raise _StreamDeadline(stream.call_id, stream.cursor, started=True) from None
            except TransportError as exc:
                if not _deadline_timed_out(exc, deadline_at):
                    raise
                stream.abort()
                raise _StreamDeadline(stream.call_id, stream.cursor, started=True) from None
            if event is _STREAM_END:
                return

    async def _close_stream(self, stream: CallStream | AsyncCallStream) -> None:
        try:
            if isinstance(stream, AsyncCallStream):
                await stream.aclose()
            else:
                stream.abort()
        except Exception:
            pass

    async def _cancel_stream(
        self,
        cancelled: asyncio.CancelledError,
        request: CallRequest,
        key: str,
        call_id: str | None,
    ) -> None:
        vars(cancelled)["idempotency_key"] = key
        if call_id is not None:
            vars(cancelled)["call_id"] = call_id
            await self._cancel_best_effort(call_id)
            return
        cleanup = asyncio.create_task(self._finish_stream_create(request, key, cancelled))
        await self._await_cleanup(cleanup, _CREATE_CLEANUP_TIMEOUT + 5.0)

    async def _finish_stream_create(
        self,
        request: CallRequest,
        key: str,
        cancelled: asyncio.CancelledError | None = None,
    ) -> str | None:
        call_id = await self._learn_stream_call_id(request, key)
        if cancelled is not None:
            vars(cancelled)["idempotency_key"] = key
            if call_id is not None:
                vars(cancelled)["call_id"] = call_id
        if call_id is not None:
            await self._cancel_best_effort(call_id)
        return call_id

    async def _learn_stream_call_id(self, request: CallRequest, key: str) -> str | None:
        stream = self._client.stream_call(
            request,
            idempotency_key=key,
            deadline_at=time.monotonic() + _CREATE_CLEANUP_TIMEOUT,
        )
        if isinstance(stream, AsyncCallStream):
            try:
                async with asyncio.timeout(_CREATE_CLEANUP_TIMEOUT):
                    await stream.__aenter__()
                    async_iterator = stream.__aiter__()
                    while stream.call_id is None:
                        await anext(async_iterator)
            except StopAsyncIteration:
                pass
            except GearboxError as exc:
                return exc.call_id or stream.call_id
            except Exception:
                return stream.call_id
            finally:
                await self._close_stream(stream)
            return stream.call_id

        def read_id() -> str | None:
            try:
                stream.__enter__()
                sync_iterator = iter(stream)
                while stream.call_id is None:
                    next(sync_iterator)
            except StopIteration:
                pass
            except Exception as exc:
                return getattr(exc, "call_id", None) or stream.call_id
            finally:
                stream.close()
            return stream.call_id

        try:
            return await asyncio.wait_for(
                asyncio.to_thread(read_id), timeout=_CREATE_CLEANUP_TIMEOUT
            )
        except TimeoutError:
            stream.abort()
            return stream.call_id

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
        cancelled: asyncio.CancelledError | None = None
        deadline = time.monotonic() + timeout
        while not cleanup.done():
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                break
            try:
                await asyncio.wait({cleanup}, timeout=remaining)
            except asyncio.CancelledError as exc:
                if cancelled is None:
                    cancelled = exc
        if cleanup.done():
            with suppress(BaseException):
                cleanup.result()
        else:
            cleanup.cancel()
        if cancelled is not None:
            raise cancelled

    async def _cancel_best_effort(self, call_id: str) -> None:
        async def cancel() -> None:
            if isinstance(self._client, AsyncClient):
                await self._client.cancel_call(call_id)
            else:
                await asyncio.to_thread(self._client.cancel_call, call_id)

        cleanup = asyncio.create_task(cancel())
        await self._await_cleanup(cleanup, _CANCEL_CLEANUP_TIMEOUT)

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


def _deadline_error_for(call_id: str | None, key: str) -> WaitTimeoutError:
    if call_id is None:
        error = WaitTimeoutError("the adapter reached its deadline")
        vars(error)["idempotency_key"] = key
        return error
    return _deadline_error(call_id, key)


def _ensure_ids(error: GearboxError, call_id: str | None, key: str) -> None:
    if error.idempotency_key is None:
        vars(error)["idempotency_key"] = key
    if error.call_id is None and call_id is not None:
        vars(error)["call_id"] = call_id


def _stream_interrupted(error: GearboxError) -> bool:
    return isinstance(error, StreamInterruptedError)


def _next_stream_event(iterator: Iterator[Any]) -> Any:
    try:
        return next(iterator)
    except StopIteration:
        return _STREAM_END


def _deadline_timed_out(error: TransportError, deadline_at: float) -> bool:
    return isinstance(error.cause, httpx.TimeoutException) and time.monotonic() >= deadline_at


class _StreamDeadline(Exception):
    def __init__(self, call_id: str | None, cursor: str | None, *, started: bool) -> None:
        super().__init__()
        self.call_id = call_id
        self.cursor = cursor
        self.started = started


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
