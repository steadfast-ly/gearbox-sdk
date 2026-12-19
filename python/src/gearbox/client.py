"""The Gearbox Caller API client.

The sync and async clients share one contract: the same request shape, the same
retry rules, the same idempotency-key durability and the same typed problems.
The Go client is the behavioural reference; this module keeps the same
decisions rather than inventing a Python-only policy.
"""

from __future__ import annotations

import asyncio
import json
import random
import socket
import ssl
import time
import uuid
from collections.abc import AsyncIterator, Callable, Iterator, Mapping
from dataclasses import dataclass
from datetime import UTC, date, datetime
from datetime import time as datetime_time
from http import HTTPStatus
from typing import Any, TypeVar
from urllib.parse import quote, urlencode, urlsplit

import httpx
from pydantic import BaseModel, ValidationError

from gearbox._gen.models import (
    AliasesView,
    Call,
    CallList,
    CallRequest,
    CallRequestDelivery,
    CallState,
    Session,
    SessionCalls,
    SessionCancel,
    UsageReport,
)
from gearbox.auth import (
    AsyncTokenSource,
    TokenSource,
    normalize_async_token_source,
    normalize_token_source,
    resolve_token,
    resolve_token_async,
)
from gearbox.credentials import Credential, Credentials
from gearbox.errors import (
    CancelSessionIncompleteError,
    GearboxError,
    ResponseCapError,
    ResponseError,
    StreamInterruptedError,
    TransportError,
    WaitTimeoutError,
    decode_problem_payload,
    parse_retry_after,
)
from gearbox.stream import STREAM_READ_TIMEOUT, AsyncCallStream, CallStream

DEFAULT_RETRIES = 2
DEFAULT_BACKOFF = 0.2
DEFAULT_MAX_BACKOFF = 5.0
DEFAULT_POLL = 0.5
DEFAULT_MAX_POLL = 5.0
DEFAULT_MAX_RESPONSE_BYTES = 64 << 20
DEFAULT_HTTP_TIMEOUT = httpx.Timeout(connect=5.0, read=35.0, write=30.0, pool=5.0)
DEFAULT_SYNC_WAIT_SECONDS = 25.0
WAIT_TIMEOUT_MARGIN = 10.0
MAX_RETRY_DELAY = 60.0
USER_AGENT = "gearbox-sdk-python"

_RETRYABLE_METHODS = frozenset({"GET", "HEAD", "PUT", "DELETE", "OPTIONS"})
_ModelT = TypeVar("_ModelT", bound=BaseModel)


@dataclass(frozen=True)
class CreateResult:
    """What ``create_call`` or ``run`` answered.

    ``status_code`` is ``200`` or ``202`` for ``create_call``. ``run`` reports
    ``200`` whenever it returns a terminal Call, including after polling a
    ``202`` or following a failed sync wait, so ``status_code == 200`` means
    "this is a result", not "the create request answered 200".
    """

    call: Call
    idempotency_key: str
    status_code: int


@dataclass(frozen=True)
class _Response:
    status: int
    headers: httpx.Headers
    body: bytes


def new_idempotency_key() -> str:
    """Return a UUIDv4 for an ``Idempotency-Key``.

    A durable worker should generate and persist one before ``create_call``, so
    a restart can re-attach with ``idempotency_key=`` instead of accepting a
    second Call.
    """
    return str(uuid.uuid4())


def _normalise_base_url(raw: str) -> str:
    parts = urlsplit(raw)
    if parts.scheme not in ("http", "https"):
        raise ValueError(f"gearbox: base URL {raw!r} must be http or https")
    if not parts.hostname:
        raise ValueError(f"gearbox: base URL {raw!r} has no host")
    if parts.username or parts.password:
        raise ValueError(f"gearbox: base URL {raw!r} must not contain userinfo")
    if parts.query or parts.fragment:
        raise ValueError(f"gearbox: base URL {raw!r} must not contain a query or fragment")
    return raw.rstrip("/")


def _next_delay(delay: float, maximum: float) -> float:
    if delay <= 0 or delay >= maximum:
        return delay
    return min(delay * 2, maximum)


def _retryable_request(method: str, idempotency_key: str | None) -> bool:
    if method in _RETRYABLE_METHODS:
        return True
    return idempotency_key is not None


def _problem_payload(body: bytes) -> dict[str, Any] | None:
    try:
        payload = json.loads(body)
    except (ValueError, UnicodeDecodeError):
        return None
    return payload if isinstance(payload, dict) else None


def _exception_chain(exc: BaseException) -> Iterator[BaseException]:
    seen: set[int] = set()
    pending: list[BaseException] = [exc]
    while pending:
        current = pending.pop()
        if id(current) in seen:
            continue
        seen.add(id(current))
        yield current
        if current.__cause__ is not None:
            pending.append(current.__cause__)
        if current.__context__ is not None:
            pending.append(current.__context__)


def _is_tls_error(exc: BaseException) -> bool:
    return any(
        isinstance(item, (ssl.SSLError, ssl.CertificateError)) for item in _exception_chain(exc)
    )


def _is_dns_not_found(exc: BaseException) -> bool:
    codes = {getattr(socket, "EAI_NONAME", -2), getattr(socket, "EAI_NODATA", -5)}
    return any(
        isinstance(item, socket.gaierror) and item.errno in codes for item in _exception_chain(exc)
    )


def _retryable_transport_error(cause: BaseException | None) -> bool:
    """Whether a transport failure is transient.

    This is a deny-list first (TLS, DNS not-found) and then an allow-list of
    the httpx errors that can clear on their own: timeouts, network errors
    (including a reset or a truncated read), an HTTP/2 stream reset and a proxy
    failure. A local protocol error or a decoding error is permanent.
    """
    if cause is None:
        return False
    if _is_tls_error(cause) or _is_dns_not_found(cause):
        return False
    return isinstance(
        cause,
        (
            httpx.TimeoutException,
            httpx.NetworkError,
            httpx.RemoteProtocolError,
            httpx.ProxyError,
            ConnectionResetError,
            ConnectionAbortedError,
        ),
    )


def _deadline_at(deadline: datetime | float | None) -> float | None:
    """Turn a deadline into a monotonic instant.

    A number is seconds from now; a datetime is an absolute instant.
    """
    if deadline is None:
        return None
    if isinstance(deadline, datetime):
        if deadline.tzinfo is None:
            deadline = deadline.replace(tzinfo=UTC)
        return time.monotonic() + (deadline - datetime.now(UTC)).total_seconds()
    return time.monotonic() + deadline


def _attach_key(exc: BaseException, key: str) -> None:
    vars(exc)["idempotency_key"] = key


def _is_stream_delivery(request: CallRequest | Mapping[str, Any]) -> bool:
    if isinstance(request, CallRequest):
        return request.delivery == CallRequestDelivery.STREAM
    delivery = request.get("delivery")
    return delivery == CallRequestDelivery.STREAM or delivery == "stream"


