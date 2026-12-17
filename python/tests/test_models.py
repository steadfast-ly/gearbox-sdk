from __future__ import annotations

from datetime import UTC, datetime

import pytest
from pydantic import ValidationError

import gearbox
from gearbox import (
    Attempt,
    AttemptCostFlag,
    CacheMarkerTtl,
    Call,
    CallRequest,
    CallState,
    ContentBlock,
    ContentBlockType,
    GearboxError,
    MediaSource,
    MediaSourceType,
    MessageRole,
    PolicyDeniedError,
    UsageReport,
    WebhookEvent,
    WebhookEventType,
)
from gearbox._gen.models import ContentReadRole, OperatorDisable

from .conftest import call_payload, problem_payload


def test_request_models_refuse_unknown_members() -> None:
    with pytest.raises(ValidationError):
        CallRequest.model_validate(
            {
                "model": {"alias": "claude"},
                "messages": [{"role": "user", "content": [{"type": "text", "text": "hi"}]}],
                "unknown": True,
            }
        )


def test_request_models_refuse_caller_mistakes() -> None:
    base = {
        "model": {"alias": "claude"},
        "messages": [{"role": "user", "content": [{"type": "text", "text": "hi"}]}],
    }
    for change in (
        {"repairs": 4},
        {"temperature": 3},
        {"top_p": -0.1},
        {"max_tokens": 0},
        {"deadline_seconds": 0},
        {"session": ""},
        {"delivery": "later"},
        {"tool_choice": "future"},
        {"thinking": {"budget_tokens": 0}},
    ):
        with pytest.raises(ValidationError):
            CallRequest.model_validate({**base, **change})


def test_request_model_ref_is_exactly_one_shape() -> None:
    for model in (
        {"alias": "claude"},
        {"family": "claude", "version": "v1", "provider": "anthropic"},
        {"deployment": "anthropic-prod"},
    ):
        request = CallRequest(
            model=model,
            messages=[{"role": "user", "content": [{"type": "text", "text": "hi"}]}],
        )
        assert request.model_dump(mode="json", exclude_none=True)["model"] == model
    with pytest.raises(ValidationError):
        CallRequest(
            model={"alias": "claude", "family": "claude"},
            messages=[],
        )


def test_closed_request_enums_refuse_unknown_values() -> None:
    for enum, value in (
        (MessageRole, "system"),
        (ContentBlockType, "future"),
        (CacheMarkerTtl, "bogus"),
    ):
        with pytest.raises(ValueError):
            enum(value)


def test_media_source_construction_and_unknown_members() -> None:
    source = MediaSource(type=MediaSourceType.BASE64, media_type="image/png", data="aGk=")
    assert source.type == MediaSourceType.BASE64
    assert source.model_dump(mode="json", exclude_none=True) == {
        "type": "base64",
        "media_type": "image/png",
        "data": "aGk=",
    }
    with pytest.raises(ValidationError):
        MediaSource(type="base64")
    with pytest.raises(ValidationError):
        MediaSource(type="base64", media_type="image/png", unknown=True)


def test_media_source_type_is_open_and_serialised_as_sent() -> None:
    future = MediaSourceType("future")
    assert future == "future"
    assert not future.is_known()
    assert MediaSourceType.BASE64.is_known()
    assert MediaSourceType.S3.is_known()
    source = MediaSource(type=future, media_type="image/png", data="aGk=")
    assert source.type == "future"
    assert not source.type.is_known()
    assert source.model_dump(mode="json", exclude_none=True)["type"] == "future"


def test_content_block_type_stays_closed_in_models() -> None:
    with pytest.raises(ValidationError):
        ContentBlock.model_validate(
            {
                "type": "future",
                "source": {"type": "base64", "media_type": "image/png", "data": "aGk="},
            }
        )


def test_nested_content_blocks_round_trip() -> None:
    payload = {
        "model": {"alias": "claude"},
        "messages": [
            {
                "role": "user",
                "content": [
                    {
                        "type": "tool_result",
                        "tool_use_id": "tool-1",
                        "content_blocks": [
                            {
                                "type": "image",
                                "source": {
                                    "type": "base64",
                                    "media_type": "image/png",
                                    "data": "aGk=",
                                },
                            },
                            {
                                "type": "document",
                                "source": {
                                    "type": "s3",
                                    "media_type": "application/pdf",
                                    "uri": "s3://bucket/key.pdf",
                                    "version_id": "v1",
                                },
                            },
                        ],
                    }
                ],
            }
        ],
    }
    request = CallRequest.model_validate(payload)
    block = request.messages[0].content[0]
    assert block.content_blocks is not None
    assert [item.type for item in block.content_blocks] == [
        ContentBlockType.IMAGE,
        ContentBlockType.DOCUMENT,
    ]
    assert block.content_blocks[0].source is not None
    assert block.content_blocks[0].source.type == MediaSourceType.BASE64
    assert block.content_blocks[1].source is not None
    assert block.content_blocks[1].source.version_id == "v1"
    dumped = request.model_dump(mode="json", by_alias=True, exclude_none=True, exclude_unset=True)
    assert dumped == payload
    assert CallRequest.model_validate(dumped) == request


