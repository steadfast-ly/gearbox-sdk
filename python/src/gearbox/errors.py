"""Typed RFC 9457 problems and the transport failures a client reports."""

from __future__ import annotations

from collections.abc import Mapping
from datetime import UTC, datetime
from email.utils import parsedate_to_datetime
from typing import Any

from gearbox._error_base import GearboxError, _status_text
from gearbox._gen.problems import (
    PROBLEM_ERRORS,
    PROBLEM_TYPES,
    BodyTooLargeError,
    BudgetExceededError,
    CapabilityUnavailableError,
    ContextExceededError,
    CredentialExpiredError,
    CredentialHeaderTooLargeError,
    CredentialMissingError,
    ForbiddenError,
    IdempotencyConflictError,
    IdempotencyKeyMissingError,
    InternalError,
    MaxCostTooLowError,
    NotFoundError,
    OperatorHeaderInvalidError,
    OperatorNotConsoleError,
    OperatorRequiredError,
    PolicyDeniedError,
    QueueFullError,
    RateLimitedError,
    RequestInvalidError,
    SchemaInvalidError,
    SelectorUnavailableError,
    SourceUnavailableError,
    UnauthenticatedError,
    UnavailableError,
    UnsupportedError,
)

__all__ = [
    "PROBLEM_ERRORS",
    "PROBLEM_TYPES",
    "BodyTooLargeError",
    "BudgetExceededError",
    "CancelSessionIncompleteError",
    "CapabilityUnavailableError",
    "ContextExceededError",
    "CredentialExpiredError",
    "CredentialHeaderTooLargeError",
    "CredentialMissingError",
    "ForbiddenError",
    "GearboxError",
    "IdempotencyConflictError",
    "IdempotencyKeyMissingError",
    "InternalError",
    "MaxCostTooLowError",
    "NotFoundError",
    "OperatorHeaderInvalidError",
    "OperatorNotConsoleError",
    "OperatorRequiredError",
    "PolicyDeniedError",
    "QueueFullError",
    "RateLimitedError",
    "RequestInvalidError",
    "ResponseCapError",
    "ResponseError",
    "SchemaInvalidError",
    "SelectorUnavailableError",
    "SourceUnavailableError",
    "StreamInterruptedError",
    "TransportError",
    "UnauthenticatedError",
    "UnavailableError",
    "UnsupportedError",
    "WaitTimeoutError",
    "decode_problem_payload",
    "parse_retry_after",
    "problem_from_payload",
]


PROBLEM_BASE_URI = "https://steadfast-ly.github.io/gearbox-sdk/problems"
"""The documentation root the contract's problem type URIs are built from."""

_STANDARD_MEMBERS = frozenset({"type", "title", "status", "detail", "instance"})


class TransportError(GearboxError):
    """The request did not produce an HTTP response."""

    cause: BaseException | None

    def __init__(self, detail: str, *, cause: BaseException | None = None) -> None:
        self.cause = cause
        super().__init__(type="transport_error", title="Transport error", detail=detail)

    def __repr__(self) -> str:
        return f"{type(self).__name__}({self.detail!r})"


class StreamInterruptedError(TransportError):
    """A stream ended, timed out or reset before call.end or call.detached."""


class ResponseError(GearboxError):
    """The response could not be read or did not match the contract."""

    def __init__(self, detail: str) -> None:
        super().__init__(type="response_error", title="Response error", detail=detail)

    def __repr__(self) -> str:
        return f"{type(self).__name__}({self.detail!r})"


class ResponseCapError(ResponseError):
    """The response exceeded the configured ``max_response_bytes``."""


class WaitTimeoutError(GearboxError):
    """``wait_call`` reached its attempt bound or deadline."""

    def __init__(self, detail: str) -> None:
        super().__init__(type="wait_timeout", title="Wait timeout", detail=detail)


class CancelSessionIncompleteError(GearboxError):
    """A Session cancel stopped at its page bound with Calls still open.

    The partial result is on ``result``; the class is a ``GearboxError`` so a
    caller can catch every client failure in one place.
    """

    result: Any

    def __init__(self, result: Any) -> None:
        self.result = result
        super().__init__(
            type="cancel_session_incomplete",
            title="Cancel session incomplete",
            detail="the session cancel page bound was reached with Calls still open",
        )


def decode_problem_payload(
    payload: Mapping[str, Any],
    *,
    status: int = 0,
    location: str | None = None,
    retry_after: float | None = None,
) -> GearboxError:
    """Build the typed exception for a problem document."""
    type_uri = str(payload.get("type") or "")
    problem_type = type_uri.rstrip("/").rsplit("/", 1)[-1]
    error_class = PROBLEM_ERRORS.get(problem_type, GearboxError)
    extensions = {key: value for key, value in payload.items() if key not in _STANDARD_MEMBERS}
    declared_status = payload.get("status")
    if isinstance(declared_status, int) and 400 <= declared_status <= 599:
        status = declared_status
    call_id = extensions.get("call_id")
    title = payload.get("title")
    detail = payload.get("detail")
    instance = payload.get("instance")
    return error_class(
        type=type_uri,
        title=str(title) if isinstance(title, str) else _status_text(status),
        status=status,
        detail=detail if isinstance(detail, str) else None,
        instance=instance if isinstance(instance, str) else None,
        extensions=extensions,
        call_id=call_id if isinstance(call_id, str) else None,
        location=location,
        retry_after=retry_after,
    )


def problem_from_payload(payload: Mapping[str, Any]) -> GearboxError:
    """Build the exception for a failed Call's embedded problem."""
    return decode_problem_payload(payload)


def parse_retry_after(value: str | None) -> float | None:
    """Parse a Retry-After header into seconds, or return None."""
    if not value:
        return None
    text = value.strip()
    try:
        seconds = int(text)
    except ValueError:
        try:
            when = parsedate_to_datetime(text)
        except (TypeError, ValueError):
            return None
        now = datetime.now(UTC)
        if when.tzinfo is None:
            when = when.replace(tzinfo=UTC)
        return max(0.0, (when - now).total_seconds())
    return float(max(0, seconds))
