# Model references and fallback

A Call names one of three model references:

| Reference | Shape | Resolution |
| --- | --- | --- |
| Alias | `{"alias": "claude"}` | A named target the Instance configures. An Alias may cross models. |
| Selector | `{"family": "claude", "version": "…", "provider": "…"}` | A family, optionally narrowed by version and provider. |
| Deployment | `{"deployment": "…"}` | One explicit Deployment, only where the Caller's configuration allows explicit targets. |

`version` and `provider` are optional on a Selector. A Selector never falls
back to another model or version; an empty match is `422 selector_unavailable`.

## The chain

At accept, the reference is matched against the catalog, narrowed by the
Caller's allowlist and the routing policy, and the remaining Deployments form
the Call's **chain** of Rungs, in provider-preference order. The Call stores a
snapshot of that chain and its prices: a later configuration change does not
change a Call that is already accepted.

`resolved.chain` on the Call shows the chain, and
`resolved.catalog_revision` and `resolved.price_revision` name the revisions it
was built from.

## Fallback

Each Attempt dispatches to one Rung. A retryable failure is retried on the
same Rung — up to three transport attempts, honouring `Retry-After` — and an
ambiguous outcome is resent once on the same Rung before a fallback. Only when
the Rung is out of transport attempts does the Call move to the next Rung. A
Rung that cannot serve a requested capability is skipped; the skip marks
`degraded_rung`, and
`on_degraded: fail` refuses the Call instead. When no Rung is left, the Call
ends `422 capability_unavailable` at accept or `failed` with the same code.

For image and document blocks, a Rung's capability includes its declared media
types, its per-request count and per-block byte limits, and the provider's
placement rules (for example, media inside `tool_result.content_blocks` is
served only where the provider places it natively, and a document-only user
message skips Bedrock). See [Images and documents](media.md).

Sampling parameters and cache markers are never a reason to skip a Rung: they
are stripped where the Rung does not accept them, and the strip marks
`degraded_rung` on the Rung that actually dispatched. `on_degraded: fail`
refuses that strip at accept for the first Rung, and at dispatch for a fallback
Rung.

`max_tokens` set by the Caller is a requirement no Rung may clamp. Left unset,
Gearbox chooses a budget from the request and clamps it per Rung. A prompt that
does not fit the Rung's context window is `422 context_exceeded` unless the
Caller allows promotion to a larger-context Rung, which is flagged
`context_promoted`.

## What you may call

`GET /v1/aliases` lists the Aliases, Selectors and explicit targets the Caller
may use, each with its effective capability profile, and an ETag that changes
when the set changes. Use it to build model pickers. It does not expose Rungs,
providers or prices.

## Where to go next

- [Sync, async and stream](delivery.md) — waiting is a normal part of fallback.
- [Costs, usage and caps](costs.md) — a fallback Rung is priced from the
  Call's snapshot.
- [Images and documents](media.md) — media capability skips and placement.
- [Structured output and validity](structured-output.md) — how a schema
  changes per Rung.
