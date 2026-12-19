"""The base class the typed problem classes and the transport errors share."""

from __future__ import annotations

from collections.abc import Mapping
from http import HTTPStatus
from typing import Any


class GearboxError(Exception):
    """One RFC 9457 problem document, or a client-side transport failure.

    The contract's problem types each have a subclass in ``gearbox.errors``,
    generated from the contract's `x-problem-types` lists, so ``isinstance``
    and ``except`` work on the stable identifier rather than on a message.
    ``problem_type`` is the URI's last segment, which is what the contract
    promises is stable.
    """

    _problem_type = ""

    status: int
    type: str
    title: str
    detail: str | None
    instance: str | None
    extensions: dict[str, Any]
    call_id: str | None
    location: str | None
    retry_after: float | None
    idempotency_key: str | None
    cursor: str | None

    def __init__(
        self,
        *,
        type: str = "",
        title: str = "",
        status: int = 0,
        detail: str | None = None,
        instance: str | None = None,
        extensions: Mapping[str, Any] | None = None,
        call_id: str | None = None,
        location: str | None = None,
        retry_after: float | None = None,
    ) -> None:
        self.type = type
        self.title = title
        self.status = status
        self.detail = detail
        self.instance = instance
        self.extensions = dict(extensions or {})
        self.call_id = call_id
        self.location = location
        self.retry_after = retry_after
        self.idempotency_key = None
        self.cursor = None
        super().__init__(self._message())

    def _message(self) -> str:
        title = self.title or _status_text(self.status)
        if self.detail:
            return f"{self.status} {title}: {self.detail}"
        return f"{self.status} {title}"

    @property
    def problem_type(self) -> str:
        """The stable suffix of the problem's type URI."""
        if self._problem_type:
            return self._problem_type
        if not self.type:
            return ""
        return self.type.rstrip("/").rsplit("/", 1)[-1]

    def is_problem(self, problem_type: str) -> bool:
        """Whether this error names ``problem_type``."""
        return self.problem_type == problem_type

    def __str__(self) -> str:
        return self._message()

    def __repr__(self) -> str:
        return (
            f"{type(self).__name__}(status={self.status!r}, "
            f"problem_type={self.problem_type!r}, call_id={self.call_id!r})"
        )

    def __reduce__(self) -> tuple[Any, tuple[Any, dict[str, Any]]]:
        state = dict(self.__dict__)
        cause = state.get("cause")
        if cause is not None:
            state["cause"] = _sanitised_cause(cause)
        return _rebuild_error, (type(self), state)


def _sanitised_cause(cause: BaseException) -> RuntimeError:
    # The original exception may hold an httpx Request with Authorization and
    # Gearbox-Credentials headers. Keep its type and message, never the objects.
    return RuntimeError(f"{type(cause).__name__}: {cause}")


def _rebuild_error(error_class: type[GearboxError], state: dict[str, Any]) -> GearboxError:
    error = error_class.__new__(error_class)
    error.__dict__.update(state)
    Exception.__init__(error, error._message())
    return error


def _status_text(status: int) -> str:
    try:
        return HTTPStatus(status).phrase
    except ValueError:
        return "Error"
