# Images and documents

An `image` or `document` content block carries a file to the model: an image,
a PDF, an Office document or a text-based document. Gearbox accepts these
blocks in `user` messages and inside a `tool_result` block's `content_blocks`.
A block's `source` is either inline base64 bytes or a reference to an S3
object under the Caller's allowlist. Gearbox validates the payload at accept,
seals the bytes into the Call, and dispatches them natively to each provider
that can serve them.

Media works only on an Instance whose operator turned it on. See
[S3 media sources](../operators/media-sources.md) for the operator side, and
note that media blocks require SDK `v0.2.0` or later.

## Block shape

```json
{
  "type": "image",
  "source": {
    "type": "base64",
    "media_type": "image/png",
    "data": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
  }
}
```

```json
{
  "type": "document",
  "source": {
    "type": "s3",
    "media_type": "application/pdf",
    "uri": "s3://example-bucket/media/report.pdf",
    "version_id": "3HL4kqtJlcpXroDTDmJ+rmSpXd3dIbrHY+MTRCxf3vjVBH40Nr8X8gdRQBpUMLUo"
  },
  "cache": {"ttl": "5m"}
}
```

An `image` or `document` block carries:

| Member | Meaning |
| --- | --- |
| `type` | `image` or `document`. |
| `source` | Required; the media payload source below. |
| `cache` | Optional cache breakpoint, supported on `image` and `document` blocks and on blocks nested in `tool_result.content_blocks`. On Bedrock, a marker on a top-level non-PDF document is stripped (Bedrock refuses a cache point there); put the marker on the next text block, or nest the document in a tool result, to cache that prefix. Requires Gearbox 0.2.1. |

Any other member on an `image` or `document` block is refused with
`400 request_invalid` at that member.

### `source`

| Member | Meaning |
| --- | --- |
| `type` | Required. `base64` or `s3`; an open enum. |
| `media_type` | Required. The IANA media type of the payload. |
| `data` | `base64` only: standard padded base64 of the bytes, with no whitespace and no data-URI prefix. Required on `base64`; refused on `s3`. |
| `uri` | `s3` only: `s3://bucket/key`. Required on `s3`; refused on `base64`. |
| `version_id` | `s3` only: an optional object version to read instead of the current one. Refused on `base64`. |
| `sha256` | Read-only: the lowercase hex SHA-256 of the accepted bytes, set by the server on `type: s3` blocks in stored-content reads. Refused on request input. |

The S3 URI is parsed strictly: it must start with `s3://`, have a non-empty
bucket and key, and contain no query, fragment, userinfo, port, whitespace or
control characters, no empty path segments and no `.` or `..` segments.

`source.type` is an open enum: a client built before a new source kind passes
it through to the server, which decides whether it can serve it. Today an
unknown value is refused `400 unsupported` at `/source/type`; see
[Open enums and forward compatibility](open-enums.md).

## Where blocks may appear

| Placement | Accepted? |
| --- | --- |
| `user` message content | Yes. |
| `tool_result.content_blocks` | Yes. |
| `system` | Refused `400 unsupported` at the block. |
| `assistant` message content | Refused `400 unsupported` at the block. |

A `tool_result` block carries either `content` (a plain string) or
`content_blocks` (a non-empty array of blocks), never both; setting both is
`400 request_invalid` at the `tool_result`. `content_blocks` accepts `text`,
`image` and `document` blocks only: a nested `tool_result`, `tool_use`,
`thinking` or `redacted_thinking` is `400 request_invalid` at its `type`.
A text-only `content_blocks` array is valid.

`source` is valid only on `image` and `document` blocks, and `content_blocks`
only on a `tool_result`; on any other block the member is `400 request_invalid`.
A media block without `source` is `400 request_invalid` at `/source`.

## Supported media types and validation

Gearbox accepts four image types and nine document types:

| Kind | Media types |
| --- | --- |
| Image | `image/png`, `image/jpeg`, `image/gif`, `image/webp` |
| Document | `application/pdf`, `text/plain`, `text/markdown`, `text/csv`, `text/html`, `application/msword`, `application/vnd.openxmlformats-officedocument.wordprocessingml.document`, `application/vnd.ms-excel`, `application/vnd.openxmlformats-officedocument.spreadsheetml.sheet` |

Payloads are validated on API pods by prefix-only checks, never by parsing an
untrusted file or container:

- Binary formats must start with their signature: `%PDF-` for PDF, the PNG,
  JPEG, GIF87a/GIF89a and RIFF+WEBP headers for images, the ZIP local-file
  header for OOXML (`docx`, `xlsx`) and the OLE compound-file header for
  `doc` and `xls`.
