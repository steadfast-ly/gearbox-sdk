# Costs, usage and caps

Every Call reports `charge`, its cost so far in micro-USD. Each Attempt records
its own `usage` and `charge`, so a Call's total is inspectable rather than just
its last Attempt.

## Usage

`GET /v1/usage` answers per UTC day: the number of Calls, the settled cost, and
token buckets. The input buckets are disjoint and sum to `input`, except that a
day's `input` may exceed the sum of its input buckets when a provider's report
contradicted itself: `input` is then the larger figure the provider named and
the buckets keep the parts it named. A count the provider sent negative is
published as zero. The Attempt's `cost_flags` records both cases; see
[Attempt cost flags](#attempt-cost-flags).

| Bucket | Tokens |
| --- | --- |
| `uncached` | Input tokens that were not cached. |
| `cache_read` | Input tokens read from a cache. |
| `cache_write_5m`, `cache_write_1h` | Input tokens written to a cache, per TTL. |
| `output` | Generated tokens, reasoning included. |
| `reasoning` | The part of `output` spent on internal reasoning. |

A provider that reports a different shape is mapped into these buckets, so the
invariant holds across providers apart from those two recorded cases.
`GET /v1/usage` is not paginated.

## Day caps

A Caller may have a day cap, optionally per Alias or per Selector. The cap is a
hard limit on the worst case, checked before the Call is accepted and again
before each Attempt:

- At accept, when the first Attempt's reservation does not fit, the answer is
  `429 budget_exceeded` with `Retry-After` at the next UTC midnight.
- At dispatch, when a later Attempt does not fit, the Call ends `failed` with
  `budget_exceeded`.
- When only other Calls' outstanding reservations block it, the Call waits for
  capacity rather than failing.

The cap is a limit on spend, not on one request: a request that cannot fit
under any circumstances is refused immediately.

## `max_cost`

`max_cost` is a ceiling on one Call's cumulative charge, in micro-USD. A value
below the first Attempt's reservation is `422 max_cost_too_low`; a later
Attempt that does not fit ends the Call `failed` with `budget_exceeded`.

A Call that charges more than its reservation — a provider reporting a higher
cost — is charged in full, counts against the caps, and is flagged
`cost_over_reservation`; the Call ends `failed` with `budget_exceeded` after
that Attempt, and no further Attempt is dispatched.

`cost_divergence` marks a different problem: the charge Gearbox computed from
usage and the provider's reported cost differ beyond the Instance's tolerance.
Both figures are recorded and the Call continues; the flag is a warning about
the price data, not a refusal.

## What is billed

Every billable Attempt counts, repairs and failed Attempts with tokens
included. An Attempt that never wrote is not billed, whatever its class. An
ambiguous outcome settles at its reservation, because the provider may have
served and charged the call. A reported cost above the reservation is charged
in full; a usage report the snapshot cannot price settles at the reservation.

## Media blocks

An Attempt whose Call carries any `image` or `document` block reserves its
input at the dispatched Rung's declared `context_window` plus `max_tokens`,
priced at the highest-priced of the Deployment's service tiers (and at the
long-context rates when the window passes their threshold): providers price
images and documents by pixels and pages, which no byte count bounds. The
text-only byte bound still drives resolution's context check.

When a Deployment declares `cache_breakpoints` and a surviving cache marker sits
on or after any media block (including nested in `tool_result.content_blocks`),
the whole `context_window` is reserved at the dearest cache-write rate;
otherwise the cached text prefix is reserved as usual. Settlement is unchanged:
providers report image and document tokens as ordinary input tokens, so the
reservation is a worst case and a media Call near a day cap or a tight
`max_cost` can be refused or wait even when the bill is far lower. See
[Images and documents](media.md).

## Attempt cost flags

Each Attempt's `cost_flags` says why its charge is what it is. `cost_unpriced`
marks a charge that is an estimate, usually followed by a reason after the
colon (`no_usage`, `no_tier`, `unplaceable_usage`; more may be added). A bare
`cost_unpriced` comes from an older release and means no reason was recorded.
Match the bare `cost_unpriced` or the `cost_unpriced:` prefix, or use the
helpers: in Go `reason, ok := flag.Unpriced()`, in Python
`reason = gearbox.cost_unpriced(flag)`, which is `None` when the charge is not
an estimate (test `is not None`: a bare flag's reason is `""`).
`cost_over_reservation` marks a charge above the worst case reserved for the
Attempt, `cost_divergence` a gap against the provider's reported cost, and
`cost_unbilled` an Attempt that cost nothing by rule.

A report whose breakdown contradicted its aggregate marks the Attempt
`cost_unpriced:unplaceable_usage`; a negative count published as zero marks it
`cost_unpriced:no_usage`.

## Where to go next

- [Model references and fallback](models.md) — prices are snapshotted at
  accept.
- [Retention: content and metadata](retention.md) — cost and usage fields are
  metadata.
- [Images and documents](media.md) — media calls reserve at the Rung's context
  window.
- [Errors and problem types](errors.md)
