from __future__ import annotations

import json
import uuid

import httpx
import pytest

from gearbox import (
    BudgetExceededError,
    Call,
    CallRequest,
    CallState,
    Client,
    ContentBlock,
    ContentBlockType,
    GearboxError,
    IdempotencyConflictError,
    InternalError,
    MediaSource,
    MediaSourceType,
    Message,
    MessageRole,
    NotFoundError,
    QueueFullError,
    ResponseError,
    TransportError,
    UnavailableError,
    api_key,
)
from gearbox.client import _encode_request

from .conftest import (
    CALL_ID,
    call_json,
    call_payload,
    make_async_client,
    make_client,
    minimal_request,
    problem_response,
    run,
)

MEDIA_REQUEST_PAYLOAD = {
    "model": {"alias": "claude"},
    "messages": [
        {
            "role": "user",
            "content": [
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
                    },
                },
                {
                    "type": "tool_result",
                    "tool_use_id": "tool-1",
                    "content_blocks": [
                        {
                            "type": "image",
                            "source": {
                                "type": "s3",
                                "media_type": "image/jpeg",
                                "uri": "s3://bucket/img.jpg",
                                "version_id": "v1",
                            },
                        }
                    ],
                },
            ],
        }
    ],
}


def media_request() -> CallRequest:
    return CallRequest(
        model={"alias": "claude"},
        messages=[
            Message(
                role=MessageRole.USER,
                content=[
                    ContentBlock(
                        type=ContentBlockType.IMAGE,
                        source=MediaSource(
                            type=MediaSourceType.BASE64,
                            media_type="image/png",
                            data="aGk=",
                        ),
                    ),
                    ContentBlock(
                        type=ContentBlockType.DOCUMENT,
                        source=MediaSource(
                            type=MediaSourceType.S3,
                            media_type="application/pdf",
                            uri="s3://bucket/key.pdf",
                        ),
                    ),
                    ContentBlock(
                        type=ContentBlockType.TOOL_RESULT,
                        tool_use_id="tool-1",
                        content_blocks=[
                            ContentBlock(
                                type=ContentBlockType.IMAGE,
                                source=MediaSource(
                                    type=MediaSourceType.S3,
                                    media_type="image/jpeg",
                                    uri="s3://bucket/img.jpg",
                                    version_id="v1",
                                ),
                            )
                        ],
                    ),
                ],
            )
        ],
    )


def test_create_call_sends_the_contract_request() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, credentials={"anthropic": api_key("sk-ant")})
    result = client.create_call(minimal_request())

    assert result.status_code == 200
    assert result.call.state == CallState.SUCCEEDED
    request = seen[0]
    assert request.method == "POST"
    assert request.url.path == "/v1/calls"
    assert request.headers["authorization"] == "Bearer test-token"
    assert request.headers["idempotency-key"] == result.idempotency_key
    assert request.headers["gearbox-credentials"] == 'anthropic="sk-ant";type="api-key"'
    assert json.loads(request.content) == {
        "model": {"alias": "claude"},
        "messages": [{"role": "user", "content": [{"type": "text", "text": "hello"}]}],
    }


def test_encode_request_keeps_media_shapes_and_drops_unset_members() -> None:
    body = json.loads(_encode_request(media_request()))
    assert body == MEDIA_REQUEST_PAYLOAD
    content = body["messages"][0]["content"]
    assert set(content[0]["source"]) == {"type", "media_type", "data"}
    assert set(content[1]["source"]) == {"type", "media_type", "uri"}
    assert set(content[2]["content_blocks"][0]["source"]) == {
        "type",
        "media_type",
        "uri",
        "version_id",
    }


def test_create_call_sends_media_shapes() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json=call_payload())

    client = make_client(handler)
    assert client.create_call(media_request()).call.state == CallState.SUCCEEDED
    assert json.loads(seen[0].content) == MEDIA_REQUEST_PAYLOAD


def test_async_create_call_sends_media_shapes() -> None:
    async def scenario() -> None:
        seen: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(request)
            return httpx.Response(200, json=call_payload())

        client = make_async_client(handler)
        try:
            result = await client.create_call(media_request())
            assert result.call.state == CallState.SUCCEEDED
        finally:
            await client.close()
        assert json.loads(seen[0].content) == MEDIA_REQUEST_PAYLOAD

    run(scenario())


def test_the_httpx_request_does_not_render_credentials() -> None:
    seen: list[httpx.Request] = []
    secret = "super-secret-value"

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, credentials={"anthropic": api_key(secret)})
    client.create_call(minimal_request())
    assert secret in seen[0].headers["gearbox-credentials"]
    assert secret not in repr(seen[0])
    assert client._http.event_hooks["request"] == []
    assert client._http.event_hooks["response"] == []


def test_create_call_generates_a_uuid4_key() -> None:
    client = make_client(lambda request: httpx.Response(200, json=call_payload()))
    result = client.create_call(minimal_request())
    assert uuid.UUID(result.idempotency_key).version == 4


