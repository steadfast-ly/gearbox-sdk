# Streaming Calls

A Caller can ask Gearbox to relay a Call's output live as Server-Sent Events
(SSE). Streaming is a property of the Call, fixed at accept: the worker uses
each Rung's streaming API where the Deployment allows it, relays each Attempt's
output, tells the client when provisional output must be discarded, and ends
with the same terminal Call body a sync `200` carries.

Streaming works only on a Gearbox server with streaming switched on
(`GEARBOX_ENABLE_STREAMING`). See [The operator switch](#the-operator-switch)
for the operator side, and note that streaming iterators (`StreamCall`/
`AttachStream` in Go, `stream_call`/`attach_stream` in Python, and the buffered
pydantic-ai streaming) require SDK `v0.3.0` or later.

A streamed Call is still one durable job. Disconnecting detaches the reader; the
Call continues and its result stays readable. `DELETE /v1/calls/{id}` (or
`cancel_call` / `CancelCall`) is the cancel.

## Requesting a stream

Send `POST /v1/calls` with `"delivery": "stream"` in the body and
`Accept: text/event-stream`:

- Refusals before the Call row commits (`400`, `409`, `413`, `422`, `429`) are
  ordinary problem documents; no stream starts.
- After the commit, the answer is `200` with `Content-Type: text/event-stream`.
  A stream that cannot start after the commit answers `503 unavailable` with
  `call_id` and `Location`; the Call continues, so poll or attach to it.
- A provider failure before any output arrives in-band as `call.end` with
  `state: "failed"`, not as an HTTP error.
- `delivery` is inside the idempotency digest, so a replay with the same key and
  body always has the same delivery kind.

The SDKs expose dedicated streaming methods:

| Client | Open a stream | Re-attach | Terminal result |
| --- | --- | --- | --- |
| Go | `Client.StreamCall` | `Client.AttachStream` | `*StreamCallEndEvent` from `event.Decode()` |
| Python | `Client.stream_call` / `AsyncClient.stream_call` | `attach_stream` | `stream.result` (a `StreamCallEndEvent`) |

The JSON methods refuse `delivery: "stream"` locally, before choosing a key or
sending a request: Go `CreateCall` and `Run` return `ErrStreamDelivery`; Python
`create_call` and `run` raise `ValueError("delivery 'stream' needs stream_call")`.
A `delivery: "stream"` Call must be opened with the streaming method; a sync or
async Call cannot be turned into a stream later.

The stream's window is `wait_seconds`, capped by the Instance's maximum stream
window (15 minutes by default). Omitting it means the cap; `0` answers
`call.start` then `call.detached` at once. The window ends no later than the
Call's execution deadline plus a short margin. A replay of a terminal Call
answers `call.start` + `call.end` whatever its window.

## Event vocabulary

Each SSE `event:` name is repeated as `type` in the JSON `data`. One JSON object
is sent per event; `: ping` comments are keepalives every 15 seconds without
another write and must be skipped by the parser.

| Event | Data | When |
| --- | --- | --- |
| `call.start` | the accepted Call's `id`, `state`, `resolved`, `flags` | first, always; carries the id needed for `DELETE` |
| `call.state` | `state`, plus `not_before` when `waiting` | every state change after `call.start`, e.g. parked on a `Retry-After` between Attempts; on attach, right after `call.start` when the Call is not `running` |
| `attempt.start` | `number`, `purpose`, `rung`, `deployment` | an Attempt is dispatched |
| `reset` | `attempt`, `purpose`, `rung` | discard every block shown since the previous `reset` |
| `gap` | `reason` (`expired`, `unknown_id`, `relay_stopped`), `attempt` | events the reader should have are missing; discard that Attempt's provisional state and show nothing more for it until the next `reset` (a later Attempt) or `call.end` |
| `block.start` | `index`, `block` (`type`; `id` and `name` for `tool_use`) | a content block opens |
| `block.delta` | `index`, `delta`: `{type: text, text}`, `{type: input_json, partial_json}`, `{type: thinking, thinking}`, `{type: signature, signature}` | a fragment (`thinking` and `signature` are reserved and emitted in a later wave) |
| `block.stop` | `index` | the block closes |
| `call.end` | the terminal Call, exactly the body a sync `200` carries (`content`, `output`, `stop_reason`, `usage`, `attempts`, `charge`; `error` when `failed`) | last, on a terminal state |
| `call.detached` | the Call's metadata as it stands, like a `202` | last, when the stream ends before the Call does |

Rules that every client must honour:

- **Provisional until `call.end`.** A closed block, `tool_use` included, can
  still be replaced by a later Attempt. Execute tools and act on content only
  from a successful `call.end`. `call.end` is the authoritative answer; a
  validated `output` that differs from the streamed text gets no `reset`, so
  replace the provisional text from `call.end`.
- **Indexes.** `index` is the block's position in its Attempt's content, from
  0, restarting with each Attempt. Blocks the stream does not carry leave gaps.
  Within an Attempt blocks open in index order, a delta always follows its
  block's start, and two Attempts' events never interleave. A block left open
  when its Attempt dies is closed implicitly by the next `reset` or by
  `call.end`.
- **Reasoning is not streamed.** The stream carries no `thinking` or
  `redacted_thinking` block and no `thinking` or `signature` delta. Reasoning
  arrives in `call.end.content` as in a sync response; suppressed blocks leave
  gaps in `index`. A thinking-heavy turn can show only keepalives before the
  first answer block; the idle timer starts at the first content event, so long
  reasoning is not cut.
- **Open enums.** `type`, `delta.type` and `block.type` are open values. A
  client passes an unknown event type through: Go decodes it as
  `StreamEventUnknown` (`Type` and raw `Data`), Python yields
  `StreamEventUnknown(id, type, data)`. Go's `StreamEvent` is the raw frame;
  Python's typed event union is `StreamEventModel`. A known type whose data
  does not decode is an error.
- **Event ids mark resume points.** `call.start` carries `id: 0.0` only on an
  attach without a cursor; on a resume it carries no `id:` line. `attempt.start`
  is `<n>.0`; block events are `<n>.<seq>`. `reset`, `gap`, `call.state`,
  `call.end`, `call.detached` and pings carry no `id:` line, so the client's
  cursor advances only on numbered frames and never moves backwards.

## Reset, gap and detach

- **`reset`** is sent just before a later Attempt's `attempt.start` to every
  attached reader that has received blocks since the previous `reset`. Discard
  everything shown since the previous `reset`. A reader that has seen nothing
  gets none: a failure before any output falls back invisibly. `purpose`
  (`initial`, `repair`, `re_ask`, `downgrade`, `truncation`) and `rung` tell a
  same-Rung retry from a fallback. A re-attached reader counts as having seen
  everything up to its cursor, so a cursor inside a superseded Attempt gets the
  `reset`. Local repair never streams; the provisional text stays as the model
  wrote it and `call.end` carries the repaired `output`.
- **`gap`** means events the reader should have are missing (`reason` is
  `expired`, `unknown_id` or `relay_stopped`, with the `attempt` it names).
  Discard that Attempt's provisional state and show nothing more until the next
  `reset` (a later Attempt) or `call.end`. No further block event of that
  Attempt is sent.
- **`call.detached`** ends the stream before the Call does — the stream window
  ran out, an API replica drained, or a slow reader fell behind. The Call keeps
  running. Keep the last cursor and re-attach; do not resend the work.

## Re-attaching with a cursor

There are two ways in, with one set of cursor rules:

1. **Replay the POST** with the same `Idempotency-Key` and the same body. It
   attaches to the running Call instead of accepting a second one.
2. **`GET /v1/calls/{id}/events`** with the cursor in `Last-Event-ID` or
   `?after=<id>`. Go wraps it as `Client.AttachStream(ctx, callID, cursor)`;
   Python as `client.attach_stream(call_id, after=cursor)`.

Every attach answers in this order: `call.start`; `call.state` when the Call is
not `running`; `reset` when the cursor lies in a superseded Attempt; `gap` when
events are missing; then numbered events strictly after the effective cursor.
With a cursor, the stream continues after that event; a cursor inside a
superseded Attempt continues from the current Attempt's first event; without a
cursor it starts at the current Attempt's first event. A resume's `call.start`
is unnumbered, so disconnecting right after it leaves the cursor unchanged and
the next attach resumes from the same point.

Only the Call's sending identity attaches; another identity of the same Caller
gets metadata only. A terminal Call answers `call.start` + `call.end`, rendered
by the same identity- and Replay-window-aware path as a read: past the Replay
window a succeeded Call's sending identity gets the metadata with
`result_expired`. `GET …/events` on a Call not created with `delivery: stream`
answers a problem document while it runs and `call.start` + `call.end` once
terminal. Browser `EventSource` cannot send the bearer header, so the GET serves
server-side and `fetch` clients.

A re-attach is bounded per API replica at 4 concurrent attaches per (identity,
Call) and 64 per identity; the initial stream is never counted, and a slot is
released when its session ends. Past either cap an attach answers `429
rate_limited` with `Retry-After: 1`; the clients never retry a stream
themselves—retrying is the Caller's decision—and surface that as the rate-limit
problem with `retry_after`. Each read has an idle bound (45 seconds, three
keepalives in the clients), and expiry is an interrupted stream that the Caller
can re-attach. Python's `deadline_at` bounds only opening a stream (connect,
write and response headers); the body read keeps the 45-second idle bound, so
for a total deadline use `abort()` (sync) or `asyncio.timeout` with `aclose()`
(async).

