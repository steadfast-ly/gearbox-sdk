# The live contract suite

The unit suites in `gearbox/` and `python/tests/` prove the clients against a
recorded contract. This directory proves them against a **running Gearbox** and
a provider it can dispatch to, and it owns both halves of that test contract:
the scenarios, and the reference provider stub they run against.

The suite never skips. A missing setting is a failed run that names what is
missing.

```sh
just contract-test     # Go, Python and TypeScript suites against GEARBOX_URL
just contract-stub     # the reference provider stub, locally
just contract-local    # Postgres + a Gearbox binary + the stub + the suite
scripts/contract-smoke.sh anthropic   # one streamed Call, raw HTTP
scripts/contract-published.sh v0.3.0  # a released SDK tag against the pinned build
```

## The interface

`just contract-test` reads these variables; the stream cases, the smoke and the
TypeScript example also read `GEARBOX_KEY_STREAM`.

| Variable | Required | What it must name |
| --- | --- | --- |
| `GEARBOX_URL` | yes | The Caller API's base URL. `https` unless the Instance is a loopback development one. |
| `GEARBOX_CA_FILE` | no | A PEM bundle the suites trust for `GEARBOX_URL`. Unset means the system pool. |
| `GEARBOX_KEY_SYNC` | yes | A static API key of an **interactive** Caller. |
| `GEARBOX_KEY_BULK` | yes | A static API key of a **bulk** Caller with `queue_depth: 1`. |
| `GEARBOX_KEY_STREAM` | yes | A static API key of the interactive `contract.stream` Caller. |
| `GEARBOX_STUB_URL` | yes | The base URL of the provider stub below. |