def test_create_call_reuses_a_supplied_key() -> None:
    seen: list[str] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.headers["idempotency-key"])
        return httpx.Response(200, json=call_payload())

    client = make_client(handler)
    result = client.create_call(minimal_request(), idempotency_key="caller-key")
    assert result.idempotency_key == "caller-key"
    assert seen == ["caller-key"]


def test_create_call_async_delivery_is_202() -> None:
    client = make_client(lambda request: httpx.Response(202, json=call_payload("running")))
    result = client.create_call(minimal_request())
    assert result.status_code == 202
    assert result.call.state == CallState.RUNNING


def test_create_call_attaches_the_key_to_a_problem() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return problem_response("idempotency_conflict", 409, call_id="call-1")

    client = make_client(handler)
    with pytest.raises(IdempotencyConflictError) as raised:
        client.create_call(minimal_request(), idempotency_key="caller-key")
    assert raised.value.idempotency_key == "caller-key"
    assert raised.value.status == 409
    assert raised.value.call_id == "call-1"


def test_create_call_attaches_the_key_to_a_transport_failure() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("boom", request=request)

    client = make_client(handler, retries=0)
    with pytest.raises(TransportError) as raised:
        client.create_call(minimal_request())
    assert raised.value.idempotency_key is not None


def test_create_call_attaches_the_key_to_a_validation_error() -> None:
    client = make_client(lambda request: httpx.Response(200, json=call_payload()))
    with pytest.raises(Exception) as raised:
        client.create_call({"model": {"alias": "claude"}})  # messages is required
    assert getattr(raised.value, "idempotency_key", None) is not None


def test_create_call_retries_a_transport_failure_with_one_key() -> None:
    keys: list[str] = []
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        keys.append(request.headers["idempotency-key"])
        if calls == 1:
            raise httpx.ConnectError("boom", request=request)
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, retries=1)
    result = client.create_call(minimal_request())
    assert calls == 2
    assert keys == [result.idempotency_key, result.idempotency_key]


def test_create_call_retries_a_5xx() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            return problem_response("internal", 500)
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, retries=1)
    assert client.create_call(minimal_request()).call.state == CallState.SUCCEEDED
    assert calls == 2


def test_budget_exceeded_is_not_retried() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return problem_response("budget_exceeded", 429, headers={"retry-after": "2"})

    client = make_client(handler, retries=2)
    sleeps: list[float] = []
    client._sleep = sleeps.append
    with pytest.raises(BudgetExceededError):
        client.create_call(minimal_request())
    assert calls == 1
    assert sleeps == []


def test_queue_full_is_retried_with_retry_after() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            return problem_response("queue_full", 429, headers={"retry-after": "2"})
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, retries=1)
    sleeps: list[float] = []
    client._sleep = sleeps.append
    assert client.create_call(minimal_request()).call.state == CallState.SUCCEEDED
    assert calls == 2
    assert sleeps == [2.0]


def test_get_call_content_and_on_behalf_of() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json=call_payload())

    client = make_client(handler)
    call = client.get_call(CALL_ID, content=True, on_behalf_of="user-1")
    assert call.id == CALL_ID
    request = seen[0]
    assert request.url.path == f"/v1/calls/{CALL_ID}"
    assert request.url.params["content"] == "true"
    assert request.headers["on-behalf-of"] == "user-1"


def test_get_call_404_raises_not_found() -> None:
    client = make_client(lambda request: problem_response("not_found", 404))
    with pytest.raises(NotFoundError):
        client.get_call("missing")


def test_wait_call_polls_to_terminal() -> None:
    states = iter(["running", "waiting", "succeeded"])

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=call_payload(next(states)))

    client = make_client(handler)
    sleeps: list[float] = []
    client._sleep = sleeps.append
    call = client.wait_call(CALL_ID)
    assert call.state == CallState.SUCCEEDED
    assert len(sleeps) == 2


def test_wait_call_keeps_polling_an_unknown_state() -> None:
    states = iter(["future_state", "succeeded"])

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=call_payload(next(states)))

    client = make_client(handler)
    assert client.wait_call(CALL_ID).state == CallState.SUCCEEDED


def test_wait_call_ends_on_a_4xx_problem() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return problem_response("not_found", 404)

    client = make_client(handler)
    with pytest.raises(NotFoundError):
        client.wait_call(CALL_ID)
    assert calls == 1


def test_wait_call_retries_a_5xx_and_a_transport_failure() -> None:
    responses = iter(
        [
            problem_response("internal", 500),
            httpx.ConnectError("boom"),
            httpx.Response(200, json=call_payload("succeeded")),
        ]
    )

    def handler(request: httpx.Request) -> httpx.Response:
        value = next(responses)
        if isinstance(value, Exception):
            raise value
        return value

    client = make_client(handler, retries=0)
    sleeps: list[float] = []
    client._sleep = sleeps.append
    assert client.wait_call(CALL_ID).state == CallState.SUCCEEDED
    assert len(sleeps) == 2


