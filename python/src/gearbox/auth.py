"""Bearer-token sources, re-read for every request and retry."""

from __future__ import annotations

import inspect
from collections.abc import Awaitable, Callable
from pathlib import Path
from typing import TypeAlias

TokenSource: TypeAlias = str | Path | Callable[[], str]
AsyncTokenSource: TypeAlias = str | Path | Callable[[], str] | Callable[[], Awaitable[str]]


def static_token(token: str) -> Callable[[], str]:
    """Return a source that always answers ``token``."""

    def source() -> str:
        if not token:
            raise ValueError("gearbox: empty bearer token")
        return token

    return source


def token_file(path: str | Path) -> Callable[[], str]:
    """Return a source that reads ``path`` on every call.

    This is the projected ServiceAccount case: the kubelet rotates the file, so
    a cached token would eventually be rejected.
    """

    token_path = Path(path)

    def source() -> str:
        token = token_path.read_text(encoding="utf-8").strip()
        if not token:
            raise ValueError(f"gearbox: token file {token_path} is empty")
        return token

    return source


def normalize_token_source(token: TokenSource) -> Callable[[], str]:
    """Turn the constructor's ``token`` argument into a source."""
    if isinstance(token, Path):
        return token_file(token)
    if isinstance(token, str):
        return static_token(token)
    if callable(token):
        return token
    raise TypeError("gearbox: token must be a string, a path, or a callable")


def normalize_async_token_source(token: AsyncTokenSource) -> Callable[[], str | Awaitable[str]]:
    """Turn the async client's ``token`` argument into a source."""
    if isinstance(token, Path):
        return token_file(token)
    if isinstance(token, str):
        return static_token(token)
    if callable(token):
        return token
    raise TypeError("gearbox: token must be a string, a path, or a callable")


def resolve_token(source: Callable[[], str]) -> str:
    """Read a token for one attempt."""
    token = source()
    if inspect.isawaitable(token):
        raise TypeError("gearbox: a sync client cannot use an async token source")
    if not token:
        raise ValueError("gearbox: token source returned an empty token")
    return token


async def resolve_token_async(source: Callable[[], str | Awaitable[str]]) -> str:
    """Read a token for one attempt of an async client."""
    token = source()
    if inspect.isawaitable(token):
        token = await token
    if not token:
        raise ValueError("gearbox: token source returned an empty token")
    return token