def _stream_timeout(timeout: httpx.Timeout | float | None) -> httpx.Timeout:
    if isinstance(timeout, httpx.Timeout):
        return httpx.Timeout(
            connect=timeout.connect,
            read=STREAM_READ_TIMEOUT,
            write=timeout.write,
            pool=timeout.pool,
        )
    if timeout is None:
        return httpx.Timeout(connect=None, read=STREAM_READ_TIMEOUT, write=None, pool=None)
    value = float(timeout)
    return httpx.Timeout(connect=value, read=STREAM_READ_TIMEOUT, write=value, pool=value)


def _restore_stream_read_timeout(request: httpx.Request) -> None:
    timeouts = request.extensions.get("timeout")
    if isinstance(timeouts, dict):
        timeouts["read"] = STREAM_READ_TIMEOUT


def _format_time(value: datetime | date | str) -> str:
    if isinstance(value, str):
        return value
    if isinstance(value, datetime):
        if value.tzinfo is None:
            value = value.replace(tzinfo=UTC)
        return value.isoformat()
    return datetime.combine(value, datetime_time.min, tzinfo=UTC).isoformat()


def _coerce_request(request: CallRequest | Mapping[str, Any]) -> CallRequest:
    if isinstance(request, CallRequest):
        return request
    return CallRequest.model_validate(request)


def _encode_request(request: CallRequest) -> bytes:
    payload = request.model_dump(mode="json", by_alias=True, exclude_none=True, exclude_unset=True)
    return json.dumps(payload, separators=(",", ":"), ensure_ascii=False).encode("utf-8")


def _decode_error(exc: ValidationError) -> ResponseError:
    details = "; ".join(
        f"{'.'.join(str(part) for part in error['loc'])}: {error['msg']}"
        for error in exc.errors(include_input=False, include_url=False)
    )
    return ResponseError(f"response does not match the contract: {details}")


class _AttemptBudget:
    def __init__(self, total: int) -> None:
        self.total = total
        self.remaining = total

    def take(self) -> bool:
        if self.remaining <= 0:
            return False
        self.remaining -= 1
        return True


def _cap_timeout(
    timeout: httpx.Timeout | float | None,
    deadline_at: float | None,
    *,
    accept_late_response: bool = False,
) -> httpx.Timeout | float | None:
    if deadline_at is None:
        return timeout
    remaining = deadline_at - time.monotonic()
    if remaining <= 0:
        return 0.001
    if isinstance(timeout, httpx.Timeout):

        def cap(value: float | None) -> float:
            return remaining if value is None else min(value, remaining)

        return httpx.Timeout(
            connect=cap(timeout.connect),
            read=timeout.read if accept_late_response else cap(timeout.read),
            write=cap(timeout.write),
            pool=cap(timeout.pool),
        )
    if timeout is None:
        return remaining
    return timeout if accept_late_response else min(timeout, remaining)


def _timeout_for_wait(
    timeout: httpx.Timeout | float | None, wait_seconds: float | None
) -> httpx.Timeout | None:
    if wait_seconds is None:
        return None
    if isinstance(timeout, httpx.Timeout):
        template = timeout
    elif isinstance(timeout, (int, float)):
        template = httpx.Timeout(float(timeout))
    else:
        template = DEFAULT_HTTP_TIMEOUT
    return httpx.Timeout(
        connect=template.connect,
        read=float(wait_seconds) + WAIT_TIMEOUT_MARGIN,
        write=template.write,
        pool=template.pool,
    )


