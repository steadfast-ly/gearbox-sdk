"""The live contract, exercised for image and document media."""

from __future__ import annotations

import asyncio
import base64
import hashlib
from typing import Any

import pytest
from gearbox import (
    AliasRef,
    CallRequest,
    CallState,
    CapabilityUnavailableError,
    ContentBlock,
    ContentBlockType,
    GearboxError,
    MediaSource,
    MediaSourceType,
    Message,
    MessageRole,
    RequestInvalidError,
    SourceUnavailableError,
    Tool,
    UnsupportedError,
)

from support import (
    BMP_BYTES,
    GIF_BYTES,
    MODEL_ALIAS,
    PDF_BYTES,
    PNG_BYTES,
    call_text,
    document_block,
    image_block,
    make_async_client,
    make_sync_client,
    marker,
    media_request,
    stub_call_for,
    stub_calls_for,
)


def _run(awaitable: Any) -> Any:
    return asyncio.run(awaitable)


def _assert_descriptor(record: dict[str, Any], kind: str, media_type: str, data: bytes) -> None:
    media = record["media"]
    assert len(media) == 1, f"stub media = {media}, want one descriptor"
    assert media[0] == {
        "kind": kind,
        "media_type": media_type,
        "size": len(data),
        "sha256": hashlib.sha256(data).hexdigest(),
    }, f"stub media descriptor = {media[0]}"


def _assert_pointer(error: GearboxError, pointer: str) -> None:
    assert error.detail is not None and error.detail.startswith(f"{pointer}:"), (
        f"detail = {error.detail!r}, want the pointer {pointer!r}"
    )


def _content_request(*blocks: ContentBlock) -> CallRequest:
    return CallRequest(
        model=AliasRef(alias=MODEL_ALIAS),
        messages=[Message(role=MessageRole.USER, content=list(blocks))],
    )


def _tool_request(mark: str, result: ContentBlock) -> CallRequest:
    return CallRequest(
        model=AliasRef(alias=MODEL_ALIAS),
        tools=[Tool(name="lookup", description="Look up a value", input_schema={"type": "object"})],
        messages=[
            Message(
                role=MessageRole.USER,
                content=[ContentBlock(type=ContentBlockType.TEXT, text=mark)],
            ),
            Message(
                role=MessageRole.ASSISTANT,
                content=[
                    ContentBlock(
                        type=ContentBlockType.TOOL_USE, id="call_1", name="lookup", input={}
                    )
                ],
            ),
            Message(role=MessageRole.USER, content=[result]),
        ],
    )


def _tool_result(
    tool_use_id: str, *blocks: ContentBlock, content: str | None = None
) -> ContentBlock:
    return ContentBlock(
        type=ContentBlockType.TOOL_RESULT,
        tool_use_id=tool_use_id,
        content=content,
        content_blocks=list(blocks) if blocks else None,
    )


def test_base64_image_success() -> None:
    client = make_sync_client()
    mark = marker("media-image")
    result = client.run(media_request(f"{mark} describe", image_block(PNG_BYTES)))
    assert result.call.state == CallState.SUCCEEDED
    assert call_text(result.call) == "stub answer"
    _assert_descriptor(stub_call_for(mark), "image", "image/png", PNG_BYTES)


def test_base64_pdf_success() -> None:
    client = make_sync_client()
    mark = marker("media-pdf")
    result = client.run(media_request(f"{mark} read", document_block(PDF_BYTES)))
    assert result.call.state == CallState.SUCCEEDED
    assert call_text(result.call) == "stub answer"
    _assert_descriptor(stub_call_for(mark), "document", "application/pdf", PDF_BYTES)


def test_tool_result_content_blocks_text_success() -> None:
    client = make_sync_client()
    mark = marker("media-tool-text")
    result_block = _tool_result(
        "call_1", ContentBlock(type=ContentBlockType.TEXT, text="tool result text")
    )
    result = client.run(_tool_request(mark, result_block))
    assert result.call.state == CallState.SUCCEEDED
    record = stub_call_for(mark)
    assert record["final_role"] == "tool"
    assert record["tool_result"] == "tool result text"
    assert record["media"] == []


