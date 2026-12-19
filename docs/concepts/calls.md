# Calls and their states

A **Call** is one model request. Accepting it writes a durable job, so the work
runs whether or not the client stays connected, and its result can be read
later by id.

## The lifecycle

```
accepted → running ⇄ waiting → succeeded | failed | cancelled
```

| State | Meaning |
| --- | --- |
| `accepted` | Written, not dispatched yet. |
| `running` | An Attempt is in flight, or the Call is about to dispatch one. |
| `waiting` | Parked until a not-before time, usually a provider's `Retry-After` or a quota window. No worker and no capacity slot is held. |
| `succeeded` | The Call finished and its answer is available. |
| `failed` | The Call finished with a typed error in `error`. |
| `cancelled` | The Call was cancelled before it finished. |

The terminal set is fixed at `succeeded`, `failed` and `cancelled`; a new
outcome is a typed error under `failed`. The state value is open, so a client
passes a value it does not know through unchanged.

A disconnect only detaches a waiter. Nothing cancels a Call except `DELETE` on
the Call or its Session, or an operator cancel.

## What every response carries

Once a Call exists, every response carries its metadata:

| Field | Meaning |
| --- | --- |
| `id` | The Call id. |
| `state` | The current state. |
| `charge` | Micro-USD charged so far. |
| `ambiguous` | An Attempt may have executed and its outcome is unknown. |
| `flags` | What the Call degraded, as open values. |
| `resolved` | The Deployment chain the Call resolved to, and the catalog and price revisions it was built from. |
| `attempts` | One entry per dispatched Attempt, with its purpose, outcome, usage and charge. |
| `validity` | Present for a schema Call, a strict client tool or a forced client tool. |

A `succeeded` Call adds `content`, `output`, `stop_reason` and `usage` when its
answer is returned — on the terminal sync response, or on the sending
identity's later read of the Call. A schema Call also adds `fragments` there. A
`failed` Call adds `error`, an embedded problem document whose `type` is the
failure code. A failed Call is answered with HTTP `200`: the request succeeded,
the model work did not.

## Reading a Call

`GET /v1/calls/{id}` answers the current metadata, and the sealed result while
it is inside the [Replay window](retention.md). `GET /v1/calls` lists metadata
only, filtered by time, Alias or Selector, state and tag. A list, a Session
read and a cancel never return content.

On the content path (`?content=true`) a `store` Caller's Reader also receives
`request`, the stored request in Gearbox's internal shape. Image and document
blocks in it show an `s3` source as a reference with its resolved `version_id`
and `sha256`, never the fetched bytes. When the stored request cannot be parsed
or has no locatable model request, it is withheld and the read answers
`request_unavailable: true`. See [Retention: content and metadata](retention.md)
and [Images and documents](media.md).

## Cancelling

`DELETE /v1/calls/{id}` records a cancel intent and answers the state the Call
is in. A terminal Call is answered unchanged. A worker with an Attempt in
flight records that Attempt, so the Call can still end `succeeded` or `failed`;
otherwise it ends `cancelled`. A parked Call is cancelled by the next run or by
Gearbox's recovery pass. See [Sessions and cancel](sessions.md).

## Where to go next

- [Sync, async and stream](delivery.md) — how long the accept request waits or streams.
- [Webhooks](webhooks.md) — terminal events pushed to a configured endpoint.
- [Idempotency and replay](idempotency.md) — sending the same request twice.
- [Errors and problem types](errors.md) — what a failed Call carries.