class _BaseClient:
    def __init__(
        self,
        base_url: str,
        token: TokenSource | AsyncTokenSource,
        *,
        credentials: Mapping[str, Credential] | Credentials | None = None,
        retries: int = DEFAULT_RETRIES,
        backoff: float = DEFAULT_BACKOFF,
        max_backoff: float = DEFAULT_MAX_BACKOFF,
        poll: float = DEFAULT_POLL,
        max_poll: float = DEFAULT_MAX_POLL,
        max_response_bytes: int = DEFAULT_MAX_RESPONSE_BYTES,
        timeout: httpx.Timeout | float | None = DEFAULT_HTTP_TIMEOUT,
        user_agent: str = USER_AGENT,
    ) -> None:
        self._base = _normalise_base_url(base_url)
        self._credentials = Credentials(credentials) if credentials is not None else Credentials()
        if self._credentials:
            self._credentials.header()
        self._retries = max(0, retries)
        self._backoff = backoff if backoff > 0 else DEFAULT_BACKOFF
        self._max_backoff = max_backoff if max_backoff >= self._backoff else self._backoff
        self._poll = poll if poll > 0 else DEFAULT_POLL
        self._max_poll = max_poll if max_poll >= self._poll else self._poll
        self._max_response_bytes = max_response_bytes
        self._timeout = timeout
        self._user_agent = user_agent
        self._rand: Callable[[], float] = random.random

    # -- URLs and headers ----------------------------------------------------

    def _url(self, *segments: str) -> str:
        return self._base + "".join("/" + quote(str(segment), safe="") for segment in segments)

    @staticmethod
    def _query(items: list[tuple[str, str]]) -> str:
        return "?" + urlencode(items) if items else ""

    def _headers(
        self,
        token: str,
        *,
        body: bytes | None,
        idempotency_key: str | None,
        extra: Mapping[str, str] | None,
        accept: str = "application/json, application/problem+json",
    ) -> dict[str, str]:
        headers = {
            "Authorization": f"Bearer {token}",
            "Accept": accept,
            "User-Agent": self._user_agent,
        }
        if body is not None:
            headers["Content-Type"] = "application/json"
        if idempotency_key is not None:
            headers["Idempotency-Key"] = idempotency_key
        if extra:
            headers.update(extra)
        return headers

    def _credentials_for(
        self, credentials: Mapping[str, Credential] | Credentials | None
    ) -> Credentials:
        if credentials is None:
            return self._credentials
        if isinstance(credentials, Credentials):
            return credentials
        return Credentials(credentials)

    # -- retry policy --------------------------------------------------------

    def _jitter(self, delay: float) -> float:
        if delay <= 0:
            return delay
        half = delay / 2
        return half + self._rand() * half

    def _backoff_for(self, attempt: int, retry_after: float | None) -> float:
        delay = self._backoff
        for _ in range(attempt):
            if delay >= self._max_backoff:
                break
            delay *= 2
        delay = min(delay, self._max_backoff)
        if retry_after is not None:
            delay = retry_after if retry_after >= delay else max(self._jitter(delay), retry_after)
        else:
            delay = self._jitter(delay)
        return min(delay, MAX_RETRY_DELAY)

    @staticmethod
    def _should_retry(response: _Response) -> bool:
        if response.headers.get("location"):
            return False
        payload = _problem_payload(response.body)
        if payload is not None and "call_id" in payload:
            return False
        if response.status == HTTPStatus.TOO_MANY_REQUESTS:
            type_uri = payload.get("type") if payload is not None else None
            if isinstance(type_uri, str):
                return type_uri.rstrip("/").rsplit("/", 1)[-1] != "budget_exceeded"
            return True
        return response.status >= 500

    @staticmethod
    def _retryable_error(exc: GearboxError) -> bool:
        if isinstance(exc, ResponseError):
            return False
        if isinstance(exc, TransportError):
            return _retryable_transport_error(exc.cause)
        return exc.status == HTTPStatus.TOO_MANY_REQUESTS or exc.status >= 500

    def _retry_delay(self, exc: GearboxError, delay: float) -> float:
        if exc.retry_after is not None and exc.retry_after > 0:
            return min(exc.retry_after, MAX_RETRY_DELAY)
        return self._jitter(delay)

    @staticmethod
    def _bounded_delay(delay: float, deadline_at: float | None) -> float:
        if deadline_at is None:
            return delay
        remaining = deadline_at - time.monotonic()
        if remaining <= 0:
            return 0.0
        return min(delay, remaining)

    # -- decoding ------------------------------------------------------------

    def _read_response(
        self,
        response: httpx.Response,
        *,
        deadline_at: float | None = None,
        accept_late_response: bool = False,
    ) -> _Response:
        chunks: list[bytes] = []
        total = 0
        try:
            for chunk in response.iter_bytes():
                if (
                    deadline_at is not None
                    and not accept_late_response
                    and time.monotonic() >= deadline_at
                ):
                    raise WaitTimeoutError("request reached its deadline")
                total += len(chunk)
                if total > self._max_response_bytes:
                    raise ResponseCapError(
                        f"response exceeds the {self._max_response_bytes}-byte limit; "
                        "raise max_response_bytes"
                    )
                chunks.append(chunk)
        except httpx.HTTPError as exc:
            if response.status_code >= 400:
                # This read is the retry probe: a failure to read the error
                # response is returned, never treated as permission to retry.
                raise ResponseError(f"reading the error response failed: {exc}") from exc
            raise
        return _Response(
            status=response.status_code, headers=response.headers, body=b"".join(chunks)
        )

    def _problem(self, response: _Response) -> GearboxError:
        payload: dict[str, Any] = {}
        if response.body:
            try:
                parsed = json.loads(response.body)
            except (ValueError, UnicodeDecodeError):
                parsed = None
            if isinstance(parsed, dict):
                payload = parsed
        return decode_problem_payload(
            payload,
            status=response.status,
            location=response.headers.get("location"),
            retry_after=parse_retry_after(response.headers.get("retry-after")),
        )

    def _decode(self, model_type: type[_ModelT], response: _Response) -> _ModelT:
        try:
            return model_type.model_validate_json(response.body)
        except ValidationError as exc:
            raise _decode_error(exc) from exc

    def _call(self, response: _Response, *, allowed: tuple[int, ...]) -> Call:
        if response.status in allowed:
            return self._decode(Call, response)
        raise self._problem(response)

    def _page(self, model_type: type[_ModelT], response: _Response) -> _ModelT:
        if response.status == HTTPStatus.OK:
            return self._decode(model_type, response)
        raise self._problem(response)

    # -- request construction ------------------------------------------------

    def _call_query(
        self,
        *,
        caller: str | None,
        from_: datetime | date | str | None,
        to: datetime | date | str | None,
        alias: str | None,
        family: str | None,
        version: str | None,
        provider: str | None,
        state: CallState | str | None,
        tags: list[str] | None,
        cursor: str | None,
        limit: int | None,
    ) -> list[tuple[str, str]]:
        items: list[tuple[str, str]] = []
        if caller:
            items.append(("caller", caller))
        if from_ is not None:
            items.append(("from", _format_time(from_)))
        if to is not None:
            items.append(("to", _format_time(to)))
        if alias:
            items.append(("alias", alias))
        if family:
            items.append(("family", family))
        if version:
            items.append(("version", version))
        if provider:
            items.append(("provider", provider))
        if state is not None:
            items.append(("state", str(state)))
        for tag in tags or ():
            items.append(("tag", tag))
        if cursor:
            items.append(("cursor", cursor))
        if limit is not None:
            items.append(("limit", str(limit)))
        return items

    def _usage_query(
        self,
        *,
        caller: str | None,
        from_: datetime | date | str | None,
        to: datetime | date | str | None,
        alias: str | None,
        family: str | None,
        version: str | None,
        provider: str | None,
        tags: list[str] | None,
    ) -> list[tuple[str, str]]:
        items: list[tuple[str, str]] = []
        if caller:
            items.append(("caller", caller))
        if from_ is not None:
            items.append(("from", _format_time(from_)))
        if to is not None:
            items.append(("to", _format_time(to)))
        if alias:
            items.append(("alias", alias))
        if family:
            items.append(("family", family))
        if version:
            items.append(("version", version))
        if provider:
            items.append(("provider", provider))
        for tag in tags or ():
            items.append(("tag", tag))
        return items


