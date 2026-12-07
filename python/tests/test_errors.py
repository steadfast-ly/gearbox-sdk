from __future__ import annotations

from datetime import UTC, datetime, timedelta
from email.utils import format_datetime

import pytest
import yaml

from gearbox import (
    PROBLEM_ERRORS,
    PROBLEM_TYPES,
    GearboxError,
    QueueFullError,
    ResponseError,
    TransportError,
    decode_problem_payload,
    parse_retry_after,
)

from .conftest import ROOT, problem_payload


def contract_problem_types() -> set[str]:
    document = yaml.safe_load((ROOT / "api" / "openapi.yaml").read_text(encoding="utf-8"))
    found: set[str] = set()

    def walk(node: object) -> None:
        if isinstance(node, dict):
            values = node.get("x-problem-types")
            if isinstance(values, list):
                found.update(str(value) for value in values)
            for value in node.values():
                walk(value)
        elif isinstance(node, list):
            for value in node:
                walk(value)

    walk(document)
    return found


def test_problem_classes_match_the_contract_exactly() -> None:
    contract = contract_problem_types()
    assert set(PROBLEM_TYPES) == contract
    assert set(PROBLEM_ERRORS) == contract
    assert all(issubclass(cls, GearboxError) for cls in PROBLEM_ERRORS.values())
    assert len({cls.__name__ for cls in PROBLEM_ERRORS.values()}) == len(contract)


def test_each_problem_type_maps_to_its_named_class() -> None:
    assert PROBLEM_ERRORS["queue_full"] is QueueFullError
    error = decode_problem_payload(problem_payload("queue_full", 429, queue_depth=12))
    assert isinstance(error, QueueFullError)
    assert error.status == 429
    assert error.problem_type == "queue_full"
    assert error.extensions["queue_depth"] == 12


def test_failed_sync_wait_carries_the_call_id_and_location() -> None:
    payload = problem_payload("unavailable", 503, call_id="call-1")
    error = decode_problem_payload(
        payload, status=503, location="/v1/calls/call-1", retry_after=2.0
    )
    assert error.problem_type == "unavailable"
    assert error.call_id == "call-1"
    assert error.location == "/v1/calls/call-1"
    assert error.retry_after == 2.0


def test_problem_type_comes_from_the_uri_suffix() -> None:
    error = decode_problem_payload(
        {
            "type": "https://example.test/problems/future_problem",
            "title": "Future",
            "status": 418,
        }
    )
    assert type(error) is GearboxError
    assert error.problem_type == "future_problem"
    assert error.is_problem("future_problem")


def test_error_rendering_does_not_include_extensions() -> None:
    error = decode_problem_payload(
        problem_payload("forbidden", 403, secret_extension="should-not-render")
    )
    assert "403" in str(error)
    assert "should-not-render" not in str(error)
    assert "should-not-render" not in repr(error)


def test_transport_and_response_errors_are_client_side() -> None:
    transport = TransportError("connection reset")
    assert transport.status == 0
    assert transport.problem_type == "transport_error"
    assert isinstance(transport, GearboxError)
    response = ResponseError("not json")
    assert response.status == 0
    assert response.problem_type == "response_error"


def test_retry_after_seconds_and_http_dates() -> None:
    assert parse_retry_after("2") == 2.0
    assert parse_retry_after("-1") == 0.0
    assert parse_retry_after("not-a-date") is None
    future = format_datetime(datetime.now(UTC) + timedelta(seconds=30), usegmt=True)
    parsed = parse_retry_after(future)
    assert parsed is not None and 25 <= parsed <= 35


def _full_problem(error_class: type[GearboxError]) -> GearboxError:
    error = error_class(
        type="https://example.test/problems/example",
        title="Example",
        status=429,
        detail="detail",
        instance="/v1/calls/1",
        extensions={"extra": "value"},
        call_id="call-1",
        location="/v1/calls/call-1",
        retry_after=2.5,
    )
    error.idempotency_key = "key-1"
    return error


@pytest.mark.parametrize(
    "error_class",
    [GearboxError, *PROBLEM_ERRORS.values()],
    ids=lambda cls: cls.__name__,
)
def test_every_problem_class_round_trips_through_pickle_and_copy(
    error_class: type[GearboxError],
) -> None:
    import copy
    import pickle

    original = _full_problem(error_class)
    restored = pickle.loads(pickle.dumps(original))
    assert type(restored) is error_class
    assert restored.__dict__ == original.__dict__
    assert str(restored) == str(original)

    shallow = copy.copy(original)
    assert type(shallow) is error_class
    assert shallow.__dict__ == original.__dict__
    deep = copy.deepcopy(original)
    assert type(deep) is error_class
    assert deep.__dict__ == original.__dict__


def test_client_side_errors_round_trip_with_cause_and_result() -> None:
    import copy
    import pickle

    from gearbox import (
        CancelSessionIncompleteError,
        ResponseCapError,
        ResponseError,
        WaitTimeoutError,
    )

    transport = TransportError("connection reset", cause=ValueError("cause"))
    transport.idempotency_key = "key-1"
    restored = pickle.loads(pickle.dumps(transport))
    assert isinstance(restored, TransportError)
    assert restored.detail == "connection reset"
    assert restored.idempotency_key == "key-1"
    assert isinstance(restored.cause, RuntimeError)
    assert "ValueError: cause" in str(restored.cause)
    assert isinstance(copy.copy(transport).cause, RuntimeError)

    for error in (
        ResponseError("bad response"),
        ResponseCapError("too large"),
        WaitTimeoutError("timed out"),
    ):
        restored = pickle.loads(pickle.dumps(error))
        assert type(restored) is type(error)
        assert restored.detail == error.detail
        assert type(copy.copy(error)) is type(error)

    incomplete = CancelSessionIncompleteError({"cancelled": 1})
    restored = pickle.loads(pickle.dumps(incomplete))
    assert isinstance(restored, GearboxError)
    assert restored.result == {"cancelled": 1}
    assert copy.copy(incomplete).result == {"cancelled": 1}


def test_transport_pickling_sanitises_the_cause_request() -> None:
    import copy
    import pickle

    import httpx

    token = "bearer-secret-token"
    credential = "credential-secret-value"
    request = httpx.Request(
        "GET",
        "https://gearbox/v1/calls",
        headers={
            "Authorization": f"Bearer {token}",
            "Gearbox-Credentials": f'anthropic="{credential}";type="api-key"',
        },
    )
    transport = TransportError(
        "connection failed", cause=httpx.ConnectError("boom", request=request)
    )

    dumped = pickle.dumps(transport)
    restored = pickle.loads(dumped)
    copies = [copy.copy(transport), copy.deepcopy(transport)]
    assert token.encode() not in dumped
    assert credential.encode() not in dumped
    for error in [restored, *copies]:
        assert isinstance(error.cause, RuntimeError)
        assert "ConnectError" in str(error.cause)
        assert token not in repr(error)
        assert credential not in repr(error)
        assert token not in repr(error.cause)
        assert credential not in repr(error.cause)
