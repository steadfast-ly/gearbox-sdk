# Other languages (HTTP)

The Go and Python clients wrap the Caller API. Any other language uses the
same HTTP flow against the contract. The
[OpenAPI document](../reference/spec.md) is the contract to generate a client
from.

Every Call is one JSON request accepted at `POST /v1/calls` and followed by
`GET /v1/calls/{id}` or a webhook; `delivery: "stream"` answers
`text/event-stream` on the same POST. There is no OpenAI- or
Anthropic-compatible endpoint. See [Streaming Calls](../concepts/streaming.md).

## The raw flow

1. Send `Authorization: Bearer <credential>` on every request.
2. `POST /v1/calls` with an `Idempotency-Key` header and a JSON body naming a
   `model` (an Alias such as `{"alias": "chat"}`, a Selector, or an explicit
   Deployment) and `messages`.
3. `sync` is the default `delivery`: the request waits up to `wait_seconds`
   (capped by the Instance's maximum wait, 25 seconds by default). A terminal
   Call answers `200`, including a `failed` Call. A wait that runs out answers
   `202` and the Call keeps running.
4. `delivery: "async"` answers `202` as soon as the Call is accepted.
5. `delivery: "stream"` answers `200 text/event-stream` and relays
   `call.start`, Attempt and block events, `reset`, `gap`, and `call.end` (or
   `call.detached` when the stream window ends first). Send
   `Accept: text/event-stream`; parse SSE and skip `: ping` comments. A
   disconnect only detaches: the Call keeps running and you can re-attach with
   `GET /v1/calls/{id}/events` and `Last-Event-ID` (or `?after=`), or replay
   the POST with the same key. `DELETE /v1/calls/{id}` is the cancel. See
   [Streaming Calls](../concepts/streaming.md).
6. Poll `GET /v1/calls/{id}` until `state` is `succeeded`, `failed`, or
   `cancelled`. Reuse the same `Idempotency-Key` when you resend
   `POST /v1/calls`. Retry transport errors and retryable `429`/`5xx` with
   backoff, honouring `Retry-After` — except a failed synchronous wait (`503`
   carrying `call_id`/`Location`: poll or cancel that Call, never resend) and
   `429 budget_exceeded` (wait for the cap to reset). Do not repeat any other
   `4xx`. See [Idempotency and replay](../concepts/idempotency.md) and
   [Sync, async and stream](../concepts/delivery.md).
7. Read a `succeeded` Call's answer from `content` (text blocks), `output` (a
   schema Call), and its cost from `charge` in micro-USD. A `failed` Call
   carries `error`, an embedded problem whose `type` is a problem URI whose
   last path segment is the failure code.

HTTP errors are `application/problem+json` problem documents. `type` is a URI
such as `https://steadfast-ly.github.io/gearbox-sdk/problems/<code>`; branch
on its last path segment, the code. Each code has a page under
[Problem types](../problems/index.md). For example, `401` carries
`.../unauthenticated`, documented at
[unauthenticated](../problems/unauthenticated.md). Do not branch on the whole
URI, `title`, or `detail`.

## Images and documents

An `image` or `document` content block carries a `source`: either `base64`
with `media_type` and `data`, or `s3` with `media_type`, `uri` and optional
`version_id`. Media blocks are accepted in `user` message content and inside a
`tool_result`'s `content_blocks`; they are refused `400 unsupported` in
`system` and `assistant`. A `tool_result` carries either `content` or
`content_blocks`, never both.

Media works only on an Instance whose operator turned it on. On an Instance
with media off, a block carrying `source` answers `400 request_invalid` with
detail `/source: unknown field`, a `tool_result` with `content_blocks` answers
`/content_blocks: unknown field`, and a bare `image` or `document` block with
no `source` answers `400 unsupported` (`blocks are reserved for wave 3`). An
S3 source must be under the Caller's `s3_sources` allowlist; an allowlist,
access denied (`403`), KMS, region or bucket-owner failure answers
`422 source_unavailable` at
`/source/uri`. See [Images and documents](../concepts/media.md) and [S3 media
sources](../operators/media-sources.md).

