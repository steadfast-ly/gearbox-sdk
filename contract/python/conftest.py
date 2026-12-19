"""Fail the run when the live environment is incomplete; never skip."""

from __future__ import annotations

import os

import pytest

REQUIRED = (
    "GEARBOX_URL",
    "GEARBOX_KEY_SYNC",
    "GEARBOX_KEY_BULK",
    "GEARBOX_KEY_STREAM",
    "GEARBOX_STUB_URL",
)


def pytest_collection_modifyitems(config: pytest.Config, items: list[pytest.Item]) -> None:
    # test_support.py is stub-free and runs in `contract-check` without a server.
    live = [item for item in items if item.path.name != "test_support.py"]
    if not live:
        return
    missing = [name for name in REQUIRED if not os.environ.get(name)]
    if missing:
        raise pytest.UsageError(
            "contract: set "
            + ", ".join(missing)
            + " to run the live contract suite (see contract/README.md)"
        )
