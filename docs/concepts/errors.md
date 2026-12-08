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
| `400` | The request is malformed, the schema does not compile, a feature is unsupported, or the key is missing. |
| `401` | The credential was rejected. |
| `403` | The identity lacks the route's scope. |
| `404` | The Call does not exist or belongs to another Caller — deliberately indistinguishable. |
| `409` | The idempotency key was reused with a different body. |
| `413` | The body or the credential header exceeded its limit. |
| `422` | The catalog, the policy or the model's capabilities cannot serve the request, a credential is missing or expired, or `max_cost` is below the first Attempt's reservation. |
| `429` | The Caller's queue is full, or a day cap has no room; honour `Retry-After`. |
| `500` | An unexpected failure; the request ID correlates it with the server's log. |
| `503` | Gearbox could not decide; the same request may succeed shortly. |

## What a failed Call carries

Once a Call exists, its failure is not an HTTP error. A `failed` Call answers
`200` with `error`, an embedded problem whose `type` is the failure code.

A new Call starts fresh only with a **new** idempotency key. Replaying the key
that ended `failed` returns that failure, or `result_expired` after the Replay
window; it never runs the work again.

| Code | Meaning | Can a new Call help? |
| --- | --- | --- |
| `schema_rejected` | The answer could not be checked: no answer schema, or one that does not compile. | Only with a corrected schema or a different model. |
| `no_final_call` | The model never produced the final answer. | Yes, with a clearer instruction or a different model. |
| `parse` | The answer could not be parsed as JSON. | Yes, with a clearer instruction or a different model. |
| `validation` | The answer did not validate against the schema. | Yes, or fix the schema. |
| `truncated` | The output budget ran out. | Yes, with a larger `max_tokens`. |
| `refused` | The provider signalled a refusal. | Only with different input; it is not retried. |
| `empty_output` | The model returned nothing. | Yes, with a clearer instruction or a different model. |
| `regex_timeout` | The schema's regex budget ran out. | Yes, with a simpler pattern. |
| `ambiguous` | An Attempt may have executed and its outcome is unknown. | Yes; check the charge first. |
| `quota_exhausted` | The provider's quota is exhausted. | Only after the quota resets. |
| `provider_error` | The provider returned an error. | Yes. |
| `credential_expired` | No valid credential was left at dispatch. | Yes, with a valid credential. |
| `identity_mismatch` | The credential's verified identity is outside the Caller's declared identities. | Only with a matching credential. |
| `policy_denied` | A routing rule denies the Deployment. | Only after the policy changes. |
| `capability_unavailable` | No Rung serves a requested capability. | Only with a different requirement. |
| `rung_misconfigured` | The last Rung is disabled. | Only after an operator clears it. |
| `deadline_exceeded` | The execution deadline passed. | Yes, with a longer `deadline_seconds`. |
| `budget_exceeded` | A day cap or `max_cost` refused the Call before dispatch, or an Attempt completed, charged more than its reservation, and the Call ended after it. | For a refusal, wait for the cap or raise `max_cost`. For an overrun, the Attempt is already charged; read `charge` before submitting another Call. |
| `retry_quota_exhausted` | The retry bucket is empty. | Yes, after it refills. |
| `attempt_ceiling_exhausted` | The 12-Attempt ceiling was reached. | Yes; a new Call has a fresh ceiling. |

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
