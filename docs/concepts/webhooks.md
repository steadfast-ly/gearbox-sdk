# Webhooks

A Caller can have webhook endpoints configured for it. The endpoints that
receive an event are those of the configuration entry that accepted the Call.
Gearbox POSTs one event per (Call, endpoint, event) when a Call reaches a
terminal state — sync Calls too. There is no endpoint API and no per-request
URL: the endpoints and their signing secret are Instance configuration, and a
Call cannot choose one.

## Events

| Event | When |
| --- | --- |
| `call.succeeded` | The Call finished successfully. |
| `call.failed` | The Call finished with an error. |
| `call.cancelled` | The Call was cancelled. |

The set is open. Match an event to a sync answer by `call.id`, never by the
event `id`.

## Payload

The body is a [`WebhookEvent`](../reference/api/schemas.md#schema-WebhookEvent):
`id`, `schemaVersion`, `type`, `caller`, `occurredAt` and `call`. `call` is the
same metadata `GET /v1/calls/{id}` answers, rendered without content:
`content`, `output`, `stop_reason` and `usage` are never delivered. The sending
identity fetches the result with `GET /v1/calls/{id}` while the Call is inside
the [Replay window](retention.md).

`id` is stable across redelivery; deduplicate on it. `occurredAt` is the instant
the Call reached its terminal state.

## Signature

Every delivery carries two headers:

| Header | Value |
| --- | --- |
| `X-Gearbox-Timestamp` | RFC 3339, fractional seconds when non-zero. |
| `X-Gearbox-Signature` | `sha256=<hex>`, an HMAC-SHA256 over `"<timestamp>.<raw body>"` with the endpoint's configured secret. |

The timestamp is the value in `X-Gearbox-Timestamp`, and the signature covers
`"<that timestamp>.<raw body>"`. Rebuild the signed string from the two headers
and the raw body, and compare it in constant time.

The timestamp is the delivery attempt's time, re-stamped on every retry. A
receiver can therefore enforce a short freshness window — five minutes is a
safe default, allowing for clock skew — without refusing a late redelivery: a
retry carries a fresh timestamp. Deduplicate by `id` regardless; a replayed
event has the same `id`. `occurredAt` is the terminal instant, stable across
redelivery, and is not the signed timestamp.

## Delivery

Delivery is at-least-once. Any `2xx` acknowledges the event. A `5xx`, a timeout
or a transport error is retried with jitter for an Instance-configured attempt
count (25 by default) and never past the Replay window; a delivery that reaches
the window is finalised `expired`. A `4xx` other than `408` and `429` is
finalised without a retry, and so is a `3xx`, because redirects are never
followed. An endpoint that is configured but not yet known to the server
handling the delivery, or an event type the endpoint is not configured for, is
retried the same way. Retries are jittered and bounded by the Replay window, so
the last attempt lands within 24 hours of the terminal write by default.

The payload carries no content and no credential.

## Where to go next

- [Calls and their states](calls.md)
- [Retention: content and metadata](retention.md)
- [Idempotency and replay](idempotency.md)
