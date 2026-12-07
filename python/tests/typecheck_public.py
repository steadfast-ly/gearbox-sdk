"""A user-style import the mypy gate checks; pytest does not collect this file."""

from gearbox import BudgetExceededError, GearboxError, QueueFullError


def classify(error: GearboxError) -> str:
    try:
        raise error
    except QueueFullError:
        return "queue"
    except BudgetExceededError:
        return "budget"
    except GearboxError:
        return "other"
