from __future__ import annotations

import json

import httpx

from gearbox.client import Client, _Response

from .conftest import ROOT


def test_retry_classification_matches_the_table() -> None:
    table = json.loads(
        (ROOT / "internal" / "retry" / "retryability.json").read_text(encoding="utf-8")
    )
    assert table
    for name, entry in table.items():
        payload = {
            "type": f"https://steadfast-ly.github.io/gearbox-sdk/problems/{name}",
            "title": name,
            "status": entry["status"],
        }
        response = _Response(
            status=entry["status"],
            headers=httpx.Headers({"content-type": "application/problem+json"}),
            body=json.dumps(payload).encode(),
        )
        assert Client._should_retry(response) == entry["automatic"], name
