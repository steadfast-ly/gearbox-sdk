# S3 media sources

For platform teams running a Gearbox Instance. Image and document blocks can
carry an S3 reference (`source.type: "s3"`) that Gearbox reads at accept time
with its own workload identity, under a per-Caller allowlist. This page covers
the Instance switch, the configuration keys, and the AWS permissions the API
pods need. The Caller-facing behaviour is in
[Images and documents](../concepts/media.md).

## Enabling media

Media is off by default on an Instance. Turning it on has two stages:

- **The media switch.** Turn it on only after every API and worker pod runs a
   build that carries media blocks. While it is off, the accept surface is the
   previous release's: a block with `source` answers `400 request_invalid`
   with detail `/source: unknown field`, a structured `tool_result` answers
   `/content_blocks: unknown field`, a bare `image` or `document` block answers
   `400 unsupported` ("reserved for wave 3"), and `GET /v1/aliases` reports
   `capabilities.images` and `capabilities.documents` false. The worker still
   runs media Calls accepted while the switch was on, and a replay of such a
   Call is still answered; only a new idempotency key is refused.
- **The media Instance keys.** Add any media Instance key — Deployment
   `image_media_types`, `max_images`, `max_image_bytes`, `document_media_types`,
   `max_documents`, `max_document_bytes`; Caller `max_media_block_bytes`,
   `max_media_request_bytes`, `max_media_blocks` and `s3_sources` — only after
   the whole fleet runs the media-capable build, because an older binary
   refuses to boot on keys it does not know. The two stages can be applied in
   either order once the fleet is on the media-capable build; with the switch
   on and no media types declared, `GET /v1/aliases` advertises no media and an
   inline media block is refused `422 capability_unavailable` (an S3 source
   also needs the Caller's `s3_sources` allowlist).

Before rolling back to a build without media, remove the media Instance keys
and turn the media switch off, then drain non-terminal Calls before the older
binary lands. The switch and the keys are a matched pair: an older binary
cannot read either.

## Caller configuration

A Caller's policy may set the S3 allowlist and lower the media limits.

### `s3_sources` — the S3 allowlist

Each entry is `{bucket, prefix, owner_account}`:

| Key | Rule |
| --- | --- |
| `bucket` | Required; no whitespace and no `/`. |
| `prefix` | Required; must end in `/`, must not start with `/`, and must contain neither `..` nor `//`. |
| `owner_account` | Required; a 12-digit AWS account id. |

Boot refuses a malformed entry or a duplicate `bucket` + `prefix` pair. An
empty or absent `s3_sources` refuses every S3 source for that Caller with
`422 source_unavailable`. When several entries match a URI, the longest
matching prefix wins and its `owner_account` is used.

Every S3 read sends `ExpectedBucketOwner` from the matched entry. Gearbox never
calls `HeadBucket` or `ListBucket`, so the workload identity needs no
`s3:ListBucket` permission.

### Caller media limits

A Caller may lower the Instance media limits; zero or absent means the
Instance default applies:

| Caller key | Bounds | Instance default |
| --- | --- | --- |
| `max_media_block_bytes` | One decoded block (inline and S3 combined). | 4,500,000 bytes (4.5 MB) |
| `max_media_request_bytes` | Summed decoded bytes of all media blocks in one Call. | 33,554,432 bytes (32 MiB) |
| `max_media_blocks` | Number of media blocks across all messages and `tool_result.content_blocks`. | 20 |

Negative values are refused at boot, and when both are set a Caller's
`max_media_request_bytes` may not be smaller than its `max_media_block_bytes`.
A Caller's `max_body_bytes` still bounds inline base64 request bodies (the
Instance default is 16 MiB);
S3 references are small and do not carry the bytes in the body.

## Deployment configuration

Each Deployment declares the media it serves in its `capabilities`:

| Image keys | Document keys |
| --- | --- |
| `images`, `image_media_types`, `max_images`, `max_image_bytes` | `documents`, `document_media_types`, `max_documents`, `max_document_bytes` |

