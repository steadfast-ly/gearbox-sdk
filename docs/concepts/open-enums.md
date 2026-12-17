# Open enums and forward compatibility

Response enums are **open**. A value a client does not know is passed through
unchanged: a new Call state, flag, Attempt purpose, stop reason, validity mode,
problem type or webhook event never breaks a client built before it existed.

Open enums are marked with `x-open-enum` in the contract rather than a JSON
Schema `enum` constraint. Generated clients type them as strings and expose a
membership helper — `Known()` in Go, `is_known()` in Python — rather than a
closed switch.

| Example | Values today |
| --- | --- |
| Call `state` | `accepted`, `running`, `waiting`, `succeeded`, `failed`, `cancelled` |
| Call `flags[]` | `degraded_rung`, `cost_over_reservation`, `cost_unpriced`, `cost_divergence`, `context_promoted`, `identity_unverified` |
| Attempt `cost_flags[]` | `cost_unpriced`, `cost_unpriced:no_usage`, `cost_unpriced:no_tier`, `cost_unpriced:unplaceable_usage`, `cost_over_reservation`, `cost_divergence`, `cost_unbilled` |
| `validity.rungs[].mode` | `native`, `plain_tool`, `prompted`, `forced_tool` |
| Media source `type` | `base64`, `s3` |
| Problem `type` | The Caller API's values, on the [problem-types page](../reference/api/problems.md). |

Request enums are closed by default. `delivery`, `on_ambiguous`,
`on_degraded`, the message `role`, the content-block `type` and
`tool_choice` are validated at accept; an unknown value is `400`.

A request enum marked `x-open-enum` is open too. A media source's `type`
(`base64`, `s3`) is open so a later source kind is additive: a client built
before it passes the unknown value through to the server instead of refusing
it, and the server decides whether it can serve it; today an unknown value is
`400 unsupported` at `/source/type`. The content-block `type` stays closed.

## Writing against an open enum

- Always keep a default branch.
- Do not reject a response because an enum value is new.
- Do not switch exhaustively on an open enum without a fallback.
- Use the membership helper for logging and metrics, not for control flow that
  drops unknown work.

A new value is an additive change under `/v1`. Removing or repurposing a value
would be a breaking change and ships as `/v2`; `/v1` stays served for at least
six months after `/v2` is released.

## Where to go next

- [The API contract](contract.md)
- [Versioning](versioning.md)
- [Images and documents](media.md) — the open media source `type`.
- [Errors and problem types](errors.md)