- Text formats (`text/plain`, `text/markdown`, `text/csv`, `text/html`) must be
  valid UTF-8 with no NUL bytes.
- Base64 must decode strictly: non-empty, standard padded base64, no whitespace
  and no data URI.
- Nothing beyond these checks is parsed. A provider's own format refusal is an
  Attempt failure (`request_error`), not an accept refusal.

Gearbox never extracts text from a document. Documents are dispatched under
neutral request-scoped generated names (`document-1`, `document-2`, … unique
across all turns and tool results; `document-N.pdf` on OpenAI), never a
Caller-supplied filename.

### Accepted bytes are final

Accept resolves inline and S3 payloads once and seals the exact bytes into the
Call's stored request. Retries, fallback, a same-key replay, stored-content
reads and the audit all use those sealed bytes; overwriting or deleting the S3
object afterwards changes nothing. A different body under the same idempotency
key is still `409 idempotency_conflict`, and a replay is answered before any S3
source is read.

## Limits

Decoded media bytes are bounded for the Call as a whole, counting inline
base64 and S3 payloads together:

| Limit | Default | Caller key to lower it |
| --- | --- | --- |
| One decoded block | 4,500,000 bytes (4.5 MB) | `max_media_block_bytes` |
| Summed decoded bytes per Call | 33,554,432 bytes (32 MiB) | `max_media_request_bytes` |
| Media blocks per Call | 20 | `max_media_blocks` |

The Instance sets the defaults; a Caller's config may lower any of them (when
both are set, a Caller's `max_media_request_bytes` may not be smaller than its
`max_media_block_bytes`). Exceeding a limit is `400 request_invalid` at the
offending block or member, and a fetched S3 object over a limit is refused at
`/source/uri`.

The request-body limit still applies to inline base64, which adds about a
third to the file size (16 MiB by default; an oversize body is `413
body_too_large`). S3 sources sidestep the body limit because only the reference
travels in the request body.

Each Deployment also declares per-request count and per-block byte limits for
images and documents; omitted limits take the provider's default:

| Provider | Images | Image bytes | Documents | Document bytes |
| --- | --- | --- | --- | --- |
| Bedrock | 20 | 3,750,000 | 5 | 4,500,000 |
| Anthropic | 100 | 5,242,880 (5 MiB) | 100 | 33,554,432 (32 MiB) |
| OpenAI | 50 | 20,971,520 (20 MiB) | 20 | 33,554,432 (32 MiB) |

Exceeding a Deployment's count or byte limit skips that Rung; when no Rung can
serve the request, accept answers `422 capability_unavailable`.

## Capability declarations, placement and fallback

Each Deployment declares what it serves in its `capabilities`:

| Image | Document |
| --- | --- |
| `images`, `image_media_types`, `max_images`, `max_image_bytes` | `documents`, `document_media_types`, `max_documents`, `max_document_bytes` |

Boot validates declared media types against the provider's supported set.
Images (`image/png`, `image/jpeg`, `image/gif`, `image/webp`) are supported on
Bedrock, Anthropic and OpenAI. Documents are supported on Bedrock (all nine
types), Anthropic (`application/pdf` and `text/plain`) and OpenAI
(`application/pdf`). OpenRouter serves no images or documents in this release: a
Deployment that declares media boots with a warning and has its media
capabilities cleared. A Deployment that declares `images: true` or
`documents: true` with an empty media-type list also boots with a warning and
serves no blocks of that kind until media types are declared.

`GET /v1/aliases` reports `capabilities.images` and `capabilities.documents`
for each entry; both are `false` on an Instance with media off, and a kind
whose Deployments declare no media types is also `false`.

At accept and at each fallback, Rungs are filtered by the request's media
needs:

- Each block's media type must be declared by the Deployment, and the request's
  block count and per-block byte size must fit its limits.
- Media inside `tool_result.content_blocks` skips OpenAI and OpenRouter
  Deployments (their tool messages are text-only). It also skips any Rung when
  the tool result would need text fallback — an undeclared tool or no matching
  prior `tool_use` — and skips Bedrock or Anthropic when the `tool_use_id` is
  outside that provider's native ID grammar.
- A `user` message carrying a top-level document with no `text` block skips
  Bedrock.
- Office formats (`doc`, `docx`, `xls`, `xlsx`) and non-PDF/plain-text
  documents (`md`, `csv`, `html`) route only to Bedrock Deployments that
  declare them.

A skip of the Rung that would dispatch marks the Call `degraded_rung` (at
accept for the first Rung, or at fallback when a skip is crossed); a sole
surviving Rung is dispatched. `on_degraded: fail` refuses the Call `422
capability_unavailable` at accept when the Rung that would be dispatched first
is skipped, and ends it `failed` with `capability_unavailable` on a fallback
skip. When no Rung is left, accept answers `422 capability_unavailable`.