[`instance.yaml`](instance.yaml) is the Instance fragment the suite expects:
three Callers (`contract.sync`, `contract.bulk` and `contract.stream`), the
Alias `contract`, and the Deployment `contract-stub` pointing at the stub.
Merge it into an Instance, or let `just contract-local` start the whole file.
The names in it are part of the interface: the suite calls Alias `contract`
and the bulk Caller's queue depth is one. Stream cases use the interactive
Caller `contract.stream`, which grants the families `stream-stub`, `stub` and
`stub-degraded` and the Aliases `contract`, `contract-degraded`,
`contract-stream`, `contract-stream-anthropic`, `contract-stream-bedrock` and
`contract-stream-openai`. `contract-degraded` chains
`contract-stub-unstreamed` (family `stub-degraded`, `streaming: false`) into
`contract-stream-anthropic`. `contract-stream-anthropic` (`streaming: true`,
`base_url` the stub root), `contract-stream-bedrock` (`provider: bedrock`,
`base_url` the stub's TLS listener, `https://127.0.0.1:8098`, with a `region`
and synthetic `account`) and `contract-stream-openai` (`provider: openai`,
`base_url` the stub's `/v1` root) are selected with a Selector naming
`provider` or by their same-named Alias.

Environment requirements the fragment cannot satisfy by itself:

- `GEARBOX_ENABLE_MEDIA=true`. The media scenarios send image and document
  blocks; with the media surface switched off the server answers
  `400 request_invalid` for every block carrying `source` or `content_blocks`.
  The suite never reads the setting itself.
- `GEARBOX_ENABLE_STREAMING=true` for stream cases and the smoke, and
  `GEARBOX_RETRY_CALLER_CAP` high enough for the retry-bearing cases in one
  minute (each `provider_error` retry costs 5 tokens, each ambiguous 10; default
  50). `contract-local.sh` sets the switch on and the cap to 1000.
- `GEARBOX_MAINTENANCE_SETTLEMENT_INTERVAL=2s` keeps the queued-DELETE scenario
  quick; a longer interval still ends the Call cancelled, just after the next
  settlement pass. `contract-local.sh` sets it.
- `GEARBOX_API_SESSION_CANCEL_BATCH=1`. The Session-cancel scenario counts the
  cancel requests the client actually sends and requires more than one for
  three Calls; a larger batch fails the scenario with a message saying so. The
  suite never reads the setting itself.
- Each Caller's `scopes` must include `calls:write` and `calls:read`, and each
  needs the OpenAI instance credential the fragment declares, because most
  scenarios supply no credential of their own. The fragment's
  `instance_credentials.openai.secret_file` must exist and be non-empty at boot:
  `/tmp/gearbox-contract/openai-key` is the path the CI harness creates, and any
  non-empty value works because the stub never sees the instance key. The local
  helper substitutes its own temporary path. The stream Caller's
  `instance_credentials.anthropic.secret_file` (`/tmp/gearbox-contract/anthropic-key`)
  follows the same rule.

Run the two suites **serially** against one server. Both share the bulk Caller,
whose `queue_depth` is one, so a Go and a Python bulk scenario running at the
same time see each other's open Call and one of them fails with
`429 queue_full`. `just contract-test` runs Go and then Python for that reason.

## The provider stub

[`stub/`](stub) is a dependency-free Go program (the module is separate so
`go build ./...` at the repository root does not see it). It serves an
OpenAI-compatible chat-completions surface, the Anthropic Messages surface and
the Bedrock Converse surface, streaming included, and records what it saw. This
is the whole contract; an implementation of it in any language is a valid stub.

### `POST /v1/chat/completions`

Accepts the OpenAI chat-completions request body and answers with a chat
completion. The decision uses the **final message** of `messages`:

1. A `tool` message must answer exactly once a tool call from the assistant
   turn immediately before the run of tool messages. A duplicate answer, an
   unknown id, an assistant call left unanswered before the next non-tool
   message or the end of the history, or a tool message with no assistant turn
   is answered `400` with an OpenAI-shaped error body, as OpenAI does. A
   matching turn is answered as text (or structured output): the tool result
   ends the round trip.
2. If it is a `user` message whose text contains `HOLD`, keep the request open
   until `POST /release?marker=M` releases a marker that appears in its text,
   the client disconnects, or the hold ceiling expires.
3. If it contains `FAIL`, answer `400` with an OpenAI-shaped error body, so the
   server ends the Call failed.
4. If it contains `SLOW`, wait `GEARBOX_STUB_SLOW_MS` milliseconds (default
   `2000`) before answering. The value has a floor of `1000`: the cancellation
   scenarios cancel a SLOW turn after at most 400 ms, so a shorter delay would
   let the turn finish first and the stub refuses it at startup.
5. If it contains `TOOL` and the request declares at least one function tool,
   answer one tool call for the **first** declared function. Its arguments are a
   minimal JSON instance of that function's `parameters` schema.
   `finish_reason` is `tool_calls` and `content` is null.
6. If it contains `LENGTH`, answer the text `stub answer` with `finish_reason`
   `length`.
7. Otherwise, if `response_format.type` is `json_schema`, answer `content` as a
   minimal JSON instance of `response_format.json_schema.schema`, with
   `finish_reason` `stop`.
8. Otherwise answer the text `stub answer`, with `finish_reason` `stop`.

The markers are checked in the order above; the suite's requests carry one.

A message's `content` may also be an OpenAI content array. Text parts carry the
text the markers and `last_user_text` read; an `image_url` part whose `url` is
a `data:<media_type>;base64,<data>` URI and a `file` part whose
`file_data` is such a URI are decoded for the media record. The stub records
each part's kind (`image` or `document`), media type, decoded byte size and
hex SHA-256, never the bytes or the data URI.

A minimal JSON instance is: the first `enum` value, the `const` value, a `$ref`
resolved through `$defs` or `definitions`, the first `oneOf`/`anyOf` branch,
every `allOf` branch merged, an object with one instance per `properties` entry,
a one-element array of the `items` instance, `"stub"` for a string, the
`minimum` (or `1`) for an integer, `true` for a boolean and null for null.

The completion carries `usage` (`prompt_tokens`, `completion_tokens`,
`total_tokens`), which is what the server meters and prices.

`stream: true` answers `text/event-stream` with `data:` chunks: a role chunk,
content deltas (or `tool_calls` deltas carrying `index`, `id`,
`function.name` and argument fragments), a `finish_reason` chunk, a usage chunk
only when `stream_options.include_usage` is true, and `data: [DONE]`. The
non-streaming JSON twin answers the same content and usage fixtures. A
streaming request follows the content rules above with the `STREAM_` markers
instead of the `HOLD` rule, read from the final message when it is a `user`
message, as on `/v1/messages`: `STREAM_TOOL` streams one tool call as argument
fragments;
`STREAM_ERROR:<id>` emits an OpenAI error chunk with `type: server_error` after
the first delta (no retry headers); `STREAM_CUT:<id>` closes after the first
delta with no finish chunk and no `[DONE]`; `STREAM_HOLD:<id>` holds after the
first delta until `/release?marker=<id>`, request-context done, or the hold
ceiling; `STREAM_PAUSE_<ms>` pauses before the next delta;
`STREAM_SILENCE_<s>` sends SSE comment keepalives only before the first chunk.
The text fixture `stub answer` streams as exactly two content deltas, `stub `
then `answer`; `STREAM_ERROR`, `STREAM_CUT` and `STREAM_HOLD` fire after the
`stub ` delta and before `answer`. The cursor scenarios rely on that split: a
cursor taken after the first delta resumes at `answer`, not `stub `.
`STREAM_ERROR`, `STREAM_CUT` and `STREAM_HOLD` fire once per unique id; the
others apply every time.

### `POST /v1/messages`

Accepts an Anthropic Messages request body. `stream: true` answers
`text/event-stream` with `message_start`, `content_block_start`,
`content_block_delta` (`text_delta`, or `input_json_delta` for a tool call),
`content_block_stop`, `message_delta` (with usage) and `message_stop`; without
`stream` it answers the JSON Message twin. Both share the fixture text `stub
answer` and usage `input_tokens: 10`, `output_tokens: 5` (the stream carries the
input on `message_start` and the final output on `message_delta`).

Markers come from the final message when it is a `user` message, so a tool
round trip's `tool_result`-only user turn carries none and ends as text while
`last_user_text` keeps the earlier prompt: `STREAM_TOOL` streams one `tool_use`
block for the first declared tool as `input_json_delta` fragments;
`STREAM_ERROR:<id>` emits the `error` event `overloaded_error` after the first
delta (no retry headers); `STREAM_CUT:<id>` closes after the first delta with no
completion marker; `STREAM_HOLD:<id>` holds after the first delta until
`/release?marker=<id>`, request-context done, or the hold ceiling;
`STREAM_PAUSE_<ms>` pauses before the next delta; `STREAM_SILENCE_<s>` sends
`ping` events only before the first block. `STREAM_ERROR`, `STREAM_CUT` and `STREAM_HOLD` fire once per unique id; the others apply every time.

### `POST /model/{id}/converse-stream` and `POST /model/{id}/converse`

Accept a Bedrock Converse request body. `/model/{id}/converse-stream` answers
`application/vnd.amazon.eventstream` with AWS event-stream frames carrying a
prelude CRC32 and a message CRC32: `messageStart`, `contentBlockStart` (for a
tool use), `contentBlockDelta` (`text`, or `toolUse.input` fragments),
`contentBlockStop`, `messageStop` (`stopReason`) and `metadata` (`usage`).
The `/converse` twin answers the JSON Converse response with
the same content and usage fixtures (`inputTokens: 10`, `outputTokens: 5`,
`totalTokens: 15`). Markers are read from the final user message as on
`/v1/messages`; `STREAM_ERROR:<id>` emits a `throttlingException` exception
frame after the first delta. `STREAM_SILENCE_<s>` sends `ping` events only
before the first event.

The stub can also listen on a TLS port (`-tls-addr`, `-tls-cert`, `-tls-key`,
or `GEARBOX_STUB_TLS_ADDR`, `GEARBOX_STUB_TLS_CERT`, `GEARBOX_STUB_TLS_KEY`).
The Bedrock Deployment points at that listener because the bearer signer
refuses plain HTTP.

### `GET /calls`

Answers `{"calls": [...]}`: one entry per answered request, oldest first, each
with `index`, `authorization_sha256`, `model`, `last_user_text`, `final_role`,
`tool_names`, `assistant_tool_call_ids`, `issued_tool_call_ids`, `tool_call_id`,
`tool_result`, `media`, `hold`, `response_format_type`, `delay_ms`, `reply`
(`text`, `tool_call`, `json`, `length` or `error`) and `created_at`. `route`
names the stub route (`/v1/chat/completions`, `/v1/messages`,
`/model/{id}/converse-stream` or `/model/{id}/converse`), `stream` whether the
request asked for a stream, `tls` whether it arrived on the TLS listener, and
`api_key_sha256` is the digest of `X-Api-Key` when the request carried one.
`last_user_text` is the text of the last `user` message, which survives a tool
round trip's tool result; `final_role` names the message the rules above looked
at. `media` lists one descriptor `{"kind", "media_type", "size", "sha256"}` per
image or file content part the request carried, in message order; it is `[]`
when the request carried none.
`issued_tool_call_ids` is what the stub's answer carried; on the following
dispatch `assistant_tool_call_ids`, `tool_call_id` and `tool_result` show what
the client sent back, so a dropped or garbled id is visible.

`authorization_sha256` is the hex SHA-256 of the **raw `Authorization` header
value** — `sha256("Bearer " + key)` for a key. The stub never records the header
itself, so a test can prove which credential reached the provider without
writing the credential anywhere. `api_key_sha256` digests the raw `X-Api-Key`
header the same way.

### `GET /healthz`

Answers `{"pid": N}`, so the local helper can confirm the process it launched
is the one answering.

### `POST /release?marker=M`

Releases the `HOLD` turns whose text carries `M` (a `STREAM_HOLD:<id>` releases
on its id). Releases are sticky: a later turn with the same marker answers
immediately, while a turn with another marker keeps waiting. A request without
`marker` is a `400`. The hold ceiling (60 s) answers a forgotten hold normally,
so a failed test cannot leave a provider request behind even if its cleanup
does not run. The suite releases each test's own marker, so one test cannot
open another's hold.

### Running it

```sh
just contract-stub                      # 127.0.0.1:8099
GEARBOX_STUB_ADDR=127.0.0.1:9000 just contract-stub
GEARBOX_STUB_SLOW_MS=1500 just contract-stub
GEARBOX_STUB_TLS_ADDR=127.0.0.1:8098 GEARBOX_STUB_TLS_CERT=server.pem \
  GEARBOX_STUB_TLS_KEY=server.key just contract-stub
```

## What the suite proves

The Go scenarios are in [`go/`](go), the Python ones in [`python/`](python).
Both run the same list; Python runs it through `Client`, again through
`AsyncClient`, and then through the pydantic-ai adapter. The streaming cases
are in `go/stream_test.go`, `python/test_stream.py` and
`python/test_stream_async.py`; the TypeScript example is under [`ts/`](ts).

| Scenario | Go | Python `Client` / `AsyncClient` | pydantic-ai |
| --- | --- | --- | --- |
| Sync create answers `200` with a terminal Call | yes | yes | |
| Async create answers `202`; `WaitCall` follows it | yes | yes | |
| `Run` accepts and follows one Call | yes | yes | |
| `Run` follows an **async** Call and polls it | yes | yes | |
| Same key and body re-attach; the provider sees one dispatch | yes | yes | |
| Same key, different body is `409 idempotency_conflict` | yes | yes | |
| `output_schema` returns the validated `output` | yes | yes | yes (one model request) |
| A supplied credential reaches the provider; no SDK surface prints it | yes | yes | |
| `CancelSession` cancels every Call and sends more than one request | yes | yes | |
| `400 request_invalid` | yes | yes | |
| The published `acceptCall` example is accepted and succeeds | yes | yes | |
| Bulk `429 queue_full` with `Retry-After` and `queue_depth` | yes | yes | |
| A provider refusal ends the Call failed with `request_error` | yes | yes | |
| A `length` finish is a succeeded Call with `max_tokens` | yes | yes | |
| An unknown response enum decodes and `WaitCall` keeps polling through it | yes | yes | |
| Cancelling the wait ends it with the context's error | yes | yes | |
| Base64 image succeeds; the stub records its kind, media type, size and SHA-256 | yes | yes | yes |
| Base64 PDF document succeeds; the stub records its descriptor | yes | yes | yes |
| Text-only `tool_result.content_blocks` succeeds and reaches the provider as the tool result | yes | yes | |
| An image inside a `tool_result` is `422 capability_unavailable` on OpenAI | yes | yes | |
| `tool_result` with both `content` and `content_blocks` is `400 request_invalid` | yes | yes | |
| Media in `system` is `400 unsupported` | yes | yes | |
| `image/bmp` is `400 unsupported` | yes | yes | |
| `image/gif` (supported, undeclared) is `422 capability_unavailable` | yes | yes | |
| `source.type: "future"` is `400 unsupported` with pointer `/source/type` | yes | yes | |
| An S3 source with an empty `s3_sources` allowlist is `422 source_unavailable` | yes | yes | |
| Media in the user prompt maps to image and document blocks | | | yes |
| Tool round trip, with the id and result verified at the provider | | | yes |
| Tools plus structured output | | | yes |
| `NativeOutput` | | | yes |
| Cancellation sends `cancel_call` | | | yes |
| A streamed text Call matches its sync twin in all three formats | yes | yes | |
| `run_stream` matches its sync twin, delivery `stream`, usage counted once | | | yes |
| `STREAM_TOOL` deltas assemble into the tool input in all three formats | yes | yes | |
| `STREAM_ERROR` resets and retries the same Rung | yes | yes | |
| `STREAM_CUT` retries once or fails ambiguous by `on_ambiguous` | yes | yes | |
| Detach leaves the Call running; `DELETE` before dispatch cancels it | yes | yes | |
| `DELETE` on a held in-flight Attempt cancels the worker unless the provider responds first | yes | yes | |
| Process shutdown leaves the Call running without `DELETE` | yes | yes | |
| Attach with a cursor resumes strictly later events | yes | yes | |
| Recovery by key replays the same Call id without a second dispatch | yes | yes | |
| JSON methods refuse stream delivery before any request | yes | yes | |
| Go `break` closes the body server-side; Python yields `.result` | yes | yes | |
| A degraded Rung relays whole blocks marked `degraded_rung` | yes | yes | |

`DELETE` on a held in-flight Attempt cancels the worker: the Attempt ends
`cancelled` unless the provider's response wins first, in which case the Call
ends `succeeded` or `failed` with that response. The scenario asserts a
terminal Call, one Attempt, and that `call.end` and the read-back agree on the
state and the Attempt outcome.

The published-example scenario posts the reference's own `acceptCall.json`.
`contract-test` regenerates `docs/reference/api/examples/` with `tools/docsgen`
first, so the scenario can never run against a stale copy. It requires each of
two JSON pointers — `/model/alias` and `/messages/0/content/0/text` — to still
hold a placeholder, replaces them with the contract Alias and a marker, and
fails, naming the pointer and token, if a field moved or any other angle-bracket
placeholder remains. The POST is a raw HTTP request with `Authorization: Bearer`
and an `Idempotency-Key`, exactly as the published curl.

The unknown-enum scenario runs through a small rewriting proxy the test starts
itself: the proxy forwards to `GEARBOX_URL` and rewrites
`"state":"succeeded"` to `"state":"future_state"` in the response, so the client
must decode a value this build has never seen. A `WaitCall` through the same
proxy with a short deadline must end in `DeadlineExceeded` (Python:
`WaitTimeoutError`) after more than one GET, proving the wait keeps polling an
unknown state.

The failure scenarios assert the server's mapping, not the stub's: an OpenAI
`400` becomes a failed Call whose embedded problem is `request_error` with
status `422`, and a `length` finish becomes `succeeded` with `max_tokens`. Each
FAIL marker must also appear in exactly one stub dispatch with `reply: error`,
so a silent retry or fall-over at the provider is visible.

The FAIL markers use the same `contract` Alias and `contract-stub` Deployment
as every other scenario. A provider `4xx` is classified `request_error`: a
caller failure that changes no Deployment health, circuit or Rung state, so the
scenarios after a FAIL still see the same healthy Rung.

## TypeScript

`just contract-test` also runs `node contract/ts/run.mjs`. The runner installs
the pinned `eventsource-parser` with `npm ci --ignore-scripts`, extracts the
HTTP guide's single `ts` block into `contract/ts/` so its bare import resolves
from that tree, and runs it with Node >= 22.6 against the live stack with
`GBX_DELIVERY=stream` for each format Alias (`contract-stream-openai`,
`contract-stream-anthropic`, `contract-stream-bedrock`; Bedrock supplies a
`bedrock-short-term` credential through `GBX_CREDENTIALS`). Each run asserts
`call.end` succeeded, the dispatched Deployment, and the stub route (streaming,
and TLS for Bedrock); stdout carries only the final answer and the `call.end`
line. The Anthropic run sends `STREAM_ERROR`, so the example crosses a `reset`
and must not print the discarded provisional text. A missing Node or npm
fails, never skips. The docs tests extract the same block into the same tree.

## Published-package lane

`scripts/contract-published.sh <sdk-tag>` checks out that tag's `contract/`
suite into a temporary tree and runs it unchanged against `GEARBOX_BIN`, with
the current reference stub and an Instance whose `contract-stub` Deployment
declares `streaming: true` (`contract-degraded`'s Rung 0
`contract-stub-unstreamed` stays unstreamed). The Go module resolves from the
module proxy at the tag (the `replace` is removed and asserted gone); Python
installs `steadfast-gearbox[pydantic-ai]` from PyPI at the tag's version. After the
released suite passes, raw-HTTP probes check `/v1/aliases` reports streaming
and that a webhook delivery for a fresh Call is signed and carries no content.

```sh
GEARBOX_BIN=/path/to/gearbox scripts/contract-published.sh v0.3.0
```

## Running locally

`just contract-local` is the maintainer helper, not the CI path. It needs
`GEARBOX_BIN` — the Gearbox server binary of the version under test, built from
the server source, which is not in this repository — plus Docker and OpenSSL.
It:

1. starts a throwaway Postgres container,
2. generates a CA and a server certificate for `127.0.0.1`, with the RFC 5280
   extensions Python's ssl requires,
3. writes the Instance file, the stub's OpenAI and Anthropic instance keys and
   three static API keys,
4. runs `migrate`, `api` and `worker` with `GEARBOX_ENABLE_MEDIA=true` and
   `GEARBOX_MAINTENANCE_SETTLEMENT_INTERVAL=2s`, starts
   the stub on its plain and TLS listeners, and exports the six variables
   above. The worker alone gets `SSL_CERT_FILE` pointing at the system roots
   plus the contract CA so its Bedrock bearer call trusts the stub's TLS
   certificate,
5. runs `just contract-test` and stops everything on exit.

```sh
GEARBOX_BIN=/path/to/gearbox just contract-local
```

`scripts/contract-smoke.sh <format>` boots the same stack (the helper also
writes the Anthropic key, sets `GEARBOX_ENABLE_STREAMING=true` and a raised
`GEARBOX_RETRY_CALLER_CAP`, and exports `GEARBOX_KEY_STREAM`) and sends one
streamed Call through the raw HTTP API for that format (`anthropic`, `bedrock`
or `openai`), asserting `call.start`, a `block.delta`, `call.end` succeeded,
the read-back Call and the stub's stream record. The Bedrock smoke supplies a
synthetic non-decodable `bedrock-short-term` credential and asserts the stub
saw the bearer request over TLS:

```sh
GEARBOX_BIN=/path/to/gearbox scripts/contract-smoke.sh anthropic
GEARBOX_BIN=/path/to/gearbox scripts/contract-smoke.sh bedrock
GEARBOX_BIN=/path/to/gearbox scripts/contract-smoke.sh openai
```

Ports are overridable for a host already using the defaults:

| Variable | Default | Listener |
| --- | --- | --- |
| `CONTRACT_PG_PORT` | `55432` | Postgres |
| `CONTRACT_API_PORT` | `18443` | Caller API (TLS) |
| `CONTRACT_CLUSTER_PORT` | `18444` | in-cluster listener (TLS) |
| `CONTRACT_HEALTH_PORT` | `18445` | health listener (TLS) |
| `CONTRACT_STUB_PORT` | `8099` | provider stub |
| `CONTRACT_STUB_TLS_PORT` | `8098` | provider stub (TLS) |

On failure the helper keeps its work directory and prints
`contract-local: kept <dir>`; the directory holds the Instance file, the
certificates and the `api`, `worker` and `stub` logs.

The helper refuses a stub port that is already in use and confirms readiness
from the process it launched (`/healthz` must report that pid), so a stray stub
cannot stand in for the one under test.

`CONTRACT_HOLD=1` keeps the stack running after a successful suite, prints the
six variables as `export` lines, and waits until interrupted. That is how a
maintainer reruns the suite against one stack:

```sh
CONTRACT_HOLD=1 GEARBOX_BIN=/path/to/gearbox just contract-local
# in another shell, with the printed lines exported:
just contract-test
```

The CI path is a server build that starts Gearbox and the stub itself and then
runs `just contract-test` with the six variables set. It must create the
instance-credential file the fragment names and start Gearbox with
`GEARBOX_ENABLE_MEDIA=true` and `GEARBOX_MAINTENANCE_SETTLEMENT_INTERVAL=2s`.
Stream cases also need `GEARBOX_ENABLE_STREAMING=true`,
the Anthropic key file and a raised `GEARBOX_RETRY_CALLER_CAP`. Bedrock stream
cases also need the stub's TLS listener (`-tls-addr`, `-tls-cert`, `-tls-key`)
serving a certificate signed by the contract CA, and the worker to trust that CA
(`SSL_CERT_FILE` on the worker process only, as `contract-local.sh` does).
