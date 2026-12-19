"""A user-style import the mypy gate checks; pytest does not collect this file."""

from typing import Any

from gearbox import (
    AsyncCallStream,
    BudgetExceededError,
    CallStream,
    GearboxError,
    QueueFullError,
    StreamEventModel,
    StreamEventUnknown,
)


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


def event_type(event: StreamEventModel) -> str:
    return event.type


def collect(stream: CallStream) -> list[StreamEventModel]:
    events: list[StreamEventModel] = []
    for event in stream:
        typed: StreamEventModel = event
        events.append(typed)
    return events


async def collect_async(stream: AsyncCallStream) -> list[StreamEventModel]:
    events: list[StreamEventModel] = []
    async for event in stream:
        typed: StreamEventModel = event
        events.append(typed)
    return events