class Client(_BaseClient):
    """The synchronous Gearbox client. It is safe for concurrent use."""

    def __init__(
        self,
        base_url: str,
        token: TokenSource,
        *,
        credentials: Mapping[str, Credential] | Credentials | None = None,
        retries: int = DEFAULT_RETRIES,
        backoff: float = DEFAULT_BACKOFF,
        max_backoff: float = DEFAULT_MAX_BACKOFF,
        poll: float = DEFAULT_POLL,
        max_poll: float = DEFAULT_MAX_POLL,
        max_response_bytes: int = DEFAULT_MAX_RESPONSE_BYTES,
        timeout: httpx.Timeout | float | None = DEFAULT_HTTP_TIMEOUT,
        transport: httpx.BaseTransport | None = None,
        user_agent: str = USER_AGENT,
    ) -> None:
        super().__init__(
            base_url,
            token,
            credentials=credentials,
            retries=retries,
            backoff=backoff,
            max_backoff=max_backoff,
            poll=poll,
            max_poll=max_poll,
            max_response_bytes=max_response_bytes,
            timeout=timeout,
            user_agent=user_agent,
        )
        self._source = normalize_token_source(token)
        self._http = httpx.Client(transport=transport, timeout=timeout, follow_redirects=False)
        self._sleep: Callable[[float], None] = time.sleep

    # -- transport -----------------------------------------------------------

    def _send_once(
        self,
        method: str,
        url: str,
        body: bytes | None,
        headers: Mapping[str, str],
        timeout: httpx.Timeout | float | None,
        *,
        deadline_at: float | None = None,
        accept_late_response: bool = False,
    ) -> _Response:
        request = self._http.build_request(
            method, url, content=body, headers=headers, timeout=timeout
        )
        try:
            response = self._http.send(request, stream=True)
            try:
                return self._read_response(
                    response,
                    deadline_at=deadline_at,
                    accept_late_response=accept_late_response,
                )
            finally:
                response.close()
        except httpx.HTTPError as exc:
            raise TransportError(f"{method} {url}: {exc}", cause=exc) from exc

    def _request(
        self,
        method: str,
        url: str,
        *,
        body: bytes | None = None,
        extra_headers: Mapping[str, str] | None = None,
        idempotency_key: str | None = None,
        timeout: httpx.Timeout | float | None = None,
        deadline_at: float | None = None,
        budget: _AttemptBudget | None = None,
        accept_late_response: bool = False,
    ) -> _Response:
        retryable = _retryable_request(method, idempotency_key)
        resolved_timeout = self._timeout if timeout is None else timeout
        attempt = 0
        while True:
            if budget is not None and not budget.take():
                raise WaitTimeoutError(f"wait_call stopped after {budget.total} attempts")
            if deadline_at is not None and time.monotonic() >= deadline_at:
                raise WaitTimeoutError("wait_call reached its deadline")
            token = resolve_token(self._source)
            headers = self._headers(
                token, body=body, idempotency_key=idempotency_key, extra=extra_headers
            )
            try:
                response = self._send_once(
                    method,
                    url,
                    body,
                    headers,
                    _cap_timeout(
                        resolved_timeout,
                        deadline_at,
                        accept_late_response=accept_late_response,
                    ),
                    deadline_at=deadline_at,
                    accept_late_response=accept_late_response,
                )
            except TransportError as exc:
                if attempt >= self._retries or not retryable or not self._retryable_error(exc):
                    raise
                if budget is not None and budget.remaining == 0:
                    raise
                self._sleep(self._bounded_delay(self._backoff_for(attempt, None), deadline_at))
                attempt += 1
                continue
            if self._should_retry(response) and retryable and attempt < self._retries:
                if budget is not None and budget.remaining == 0:
                    return response
                delay = self._backoff_for(
                    attempt, parse_retry_after(response.headers.get("retry-after"))
                )
                self._sleep(self._bounded_delay(delay, deadline_at))
                attempt += 1
                continue
            return response

    # -- Calls ---------------------------------------------------------------

    def create_call(
        self,
        request: CallRequest | Mapping[str, Any],
        *,
        idempotency_key: str | None = None,
        credentials: Mapping[str, Credential] | Credentials | None = None,
        deadline_at: float | None = None,
    ) -> CreateResult:
        """Accept a Call.

        A UUIDv4 key is generated when none is supplied. It is returned on the
        result and attached to any exception raised after it is generated, so a
        retry or a restarted worker can reuse it.
        """
        if _is_stream_delivery(request):
            raise ValueError("delivery 'stream' needs stream_call")
        key = idempotency_key or new_idempotency_key()
        try:
            model = _coerce_request(request)
            if model.delivery == CallRequestDelivery.STREAM:
                raise ValueError("delivery 'stream' needs stream_call")
            body = _encode_request(model)
            header = self._credentials_for(credentials).header()
            extra = {"Gearbox-Credentials": header} if header else None
            wait_seconds: float | None = model.wait_seconds
            if wait_seconds is None and str(model.delivery) == "sync":
                wait_seconds = DEFAULT_SYNC_WAIT_SECONDS
            response = self._request(
                "POST",
                self._url("v1", "calls"),
                body=body,
                extra_headers=extra,
                idempotency_key=key,
                timeout=_timeout_for_wait(self._timeout, wait_seconds),
                deadline_at=deadline_at,
                accept_late_response=True,
            )
            call = self._call(response, allowed=(HTTPStatus.OK, HTTPStatus.ACCEPTED))
        except BaseException as exc:
            _attach_key(exc, key)
            raise
        return CreateResult(call=call, idempotency_key=key, status_code=response.status)

    def stream_call(
        self,
        request: CallRequest | Mapping[str, Any],
        *,
        idempotency_key: str | None = None,
        credentials: Mapping[str, Credential] | Credentials | None = None,
        deadline_at: float | None = None,
    ) -> CallStream:
        """Open a stream for a Call; the request is sent when the stream is entered.

        ``deadline_at`` is an absolute ``time.monotonic()`` instant that bounds
        opening the stream (connect, write and response headers); the body read
        keeps the 45-second idle bound. For a total deadline use ``abort()``
        (sync) or ``asyncio.timeout`` with ``aclose()`` (async); ``None`` means
        no deadline.
        """
        key = idempotency_key or new_idempotency_key()
        try:
            model = _coerce_request(request).model_copy(
                update={"delivery": CallRequestDelivery.STREAM}
            )
            body = _encode_request(model)
            header = self._credentials_for(credentials).header()
            extra = {"Gearbox-Credentials": header} if header else None
        except BaseException as exc:
            _attach_key(exc, key)
            raise
        url = self._url("v1", "calls")

        def open_response() -> httpx.Response:
            token = resolve_token(self._source)
            headers = self._headers(
                token,
                body=body,
                idempotency_key=key,
                extra=extra,
                accept="text/event-stream",
            )
            return self._stream_response("POST", url, body, headers, deadline_at=deadline_at)

        return CallStream(
            open_response,
            idempotency_key=key,
            call_id=None,
            cursor=None,
            max_response_bytes=self._max_response_bytes,
        )

    def attach_stream(
        self,
        call_id: str,
        *,
        after: str | None = None,
        deadline_at: float | None = None,
    ) -> CallStream:
        """Attach to an existing Call's stream, resuming after a cursor when given.

        ``deadline_at`` is an absolute ``time.monotonic()`` instant that bounds
        opening the stream (connect, write and response headers); the body read
        keeps the 45-second idle bound. For a total deadline use ``abort()``
        (sync) or ``asyncio.timeout`` with ``aclose()`` (async); ``None`` means
        no deadline.
        """
        url = self._url("v1", "calls", call_id, "events")
        cursor = after if after else None
        extra = {"Last-Event-ID": cursor} if cursor else None

        def open_response() -> httpx.Response:
            token = resolve_token(self._source)
            headers = self._headers(
                token,
                body=None,
                idempotency_key=None,
                extra=extra,
                accept="text/event-stream",
            )
            return self._stream_response("GET", url, None, headers, deadline_at=deadline_at)

        return CallStream(
            open_response,
            idempotency_key=None,
            call_id=call_id,
            cursor=cursor,
            max_response_bytes=self._max_response_bytes,
        )

    def _stream_response(
        self,
        method: str,
        url: str,
        body: bytes | None,
        headers: Mapping[str, str],
        *,
        deadline_at: float | None = None,
    ) -> httpx.Response:
        request = self._http.build_request(
            method,
            url,
            content=body,
            headers=headers,
            timeout=_cap_timeout(_stream_timeout(self._timeout), deadline_at),
        )
        try:
            response = self._http.send(request, stream=True)
        except (httpx.ReadTimeout, httpx.ReadError, httpx.RemoteProtocolError) as exc:
            raise StreamInterruptedError(f"{method} {url}: {exc}", cause=exc) from exc
        except httpx.HTTPError as exc:
            raise TransportError(f"{method} {url}: {exc}", cause=exc) from exc
        if response.status_code != HTTPStatus.OK:
            try:
                error_response = self._read_response(response)
                raise self._problem(error_response)
            finally:
                response.close()
        _restore_stream_read_timeout(request)
        return response

    def get_call(
        self,
        call_id: str,
        *,
        content: bool = False,
        on_behalf_of: str | None = None,
    ) -> Call:
        """Read one Call, optionally through the Caller's content Reader."""
        return self._get_call(call_id, content=content, on_behalf_of=on_behalf_of)

    def _get_call(
        self,
        call_id: str,
        *,
        content: bool = False,
        on_behalf_of: str | None = None,
        deadline_at: float | None = None,
        budget: _AttemptBudget | None = None,
    ) -> Call:
        url = self._url("v1", "calls", call_id)
        if content:
            url += "?content=true"
        extra = {"On-Behalf-Of": on_behalf_of} if on_behalf_of else None
        response = self._request(
            "GET", url, extra_headers=extra, deadline_at=deadline_at, budget=budget
        )
        return self._call(response, allowed=(HTTPStatus.OK,))

    def wait_call(
        self,
        call_id: str,
        *,
        max_attempts: int | None = None,
        deadline: datetime | float | None = None,
    ) -> Call:
        """Poll a Call until it reaches a terminal state.

        Transient transport failures and 429/5xx problems are retried; a TLS or
        DNS failure, a token-source error, a 3xx, the response-cap error and a
        decode error on a complete body end the wait at once. A server
        ``Retry-After`` is honoured exactly and the client's own backoff is
        jittered.

        ``max_attempts`` bounds the HTTP attempts, including a GET's own
        transport retries. ``deadline`` is a number of seconds from now or an
        absolute ``datetime``; it also caps each GET's read timeout. Either
        bound raises ``WaitTimeoutError``.
        """
        deadline_at = _deadline_at(deadline)
        delay = self._poll
        budget = _AttemptBudget(max_attempts) if max_attempts is not None else None
        while True:
            if budget is not None and budget.remaining <= 0:
                raise WaitTimeoutError(f"wait_call stopped after {budget.total} attempts")
            if deadline_at is not None and time.monotonic() >= deadline_at:
                raise WaitTimeoutError("wait_call reached its deadline")
            try:
                call = self._get_call(call_id, deadline_at=deadline_at, budget=budget)
            except GearboxError as exc:
                if not self._retryable_error(exc):
                    raise
                self._sleep(self._bounded_delay(self._retry_delay(exc, delay), deadline_at))
                delay = _next_delay(delay, self._max_poll)
                continue
            if call.state.terminal():
                return call
            self._sleep(self._bounded_delay(self._jitter(delay), deadline_at))
            delay = _next_delay(delay, self._max_poll)

    def run(
        self,
        request: CallRequest | Mapping[str, Any],
        *,
        idempotency_key: str | None = None,
        credentials: Mapping[str, Credential] | Credentials | None = None,
    ) -> CreateResult:
        """Accept a Call and follow it to a terminal state.

        A ``failed`` Call is returned, not raised: its ``error`` is the typed
        exception the same problem would raise on a request. A failed sync wait
        that names its accepted Call (503 ``unavailable`` with ``call_id`` and
        ``Location``) is polled rather than returned as an error. The returned
        ``status_code`` is ``200`` on both wait paths.
        """
        if _is_stream_delivery(request):
            raise ValueError("delivery 'stream' needs stream_call")
        try:
            result = self.create_call(
                request, idempotency_key=idempotency_key, credentials=credentials
            )
        except GearboxError as exc:
            if (
                exc.status == HTTPStatus.SERVICE_UNAVAILABLE
                and exc.problem_type == "unavailable"
                and exc.call_id
                and exc.location
            ):
                key = exc.idempotency_key or idempotency_key or ""
                try:
                    call = self.wait_call(exc.call_id)
                except BaseException as wait_exc:
                    _attach_key(wait_exc, key)
                    raise
                return CreateResult(call=call, idempotency_key=key, status_code=int(HTTPStatus.OK))
            raise
        if result.call.state.terminal():
            return result
        try:
            call = self.wait_call(result.call.id)
        except BaseException as exc:
            _attach_key(exc, result.idempotency_key)
            raise
        return CreateResult(
            call=call,
            idempotency_key=result.idempotency_key,
            status_code=int(HTTPStatus.OK),
        )

    def cancel_call(self, call_id: str) -> Call:
        """Record a cancel intent for one Call. A terminal Call is unchanged."""
        response = self._request("DELETE", self._url("v1", "calls", call_id))
        return self._call(response, allowed=(HTTPStatus.OK,))

    def list_calls(
        self,
        *,
        caller: str | None = None,
        from_: datetime | date | str | None = None,
        to: datetime | date | str | None = None,
        alias: str | None = None,
        family: str | None = None,
        version: str | None = None,
        provider: str | None = None,
        state: CallState | str | None = None,
        tags: list[str] | None = None,
        cursor: str | None = None,
        limit: int | None = None,
    ) -> CallList:
        """Return one page of the Caller's Calls, newest first."""
        query = self._query(
            self._call_query(
                caller=caller,
                from_=from_,
                to=to,
                alias=alias,
                family=family,
                version=version,
                provider=provider,
                state=state,
                tags=tags,
                cursor=cursor,
                limit=limit,
            )
        )
        response = self._request("GET", self._url("v1", "calls") + query)
        return self._page(CallList, response)

    def iter_calls(
        self,
        *,
        caller: str | None = None,
        from_: datetime | date | str | None = None,
        to: datetime | date | str | None = None,
        alias: str | None = None,
        family: str | None = None,
        version: str | None = None,
        provider: str | None = None,
        state: CallState | str | None = None,
        tags: list[str] | None = None,
        cursor: str | None = None,
        limit: int | None = None,
    ) -> Iterator[Call]:
        """Follow the cursor and yield every Call. A repeated cursor is an error."""
        seen: set[str] = {cursor} if cursor else set()
        while True:
            page = self.list_calls(
                caller=caller,
                from_=from_,
                to=to,
                alias=alias,
                family=family,
                version=version,
                provider=provider,
                state=state,
                tags=tags,
                cursor=cursor,
                limit=limit,
            )
            yield from page.calls
            if not page.next:
                return
            if page.next in seen:
                raise ResponseError(f"the Calls cursor repeated: {page.next!r}")
            seen.add(page.next)
            cursor = page.next

    def usage(
        self,
        *,
        caller: str | None = None,
        from_: datetime | date | str | None = None,
        to: datetime | date | str | None = None,
        alias: str | None = None,
        family: str | None = None,
        version: str | None = None,
        provider: str | None = None,
        tags: list[str] | None = None,
    ) -> UsageReport:
        """Return the Caller's cost and token totals per UTC day."""
        query = self._query(
            self._usage_query(
                caller=caller,
                from_=from_,
                to=to,
                alias=alias,
                family=family,
                version=version,
                provider=provider,
                tags=tags,
            )
        )
        response = self._request("GET", self._url("v1", "usage") + query)
        return self._page(UsageReport, response)

    def session_calls(
        self,
        session_id: str,
        *,
        limit: int | None = None,
        after: str | None = None,
    ) -> SessionCalls:
        """Return one page of a Session's Calls."""
        items: list[tuple[str, str]] = []
        if limit is not None:
            items.append(("limit", str(limit)))
        if after:
            items.append(("after", after))
        response = self._request(
            "GET", self._url("v1", "sessions", session_id, "calls") + self._query(items)
        )
        return self._page(SessionCalls, response)

    def aliases(self) -> AliasesView:
        """Return the Aliases, Selectors and targets this Caller may use."""
        response = self._request("GET", self._url("v1", "aliases"))
        return self._page(AliasesView, response)

    def refresh_credential(
        self,
        provider: str,
        credentials: Mapping[str, Credential] | Credentials,
    ) -> None:
        """Store a Caller-scoped credential used by queued and waiting Calls."""
        if not provider:
            raise ValueError("gearbox: provider is empty")
        creds = credentials if isinstance(credentials, Credentials) else Credentials(credentials)
        if len(creds) != 1 or provider not in creds:
            raise ValueError(
                f"gearbox: a credential refresh for {provider!r} carries exactly one "
                f"{provider!r} credential"
            )
        header = creds.header()
        response = self._request(
            "PUT",
            self._url("v1", "credentials", provider),
            extra_headers={"Gearbox-Credentials": header},
        )
        if response.status != HTTPStatus.NO_CONTENT:
            raise self._problem(response)

    def get_session(self, session_id: str) -> Session:
        """Summarise a Session: per-state counts and its total charge."""
        response = self._request("GET", self._url("v1", "sessions", session_id))
        return self._page(Session, response)

    def cancel_session(self, session_id: str, *, max_pages: int = 100) -> SessionCancel:
        """Cancel every non-terminal Call of a Session, repeating until done."""
        total = SessionCancel(cancelled=0, calls=[], more=False)
        index: dict[str, int] = {}
        for _ in range(max(1, max_pages)):
            response = self._request("DELETE", self._url("v1", "sessions", session_id, "calls"))
            batch = self._page(SessionCancel, response)
            total.cancelled += batch.cancelled
            for call in batch.calls:
                if call.id in index:
                    total.calls[index[call.id]] = call
                else:
                    index[call.id] = len(total.calls)
                    total.calls.append(call)
            total.more = batch.more
            if not batch.more:
                return total
        raise CancelSessionIncompleteError(total)

    # -- lifecycle -----------------------------------------------------------

    def close(self) -> None:
        """Close the underlying HTTP connection pool."""
        self._http.close()

    def __enter__(self) -> Client:
        return self

    def __exit__(self, *exc_info: object) -> None:
        self.close()


