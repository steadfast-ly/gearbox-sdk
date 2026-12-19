"""SSE parsing, event decoding and the synchronous and asynchronous Call streams."""

from __future__ import annotations

import json
import socket
import threading
from collections.abc import AsyncIterator, Awaitable, Callable, Iterator
from contextlib import suppress
from dataclasses import dataclass
from types import TracebackType
from typing import Any, cast

import httpx
from pydantic import BaseModel, ConfigDict, ValidationError

from gearbox._gen.models import (
    StreamAttemptStartEvent,
    StreamBlockDeltaEvent,
    StreamBlockStartEvent,
    StreamBlockStopEvent,
    StreamCallDetachedEvent,
    StreamCallEndEvent,
    StreamCallStartEvent,
    StreamCallStateEvent,
    StreamGapEvent,
    StreamResetEvent,
)
from gearbox.errors import ResponseCapError, ResponseError, StreamInterruptedError

STREAM_READ_TIMEOUT = 45.0

_EVENT_MODELS: dict[str, type[BaseModel]] = {
    "call.start": StreamCallStartEvent,
    "call.state": StreamCallStateEvent,
    "attempt.start": StreamAttemptStartEvent,
    "reset": StreamResetEvent,
    "gap": StreamGapEvent,
    "block.start": StreamBlockStartEvent,
    "block.delta": StreamBlockDeltaEvent,
    "block.stop": StreamBlockStopEvent,
    "call.end": StreamCallEndEvent,
    "call.detached": StreamCallDetachedEvent,
}


@dataclass(frozen=True)
class SSEFrame:
    event: str
    data: bytes
    id: str | None


class StreamEventUnknown(BaseModel):
    """A stream event whose type this client does not know yet."""

    model_config = ConfigDict(extra="allow", populate_by_name=True)

    id: str | None = None
    type: str
    data: Any


StreamEventModel = (
    StreamCallStartEvent
    | StreamCallStateEvent
    | StreamAttemptStartEvent
    | StreamResetEvent
    | StreamGapEvent
    | StreamBlockStartEvent
    | StreamBlockDeltaEvent
    | StreamBlockStopEvent
    | StreamCallEndEvent
    | StreamCallDetachedEvent
    | StreamEventUnknown
)


class SSEParser:
    """Incremental SSE frame parser over raw bytes."""

    def __init__(self, max_event_bytes: int) -> None:
        self._max = max_event_bytes
        self._buf = bytearray()
        self._pos = 0
        self._scan = 0
        self._bom_checked = False
        self._event = ""
        self._id = ""
        self._data: list[bytes] = []
        self._data_size = 0

    def feed(self, chunk: bytes) -> Iterator[SSEFrame]:
        self._buf.extend(chunk)
        self._strip_bom()
        try:
            while True:
                line = self._next_line()
                if line is None:
                    break
                frame = self._line(line)
                if frame is not None:
                    yield frame
            if len(self._buf) - self._pos > self._max:
                raise ResponseCapError(
                    f"stream event exceeds the {self._max}-byte limit; raise max_response_bytes"
                )
        finally:
            self._compact()

    def _compact(self) -> None:
        if self._pos:
            del self._buf[: self._pos]
            self._scan -= self._pos
            self._pos = 0

    def _strip_bom(self) -> None:
        if self._bom_checked:
            return
        buf = self._buf
        if buf.startswith(b"\xef\xbb\xbf"):
            del buf[:3]
            self._pos = 0
            self._scan = 0
            self._bom_checked = True
        elif len(buf) >= 3 or not b"\xef\xbb\xbf".startswith(bytes(buf)):
            self._bom_checked = True

    def _next_line(self) -> bytes | None:
        buf = self._buf
        start = self._scan
        lf = buf.find(b"\n", start)
        cr = buf.find(b"\r", start, lf if lf != -1 else len(buf))
        if lf == -1 and cr == -1:
            self._scan = len(buf)
            return None
        if cr != -1 and (lf == -1 or cr < lf):
            if cr + 1 == len(buf):
                self._scan = cr
                return None
            end = cr + 2 if buf[cr + 1] == 10 else cr + 1
            line = bytes(buf[self._pos : cr])
            self._pos = end
            self._scan = end
            return line
        line = bytes(buf[self._pos : lf])
        self._pos = lf + 1
        self._scan = lf + 1
        return line

    def _line(self, line: bytes) -> SSEFrame | None:
        if not line:
            return self._dispatch()
        if line.startswith(b":"):
            return None
        if b":" in line:
            field, value = line.split(b":", 1)
            if value.startswith(b" "):
                value = value[1:]
        else:
            field, value = line, b""
        name = field.decode("utf-8", "replace")
        if name == "event":
            self._event = value.decode("utf-8", "replace")
        elif name == "id":
            if b"\x00" not in value:
                self._id = value.decode("utf-8", "replace")
        elif name == "data":
            self._data_size += len(value) + (1 if self._data else 0)
            if self._data_size > self._max:
                raise ResponseCapError(
                    f"stream event exceeds the {self._max}-byte limit; raise max_response_bytes"
                )
            self._data.append(value)
        return None

    def _dispatch(self) -> SSEFrame | None:
        frame: SSEFrame | None = None
        if self._data:
            frame = SSEFrame(
                event=self._event,
                data=b"\n".join(self._data),
                id=self._id or None,
            )
        self._event = ""
        self._id = ""
        self._data = []
        self._data_size = 0
        return frame