`image_media_types` and `document_media_types` are validated at boot against
the provider's supported set:

| Provider | Image types | Document types |
| --- | --- | --- |
| Bedrock | `image/gif`, `image/jpeg`, `image/png`, `image/webp` | all nine: `application/msword`, `application/pdf`, `application/vnd.ms-excel`, `application/vnd.openxmlformats-officedocument.spreadsheetml.sheet`, `application/vnd.openxmlformats-officedocument.wordprocessingml.document`, `text/csv`, `text/html`, `text/markdown`, `text/plain` |
| Anthropic | the four images | `application/pdf`, `text/plain` |
| OpenAI | the four images | `application/pdf` |

OpenRouter Deployments serve no media in this release: declaring `images`,
`documents` or media types on one logs a boot warning and clears the media
capabilities. Any Deployment that declares `images: true` or `documents: true`
with no media-type list logs a warning and serves no blocks of that kind; a
Deployment that declares media types while its capability is false also logs a
warning.

Omitted per-Deployment limits take the provider defaults:

| Provider | `max_images` | `max_image_bytes` | `max_documents` | `max_document_bytes` |
| --- | --- | --- | --- | --- |
| Bedrock | 20 | 3,750,000 | 5 | 4,500,000 |
| Anthropic | 100 | 5,242,880 (5 MiB) | 100 | 33,554,432 (32 MiB) |
| OpenAI | 50 | 20,971,520 (20 MiB) | 20 | 33,554,432 (32 MiB) |

A request exceeding a Deployment's declared count or byte limit skips that
Rung; if no Rung can serve it, accept answers `422 capability_unavailable`.

## AWS identity and permissions

The API pods read S3 media at accept; the worker never reads S3 for media
because the bytes are sealed into the request. The API workload role (for
example an EKS ServiceAccount role) needs two grants:

- **S3**: `s3:GetObject` and `s3:GetObjectVersion` on each allowlisted
  bucket/prefix, for example `arn:aws:s3:::example-bucket/media/*`.
- **KMS**, for objects encrypted with SSE-KMS: `kms:Decrypt` and
  `kms:GenerateDataKey` on the CMK, scoped with `kms:ViaService` to the S3
  regional endpoint (`s3.<region>.amazonaws.com`).

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["s3:GetObject", "s3:GetObjectVersion"],
      "Resource": "arn:aws:s3:::example-bucket/media/*"
    },
    {
      "Effect": "Allow",
      "Action": ["kms:Decrypt", "kms:GenerateDataKey"],
      "Resource": "arn:aws:kms:us-east-1:111122223333:key/<key-id>",
      "Condition": {
        "StringEquals": {"kms:ViaService": "s3.us-east-1.amazonaws.com"}
      }
    }
  ]
}
```

`kms:ViaService` keeps the key usable only through S3 in that region, so the
role cannot call KMS directly with it. No `s3:ListBucket` grant is needed and
none is used.

### Cross-account buckets

When the bucket (or the CMK) is in another account, its resource policy must
also grant the API workload role. The bucket policy grants the same read
actions on the allowlisted prefix:

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": {"AWS": "arn:aws:iam::111122223333:role/gearbox-api"},
    "Action": ["s3:GetObject", "s3:GetObjectVersion"],
    "Resource": "arn:aws:s3:::example-bucket/media/*"
  }]
}
```

The KMS key policy grants `kms:Decrypt` and `kms:GenerateDataKey` to the same
role, again with the `kms:ViaService` condition for the bucket's region. The
`owner_account` in the Caller's `s3_sources` entry must be the bucket's own
account id; `ExpectedBucketOwner` checks it on every read.

### Versioning

Versioning is optional. When a Caller names `version_id`, Gearbox reads that
version with `GetObject` and `VersionId`, which needs `s3:GetObjectVersion`.
Without a `version_id`, Gearbox reads the current object; if the bucket is
versioned, S3 returns the resolved version id and Gearbox records it. Either
way the accepted bytes are sealed into the Call, so overwriting or deleting the
object later does not change an accepted Call or its audit.

