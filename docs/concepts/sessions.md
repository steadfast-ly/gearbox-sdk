# Sessions and cancel

A **Session** is a Caller-supplied correlation id. Gearbox stores no
conversation state: the id groups Calls for counting, listing and one-call
cancel. A Call may also name a `parent` Call id, recording that it continues
another Call.

Session ids are opaque and must not carry personal data. A durable worker
typically uses one Session per unit of work and records the id next to its own
state.

## Reading a Session

`GET /v1/sessions/{id}` answers the per-state counts and the Session's total
charge. An id the Caller never used answers zero counts rather than `404`:
nothing can be absent from an opaque correlation id.

`GET /v1/sessions/{id}/calls` pages the Session's Calls, metadata only, keyed
by Call id. Content is never returned by a list.

## Cancelling a Call

`DELETE /v1/calls/{id}` records a cancel intent. A terminal Call is answered
unchanged. A worker with an Attempt in flight records that Attempt, so the Call
can still end `succeeded` or `failed`; otherwise it ends `cancelled`. A parked
Call is cancelled by the next run or by Gearbox's recovery pass.

## Cancelling a Session

`DELETE /v1/sessions/{id}/calls` cancels every non-terminal Call of the
Session. One request processes a bounded batch, and the response's `more` flag
says that Calls with no cancel intent remain: send the `DELETE` again to
continue. The client packages repeat it until `more` is false and deduplicate
the Calls they touched by id.

A Call the batch touched that is still running does not set `more`; its cancel
is recorded and handed to its worker. A Call that vanished between the
candidate query and its cancel is skipped rather than answered `404`.

Cancel the Session when the work that owns it is cancelled, never on process
shutdown: a restarted worker re-attaches by idempotency key, and a shutdown
cancel would kill work another worker is waiting for.

## Where to go next

- [Idempotency and replay](idempotency.md) — how a restarted worker re-attaches.
- [Calls and their states](calls.md)
