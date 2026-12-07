# Idempotency and replay

Every `POST /v1/calls` carries an `Idempotency-Key`. The key is scoped per
Caller and bound to a digest of the request body; the credential header is not
part of the digest.

## The four answers

| Situation | Answer |
| --- | --- |
| Same key, same body, Call running | A sync replay enters the wait; an async replay answers `202` with the Call id. |
| Same key, same body, Call terminal, inside the Replay window | `200` with the Call re-rendered from its current state and sealed response, at no charge. |
| Same key, same body, after the Replay window | The Call's metadata with `result_expired`; the Call never runs again. |
| Same key, different body | `409 idempotency_conflict`. |

A replay never dispatches the Call again and is never charged.

## The Replay window

A Call's sealed result — `content`, `output`, `stop_reason`, `usage` and
`fragments` — stays readable from the moment the Call reaches a terminal state
for the Replay window: 24 hours by default, configured per Instance. Past it
the sending identity reads the metadata with `result_expired`, and the result
never comes back. A webhook delivery that has not been acknowledged is
finalised `expired` rather than retried past the window.

## Sending identity

The **sending identity** is the authenticated identity that sent the Call.
While the sealed result is inside the window, that identity reads the result.
Every other identity of the same Caller reads metadata only, and never
`result_expired`.

## Durable workers

Generate and persist the key *before* the request. A worker that restarts then
re-sends the same key and re-attaches to the Call instead of paying for a
second one. The Go client exposes `NewIdempotencyKey` and `WithIdempotencyKey`;
the Python package exposes `new_idempotency_key` and an `idempotency_key`
argument.

The client generates a key when none is supplied and reuses it across transport
retries, so a retry can never accept a second Call. But a key generated in
memory is lost with the process: for work that must survive a restart, persist
your own key first.

A replay of a running sync Call enters the wait exactly like a fresh Call; it
does not answer `202` early. An attach that carries credentials also refreshes
the Call's supplied credentials.

Trying the same work again after the Call ended `failed` needs a **new** key.
The persisted key replays the failed Call, and after the Replay window it
answers `result_expired`; neither runs the work again. A failed Call is a
terminal outcome, not a retryable state.

## Where to go next

- [Calls and their states](calls.md)
- [Retention: content and metadata](retention.md) — the Replay window in
  context.
- [Adopting Gearbox](../guides/adopting.md) — the durable-worker checklist.