### Inline base64 image

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_ALIAS="chat"
export GBX_API_KEY=[REDACTED:contexted]

KEY=[REDACTED:env-line]

curl -sS "$GBX_URL/v1/calls" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $KEY" \
  --cacert "$GBX_CA_FILE" \
  -d '{
    "model": {"alias": "'"$GBX_ALIAS"'"},
    "messages": [
      {
        "role": "user",
        "content": [
          {"type": "text", "text": "What is in this image?"},
          {
            "type": "image",
            "source": {
              "type": "base64",
              "media_type": "image/png",
              "data": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
            }
          }
        ]
      }
    ]
  }'
```

### S3 document

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_ALIAS="chat"
export GBX_API_KEY=[REDACTED:contexted]

KEY=[REDACTED:env-line]

curl -sS "$GBX_URL/v1/calls" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $KEY" \
  --cacert "$GBX_CA_FILE" \
  -d '{
    "model": {"alias": "'"$GBX_ALIAS"'"},
    "messages": [
      {
        "role": "user",
        "content": [
          {
            "type": "document",
            "source": {
              "type": "s3",
              "media_type": "application/pdf",
              "uri": "s3://example-bucket/media/report.pdf",
              "version_id": "3HL4kqtJlcpXroDTDmJ+rmSpXd3dIbrHY+MTRCxf3vjVBH40Nr8X8gdRQBpUMLUo"
            }
          },
          {"type": "text", "text": "Summarise this report."}
        ]
      }
    ]
  }'
```

## curl

The curl examples read the alias from `GBX_ALIAS` and include
`--cacert "$GBX_CA_FILE"`. Omit `--cacert` when the endpoint presents a public
certificate (the normal ingress listener); set it for a private certificate.
See [Trusting a private CA](private-ca.md).

### Synchronous Call

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_ALIAS="chat"
export GBX_API_KEY="<your-api-key>"

KEY=$(uuidgen)

curl -sS "$GBX_URL/v1/calls" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $KEY" \
  --cacert "$GBX_CA_FILE" \
  -d '{
    "model": {"alias": "'"$GBX_ALIAS"'"},
    "messages": [
      {"role": "user", "content": [{"type": "text", "text": "Reply with one short sentence."}]}
    ]
  }'
```

### Asynchronous Call

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_ALIAS="chat"
export GBX_API_KEY="<your-api-key>"

KEY=$(uuidgen)

curl -sS "$GBX_URL/v1/calls" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $KEY" \
  --cacert "$GBX_CA_FILE" \
  -d '{
    "model": {"alias": "'"$GBX_ALIAS"'"},
    "delivery": "async",
    "messages": [
      {"role": "user", "content": [{"type": "text", "text": "Summarise this ticket."}]}
    ]
  }'
```

### Stream a Call (SSE)

`curl -N` disables buffering so each event prints as it arrives. Send
`Accept: text/event-stream` and `"delivery": "stream"`; the terminal
`call.end` event carries the same Call body as a sync `200`.

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_ALIAS="chat"
export GBX_API_KEY=[REDACTED:contexted]

KEY=[REDACTED:env-line]

curl -N -sS "$GBX_URL/v1/calls" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  -H "Accept: text/event-stream" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $KEY" \
  --cacert "$GBX_CA_FILE" \
  -d '{
    "model": {"alias": "'"$GBX_ALIAS"'"},
    "delivery": "stream",
    "messages": [
      {"role": "user", "content": [{"type": "text", "text": "Reply with one short sentence."}]}
    ]
  }'
```

### Re-attach to a stream

Replay the POST with the same key and body, or attach by Call id with the last
cursor in `Last-Event-ID` (or `?after=`). A resume's `call.start` is unnumbered,
so the cursor advances only on numbered frames.

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_API_KEY=[REDACTED:contexted]
export CALL_ID="<call-id>"
export CURSOR="<last-event-id>"

curl -N -sS "$GBX_URL/v1/calls/$CALL_ID/events" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  -H "Accept: text/event-stream" \
  -H "Last-Event-ID: $CURSOR" \
  --cacert "$GBX_CA_FILE"
```

