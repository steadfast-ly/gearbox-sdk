# Errors and problem types

Every HTTP error is an [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457)
problem document: `application/problem+json` with `type`, `title`, `status`,
`detail` and `instance`, plus type-specific members. `type` is a stable URI;
branch on it. `title` and `detail` are for humans.

Each response lists the types it can emit under `x-problem-types`. The
[problem-types page](../reference/api/problems.md) lists the Caller API's
types, the statuses that carry them, and whether the clients retry them
automatically.

## Before a Call exists

An error raised before a Call exists carries no Call fields.

| Status | Meaning |
| --- | --- |
| `400` | The request is malformed, the schema does not compile, a feature, media type or placement is unsupported, or the key is missing. |
| `401` | The credential was rejected. |
| `403` | The identity lacks the route's scope. |
| `404` | The Call does not exist or belongs to another Caller — deliberately indistinguishable. |
| `409` | The idempotency key was reused with a different body. |
| `413` | The body or the credential header exceeded its limit. |
| `422` | The catalog, the policy or the model's capabilities cannot serve the request, a media source cannot be read (`source_unavailable`), a credential is missing or expired, or `max_cost` is below the first Attempt's reservation. |
| `429` | The Caller's queue is full, or a day cap has no room; honour `Retry-After`. |
| `500` | An unexpected failure; the request ID correlates it with the server's log. |
| `503` | Gearbox could not decide (including the accept deadline running out or the S3 in-flight media byte budget being full); the same request may succeed shortly. Honour `Retry-After`. |

Media refusals have a fixed split: `400 unsupported` is a media type or
placement Gearbox never accepts; `422 capability_unavailable` is a supported
type or placement that no Deployment in the resolved chain can serve;
`422 source_unavailable` is an S3 source not permitted by the Caller's
`s3_sources` allowlist, or one that could not be read.
See [Images and documents](media.md).

## What a failed Call carries

Once a Call exists, its failure is not an HTTP error. A `failed` Call answers
`200` with `error`, an embedded problem whose `type` is the failure code.

A new Call starts fresh only with a **new** idempotency key. Replaying the key
that ended `failed` returns that failure, or `result_expired` after the Replay
window; it never runs the work again.

Each code links to its page under [Problem types](../problems/index.md). Each code's page says what to do.

| Code | Meaning |
| --- | --- |
| [`schema_rejected`](../problems/schema_rejected.md) | The answer schema could not be checked: no answer schema was present, or the schema does not compile. |
| [`no_final_call`](../problems/no_final_call.md) | The model did not produce the final answer the schema or tool request required. |
| [`parse`](../problems/parse.md) | The model's answer could not be parsed as JSON. |
| [`validation`](../problems/validation.md) | The answer did not validate against the output schema. |
| [`truncated`](../problems/truncated.md) | The model stopped before finishing because the output budget or the input context window ran out. |
| [`refused`](../problems/refused.md) | The provider explicitly refused the request. |
| [`empty_output`](../problems/empty_output.md) | The model returned no answer. |
| [`regex_timeout`](../problems/regex_timeout.md) | Validating the answer against a schema regular expression exhausted its time budget. |
| [`ambiguous`](../problems/ambiguous.md) | An Attempt may have executed and its outcome is unknown, so it may have been charged. |
| [`quota_exhausted`](../problems/quota_exhausted.md) | The provider account's quota or credit is exhausted. |
| [`provider_error`](../problems/provider_error.md) | The provider returned an error while executing the Attempt. |
| [`credential_expired`](../problems/credential_expired.md) | No valid credential was left at dispatch, for example because the supplied credential expired. |
| [`identity_mismatch`](../problems/identity_mismatch.md) | The supplied credential's verified identity is outside the identities the caller declared. |
| [`policy_denied`](../problems/policy_denied.md) | A routing rule denied the Deployment the Call tried to use. |
| [`capability_unavailable`](../problems/capability_unavailable.md) | The Call ended because no remaining Deployment can serve a required capability, or the only Deployment that could serve it would degrade the request and the caller set `on_degraded: fail`. |
| [`capability_rejected`](../problems/capability_rejected.md) | The provider refused a capability that the Deployment declared for this request. |
| [`rung_misconfigured`](../problems/rung_misconfigured.md) | The provider refused the Deployment's own configuration, credential, permission or model. |
| [`not_executed`](../problems/not_executed.md) | This Attempt did not execute; earlier Attempts may have been charged — read `charge`. |
| [`request_error`](../problems/request_error.md) | The provider rejected the request as invalid for every Deployment in the chain. |
| [`deadline_exceeded`](../problems/deadline_exceeded.md) | The Call's execution deadline passed before the Call could finish. |
| [`budget_exceeded`](../problems/budget_exceeded.md) | The Call ended because a day cap or its `max_cost` could not accommodate the next Attempt, or an Attempt overran its reservation. |
| [`retry_quota_exhausted`](../problems/retry_quota_exhausted.md) | The Call had no retry allowance left to continue. |
| [`attempt_ceiling_exhausted`](../problems/attempt_ceiling_exhausted.md) | The Call reached the maximum number of dispatched Attempts. |
| [`unsupported_by_worker`](../problems/unsupported_by_worker.md) | A worker could not run the stored request: it carries a member, delivery mode or block kind the worker does not understand. |

`budget_exceeded` is not always a pre-dispatch refusal: an over-reservation
ends the Call after the charged Attempt. Read `charge` before retrying.

The set is open. A provider error's embedded problem carries only the
provider's error code and type; the provider's error body is content.

## Retrying

The client packages retry `429` and every `5xx` with backoff, honouring
`Retry-After`; a `429 budget_exceeded` is returned to the caller instead of
retried. A `4xx` other than `429` will not change by repeating the same
request. The problem-types page says which types the clients retry
automatically; an application that uses the clients does not need its own
retry loop.

## Where to go next

- [Open enums and forward compatibility](open-enums.md)
- [Calls and their states](calls.md)
- [The problem-types reference](../reference/api/problems.md)