## Region and network

The S3 client is regional: it sends one `GetObject` to the API pod's AWS
region (`AWS_REGION` in the chart's `env` map; the Instance file has no region
setting) and refuses redirects. A bucket in another region is refused `422
source_unavailable`, with the bucket's region in the detail when the response
names it; there is no cross-region `HeadBucket` or fallback. Keep every
allowlisted bucket, and the S3 gateway endpoint, in that region.

Use an S3 gateway endpoint in that region so the API pods reach S3
privately. The API pod's egress NetworkPolicy must admit the addresses S3
reaches: with the chart default (`networkPolicy.apiAwsPublic: true`) the
public AWS range is admitted, which covers public S3 addresses routed through
a gateway endpoint; if you set `networkPolicy.apiAwsPublic: false`, name the
endpoint's CIDRs in `networkPolicy.awsEndpointCidrs` (an endpoint the policy
drops fails the read as a transport error, not `source_unavailable`).

## What is refused

These are refused at accept with `422 source_unavailable` at the block's
`/source/uri`:

- a bucket or key outside the Caller's `s3_sources` allowlist;
- a missing object or `version_id`, an access denial (`403`), a missing key
  (`404`), or a bucket owner mismatch (`412`/`403`) from `ExpectedBucketOwner`;
- a bucket in another region (the detail names its region when known);
- a missing KMS grant for an SSE-KMS object;
- an object using customer-provided encryption (SSE-C);
- a cross-account requester-pays bucket: Gearbox never sends `RequestPayer`,
  so S3 refuses the read (a bucket in the Instance's own account pays either
  way).

An S3 object larger than the effective per-block or per-request media limit,
or one whose bytes fail the media-type prefix check, is `400 request_invalid`
at `/source/uri` instead. Pod signing, clock or transport faults and other
`5xx` responses stay `5xx` internal errors.

The allowlist and the pre-fetch eligibility checks (credentials, `max_cost`,
`on_degraded: fail` capability skips) run before any S3 read; day-cap and
queue-depth refusals are checked after the fetch.

## Accept back-pressure

S3 reads happen during `POST /v1/calls`, before the Call is committed:

- One Call fetches its S3 blocks concurrently up to a bounded parallelism
  (default 4), keeping block order; the first refusal cancels the rest.
- Each block reserves its byte allowance against both the Call's remaining
  media allowance and a pod-wide in-flight S3 byte budget (default 256 MiB)
  before its `GetObject`, shrinking to `ContentLength` when headers arrive.
- One absolute accept deadline covers the body read, any waits and all S3
  fetches: the HTTP write timeout minus a 5-second seal/commit headroom, with
  a 1-second floor. No Call is committed after the deadline.

When the pod-wide byte budget is full or the accept deadline runs out before
the commit, accept answers `503 unavailable` with `Retry-After` (1 second) and
commits nothing; resend the same body with the same `Idempotency-Key`. Clients
retry `5xx` automatically, honouring `Retry-After`. Exceeding a per-Call media
limit stays `400 request_invalid`.

## Storage

Fetched S3 bytes are sealed into the Call's operational request store at
accept, exactly like inline bytes. For a Caller in `store` audit mode they are
also written to the audit store, sealed and deduplicated per Caller and
Session; a `none` Caller's audit keeps keyed digests, not file bodies. The
worker dispatches the sealed bytes and never re-reads S3. Re-sending the same
documents across turns multiplies operational storage and can multiply audit
storage, so prefer one document per conversation where the model allows it.

## Where to go next

- [Images and documents](../concepts/media.md) — block shapes, limits,
  content reads and errors.
- [Admitting callers](admitting-callers.md) — Caller configuration overview.
- [Retention: content and metadata](../concepts/retention.md) — operational and
  audit storage.
- [Errors and problem types](../concepts/errors.md) — `source_unavailable` in
  context.