def test_call_decodes_request_unavailable() -> None:
    assert "request_unavailable" in Call.model_fields
    call = Call.model_validate(call_payload(request_unavailable=True))
    assert call.request_unavailable is True
    assert call.request is None


def test_open_response_enums_keep_unknown_values() -> None:
    call = Call.model_validate(
        call_payload(
            state="future_state",
            flags=["future_flag"],
            stop_reason="future_stop",
            extra_field={"kept": True},
        )
    )
    assert isinstance(call.state, CallState)
    assert call.state == "future_state"
    assert not call.state.is_known()
    assert not call.state.terminal()
    assert call.flags[0] == "future_flag"
    assert not call.flags[0].is_known()
    assert call.stop_reason is not None and not call.stop_reason.is_known()
    assert call.model_extra == {"extra_field": {"kept": True}}


def test_open_enum_helpers() -> None:
    assert CallState.SUCCEEDED.is_known()
    assert CallState.SUCCEEDED.terminal()
    assert CallState.FAILED.terminal()
    assert CallState.CANCELLED.terminal()
    assert not CallState.RUNNING.terminal()
    assert not CallState("future_state").terminal()
    assert CallState.known_values() == {
        "accepted",
        "running",
        "waiting",
        "succeeded",
        "failed",
        "cancelled",
    }
    assert WebhookEventType.CALL_SUCCEEDED == "call.succeeded"
    assert WebhookEventType.CALL_SUCCEEDED.is_known()


def test_the_content_read_server_gap_enum_is_open() -> None:
    assert ContentReadRole("future").is_known() is False


def test_attempt_cost_flag_unpriced_helper() -> None:
    assert gearbox.cost_unpriced(AttemptCostFlag("cost_unpriced")) == ""
    for reason in ("no_usage", "no_tier", "unplaceable_usage", "new_reason"):
        assert gearbox.cost_unpriced(f"cost_unpriced:{reason}") == reason
    for flag in ("cost_divergence", "cost_over_reservation", "cost_unbilled"):
        assert gearbox.cost_unpriced(AttemptCostFlag(flag)) is None
    assert not gearbox.cost_unpriced("cost_unbilled")
    attempt = Attempt.model_validate(
        {
            "number": 1,
            "purpose": "initial",
            "rung": 0,
            "deployment": "d",
            "state": "succeeded",
            "charge": 0,
            "cost_flags": ["cost_unpriced:new_reason"],
        }
    )
    assert attempt.cost_flags is not None
    assert gearbox.cost_unpriced(attempt.cost_flags[0]) == "new_reason"


def test_response_models_keep_unknown_fields() -> None:
    call = Call.model_validate(call_payload(future_member={"a": 1}))
    assert call.model_extra == {"future_member": {"a": 1}}


def test_failed_call_error_maps_to_the_typed_class() -> None:
    call = Call.model_validate(
        call_payload(state="failed", error=problem_payload("policy_denied", 403))
    )
    assert isinstance(call.error, PolicyDeniedError)
    assert call.error.problem_type == "policy_denied"
    assert call.error.status == 403


def test_failed_call_unknown_error_type_is_the_base_class() -> None:
    call = Call.model_validate(
        call_payload(
            state="failed",
            error={
                "type": "https://steadfast-ly.github.io/gearbox-sdk/problems/schema_rejected",
                "title": "Schema rejected",
                "status": 422,
            },
        )
    )
    assert type(call.error) is GearboxError
    assert call.error is not None
    assert call.error.problem_type == "schema_rejected"


def test_request_serialisation_uses_wire_names_and_omits_unset_defaults() -> None:
    request = CallRequest(
        model={"alias": "claude"},
        messages=[{"role": "user", "content": [{"type": "text", "text": "hi"}]}],
        delivery="async",
    )
    payload = request.model_dump(mode="json", by_alias=True, exclude_none=True, exclude_unset=True)
    assert payload == {
        "model": {"alias": "claude"},
        "messages": [{"role": "user", "content": [{"type": "text", "text": "hi"}]}],
        "delivery": "async",
    }


def test_response_aliases_round_trip_the_wire_name() -> None:
    report = UsageReport.model_validate(
        {
            "caller": "caller",
            "from": "2026-01-01T00:00:00Z",
            "to": "2026-01-02T00:00:00Z",
            "days": [],
        }
    )
    assert report.from_ == datetime(2026, 1, 1, tzinfo=UTC)
    assert report.model_dump(by_alias=True, exclude_none=True)["from"] == datetime(
        2026, 1, 1, tzinfo=UTC
    )

    event = WebhookEvent.model_validate(
        {
            "id": "11111111-1111-4111-8111-111111111111",
            "schemaVersion": 1,
            "type": "call.succeeded",
            "caller": "caller",
            "occurredAt": "2026-01-01T00:00:00Z",
            "call": call_payload(),
        }
    )
    assert event.occurred_at == datetime(2026, 1, 1, tzinfo=UTC)

    disable = OperatorDisable.model_validate(
        {
            "deployment": "d",
            "credential_revision": "r",
            "disabled_at": "2026-01-01T00:00:00Z",
            "class": "auth",
            "reason": "denied",
            "probe_due_at": "2026-01-01T01:00:00Z",
            "trial_open": False,
        }
    )
    assert disable.model_dump(by_alias=True)["class"] == "auth"