### Poll a Call

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_ALIAS="chat"
export GBX_API_KEY="<your-api-key>"
export CALL_ID="<call-id>"

curl -sS "$GBX_URL/v1/calls/$CALL_ID" \
  --cacert "$GBX_CA_FILE" \
  -H "Authorization: Bearer $GBX_API_KEY"
```

## TypeScript

Node 20+; save as `call.mts` (top-level await needs ES modules) and run with
`npx --yes tsx call.mts` (this fetches `tsx` from npm), or compile with `tsc`.
On Node >= 23.6 you can run `node call.mts` directly; Node 22.6–23.5 runs
`node --experimental-strip-types call.mts`. `fetch` and `crypto.randomUUID`
are built in; streaming parses Server-Sent Events with the
`eventsource-parser` package (`npm install eventsource-parser`). The example
below uses `fetch`, a timeout signal and that parser; see [Streaming
Calls](../concepts/streaming.md) for the event rules. Set
`GBX_DELIVERY=stream` to follow a Call's event stream to `call.end`,
`GBX_DELIVERY=async` to accept and poll, or leave it unset for synchronous
delivery with a poll if the wait returns `202`. `GBX_ALIAS` is the alias name
to call and `GBX_PROMPT` overrides the prompt. `GBX_CREDENTIALS` sets the
`Gearbox-Credentials` header when the Caller has no instance credential for a
provider in the chain; its value is an RFC 9651 dictionary such as
`bedrock="…";type="bedrock-short-term"` (see [Supplied credentials and
identity](../concepts/credentials.md)). `GBX_IDEMPOTENCY_KEY` supplies a
persisted key (an empty value is treated as unset); `GBX_WAIT_SECONDS`
(default 300) bounds polling from the moment polling begins, not the create
request. `GBX_STREAM_TIMEOUT_SECONDS` (default 300) bounds the whole streamed
request through an `AbortController`; aborting only detaches, so the Call keeps
running. In stream mode provisional deltas are rendered to stderr and cleared
with a stderr note on `reset` or `gap`; stdout carries only the authoritative
answer from `call.end` and the `call.end:` status line. The create fetch times
out after 30 seconds: the Instance's documented maximum synchronous wait (25
seconds by default) plus a 5-second margin; a sync create that outlives it is
retried with the same key, which replays the accepted Call. Each poll fetch is
aborted at the remaining `GBX_WAIT_SECONDS` deadline. For a private CA, set
`NODE_EXTRA_CA_CERTS=$GBX_CA_FILE`; see
[Trusting a private CA](private-ca.md).

```ts
import { createParser } from "eventsource-parser";

function requireEnv(name: string): string {
  const value = process.env[name];
  if (!value) {
    throw new Error(`Set ${name}`);
  }
  return value;
}

function problemCode(type: string): string {
  const trimmed = type.replace(/\/+$/, "");
  const slash = trimmed.lastIndexOf("/");
  return slash === -1 ? trimmed : trimmed.slice(slash + 1);
}