def test_wait_call_honours_retry_after() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            return problem_response("queue_full", 429, headers={"retry-after": "1"})
        return httpx.Response(200, json=call_payload("succeeded"))

    client = make_client(handler)
    sleeps: list[float] = []
    client._sleep = sleeps.append
    assert client.wait_call(CALL_ID).state == CallState.SUCCEEDED
    assert sleeps == [1.0]


def test_run_follows_a_failed_sync_wait_with_a_location() -> None:
    gets = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal gets
        if request.method == "POST":
            return problem_response(
                "unavailable",
                503,
                headers={"location": f"/v1/calls/{CALL_ID}"},
                call_id=CALL_ID,
            )
        gets += 1
        return httpx.Response(200, json=call_payload("succeeded"))

    client = make_client(handler, retries=0)
    result = client.run(minimal_request())
    assert result.call.state == CallState.SUCCEEDED
    assert result.idempotency_key
    assert gets == 1


def test_run_does_not_follow_a_conflict_call_id() -> None:
    gets = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal gets
        if request.method == "POST":
            return problem_response("idempotency_conflict", 409, call_id=CALL_ID)
        gets += 1
        return httpx.Response(200, json=call_payload("succeeded"))

    client = make_client(handler)
    with pytest.raises(IdempotencyConflictError):
        client.run(minimal_request())
    assert gets == 0


def test_run_returns_a_failed_call_without_raising() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json=call_payload(
                "failed",
                error={
                    "type": "https://steadfast-ly.github.io/gearbox-sdk/problems/policy_denied",
                    "title": "Policy denied",
                    "status": 403,
                },
            ),
        )

    client = make_client(handler)
    result = client.run(minimal_request())
    assert result.call.state == CallState.FAILED
    assert isinstance(result.call.error, GearboxError)
    assert result.call.error.problem_type == "policy_denied"


def test_run_waits_for_an_accepted_call() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            return httpx.Response(202, json=call_payload("running"))
        return httpx.Response(200, json=call_payload("succeeded"))

    client = make_client(handler)
    result = client.run(minimal_request())
    assert result.call.state == CallState.SUCCEEDED
    assert calls == 2


def test_response_cap_names_the_option() -> None:
    body = b" " * 64 + call_json().encode()
    client = make_client(lambda request: httpx.Response(200, content=body), max_response_bytes=32)
    with pytest.raises(ResponseError) as raised:
        client.get_call(CALL_ID)
    assert "max_response_bytes" in str(raised.value)

    raised_client = make_client(
        lambda request: httpx.Response(200, content=body), max_response_bytes=len(body)
    )
    assert raised_client.get_call(CALL_ID).state == CallState.SUCCEEDED


def test_base_url_is_validated() -> None:
    for base in ("ftp://gearbox", "https://user:pass@gearbox", "https://gearbox?x=1"):
        with pytest.raises(ValueError):
            Client(base, "token")


def test_token_source_is_read_for_every_request(tmp_path) -> None:
    path = tmp_path / "token"
    path.write_text("first\n", encoding="utf-8")
    seen: list[str] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.headers["authorization"])
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, token=path)
    client.get_call(CALL_ID)
    path.write_text("second\n", encoding="utf-8")
    client.get_call(CALL_ID)
    assert seen == ["Bearer first", "Bearer second"]


def test_client_does_not_follow_redirects() -> None:
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        return httpx.Response(302, headers={"location": "https://elsewhere"})

    client = make_client(handler)
    with pytest.raises(GearboxError):
        client.get_call(CALL_ID)
    assert calls == 1


def test_credentials_override_per_call() -> None:
    seen: list[str] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.headers["gearbox-credentials"])
        return httpx.Response(200, json=call_payload())

    client = make_client(handler, credentials={"anthropic": api_key("default")})
    client.create_call(minimal_request(), credentials={"openai": api_key("override")})
    assert seen == ['openai="override";type="api-key"']


def test_cancel_call_returns_the_state() -> None:
    client = make_client(lambda request: httpx.Response(200, json=call_payload("cancelled")))
    assert client.cancel_call(CALL_ID).state == CallState.CANCELLED


def test_unknown_attributes_are_not_a_client_error() -> None:
    client = make_client(lambda request: httpx.Response(200, json=call_payload("future_state")))
    call = client.get_call(CALL_ID)
    assert isinstance(call, Call)
    assert not call.state.is_known()
    assert not call.state.terminal()


def test_internal_error_is_typed() -> None:
    client = make_client(lambda request: problem_response("internal", 500), retries=0)
    with pytest.raises(InternalError):
        client.get_call(CALL_ID)


def test_queue_full_class_is_exported() -> None:
    assert QueueFullError is not None
    assert UnavailableError is not None


def test_create_read_timeout_follows_wait_seconds() -> None:
    seen: list[float | None] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.extensions["timeout"]["read"])
        return httpx.Response(200, json=call_payload("succeeded"))

    client = make_client(handler)
    request = minimal_request().model_copy(update={"wait_seconds": 60})
    client.create_call(request)
    assert seen[0] is not None and seen[0] > 60