def test_tool_result_image_capability_unavailable() -> None:
    client = make_sync_client()
    mark = marker("media-tool-image")
    result_block = _tool_result("call_1", image_block(PNG_BYTES))
    with pytest.raises(CapabilityUnavailableError) as info:
        client.create_call(_tool_request(mark, result_block))
    assert info.value.status == 422
    assert stub_calls_for(mark) == []


def test_tool_result_content_and_content_blocks_invalid() -> None:
    client = make_sync_client()
    block = _tool_result(
        "call_1",
        ContentBlock(type=ContentBlockType.TEXT, text="structured"),
        content="plain",
    )
    with pytest.raises(RequestInvalidError) as info:
        client.create_call(_content_request(block))
    assert info.value.status == 400
    _assert_pointer(info.value, "/messages/0/content/0")


def test_media_in_system_unsupported() -> None:
    client = make_sync_client()
    mark = marker("media-system")
    request = CallRequest(
        model=AliasRef(alias=MODEL_ALIAS),
        system=[image_block(PNG_BYTES)],
        messages=[
            Message(
                role=MessageRole.USER,
                content=[ContentBlock(type=ContentBlockType.TEXT, text=mark)],
            )
        ],
    )
    with pytest.raises(UnsupportedError) as info:
        client.create_call(request)
    assert info.value.status == 400
    _assert_pointer(info.value, "/system/0")


def test_image_bmp_unsupported() -> None:
    client = make_sync_client()
    request = _content_request(image_block(BMP_BYTES, "image/bmp"))
    with pytest.raises(UnsupportedError) as info:
        client.create_call(request)
    assert info.value.status == 400
    _assert_pointer(info.value, "/messages/0/content/0/source/media_type")


def test_image_gif_capability_unavailable() -> None:
    client = make_sync_client()
    request = _content_request(image_block(GIF_BYTES, "image/gif"))
    with pytest.raises(CapabilityUnavailableError) as info:
        client.create_call(request)
    assert info.value.status == 422


def test_unknown_source_type_unsupported() -> None:
    client = make_sync_client()
    data = base64.b64encode(PNG_BYTES).decode("ascii")
    source = MediaSource(type=MediaSourceType("future"), media_type="image/png", data=data)
    request = _content_request(ContentBlock(type=ContentBlockType.IMAGE, source=source))
    with pytest.raises(UnsupportedError) as info:
        client.create_call(request)
    assert info.value.status == 400
    _assert_pointer(info.value, "/messages/0/content/0/source/type")


def test_s3_source_unavailable() -> None:
    client = make_sync_client()
    source = MediaSource(
        type=MediaSourceType.S3,
        media_type="application/pdf",
        uri="s3://contract-bucket/docs/file.pdf",
    )
    request = _content_request(ContentBlock(type=ContentBlockType.DOCUMENT, source=source))
    with pytest.raises(SourceUnavailableError) as info:
        client.create_call(request)
    assert info.value.status == 422
    _assert_pointer(info.value, "/messages/0/content/0/source/uri")


def test_async_base64_image_success() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-media-image")
            result = await client.run(media_request(f"{mark} describe", image_block(PNG_BYTES)))
            assert result.call.state == CallState.SUCCEEDED
            assert call_text(result.call) == "stub answer"
            _assert_descriptor(stub_call_for(mark), "image", "image/png", PNG_BYTES)
        finally:
            await client.close()

    _run(scenario())


def test_async_base64_pdf_success() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-media-pdf")
            result = await client.run(media_request(f"{mark} read", document_block(PDF_BYTES)))
            assert result.call.state == CallState.SUCCEEDED
            _assert_descriptor(stub_call_for(mark), "document", "application/pdf", PDF_BYTES)
        finally:
            await client.close()

    _run(scenario())


