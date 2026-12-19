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

## Media in tool results

A `tool_result` carries either `content` (a plain string) or `content_blocks`
(a non-empty array of `text`, `image` and `document` blocks), never both;
setting both is `400 request_invalid` at the `tool_result`. Text-only
`content_blocks` is valid, and a nested `tool_result` is refused. A media
block is accepted in a `tool_result` and in `user` turns, and refused
`400 unsupported` in `system` and `assistant` turns.

A media-carrying tool result is served only where the provider places it
natively: OpenAI and OpenRouter Rungs are skipped, as is any Rung where the
result would need text fallback (an undeclared tool or no matching prior
`tool_use`), and Bedrock or Anthropic Rungs whose `tool_use_id` is outside the
provider's native ID grammar. A skip of the Rung that would dispatch marks the
Call `degraded_rung` (at accept for the first Rung, or at fallback when a skip
is crossed); when no Rung is left the Call is `422 capability_unavailable`. See
[Images and documents](media.md).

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

## Streaming tool calls

A streamed Call relays a tool-use turn's blocks as they arrive: `block.start`
with the tool's `id` and `name`, `block.delta` with `input_json` fragments, and
`block.stop`. Tool input still arrives as deltas only when the dispatched
Deployment allows eager input streaming; Anthropic and Bedrock-Claude
Deployments without `capabilities.eager_tool_streaming` buffer the arguments
until the tool call completes, while OpenAI-format lanes stream them as the
provider sends them. A tool-use turn stays provisional until `call.end`: run
the tool only from a successful `call.end`. See [Streaming
Calls](streaming.md).

## Where to go next

- [Images and documents](media.md) — media blocks in messages and tool results.
- [Structured output and validity](structured-output.md)
- [Calls and their states](calls.md)
- [The API reference](../reference/api/calls.md)