## Recovery by idempotency key

Choose the idempotency key before any network call and keep it with the work
item. The streaming errors carry everything needed to resume:

- Go: every yielded error is a `*StreamError` with `Err`, `IdempotencyKey`,
  `CallID` and `Cursor`; `errors.Is` matches the sentinel errors
  (`ErrStreamInterrupted`, `ErrStreamEventTooLarge`, problem-type sentinels
  such as `ErrRateLimited`) and context errors, and `errors.As` reaches the
  `*gearbox.StreamError` or a problem `*gearbox.Error`.
- Python: a stream error carries `idempotency_key`, `call_id` and `cursor` on
  the exception. An EOF before `call.end` or `call.detached`, an idle timeout
  or a connection reset raises `StreamInterruptedError` (a `TransportError`)
  with those fields; so does a read timeout or reset while waiting for the
  response headers.

A cut before any frame arrives leaves `CallID` empty but keeps the key: replay
the POST with that key and body to reach the same Call (an idempotent replay
re-attaches and counts against the re-attach cap of 4 per Call, 64 per
identity). A cut after `call.start` also has the Call id and cursor: re-attach
with the cursor, or replay the POST with the key. A `503` with
`call_id`/`Location` means the Call was accepted but
the stream could not start; poll or attach to that Call, never resend with a
new key.