def _unknown_event(frame: SSEFrame, event_type: str, data: Any) -> StreamEventUnknown:
    return StreamEventUnknown.model_validate({"id": frame.id, "type": event_type, "data": data})


def _response_socket(response: httpx.Response) -> Any:
    network_stream = response.extensions.get("network_stream")
    get_extra_info = getattr(network_stream, "get_extra_info", None)
    return get_extra_info("socket") if get_extra_info is not None else None


def _shutdown_socket(sock: Any) -> None:
    if sock is not None:
        with suppress(OSError):
            sock.shutdown(socket.SHUT_RDWR)


def _abort_response(response: httpx.Response) -> None:
    _shutdown_socket(_response_socket(response))
    response.close()


def _validation_details(exc: ValidationError) -> str:
    return "; ".join(
        f"{'.'.join(str(part) for part in error['loc'])}: {error['msg']}"
        for error in exc.errors(include_input=False, include_url=False)
    )


def decode_frame(frame: SSEFrame) -> StreamEventModel:
    """Decode one SSE frame into its typed model, or an unknown passthrough."""
    raw = frame.data
    try:
        payload = json.loads(raw)
    except (ValueError, UnicodeDecodeError) as exc:
        if frame.event in _EVENT_MODELS:
            raise ResponseError(f"stream event {frame.event!r} is not valid JSON: {exc}") from exc
        return _unknown_event(frame, frame.event, raw.decode("utf-8", "replace"))
    event_type = frame.event
    if not event_type and isinstance(payload, dict):
        declared = payload.get("type")
        if isinstance(declared, str):
            event_type = declared
    model = _EVENT_MODELS.get(event_type)
    if model is None:
        data: Any = payload if isinstance(payload, dict) else raw.decode("utf-8", "replace")
        return _unknown_event(frame, event_type, data)
    if not isinstance(payload, dict):
        raise ResponseError(f"stream event {event_type!r} is not a JSON object")
    try:
        return cast(StreamEventModel, model.model_validate(payload))
    except ValidationError as exc:
        raise ResponseError(
            f"stream event {event_type!r} does not match the contract: {_validation_details(exc)}"
        ) from exc


class _StreamState:
    """State shared by the synchronous and asynchronous stream handles."""

    def __init__(
        self,
        *,
        idempotency_key: str | None,
        call_id: str | None,
        cursor: str | None,
    ) -> None:
        self.idempotency_key = idempotency_key
        self.call_id = call_id
        self.cursor = cursor
        self.detached = False
        self.terminal = False
        self._result: StreamCallEndEvent | None = None

    @property
    def result(self) -> StreamCallEndEvent:
        if self._result is None:
            raise RuntimeError("the stream has no call.end result")
        return self._result

    def observe(self, frame: SSEFrame, event: StreamEventModel) -> None:
        if frame.id:
            self.cursor = frame.id
        if isinstance(event, StreamCallStartEvent):
            self.call_id = event.id
        elif isinstance(event, StreamCallEndEvent):
            self._result = event
            self.terminal = True
        elif isinstance(event, StreamCallDetachedEvent):
            self.detached = True
            self.terminal = True

    def attach(self, exc: BaseException) -> None:
        existing_key = getattr(exc, "idempotency_key", None)
        vars(exc)["idempotency_key"] = (
            self.idempotency_key if self.idempotency_key is not None else existing_key
        )
        existing_call = getattr(exc, "call_id", None)
        vars(exc)["call_id"] = self.call_id if self.call_id is not None else existing_call
        vars(exc)["cursor"] = self.cursor


class _BaseCallStream:
    def __init__(
        self,
        *,
        idempotency_key: str | None,
        call_id: str | None,
        cursor: str | None,
        max_response_bytes: int,
    ) -> None:
        self._max_response_bytes = max_response_bytes
        self._state = _StreamState(idempotency_key=idempotency_key, call_id=call_id, cursor=cursor)
        self._response: httpx.Response | None = None
        self._opened = False
        self._used = False
        self._closed = False

    @property
    def idempotency_key(self) -> str | None:
        return self._state.idempotency_key

    @property
    def call_id(self) -> str | None:
        return self._state.call_id

    @property
    def cursor(self) -> str | None:
        return self._state.cursor

    @property
    def result(self) -> StreamCallEndEvent:
        return self._state.result

    @property
    def detached(self) -> bool:
        return self._state.detached

    def _begin(self) -> None:
        if self._used:
            error = RuntimeError("stream already used")
            self._error(error)
            raise error
        if self._closed:
            error = RuntimeError("stream is closed")
            self._error(error)
            raise error
        self._used = True

    def _response_or_raise(self) -> httpx.Response:
        response = self._response
        if response is None:
            error = RuntimeError("stream is closed")
            self._error(error)
            raise error
        return response

    def _error(self, exc: BaseException) -> None:
        self._state.attach(exc)

    def _closed_error(self) -> RuntimeError:
        error = RuntimeError("stream is closed")
        self._error(error)
        return error


