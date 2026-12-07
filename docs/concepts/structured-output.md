# Structured output and validity

Send `output_schema` — a JSON Schema, 2020-12 by default — or force a client
tool, and Gearbox guarantees that the answer validates against the schema it
was given. The guarantee covers the Call, not one provider: Gearbox chooses how
each Rung carries the schema and repairs the answer before returning it.

## What Gearbox does

1. **Compiles the schema at accept.** A malformed schema is
   `400 schema_invalid`; a schema that cannot be compiled at all is a typed
   failure, never a silent `null`.
2. **Carries it on each Rung in the strongest mode that Rung supports:** the
   provider's native structured-output format, the plain `gearbox_final_result`
   tool, or the schema in the prompt.
3. **Applies local repairs without a model call:** strict parse, extraction
   from a single fenced block, syntax fixes such as trailing commas, a null the
   provider's optional-field rewrite introduced, and unambiguous shape
   coercions. Each fix is named and recorded.
4. **Re-asks the model with the validation errors** when local repair is not
   enough. `repairs` sets how many model repairs a Rung conversation may spend:
   0 to 3, default 1.
5. **Validates the final answer against the Caller's original schema**, not the
   provider projection, and returns it as `Call.output`.

`output` is whatever the schema allows: an object, an array or a scalar. It is
content, so it appears on a content path.

## `validity`

A Call that carried a schema, a strict client tool or a named forced tool
answers `validity`:

| Field | Meaning |
| --- | --- |
| `rungs[]` | One entry per Rung, in chain order. |
| `rungs[].mode` | The mode the Rung can serve: `native`, `plain_tool`, `prompted` or `forced_tool` (open). |
| `rungs[].used_mode` | The mode an Attempt actually dispatched under; a provider's "schema too complex" refusal can lower it. |
| `rungs[].dropped_keywords` | Every transform applied to the Rung's carrier. |
| `rungs[].limits_hit` | The Rung's limits the schema reached. |
| `rungs[].rewrite_optional` | The optional-to-required-and-nullable rewrite ran on this Rung. |
| `fixes[]` | Local repairs, each with a pointer template. |
| `re_asks` | How many `no_final_call` re-asks the Call spent. |
| `repairs` | How many model repairs the Call dispatched. |
| `failure` | The failing keyword and pointer template when the Call failed validation. |

Pointer templates keep array indices and replace every property name with an
Instance-keyed digest, so `validity` is metadata, not content. The observed and
allowed values live in `fragments`, which is content.

## Do not re-ask

A schema Call that cannot produce a valid answer ends `failed` with a typed
code: `validation`, `parse`, `no_final_call`, `truncated`, `refused`,
`empty_output`, `schema_rejected` or `regex_timeout`. Asking the same model
again yourself duplicates a loop Gearbox already ran, with its own repair
budget and its own fallback across Rungs. Read `Call.error.type` and decide
whether the input, the schema or the token budget is wrong.

Thinking blocks pass through unconstrained: reasoning is never validated
against the schema.

## Where to go next

- [Tools and forced tools](tools.md)
- [Errors and problem types](errors.md)
- [Adopting Gearbox](../guides/adopting.md) — replacing a JSON-repair loop.
