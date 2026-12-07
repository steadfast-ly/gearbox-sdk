"""Stub-free checks of the published-example substitution."""

from __future__ import annotations

import pytest

from support import _set_pointer


def test_set_pointer_requires_a_placeholder() -> None:
    with pytest.raises(AssertionError, match="not a placeholder"):
        _set_pointer({"alias": "default"}, "/alias", "contract")
    with pytest.raises(AssertionError, match="not a placeholder"):
        _set_pointer({"items": ["fixed"]}, "/items/0", "value")


def test_set_pointer_replaces_a_placeholder() -> None:
    body: dict[str, object] = {"alias": "<string>", "items": ["<string>"]}
    _set_pointer(body, "/alias", "contract")
    _set_pointer(body, "/items/0", "marker")
    assert body == {"alias": "contract", "items": ["marker"]}