def test_async_tool_result_content_blocks_text_success() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-media-tool-text")
            result_block = _tool_result(
                "call_1", ContentBlock(type=ContentBlockType.TEXT, text="tool result text")
            )
            result = await client.run(_tool_request(mark, result_block))
            assert result.call.state == CallState.SUCCEEDED
            record = stub_call_for(mark)
            assert record["final_role"] == "tool"
            assert record["tool_result"] == "tool result text"
            assert record["media"] == []
        finally:
            await client.close()

    _run(scenario())


def test_async_tool_result_image_capability_unavailable() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-media-tool-image")
            result_block = _tool_result("call_1", image_block(PNG_BYTES))
            with pytest.raises(CapabilityUnavailableError) as info:
                await client.create_call(_tool_request(mark, result_block))
            assert info.value.status == 422
            assert stub_calls_for(mark) == []
        finally:
            await client.close()

    _run(scenario())


def test_async_tool_result_content_and_content_blocks_invalid() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            block = _tool_result(
                "call_1",
                ContentBlock(type=ContentBlockType.TEXT, text="structured"),
                content="plain",
            )
            with pytest.raises(RequestInvalidError) as info:
                await client.create_call(_content_request(block))
            assert info.value.status == 400
            _assert_pointer(info.value, "/messages/0/content/0")
        finally:
            await client.close()

    _run(scenario())


def test_async_media_in_system_unsupported() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            mark = marker("async-media-system")
            request = CallRequest(
                model=AliasRef(alias=MODEL_ALIAS),
                system=[image_block(PNG_BYTES)],
                messages=[
                    Message(
                        role=MessageRole.USER,
                        content=[ContentBlock(type=ContentBlockType.TEXT, text=mark)],
                    )
                ],
            )
            with pytest.raises(UnsupportedError) as info:
                await client.create_call(request)
            assert info.value.status == 400
            _assert_pointer(info.value, "/system/0")
        finally:
            await client.close()

    _run(scenario())


def test_async_image_bmp_unsupported() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            request = _content_request(image_block(BMP_BYTES, "image/bmp"))
            with pytest.raises(UnsupportedError) as info:
                await client.create_call(request)
            assert info.value.status == 400
            _assert_pointer(info.value, "/messages/0/content/0/source/media_type")
        finally:
            await client.close()

    _run(scenario())


def test_async_image_gif_capability_unavailable() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            request = _content_request(image_block(GIF_BYTES, "image/gif"))
            with pytest.raises(CapabilityUnavailableError) as info:
                await client.create_call(request)
            assert info.value.status == 422
        finally:
            await client.close()

    _run(scenario())


def test_async_unknown_source_type_unsupported() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            data = base64.b64encode(PNG_BYTES).decode("ascii")
            source = MediaSource(type=MediaSourceType("future"), media_type="image/png", data=data)
            request = _content_request(ContentBlock(type=ContentBlockType.IMAGE, source=source))
            with pytest.raises(UnsupportedError) as info:
                await client.create_call(request)
            assert info.value.status == 400
            _assert_pointer(info.value, "/messages/0/content/0/source/type")
        finally:
            await client.close()

    _run(scenario())


def test_async_s3_source_unavailable() -> None:
    async def scenario() -> None:
        client = make_async_client()
        try:
            source = MediaSource(
                type=MediaSourceType.S3,
                media_type="application/pdf",
                uri="s3://contract-bucket/docs/file.pdf",
            )
            request = _content_request(ContentBlock(type=ContentBlockType.DOCUMENT, source=source))
            with pytest.raises(SourceUnavailableError) as info:
                await client.create_call(request)
            assert info.value.status == 422
            _assert_pointer(info.value, "/messages/0/content/0/source/uri")
        finally:
            await client.close()

    _run(scenario())