class CallStream(_BaseCallStream):
    """A synchronous stream of typed Call events, opened as a context manager."""

    def __init__(
        self,
        open_response: Callable[[], httpx.Response],
        *,
        idempotency_key: str | None,
        call_id: str | None,
        cursor: str | None,
        max_response_bytes: int,
    ) -> None:
        super().__init__(
            idempotency_key=idempotency_key,
            call_id=call_id,
            cursor=cursor,
            max_response_bytes=max_response_bytes,
        )
        self._lock = threading.Lock()
        self._reading = False
        self._open_response = open_response

    def __enter__(self) -> CallStream:
        self._open()
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: TracebackType | None,
    ) -> None:
        self.close()

    def _open(self) -> None:
        self._begin()
        try:
            response = self._open_response()
        except Exception as exc:
            self._error(exc)
            raise
        with self._lock:
            closed = self._closed
            if not closed:
                self._response = response
                self._opened = True
        if closed:
            _abort_response(response)
            error = RuntimeError("stream is closed")
            self._error(error)
            raise error

    def _start_read(self) -> httpx.Response:
        with self._lock:
            response = self._response
            if response is not None:
                self._reading = True
                return response
        error = RuntimeError("stream is closed")
        self._error(error)
        raise error

    def close(self) -> None:
        with self._lock:
            response = self._response
            self._response = None
            self._closed = True
            self._reading = False
        if response is not None:
            response.close()

    def abort(self) -> None:
        """Close the stream and unblock a read in another thread."""
        with self._lock:
            self._closed = True
            response = self._response
            sock = _response_socket(response) if response is not None else None
            reading = self._reading and sock is not None
            if not reading:
                self._response = None
        if response is None:
            return
        if reading:
            _shutdown_socket(sock)
        else:
            _abort_response(response)

    def __iter__(self) -> Iterator[StreamEventModel]:
        if not self._opened:
            self._open()
        response = self._start_read()
        parser = SSEParser(self._max_response_bytes)
        try:
            for chunk in response.iter_bytes():
                for frame in parser.feed(chunk):
                    event = decode_frame(frame)
                    self._state.observe(frame, event)
                    yield event
                    if self._state.terminal:
                        return
        except httpx.HTTPError as exc:
            if self._closed:
                raise self._closed_error() from exc
            interrupted = StreamInterruptedError(f"stream interrupted: {exc}", cause=exc)
            self._error(interrupted)
            raise interrupted from exc
        except Exception as exc:
            if self._closed:
                raise self._closed_error() from exc
            self._error(exc)
            raise
        finally:
            self.close()
        if not self._state.terminal:
            eof_error = StreamInterruptedError("stream ended before call.end or call.detached")
            self._error(eof_error)
            raise eof_error


class AsyncCallStream(_BaseCallStream):
    """An asynchronous stream of typed Call events, opened as a context manager."""

    def __init__(
        self,
        open_response: Callable[[], Awaitable[httpx.Response]],
        *,
        idempotency_key: str | None,
        call_id: str | None,
        cursor: str | None,
        max_response_bytes: int,
    ) -> None:
        super().__init__(
            idempotency_key=idempotency_key,
            call_id=call_id,
            cursor=cursor,
            max_response_bytes=max_response_bytes,
        )
        self._open_response = open_response

    async def __aenter__(self) -> AsyncCallStream:
        await self._open()
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: TracebackType | None,
    ) -> None:
        await self.aclose()

    async def _open(self) -> None:
        self._begin()
        try:
            response = await self._open_response()
        except Exception as exc:
            self._error(exc)
            raise
        if self._closed:
            await response.aclose()
            raise self._closed_error()
        self._response = response
        self._opened = True

    async def aclose(self) -> None:
        response = self._response
        self._response = None
        self._closed = True
        if response is not None:
            await response.aclose()

    async def __aiter__(self) -> AsyncIterator[StreamEventModel]:
        if not self._opened:
            await self._open()
        response = self._response_or_raise()
        parser = SSEParser(self._max_response_bytes)
        try:
            async for chunk in response.aiter_bytes():
                for frame in parser.feed(chunk):
                    event = decode_frame(frame)
                    self._state.observe(frame, event)
                    yield event
                    if self._state.terminal:
                        return
        except httpx.HTTPError as exc:
            if self._closed:
                raise self._closed_error() from exc
            interrupted = StreamInterruptedError(f"stream interrupted: {exc}", cause=exc)
            self._error(interrupted)
            raise interrupted from exc
        except Exception as exc:
            if self._closed:
                raise self._closed_error() from exc
            self._error(exc)
            raise
        finally:
            await self.aclose()
        if not self._state.terminal:
            eof_error = StreamInterruptedError("stream ended before call.end or call.detached")
            self._error(eof_error)
            raise eof_error