const baseUrl = requireEnv("GBX_URL");
const apiKey = requireEnv("GBX_API_KEY");
const authorization = "Bearer " + apiKey;
const alias = requireEnv("GBX_ALIAS");
const prompt = process.env.GBX_PROMPT ?? "Reply with one short sentence.";
const requestedDelivery = process.env.GBX_DELIVERY ?? "sync";
if (requestedDelivery !== "sync" && requestedDelivery !== "async" && requestedDelivery !== "stream") {
  throw new Error("GBX_DELIVERY must be sync, async or stream");
}
const delivery = requestedDelivery;
const configuredKey = process.env.GBX_IDEMPOTENCY_KEY?.trim();
const idempotencyKey = configuredKey || crypto.randomUUID();
if (!configuredKey) {
  // Real code derives or persists this key per unit of work, so a rerun
  // replays the same Call instead of accepting a second one.
  console.error(`Idempotency-Key: ${idempotencyKey}`);
}
const waitSeconds = Number(process.env.GBX_WAIT_SECONDS ?? "300");
if (!Number.isFinite(waitSeconds) || waitSeconds <= 0) {
  throw new Error("GBX_WAIT_SECONDS must be a positive number");
}
const streamTimeoutSeconds = Number(process.env.GBX_STREAM_TIMEOUT_SECONDS ?? "300");
if (!Number.isFinite(streamTimeoutSeconds) || streamTimeoutSeconds <= 0) {
  throw new Error("GBX_STREAM_TIMEOUT_SECONDS must be a positive number");
}
const suppliedCredentials = process.env.GBX_CREDENTIALS;
const maxCreateAttempts = 5;
const maxPollErrors = 5;
const maxSyncWaitSeconds = 25;
const createTimeoutMs = (maxSyncWaitSeconds + 5) * 1000;

type Call = {
  id: string;
  state: string;
  charge: number;
  content?: Array<{ type: string; text?: string }>;
  error?: { type: string; title: string; detail?: string };
};

type Problem = {
  type: string;
  title: string;
  status: number;
  detail?: string;
  call_id?: string;
};

type CreateOutcome = { call: Call } | { callId: string };

class HttpError extends Error {
  readonly problem: Problem;

  constructor(problem: Problem) {
    super(`${problem.status} ${problemCode(problem.type)}: ${problem.detail ?? problem.title}`);
    this.problem = problem;
  }
}

async function readProblem(response: Response): Promise<Problem> {
  try {
    return (await response.json()) as Problem;
  } catch {
    return { type: "unknown", title: response.statusText, status: response.status };
  }
}

function sleep(seconds: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, seconds * 1000));
}

function timeoutSignal(milliseconds: number): AbortSignal {
  return AbortSignal.timeout(Math.max(1, Math.floor(milliseconds)));
}

function resumeHint(callId: string): void {
  console.error(`gave up waiting for Call ${callId}; resume with GET /v1/calls/${callId}`);
}

function retryAfterSeconds(response: Response): number | null {
  const value = response.headers.get("Retry-After");
  if (value === null) {
    return null;
  }
  const seconds = Number(value);
  return Number.isFinite(seconds) && seconds >= 0 ? seconds : null;
}

function backoffSeconds(attempt: number): number {
  return Math.min(2 ** (attempt - 1), 10);
}

function retryDelaySeconds(attempt: number, response: Response | null): number {
  if (response !== null) {
    const retryAfter = retryAfterSeconds(response);
    if (retryAfter !== null) {
      return retryAfter;
    }
  }
  return backoffSeconds(attempt);
}

function isRetryableCreate(status: number, problem: Problem): boolean {
  if (status === 429) {
    return problemCode(problem.type) !== "budget_exceeded";
  }
  if (status === 503 && problem.call_id !== undefined) {
    return false;
  }
  return status >= 500;
}

