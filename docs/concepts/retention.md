# Retention: content and metadata

Gearbox separates a Call's **metadata** from its **content**.

## Metadata

Metadata is always available to the owning Caller: `GET /v1/calls/{id}`,
`GET /v1/calls`, `GET /v1/sessions/{id}`, `GET /v1/sessions/{id}/calls` and
`GET /v1/usage`. It never contains content. Metadata is retained for the
Instance's metadata retention, 13 months by default, and then deleted.

When a Caller's audit retention ends, `principal` and the tag values the Caller
marked personal are replaced by Instance-keyed pseudonyms. Credential
fingerprints and other tags are kept.

## Content

Content is the sealed result: `content`, `output`, `stop_reason`, `usage` and
`fragments`. It is readable by the sending identity from the moment the Call
reaches a terminal state for the **Replay window**: 24 hours by default,
configured per Instance. Past it, the same read answers the metadata with
`result_expired`, and the result never comes back. A [webhook](webhooks.md)
delivery that reaches the window is finalised `expired` rather than retried.

The stored request body is returned only on the content path,
`GET /v1/calls/{id}?content=true`, and only to the Caller's content Reader when
the Caller's retention mode is `store`. A Caller in `none` mode has no Reader,
so its stored bodies are never readable; its metadata still is.

A stored request carrying image or document blocks keeps a `base64` source's
`Data` as accepted, while an `s3` source is returned as its reference member
`source` (`type`, `media_type`, `uri`, `version_id`, `sha256`, only the
non-empty fields) and never the fetched bytes. Unknown or wrong-typed members
are dropped; a block carrying one becomes a placeholder with no inline data.
When the stored request cannot be parsed or has no locatable model request, the
read withholds it and answers `request_unavailable: true` instead of
`request`. Media bytes follow the request's lifecycle: sealed at accept, kept
with the operational request, and also written to the audit store for `store`
Callers; re-sending the same documents every turn multiplies operational
storage and can multiply audit storage. See [Images and documents](media.md).

Every content read is written to an audit row before any plaintext leaves: who
read, on behalf of whom, which Call, and which parts. A read is by Call id,
never browsable, and a failed audit write fails the read.

## Operators

Gearbox's console can read a `store` Caller's retained audit content with the
`admin` role. It cannot read a `none` Caller's operational copy, nor any
Caller's operational copy inside the Replay window.

## Where to go next

- [Idempotency and replay](idempotency.md) — what the Replay window answers
  after it passes.
- [Images and documents](media.md) — media blocks in stored requests.
- [Costs, usage and caps](costs.md) — cost and usage are metadata.