## S3 sources

An S3 source is permitted only by the Caller's `s3_sources` allowlist: entries
of `{bucket, prefix, owner_account}` where `prefix` ends in `/` with no leading
`/`, no `..` and no `//`, and `owner_account` is a 12-digit AWS account id.
The longest matching bucket/prefix entry wins. An empty allowlist refuses every
S3 source with `422 source_unavailable`.

Gearbox reads the object once at accept with the Instance's own workload
identity, not a Caller credential:

- One regional `GetObject` with `ExpectedBucketOwner` set from the allowlist
  entry and `VersionId` set when the request named one; redirects are refused,
  and there is no `HeadBucket` or `ListBucket` call.
- The read is bounded by the per-block and per-request limits plus one byte.
- `sha256` and the resolved `version_id` are recorded on the stored block;
  content reads echo them.

The source is refused `422 source_unavailable` at `/source/uri` when it is
outside the allowlist, the object or version is missing, the bucket owner does
not match, access is denied, the bucket is in another region (the detail names
the bucket's region when the response does), the object is SSE-C encrypted, a
cross-account requester-pays bucket refuses the read, or the KMS grant is
missing. S3's `403`, `404` and `412` all map to `source_unavailable`; pod
signing, clock or transport faults stay `5xx` internal.

The allowlist and the pre-fetch eligibility checks (credentials, `max_cost`,
`on_degraded: fail` capability skips) run before any S3 read; day-cap and
queue-depth refusals are checked after the fetch. See
[S3 media sources](../operators/media-sources.md) for the IAM,
KMS, endpoint and bucket-policy setup.

## Media off on an Instance

Media works only on an Instance whose operator turned it on. On an Instance
where it is off, the accept surface is the previous release's:

| Request | Answer |
| --- | --- |
| A block with `source` (inline or S3) | `400 request_invalid`, detail `/source: unknown field` |
| A `tool_result` with `content_blocks`, text-only included | `400 request_invalid`, detail `/content_blocks: unknown field` |
| A bare `image` or `document` block with no `source` | `400 unsupported`, detail ending `blocks are reserved for wave 3` |

The "reserved" `400 unsupported` appears only for a block without `source`.
On a media-enabled Instance the same bare block is `400 request_invalid` at
`/source`. While the Instance is off, `GET /v1/aliases` reports
`capabilities.images` and `capabilities.documents` false, and the worker still
runs media Calls accepted while the switch was on. A replay of a Call accepted
while it was on is still answered from the stored Call; only a new idempotency
key is refused.

## Content reads and retention

Media follows the request's lifecycle: sealed at accept, kept with the Call's
operational request until it is terminal, then collected with the rest of the
operational payloads. A Caller in `store` audit mode also keeps the sealed
content in the audit store, deduplicated per Caller and Session; a `none`
Caller's audit keeps keyed digests, not file bodies. Re-sending the same
documents every turn multiplies operational storage and can multiply audit
storage.

The stored request is returned only on the content path,
`GET /v1/calls/{id}?content=true`, to the Caller's Reader, and never on a
metadata read. In the stored request's internal shape
(`model_request.Messages[].Blocks[]`):

- A `base64` block keeps the Caller's `Data` as accepted.
- An `s3` block is shown as the reference member `source`
  (`{"type":"s3","media_type":"...","uri":"...","version_id":"...","sha256":"..."}`,
  only the non-empty fields) and never the fetched bytes.
- Unknown or wrong-typed members are dropped; a block carrying one becomes a
  placeholder with `Kind` (the original kind string, or `unknown`),
  `Placeholder: true`, and the string members `MediaType`, `SHA256`, `S3URI`
  and `S3VersionID` when the stored block carried them. A placeholder never
  carries inline data.
- If the stored request cannot be parsed or has no locatable model request,
  the read withholds it and answers `request_unavailable: true` instead of
  `request`.

See [Retention: content and metadata](retention.md).

## Costs and reservation

Providers price images and documents by pixels and pages, which no byte count
bounds, so a Call carrying any image or document block reserves its input at
the dispatched Rung's declared `context_window` plus `max_tokens`, priced at
the highest-priced of the Deployment's service tiers (and at the long-context
rates when the window passes their threshold). The text-only byte bound is
still used for resolution's context check, so media bytes never make a Rung
look `context_exceeded`.

When a Rung declares `cache_breakpoints` and a surviving cache marker sits on or
after any media block (including a marker nested in
`tool_result.content_blocks`), the whole `context_window` is reserved at the
dearest cache-write rate; otherwise only the cached text prefix is reserved at
the write rate as usual.

