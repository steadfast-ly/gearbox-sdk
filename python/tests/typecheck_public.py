"""A user-style import the mypy gate checks; pytest does not collect this file."""

from typing import Any

from gearbox import BudgetExceededError, GearboxError, QueueFullError, StreamEventUnknown


def classify(error: GearboxError) -> str:
    try:
        raise error
    except QueueFullError:
        return "queue"
    except BudgetExceededError:
        return "budget"
    except GearboxError:
        return "other"


def describe_unknown(event: StreamEventUnknown) -> tuple[str | None, str, Any]:
    return event.id, event.type, event.data
