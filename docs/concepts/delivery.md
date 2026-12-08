# Sync and async

`delivery` chooses how long the accept request waits for the Call to finish.

| `delivery` | Behaviour |
| --- | --- |
| `sync` (default) | The request waits up to `wait_seconds` for a terminal state. |
| `async` | The request answers as soon as the Call is accepted. |

| Answer | Meaning |
| --- | --- |
| `200` | The Call is terminal. `failed` is a `200` too. |
| `202` | The Call is accepted and still running. |

A sync wait that runs out answers `202` with the Call's metadata as it stands
at the end of the wait, and the Call keeps running. Poll `GET /v1/calls/{id}`,
or use the client's `Run` / `run`, which follows the `202` for you.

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
- [Model references and fallback](models.md)
- [Errors and problem types](errors.md)
