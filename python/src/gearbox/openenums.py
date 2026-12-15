"""Hand-written helpers on the generated open-enum types."""

from __future__ import annotations

_UNPRICED = "cost_unpriced"
_UNPRICED_PREFIX = f"{_UNPRICED}:"


def cost_unpriced(flag: str) -> str | None:
    """Return the reason after ``cost_unpriced:``; "" for bare, or None if not unpriced."""
    value = str(flag)
    if value == _UNPRICED:
        return ""
    if value.startswith(_UNPRICED_PREFIX):
        return value[len(_UNPRICED_PREFIX) :]
    return None


__all__ = ["cost_unpriced"]