## Cancel is not detach

Closing a stream — leaving the Python `with` block, cancelling the task or
context, `break` out of the Go iterator, or `CallStream.abort()` in Python —
only **detaches**: the response body closes, no `DELETE` is sent, and the Call
continues to terminal. In Python, a blocked read on an aborted stream, or any
read on a closed one, raises `RuntimeError("stream is closed")` carrying the
stream's `idempotency_key`, `call_id` and `cursor`, not
`StreamInterruptedError`. Process shutdown never cancels either. A chat Caller
that abandons a turn calls `DELETE /v1/calls/{id}` explicitly (`CancelCall` in
Go, `cancel_call` in Python) when the user leaves.

`DELETE` records a cancel intent and answers the state the Call is in. A
terminal Call is answered unchanged. `DELETE` cancels the worker: an Attempt in
flight ends `cancelled` unless the provider's response wins first, in which
case the Call ends `succeeded` or `failed` with that response. A parked Call is
cancelled by the next run or by Gearbox's recovery pass.

## Degraded Rungs

Streaming is not a Rung skip. A Deployment runs on the provider's streaming API
only when the operator declares `capabilities.streaming: true` (default
`false`). On any other Rung the Attempt runs unstreamed and its blocks are
relayed whole when the Attempt ends, marked with the `degraded_rung` Call flag.
`on_degraded: "fail"` refuses that degradation: at accept for the first Rung, at
dispatch for a fallback Rung. The stream idle timeout never applies to an
unstreamed Attempt.

A provider stream-permission refusal — Bedrock's `AccessDeniedException` naming
`bedrock:InvokeModelWithResponseStream`, recognised only on that positive
evidence — re-sends the Attempt unstreamed on the same Rung (counted toward the
12-Attempt ceiling, drawing no retry quota), marks it `degraded_rung`, and
honours `on_degraded: "fail"` at dispatch. A negative verdict is kept per
(Deployment, credential revision) for an instance credential and per Call and
supplied-credential set for a supplied one; replacing the Call's supplied
credentials drops it. It never disables the Rung and never changes streaming
for another credential.

## Eager tool input per Deployment

Anthropic buffers a tool call's arguments until the call is complete unless the
request asks for eager input streaming. The Anthropic and Bedrock-Claude
adapters set `eager_input_streaming` on a streamed Call's tools only when the
dispatched Deployment declares `capabilities.eager_tool_streaming: true`
(default `false`; boot refuses it on other providers). Without the flag those
Deployments buffer tool input until the tool call completes; the OpenAI-format
lanes stream tool-input deltas as the provider sends them. Eager input is not a
skip reason. Forced tool calls stream `input_json` deltas under the tool's id,
and a tool-use turn's deltas assemble to the same `input` `call.end` carries.

## The operator switch

Streaming is gated per Instance by `GEARBOX_ENABLE_STREAMING` (default
`false`). While it is off:

- a new `delivery: "stream"` request is refused `400 request_invalid` with
  detail `/delivery: delivery must be "sync" or "async"` (the pre-streaming
  answer);
- `GET /v1/calls/{id}/events` answers `404 not_found` (`no such endpoint`) for
  a Call that is not a stored stream Call;
- `GET /v1/aliases` reports each Deployment's declared `capabilities.streaming`
  as before, with the same ETag for the same Instance.

A Call stored with `delivery: "stream"` while the switch was on keeps the
switched-on behaviour until it is terminal: replaying its POST and attaching to
`GET /v1/calls/{id}/events` still deliver its remaining events and `call.end`.
The worker does not read the switch. Turn it on only after every worker and API
pod runs the streaming build; for a rollback, turn the switch off first.

## Where to go next

- [Sync, async and stream](delivery.md) — the other two deliveries.
- [Calls and their states](calls.md) — the Call lifecycle.
- [Idempotency and replay](idempotency.md) — keys and replay.
- [Sessions and cancel](sessions.md) — cancel semantics.
- [The Go guide](../guides/go.md) and [the Python guide](../guides/python.md) —
  `StreamCall`/`AttachStream` and `stream_call`/`attach_stream`.
- [Other languages (HTTP)](../guides/http.md) — the raw SSE flow.
