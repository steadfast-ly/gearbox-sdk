# Troubleshooting

Find the symptom, then the cause and the fix. Every problem `type` is a URI
whose last path segment is the code; branch on that last segment, for example
`unauthenticated` from
`https://steadfast-ly.github.io/gearbox-sdk/problems/unauthenticated`.

## Connection and TLS

| Symptom | Cause | Fix | Problem page |
| --- | --- | --- | --- |
| Connect timeout or connection refused | The Instance's NetworkPolicy does not admit your namespace or labels, or the host/port is wrong | Check the base URL your platform team gave you (`https://<gearbox-service>:<port>` in-cluster) and ask them to admit your namespace or labels on the listener port. See [Getting admitted](getting-admitted.md) and [Kubernetes](kubernetes.md). | — |
| TLS `unknown authority` or certificate verification failure | The in-cluster Instance uses a private CA and the client has no CA bundle | Mount the Instance's CA bundle and trust it in your HTTP transport; see [Kubernetes](kubernetes.md) and [Environments](environments.md). On the ingress listener use the public certificate with no CA bundle. | — |

## HTTP problems

| Symptom | Cause | Fix | Problem page |
| --- | --- | --- | --- |
| `401 unauthenticated` | Wrong token audience, an expired or missing token, a bad static key, or a credential presented on the wrong listener | Use a projected ServiceAccount token minted for the Instance's `gearbox.<instance>` audience on the in-cluster listener, or a static key on the ingress listener. Check expiry and the `Authorization: Bearer` header. See [Callers and authentication](../concepts/callers.md). | [`unauthenticated`](../problems/unauthenticated.md) |
| `403 forbidden` | The credential authenticated, but the identity is not a declared Caller or lacks the route's scope (`calls:write` for accepting or cancelling Calls, writing credentials and listing aliases; `calls:read` for reading Calls, Sessions and usage) | Ask your platform team to configure your Caller and scopes; see [Getting admitted](getting-admitted.md). An alias or model the Caller's policy does not grant is `422 policy_denied`, not `403`. | [`forbidden`](../problems/forbidden.md) |
| `404 not_found` | Wrong Call id, or the Call belongs to another Caller — the two are deliberately indistinguishable | Check the Call id and that you use the Caller that sent it. | [`not_found`](../problems/not_found.md) |
| `409 idempotency_conflict` | The same `Idempotency-Key` was reused with a different request body | Use a new key for a different body, or resend the original body unchanged. | [`idempotency_conflict`](../problems/idempotency_conflict.md) |
| `400 request_invalid` with detail `/source: unknown field` or `/content_blocks: unknown field`, or `400 unsupported` ending `blocks are reserved for wave 3` | Media is not enabled on this Instance | Ask your platform team to turn media on for the Instance; see [Images and documents](../concepts/media.md). A block with `source` gets the unknown-field answer, a `tool_result` with `content_blocks` gets `/content_blocks: unknown field`, and a bare `image` or `document` block with no `source` gets the reserved answer. | [`request_invalid`](../problems/request_invalid.md) |
| `422 credential_missing` | The Call needs a supplied credential for a provider in its chain and none was sent | Supply a credential for every provider the Call may use in `Gearbox-Credentials`; see [Supplied credentials and identity](../concepts/credentials.md). | [`credential_missing`](../problems/credential_missing.md) |
| `422 policy_denied` | The Caller's policy does not grant the requested Alias, model reference, or credential provider | Use a model reference or provider your Caller is allowed, or ask your platform team to grant it. | [`policy_denied`](../problems/policy_denied.md) |
| `422 capability_unavailable` | No Deployment in the resolved chain serves the request as asked, such as an unsupported capability or `max_tokens` | Remove or change the unsupported requirement, allow degradation where acceptable, or choose a different model reference. | [`capability_unavailable`](../problems/capability_unavailable.md) |
| `422 source_unavailable` | An `s3` media source is outside the Caller's `s3_sources` allowlist, or the Instance could not read it: missing object or version, bucket owner mismatch, access denied, wrong region, missing KMS grant, requester-pays refusal or SSE-C | Check the `s3://` URI, the version and the Caller's allowlist entry (`bucket`, `prefix`, `owner_account`), then ask your platform team to check the API workload's `s3:GetObject`/`s3:GetObjectVersion` and KMS grants and that the bucket is in the API pod's AWS region (`AWS_REGION` in the chart's `env` map); see [S3 media sources](../operators/media-sources.md) and [Images and documents](../concepts/media.md). | [`source_unavailable`](../problems/source_unavailable.md) |
| `429 budget_exceeded` | A day cap has no room for the first Attempt's worst-case reservation | Wait for the next UTC midnight named by `Retry-After`, or ask your platform team to raise the cap. | [`budget_exceeded`](../problems/budget_exceeded.md) |
| `429 rate_limited` | The Caller exceeded its content-read rate limit through a Reader | Wait for the `Retry-After` interval and retry the content read. | [`rate_limited`](../problems/rate_limited.md) |
| `429 queue_full` | A bulk Caller's queue is at its depth limit | Wait for the `Retry-After` interval and retry. | [`queue_full`](../problems/queue_full.md) |
| `503 unavailable` | Gearbox could not decide because a bounded resource was full, or a failed sync wait after the Call was accepted | Retry with backoff honouring `Retry-After`. A failed sync wait carries `call_id` and `Location`: poll or cancel that Call instead of accepting another. | [`unavailable`](../problems/unavailable.md) |

Other `422` types — [`context_exceeded`](../problems/context_exceeded.md),
[`selector_unavailable`](../problems/selector_unavailable.md),
[`credential_expired`](../problems/credential_expired.md), and
[`max_cost_too_low`](../problems/max_cost_too_low.md) — and the `400`/`413`
request refusals are listed on [Errors and problem types](../concepts/errors.md)
and [Problem types](../problems/index.md).

## Failed Calls

A `failed` Call is an HTTP `200`: the request succeeded and the model work did
not. Read `state`, the embedded `error` problem and `charge`. `error.type` is
a URI whose last path segment is the failure code; each code links to its page
under [Problem types](../problems/index.md) and is explained in
[Errors and problem types](../concepts/errors.md).

A failed Call is terminal. Inside the Replay window, replaying the same key
returns the same failure; past it, the replay answers the Call's metadata with
`result_expired`. Either way a retry of the work needs a new key; read
`charge` first. See [Idempotency and replay](../concepts/idempotency.md).
