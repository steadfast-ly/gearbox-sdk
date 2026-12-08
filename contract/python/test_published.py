"""The published accept example, posted exactly as the reference's curl does."""

from __future__ import annotations

import json
import os
import time
import uuid

from support import (
    SYNC_KEY_ENV,
    marker,
    published_accept_example,
    raw_http_client,
    url,
)

CALLS = "/v1/calls"


def _headers() -> dict[str, str]:
    return {"Authorization": f"Bearer {os.environ[SYNC_KEY_ENV]}"}


def test_published_accept_example() -> None:
    example = published_accept_example(marker("published"))
    key = str(uuid.uuid4())

    with raw_http_client() as client:
        response = client.post(
            url() + CALLS,
            content=json.dumps(example).encode("utf-8"),
            headers={
                **_headers(),
                "Idempotency-Key": key,
                "Content-Type": "application/json",
            },
        )
        assert response.status_code in (200, 202), response.text
        call = response.json()
        assert call["id"]
        assert call["state"] in {"succeeded", "accepted", "running", "waiting"}

        deadline = time.monotonic() + 30.0
        while call["state"] != "succeeded":
            assert call["state"] not in {"failed", "cancelled"}, call
            assert time.monotonic() < deadline, call
            time.sleep(0.1)
            poll = client.get(url() + CALLS + "/" + call["id"], headers=_headers())
            assert poll.status_code == 200, poll.text
            call = poll.json()

        assert call["state"] == "succeeded"