class AsyncClient(_BaseClient):
    """The asynchronous Gearbox client, with the synchronous client's surface."""

    def __init__(
        self,
        base_url: str,
        token: AsyncTokenSource,
        *,
        credentials: Mapping[str, Credential] | Credentials | None = None,
        retries: int = DEFAULT_RETRIES,
        backoff: float = DEFAULT_BACKOFF,
        max_backoff: float = DEFAULT_MAX_BACKOFF,
        poll: float = DEFAULT_POLL,
        max_poll: float = DEFAULT_MAX_POLL,
        max_response_bytes: int = DEFAULT_MAX_RESPONSE_BYTES,
        timeout: httpx.Timeout | float | None = DEFAULT_HTTP_TIMEOUT,
        transport: httpx.AsyncBaseTransport | None = None,
        user_agent: str = USER_AGENT,
    ) -> None:
        super().__init__(
            base_url,
            token,
            credentials=credentials,
            retries=retries,
            backoff=backoff,
            max_backoff=max_backoff,
            poll=poll,
            max_poll=max_poll,
            max_response_bytes=max_response_bytes,
            timeout=timeout,
            user_agent=user_agent,
        )
        self._source = normalize_async_token_source(token)
        self._http = httpx.AsyncClient(transport=transport, timeout=timeout, follow_redirects=False)
        self._async_sleep: Callable[[float], Any] = asyncio.sleep

    # -- transport -----------------------------------------------------------

    async def _send_once(
        self,
        method: str,
        url: str,
        body: bytes | None,
        headers: Mapping[str, str],
        timeout: httpx.Timeout | float | None,
        *,
        deadline_at: float | None = None,
        accept_late_response: bool = False,
    ) -> _Response:
        request = self._http.build_request(
            method, url, content=body, headers=headers, timeout=timeout
        )
        try:
            response = await self._http.send(request, stream=True)
            try:
                chunks: list[bytes] = []
                total = 0
                try:
                    async for chunk in response.aiter_bytes():
                        if (
                            deadline_at is not None
                            and not accept_late_response
                            and time.monotonic() >= deadline_at
                        ):
                            raise WaitTimeoutError("request reached its deadline")
                        total += len(chunk)
                        if total > self._max_response_bytes:
                            raise ResponseCapError(
                                f"response exceeds the {self._max_response_bytes}-byte limit; "
                                "raise max_response_bytes"
                            )
                        chunks.append(chunk)
                except httpx.HTTPError as exc:
                    if response.status_code >= 400:
                        # This read is the retry probe: a failure to read the
                        # error response is returned, never retried.
                        raise ResponseError(f"reading the error response failed: {exc}") from exc
                    raise
                return _Response(
                    status=response.status_code,
                    headers=response.headers,
                    body=b"".join(chunks),
                )
            finally:
                await response.aclose()
        except httpx.HTTPError as exc:
            raise TransportError(f"{method} {url}: {exc}", cause=exc) from exc

    async def _request(
        self,
        method: str,
        url: str,
        *,
        body: bytes | None = None,
        extra_headers: Mapping[str, str] | None = None,
        idempotency_key: str | None = None,
        timeout: httpx.Timeout | float | None = None,
        deadline_at: float | None = None,
        budget: _AttemptBudget | None = None,
        accept_late_response: bool = False,
    ) -> _Response:
        retryable = _retryable_request(method, idempotency_key)
        resolved_timeout = self._timeout if timeout is None else timeout
        attempt = 0
        while True:
            if budget is not None and not budget.take():
                raise WaitTimeoutError(f"wait_call stopped after {budget.total} attempts")
            if deadline_at is not None and time.monotonic() >= deadline_at:
                raise WaitTimeoutError("wait_call reached its deadline")
            token = await resolve_token_async(self._source)
            headers = self._headers(
                token, body=body, idempotency_key=idempotency_key, extra=extra_headers
            )
            try:
                response = await self._send_once(
                    method,
                    url,
                    body,
                    headers,
                    _cap_timeout(
                        resolved_timeout,
                        deadline_at,
                        accept_late_response=accept_late_response,
                    ),
                    deadline_at=deadline_at,
                    accept_late_response=accept_late_response,
                )
            except TransportError as exc:
                if attempt >= self._retries or not retryable or not self._retryable_error(exc):
                    raise
                if budget is not None and budget.remaining == 0:
                    raise
                await self._async_sleep(
                    self._bounded_delay(self._backoff_for(attempt, None), deadline_at)
                )
                attempt += 1
                continue
            if self._should_retry(response) and retryable and attempt < self._retries:
                if budget is not None and budget.remaining == 0:
                    return response
                delay = self._backoff_for(
                    attempt, parse_retry_after(response.headers.get("retry-after"))
                )
                await self._async_sleep(self._bounded_delay(delay, deadline_at))
                attempt += 1
                continue
            return response

    # -- Calls ---------------------------------------------------------------

    async def create_call(
        self,
        request: CallRequest | Mapping[str, Any],
        *,
        idempotency_key: str | None = None,
        credentials: Mapping[str, Credential] | Credentials | None = None,
        deadline_at: float | None = None,
    ) -> CreateResult:
        """Accept a Call. See :meth:`Client.create_call`."""
        if _is_stream_delivery(request):
            raise ValueError("delivery 'stream' needs stream_call")
        key = idempotency_key or new_idempotency_key()
        try:
            model = _coerce_request(request)
            if model.delivery == CallRequestDelivery.STREAM:
                raise ValueError("delivery 'stream' needs stream_call")
            body = _encode_request(model)
            header = self._credentials_for(credentials).header()
            extra = {"Gearbox-Credentials": header} if header else None
            wait_seconds: float | None = model.wait_seconds
            if wait_seconds is None and str(model.delivery) == "sync":
                wait_seconds = DEFAULT_SYNC_WAIT_SECONDS
            response = await self._request(
                "POST",
                self._url("v1", "calls"),
                body=body,
                extra_headers=extra,
                idempotency_key=key,
                timeout=_timeout_for_wait(self._timeout, wait_seconds),
                deadline_at=deadline_at,
                accept_late_response=True,
            )
            call = self._call(response, allowed=(HTTPStatus.OK, HTTPStatus.ACCEPTED))
        except BaseException as exc:
            _attach_key(exc, key)
            raise
        return CreateResult(call=call, idempotency_key=key, status_code=response.status)

    def stream_call(
        self,
        request: CallRequest | Mapping[str, Any],
        *,
        idempotency_key: str | None = None,
        credentials: Mapping[str, Credential] | Credentials | None = None,
        deadline_at: float | None = None,
    ) -> AsyncCallStream:
        """Open a stream for a Call; the request is sent when the stream is entered.

        ``deadline_at`` is an absolute ``time.monotonic()`` instant that bounds
        opening the stream (connect, write and response headers); the body read
        keeps the 45-second idle bound. For a total deadline use ``abort()``
        (sync) or ``asyncio.timeout`` with ``aclose()`` (async); ``None`` means
        no deadline.
        """
        key = idempotency_key or new_idempotency_key()
        try:
            model = _coerce_request(request).model_copy(
                update={"delivery": CallRequestDelivery.STREAM}
            )
            body = _encode_request(model)
            header = self._credentials_for(credentials).header()
            extra = {"Gearbox-Credentials": header} if header else None
        except BaseException as exc:
            _attach_key(exc, key)
            raise
        url = self._url("v1", "calls")

        async def open_response() -> httpx.Response:
            token = await resolve_token_async(self._source)
            headers = self._headers(
                token,
                body=body,
                idempotency_key=key,
                extra=extra,
                accept="text/event-stream",
            )
            return await self._stream_response("POST", url, body, headers, deadline_at=deadline_at)

        return AsyncCallStream(
            open_response,
            idempotency_key=key,
            call_id=None,
            cursor=None,
            max_response_bytes=self._max_response_bytes,
        )

    def attach_stream(
        self,
        call_id: str,
        *,
        after: str | None = None,
        deadline_at: float | None = None,
    ) -> AsyncCallStream:
        """Attach to an existing Call's stream, resuming after a cursor when given.

        ``deadline_at`` is an absolute ``time.monotonic()`` instant that bounds
        opening the stream (connect, write and response headers); the body read
        keeps the 45-second idle bound. For a total deadline use ``abort()``
        (sync) or ``asyncio.timeout`` with ``aclose()`` (async); ``None`` means
        no deadline.
        """
        url = self._url("v1", "calls", call_id, "events")
        cursor = after if after else None
        extra = {"Last-Event-ID": cursor} if cursor else None

        async def open_response() -> httpx.Response:
            token = await resolve_token_async(self._source)
            headers = self._headers(
                token,
                body=None,
                idempotency_key=None,
                extra=extra,
                accept="text/event-stream",
            )
            return await self._stream_response("GET", url, None, headers, deadline_at=deadline_at)

        return AsyncCallStream(
            open_response,
            idempotency_key=None,
            call_id=call_id,
            cursor=cursor,
            max_response_bytes=self._max_response_bytes,
        )

    async def _stream_response(
        self,
        method: str,
        url: str,
        body: bytes | None,
        headers: Mapping[str, str],
        *,
        deadline_at: float | None = None,
    ) -> httpx.Response:
        request = self._http.build_request(
            method,
            url,
            content=body,
            headers=headers,
            timeout=_cap_timeout(_stream_timeout(self._timeout), deadline_at),
        )
        try:
            response = await self._http.send(request, stream=True)
        except (httpx.ReadTimeout, httpx.ReadError, httpx.RemoteProtocolError) as exc:
            raise StreamInterruptedError(f"{method} {url}: {exc}", cause=exc) from exc
        except httpx.HTTPError as exc:
            raise TransportError(f"{method} {url}: {exc}", cause=exc) from exc
        if response.status_code != HTTPStatus.OK:
            chunks: list[bytes] = []
            total = 0
            try:
                try:
                    async for chunk in response.aiter_bytes():
                        total += len(chunk)
                        if total > self._max_response_bytes:
                            raise ResponseCapError(
                                f"response exceeds the {self._max_response_bytes}-byte limit; "
                                "raise max_response_bytes"
                            )
                        chunks.append(chunk)
                except httpx.HTTPError as exc:
                    raise ResponseError(f"reading the error response failed: {exc}") from exc
                error_response = _Response(
                    status=response.status_code,
                    headers=response.headers,
                    body=b"".join(chunks),
                )
                raise self._problem(error_response)
            finally:
                await response.aclose()
        _restore_stream_read_timeout(request)
        return response

    async def get_call(
        self,
        call_id: str,
        *,
        content: bool = False,
        on_behalf_of: str | None = None,
    ) -> Call:
        """Read one Call, optionally through the Caller's content Reader."""
        return await self._get_call(call_id, content=content, on_behalf_of=on_behalf_of)

    async def _get_call(
        self,
        call_id: str,
        *,
        content: bool = False,
        on_behalf_of: str | None = None,
        deadline_at: float | None = None,
        budget: _AttemptBudget | None = None,
    ) -> Call:
        url = self._url("v1", "calls", call_id)
        if content:
            url += "?content=true"
        extra = {"On-Behalf-Of": on_behalf_of} if on_behalf_of else None
        response = await self._request(
            "GET", url, extra_headers=extra, deadline_at=deadline_at, budget=budget
        )
        return self._call(response, allowed=(HTTPStatus.OK,))

    async def wait_call(
        self,
        call_id: str,
        *,
        max_attempts: int | None = None,
        deadline: datetime | float | None = None,
    ) -> Call:
        """Poll a Call until it reaches a terminal state.

        Cancellation propagates: a cancelled task raises ``CancelledError``
        instead of polling on. See :meth:`Client.wait_call` for the bounds.
        """
        deadline_at = _deadline_at(deadline)
        delay = self._poll
        budget = _AttemptBudget(max_attempts) if max_attempts is not None else None
        while True:
            if budget is not None and budget.remaining <= 0:
                raise WaitTimeoutError(f"wait_call stopped after {budget.total} attempts")
            if deadline_at is not None and time.monotonic() >= deadline_at:
                raise WaitTimeoutError("wait_call reached its deadline")
            try:
                call = await self._get_call(call_id, deadline_at=deadline_at, budget=budget)
            except GearboxError as exc:
                if not self._retryable_error(exc):
                    raise
                await self._async_sleep(
                    self._bounded_delay(self._retry_delay(exc, delay), deadline_at)
                )
                delay = _next_delay(delay, self._max_poll)
                continue
            if call.state.terminal():
                return call
            await self._async_sleep(self._bounded_delay(self._jitter(delay), deadline_at))
            delay = _next_delay(delay, self._max_poll)

    async def run(
        self,
        request: CallRequest | Mapping[str, Any],
        *,
        idempotency_key: str | None = None,
        credentials: Mapping[str, Credential] | Credentials | None = None,
    ) -> CreateResult:
        """Accept a Call and follow it to a terminal state."""
        if _is_stream_delivery(request):
            raise ValueError("delivery 'stream' needs stream_call")
        try:
            result = await self.create_call(
                request, idempotency_key=idempotency_key, credentials=credentials
            )
        except GearboxError as exc:
            if (
                exc.status == HTTPStatus.SERVICE_UNAVAILABLE
                and exc.problem_type == "unavailable"
                and exc.call_id
                and exc.location
            ):
                key = exc.idempotency_key or idempotency_key or ""
                try:
                    call = await self.wait_call(exc.call_id)
                except BaseException as wait_exc:
                    _attach_key(wait_exc, key)
                    raise
                return CreateResult(call=call, idempotency_key=key, status_code=int(HTTPStatus.OK))
            raise
        if result.call.state.terminal():
            return result
        try:
            call = await self.wait_call(result.call.id)
        except BaseException as exc:
            _attach_key(exc, result.idempotency_key)
            raise
        return CreateResult(
            call=call,
            idempotency_key=result.idempotency_key,
            status_code=int(HTTPStatus.OK),
        )

    async def cancel_call(self, call_id: str) -> Call:
        """Record a cancel intent for one Call."""
        response = await self._request("DELETE", self._url("v1", "calls", call_id))
        return self._call(response, allowed=(HTTPStatus.OK,))

    async def list_calls(
        self,
        *,
        caller: str | None = None,
        from_: datetime | date | str | None = None,
        to: datetime | date | str | None = None,
        alias: str | None = None,
        family: str | None = None,
        version: str | None = None,
        provider: str | None = None,
        state: CallState | str | None = None,
        tags: list[str] | None = None,
        cursor: str | None = None,
        limit: int | None = None,
    ) -> CallList:
        """Return one page of the Caller's Calls, newest first."""
        query = self._query(
            self._call_query(
                caller=caller,
                from_=from_,
                to=to,
                alias=alias,
                family=family,
                version=version,
                provider=provider,
                state=state,
                tags=tags,
                cursor=cursor,
                limit=limit,
            )
        )
        response = await self._request("GET", self._url("v1", "calls") + query)
        return self._page(CallList, response)

    async def iter_calls(
        self,
        *,
        caller: str | None = None,
        from_: datetime | date | str | None = None,
        to: datetime | date | str | None = None,
        alias: str | None = None,
        family: str | None = None,
        version: str | None = None,
        provider: str | None = None,
        state: CallState | str | None = None,
        tags: list[str] | None = None,
        cursor: str | None = None,
        limit: int | None = None,
    ) -> AsyncIterator[Call]:
        """Follow the cursor and yield every Call. A repeated cursor is an error."""
        seen: set[str] = {cursor} if cursor else set()
        while True:
            page = await self.list_calls(
                caller=caller,
                from_=from_,
                to=to,
                alias=alias,
                family=family,
                version=version,
                provider=provider,
                state=state,
                tags=tags,
                cursor=cursor,
                limit=limit,
            )
            for call in page.calls:
                yield call
            if not page.next:
                return
            if page.next in seen:
                raise ResponseError(f"the Calls cursor repeated: {page.next!r}")
            seen.add(page.next)
            cursor = page.next

    async def usage(
        self,
        *,
        caller: str | None = None,
        from_: datetime | date | str | None = None,
        to: datetime | date | str | None = None,
        alias: str | None = None,
        family: str | None = None,
        version: str | None = None,
        provider: str | None = None,
        tags: list[str] | None = None,
    ) -> UsageReport:
        """Return the Caller's cost and token totals per UTC day."""
        query = self._query(
            self._usage_query(
                caller=caller,
                from_=from_,
                to=to,
                alias=alias,
                family=family,
                version=version,
                provider=provider,
                tags=tags,
            )
        )
        response = await self._request("GET", self._url("v1", "usage") + query)
        return self._page(UsageReport, response)

    async def session_calls(
        self,
        session_id: str,
        *,
        limit: int | None = None,
        after: str | None = None,
    ) -> SessionCalls:
        """Return one page of a Session's Calls."""
        items: list[tuple[str, str]] = []
        if limit is not None:
            items.append(("limit", str(limit)))
        if after:
            items.append(("after", after))
        response = await self._request(
            "GET", self._url("v1", "sessions", session_id, "calls") + self._query(items)
        )
        return self._page(SessionCalls, response)

    async def aliases(self) -> AliasesView:
        """Return the Aliases, Selectors and targets this Caller may use."""
        response = await self._request("GET", self._url("v1", "aliases"))
        return self._page(AliasesView, response)

    async def refresh_credential(
        self,
        provider: str,
        credentials: Mapping[str, Credential] | Credentials,
    ) -> None:
        """Store a Caller-scoped credential used by queued and waiting Calls."""
        if not provider:
            raise ValueError("gearbox: provider is empty")
        creds = credentials if isinstance(credentials, Credentials) else Credentials(credentials)
        if len(creds) != 1 or provider not in creds:
            raise ValueError(
                f"gearbox: a credential refresh for {provider!r} carries exactly one "
                f"{provider!r} credential"
            )
        header = creds.header()
        response = await self._request(
            "PUT",
            self._url("v1", "credentials", provider),
            extra_headers={"Gearbox-Credentials": header},
        )
        if response.status != HTTPStatus.NO_CONTENT:
            raise self._problem(response)

    async def get_session(self, session_id: str) -> Session:
        """Summarise a Session: per-state counts and its total charge."""
        response = await self._request("GET", self._url("v1", "sessions", session_id))
        return self._page(Session, response)

    async def cancel_session(self, session_id: str, *, max_pages: int = 100) -> SessionCancel:
        """Cancel every non-terminal Call of a Session, repeating until done."""
        total = SessionCancel(cancelled=0, calls=[], more=False)
        index: dict[str, int] = {}
        for _ in range(max(1, max_pages)):
            response = await self._request(
                "DELETE", self._url("v1", "sessions", session_id, "calls")
            )
            batch = self._page(SessionCancel, response)
            total.cancelled += batch.cancelled
            for call in batch.calls:
                if call.id in index:
                    total.calls[index[call.id]] = call
                else:
                    index[call.id] = len(total.calls)
                    total.calls.append(call)
            total.more = batch.more
            if not batch.more:
                return total
        raise CancelSessionIncompleteError(total)

    # -- lifecycle -----------------------------------------------------------

    async def close(self) -> None:
        """Close the underlying HTTP connection pool."""
        await self._http.aclose()

    async def __aenter__(self) -> AsyncClient:
        return self

    async def __aexit__(self, *exc_info: object) -> None:
        await self.close()