Settlement is unchanged: providers report image and document tokens as
ordinary input tokens and the bill is the real usage. The reservation is a
worst case, so a media Call near a day cap or a tight `max_cost` can be refused
or wait even when it would cost far less. A `max_cost` below the first
Attempt's reservation is `422 max_cost_too_low` with the `reservation`
extension; a day cap with no room is `429 budget_exceeded`. See
[Costs, usage and caps](costs.md).

## Errors

| Status | Type | When |
| --- | --- | --- |
| `400` | `request_invalid` | Malformed JSON or base64, unknown members, a missing required `source` member, `sha256` on input, `data` on an `s3` source, `uri`/`version_id` on a `base64` source, a malformed S3 URI, failed prefix or UTF-8 checks, an empty payload, exceeding a per-block/per-request/block-count limit, a `tool_result` setting both `content` and `content_blocks`, an empty `content_blocks`, or a disallowed block inside `content_blocks`. The detail names the offending member; an unknown member is reported as `/<field>: unknown field` (for example `/source: unknown field`), and malformed JSON has no pointer. |
| `400` | `unsupported` | An `image`/`document` block in `system` or `assistant`; a `media_type` outside the four image and nine document types; an unknown `source.type`. |
| `422` | `capability_unavailable` | A supported media type that no Deployment in the chain declares; a block count or byte size no Deployment can serve; a placement no Rung can serve (media in a tool result on OpenAI-only chains, a Bedrock document-only message, an unmatched tool result); or a front-Rung skip under `on_degraded: fail`. |
| `422` | `source_unavailable` | An S3 source not permitted by `s3_sources`, or one that cannot be read: missing object or version, wrong bucket owner, access denied, wrong region, missing KMS grant, requester-pays refusal or SSE-C. |
| `413` | `body_too_large` | An inline body over the body limit. |
| `503` | `unavailable` | The accept deadline ran out or the pod-wide S3 in-flight byte budget is full; carries `Retry-After` and commits nothing. Resend the same body with the same `Idempotency-Key`. |

The `400 unsupported` and `422 capability_unavailable` split is deliberate:

- **`400 unsupported`** is a type or placement Gearbox never accepts: the
  media type is outside the thirteen above, or the block is in `system` or
  `assistant`. The contract's `MediaSource.media_type` note names this `400`
  refusal.
- **`422 capability_unavailable`** is a supported type that no Deployment in
  the resolved chain declares, or a count, byte size or placement no Rung can
  serve. The request is valid; the catalog cannot serve it.

`422 source_unavailable` is an external source problem; it is not a failed-Call
code. Other refusals (missing or expired provider credentials, `max_cost`,
policy, day caps) apply to media Calls unchanged.

## Client support

The Go client has constructors `Base64Source(mediaType, data)`,
`S3Source(mediaType, uri)` (set `VersionId` on the returned value when needed),
`ImageBlock(src)` and `DocumentBlock(src)`. The Python package exposes the
generated `MediaSource`, `MediaSourceType` and `ContentBlock` models. Neither
client re-implements server validation: the server's typed problems are the
contract.

The pydantic-ai `Model` adapter maps `BinaryContent` with an image media type
to an `image` block and a document media type to a `document` block, both
base64, in user prompts and in tool returns. A tool return's text becomes the
`tool_result` block and its files become image/document blocks in a user turn
placed after the request's tool results, with a framing caption naming the
file; each provider's and Deployment's media capabilities still apply. The
adapter refuses, with `NotImplementedError`, `ImageUrl`, `DocumentUrl`,
`AudioUrl`, `VideoUrl` and `UploadedFile` (Gearbox never fetches a Caller URL),
audio and video `BinaryContent`, and text-like `BinaryContent` outside the
nine document types (`application/json`, `…/yaml`, `…/xml`, `text/x-*`). In
user prompts, other image or document types (such as `image/bmp`,
`application/rtf` or `application/vnd.oasis.opendocument.text`) are passed to
Gearbox, which refuses unsupported types with `400 unsupported`; a tool return
refuses any image/document type outside the four images and nine documents
with `NotImplementedError`.

## Where to go next

- [Tools and forced tools](tools.md) — `tool_result` and `content_blocks`.
- [Model references and fallback](models.md) — capability skips and degradation.
- [Costs, usage and caps](costs.md) — how media calls reserve against caps.
- [Retention: content and metadata](retention.md) — stored requests and the
  content path.
- [Errors and problem types](errors.md) — the refusal types in context.
- [S3 media sources](../operators/media-sources.md) — operator setup for S3
  sources.
- [The API reference](../reference/api/schemas.md) — `ContentBlock` and
  `MediaSource`.
