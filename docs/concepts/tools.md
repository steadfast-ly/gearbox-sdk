# Tools and forced tools

`tools[]` declares client tools: `name`, `description`, a JSON Schema
`input_schema`, an optional `strict`, and an optional cache marker.
`tool_choice` is `auto`, `any`, `none`, or `{"name": "..."}`.

## A tool-use turn

When the model calls client tools and no forced client tool is pending, the
response is returned unvalidated as a tool-use turn: `tool_use` blocks in
`content`, with any text beside them. Your application runs the tool and sends
the result back as a `tool_result` block carrying the same `tool_use_id`, in the
next Call. Gearbox holds no conversation state, so the transcript travels in
`messages`.

## Forced tools

Naming a tool in `tool_choice` makes the response always that tool's
`tool_use` with validated arguments. Gearbox picks the wire form each Rung
supports, disables parallel tool use so exactly one call comes back, and
validates the arguments against the tool's `input_schema`.

A forced client tool governs the turn, so an `output_schema` is not carried
beside it. Forcing is gated on thinking: a Call that asks for thinking is
answered through a weaker form — a native wrap, or `auto` plus an instruction —
on Rungs that refuse a forced choice beside it.

A tool name starting `gearbox_` is reserved and refused with `400`.

## Strict tools

`strict: true` asks for the provider's native schema mode for that tool's
arguments. It is a capability of the Rung, not a promise: a Rung without a
native mode falls back to validating the arguments after the call. The answer
is still validated, but the provider did not enforce a grammar.

## Streaming is not part of this version

A tool-use turn is returned whole. There is no streaming API in this version,
and no partial tool-input deltas.

## Where to go next

- [Structured output and validity](structured-output.md)
- [Calls and their states](calls.md)
- [The API reference](../reference/api/calls.md)