function callIdFromLocation(location: string): string {
  const match = /\/v1\/calls\/([^/?#]+)/.exec(location);
  if (match === null) {
    throw new Error(`Location header has no Call id: ${location}`);
  }
  return decodeURIComponent(match[1]);
}

function terminal(state: string): boolean {
  return state === "succeeded" || state === "failed" || state === "cancelled";
}

async function pollCallLoop(callId: string, deadlineAt: number): Promise<Call | null> {
  let consecutiveErrors = 0;
  let delay = 0;
  while (Date.now() < deadlineAt) {
    const remaining = deadlineAt - Date.now();
    if (remaining <= 0) {
      break;
    }
    if (delay > 0) {
      await sleep(Math.min(delay, remaining / 1000));
    }
    const left = deadlineAt - Date.now();
    if (left <= 0) {
      break;
    }
    let response: Response;
    try {
      response = await fetch(`${baseUrl}/v1/calls/${callId}`, {
        method: "GET",
        headers: { Authorization: authorization },
        signal: timeoutSignal(left),
      });
    } catch (error) {
      consecutiveErrors += 1;
      if (consecutiveErrors >= maxPollErrors) {
        break;
      }
      delay = backoffSeconds(consecutiveErrors);
      continue;
    }
    if (response.ok) {
      let call: Call;
      try {
        call = (await response.json()) as Call;
      } catch (error) {
        consecutiveErrors += 1;
        if (consecutiveErrors >= maxPollErrors) {
          break;
        }
        delay = backoffSeconds(consecutiveErrors);
        continue;
      }
      consecutiveErrors = 0;
      if (terminal(call.state)) {
        return call;
      }
      delay = 1;
      continue;
    }
    const problem = await readProblem(response);
    const transient = response.status === 429 || response.status >= 500;
    if (!transient) {
      throw new HttpError(problem);
    }
    consecutiveErrors += 1;
    if (consecutiveErrors >= maxPollErrors) {
      break;
    }
    if (response.status === 429 || response.status === 503) {
      delay = retryAfterSeconds(response) ?? backoffSeconds(consecutiveErrors);
    } else {
      delay = backoffSeconds(consecutiveErrors);
    }
  }
  return null;
}

async function pollCall(callId: string): Promise<Call | null> {
  const deadlineAt = Date.now() + waitSeconds * 1000;
  try {
    const call = await pollCallLoop(callId, deadlineAt);
    if (call === null) {
      resumeHint(callId);
    }
    return call;
  } catch (error) {
    resumeHint(callId);
    throw error;
  }
}

async function createCall(): Promise<CreateOutcome> {
  for (let attempt = 1; attempt <= maxCreateAttempts; attempt += 1) {
    let response: Response;
    try {
      response = await fetch(`${baseUrl}/v1/calls`, {
        method: "POST",
        headers: {
          Authorization: authorization,
          "Content-Type": "application/json",
          "Idempotency-Key": idempotencyKey,
          ...(suppliedCredentials ? { "Gearbox-Credentials": suppliedCredentials } : {}),
        },
        body: JSON.stringify({
          model: { alias: alias },
          delivery: delivery,
          messages: [
            {
              role: "user",
              content: [
                { type: "text", text: prompt },
                {
                  type: "image",
                  source: {
                    type: "base64",
                    media_type: "image/png",
                    data: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
                  }
                }
              ]
            }
          ]
        }),
        signal: timeoutSignal(createTimeoutMs),
        redirect: "error",
      });
    } catch (error) {
      if (attempt === maxCreateAttempts) {
        throw error;
      }
      await sleep(retryDelaySeconds(attempt, null));
      continue;
    }
    if (response.ok) {
      try {
        return { call: (await response.json()) as Call };
      } catch (error) {
        if (attempt === maxCreateAttempts) {
          throw error;
        }
        await sleep(retryDelaySeconds(attempt, null));
        continue;
      }
    }
    const location = response.headers.get("Location");
    if (response.status === 503 && location !== null) {
      return { callId: callIdFromLocation(location) };
    }
    const problem = await readProblem(response);
    if (response.status === 503 && problem.call_id !== undefined) {
      return { callId: problem.call_id };
    }
    if (response.status === 429 && problemCode(problem.type) === "budget_exceeded") {
      throw new Error(
        `429 budget_exceeded: wait for the day cap to reset (Retry-After: ${response.headers.get("Retry-After") ?? "unknown"}) before sending a new Call`,
      );
    }
    if (!isRetryableCreate(response.status, problem) || attempt === maxCreateAttempts) {
      throw new HttpError(problem);
    }
    await sleep(retryDelaySeconds(attempt, response));
  }
  throw new Error("create attempts exhausted");
}

async function streamCall(): Promise<void> {
  const controller = new AbortController();
  const streamTimer = setTimeout(() => controller.abort(), streamTimeoutSeconds * 1000);
  const state: { callId: string; ended: Call | null } = { callId: "", ended: null };
  try {
    const response = await fetch(`${baseUrl}/v1/calls`, {
      method: "POST",
      headers: {
        Authorization: authorization,
        Accept: "text/event-stream",
        "Content-Type": "application/json",
        "Idempotency-Key": idempotencyKey,
        ...(suppliedCredentials ? { "Gearbox-Credentials": suppliedCredentials } : {}),
      },
      body: JSON.stringify({
        model: { alias: alias },
        delivery: "stream",
        messages: [{ role: "user", content: [{ type: "text", text: prompt }] }],
      }),
      signal: controller.signal,
      redirect: "error",
    });
    if (!response.ok) {
      throw new HttpError(await readProblem(response));
    }
    if (response.body === null) {
      throw new Error("the streaming response has no body");
    }
    let provisional = "";
    const parser = createParser({
      onEvent(event) {
        const payload = JSON.parse(event.data) as Record<string, unknown>;
        const type =
          event.event ?? (typeof payload.type === "string" ? payload.type : undefined);
        if (type === "call.start" && typeof payload.id === "string") {
          state.callId = payload.id;
        } else if (type === "block.delta") {
          const delta = payload.delta as { type?: string; text?: string };
          if (delta.type === "text" && typeof delta.text === "string") {
            provisional += delta.text;
            process.stderr.write(delta.text);
          }
        } else if (type === "reset" || type === "gap") {
          const discarded = provisional.length;
          provisional = "";
          process.stderr.write(
            `\n${type}: attempt ${String(payload.attempt)}: discarded ${discarded} provisional characters\n`,
          );
        } else if (type === "call.end") {
          state.ended = payload as unknown as Call;
        }
      },
    });
    const decoder = new TextDecoder();
    for await (const chunk of response.body) {
      parser.feed(decoder.decode(chunk, { stream: true }));
      if (state.ended !== null) {
        break;
      }
    }
    if (state.ended === null) {
      parser.feed(decoder.decode());
    }
    const call = state.ended;
    if (call === null) {
      throw new Error("the stream ended before call.end");
    }
    const answer = (call.content ?? [])
      .filter((block) => block.type === "text" && typeof block.text === "string")
      .map((block) => block.text)
      .join("");
    if (answer.length > 0) {
      process.stdout.write(`${answer}\n`);
    }
    process.stderr.write("\n");
    console.error(`call id: ${state.callId}`);
    console.log(`call.end: ${call.state} (charge ${call.charge} micro-USD)`);
    if (call.state === "succeeded") {
      return;
    }
    if (call.error) {
      console.error(`${problemCode(call.error.type)}: ${call.error.detail ?? call.error.title}`);
    } else {
      console.error(`call ended ${call.state}`);
    }
    process.exitCode = 1;
  } catch (error) {
    if (controller.signal.aborted) {
      console.error(`call id: ${state.callId}`);
      throw new Error(`the stream did not finish within ${streamTimeoutSeconds} seconds`);
    }
    throw error;
  } finally {
    clearTimeout(streamTimer);
  }
}

async function main(): Promise<void> {
  try {
    if (delivery === "stream") {
      await streamCall();
      return;
    }
    const outcome = await createCall();
    let call: Call | null;
    if ("callId" in outcome) {
      call = await pollCall(outcome.callId);
    } else if (terminal(outcome.call.state)) {
      call = outcome.call;
    } else {
      call = await pollCall(outcome.call.id);
    }
    if (call === null) {
      process.exitCode = 1;
      return;
    }
    if (call.state === "succeeded") {
      for (const block of call.content ?? []) {
        if (block.type === "text" && block.text !== undefined) {
          console.log(block.text);
        }
      }
      console.log(`charge: ${call.charge} micro-USD`);
      return;
    }
    if (call.error) {
      console.error(`${problemCode(call.error.type)}: ${call.error.detail ?? call.error.title}`);
    } else {
      console.error(`call ended ${call.state}`);
    }
    process.exitCode = 1;
  } catch (error) {
    if (error instanceof Error) {
      console.error(error.message);
    } else {
      console.error(error);
    }
    process.exitCode = 1;
  }
}

await main();
```
