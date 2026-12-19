# Sync, async and stream

`delivery` chooses how long the accept request waits for the Call to finish.

| `delivery` | Behaviour |
| --- | --- |
| `sync` (default) | The request waits up to `wait_seconds` for a terminal state. |
| `async` | The request answers as soon as the Call is accepted. |
| `stream` | The request answers `200 text/event-stream` and relays events until the Call is terminal or the stream window ends. |

| Answer | Meaning |
| --- | --- |
| `200` | The Call is terminal. `failed` is a `200` too. |
| `200 text/event-stream` | A `stream` Call; the answer is an SSE event stream. |
| `202` | The Call is accepted and still running. |

A sync wait that runs out answers `202` with the Call's metadata as it stands
at the end of the wait, and the Call keeps running. Poll `GET /v1/calls/{id}`,
or use the client's `Run` / `run`, which follows the `202` for you.

## Streaming

`delivery: "stream"` is the third delivery. Streaming is fixed at accept and
stored on the Call, so a replay with the same key is always the same kind of
request. The POST answers an SSE stream; the stream's window is `wait_seconds`,
capped by the Instance's maximum stream window (15 minutes by default). A
disconnect only detaches the reader: the Call continues, and the client
re-attaches with `GET /v1/calls/{id}/events` or by replaying the POST with the
same idempotency key. `DELETE` is the cancel. The JSON clients' `CreateCall` /
`Run` and `create_call` / `run` refuse `delivery: "stream"`; use `StreamCall` /
`stream_call` and their `AttachStream` / `attach_stream` companions. See
[Streaming Calls](streaming.md) for the event vocabulary, resets, gaps,
degraded Rungs and the operator switch.

`wait_seconds` is capped by the Instance's maximum wait, 25 seconds by default.
Omitting it means the cap, not an unbounded wait. A sync wait that fails before
it could read the Call answers `503 unavailable` carrying the accepted Call's
`call_id` and a `Location` header; poll or cancel that Call like any other.

## Two deadlines

| Field | Bounds |
| --- | --- |
| `wait_seconds` | The HTTP wait only. |
| `deadline_seconds` | The Call's execution, which survives a disconnect. Capped by the Instance's maximum execution deadline, one hour by default. |

A short wait does not shorten the work. Setting `delivery: async` and polling
is the normal shape for a durable worker; a sync wait is for an interactive
caller that wants the answer in the same request.

## Waiting

`waiting` means the Call is parked until a not-before time, usually a
provider's `Retry-After`. A parked Call holds no worker and no capacity slot.
Waiting is not an error and needs no client action; the Call resumes on its
own. If the not-before time cannot fit the remaining execution deadline, the
Call falls over to another Deployment instead of waiting.

## Where to go next

- [Calls and their states](calls.md)
- [Streaming Calls](streaming.md)
- [Model references and fallback](models.md)
- [Errors and problem types](errors.md)
