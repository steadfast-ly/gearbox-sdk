# Other languages (HTTP)

The Go and Python clients wrap the Caller API. Any other language uses the
same HTTP flow against the contract. The
[OpenAPI document](../reference/spec.md) is the contract to generate a client
from.

There is no streaming response and no OpenAI- or Anthropic-compatible
endpoint. Every Call is one JSON request accepted at `POST /v1/calls` and
followed by `GET /v1/calls/{id}` or a webhook.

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
5. Poll `GET /v1/calls/{id}` until `state` is `succeeded`, `failed`, or
   `cancelled`. Reuse the same `Idempotency-Key` when you resend
   `POST /v1/calls`. Retry transport errors and retryable `429`/`5xx` with
   backoff, honouring `Retry-After` — except a failed synchronous wait (`503`
   carrying `call_id`/`Location`: poll or cancel that Call, never resend) and
   `429 budget_exceeded` (wait for the cap to reset). Do not repeat any other
   `4xx`. See [Idempotency and replay](../concepts/idempotency.md) and
   [Sync and async](../concepts/delivery.md).
6. Read a `succeeded` Call's answer from `content` (text blocks), `output` (a
   schema Call), and its cost from `charge` in micro-USD. A `failed` Call
   carries `error`, an embedded problem whose `type` is the failure code.

HTTP errors are `application/problem+json` problem documents. Branch on
`type`: its URI is `https://steadfast-ly.github.io/gearbox-sdk/problems/<code>`
and each code has a page under [Problem types](../problems/index.md). For
example, `401` carries `.../unauthenticated`, documented at
[unauthenticated](../problems/unauthenticated.md). Do not branch on `title`
or `detail`.

## curl

### Synchronous Call

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_API_KEY="<your-api-key>"

KEY=$(uuidgen)

curl -sS "$GBX_URL/v1/calls" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $KEY" \
  -d '{
    "model": {"alias": "chat"},
    "messages": [
      {"role": "user", "content": [{"type": "text", "text": "Reply with one short sentence."}]}
    ]
  }'
```

### Asynchronous Call

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_API_KEY="<your-api-key>"

KEY=$(uuidgen)

curl -sS "$GBX_URL/v1/calls" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $KEY" \
  -d '{
    "model": {"alias": "chat"},
    "delivery": "async",
    "messages": [
      {"role": "user", "content": [{"type": "text", "text": "Summarise this ticket."}]}
    ]
  }'
```

### Poll a Call

```bash
export GBX_URL="https://gearbox.example.com"
export GBX_API_KEY="<your-api-key>"
export CALL_ID="<call-id>"

curl -sS "$GBX_URL/v1/calls/$CALL_ID" \
  -H "Authorization: Bearer $GBX_API_KEY"
```

## TypeScript

Node 20+; save as `call.mts` (top-level await needs ES modules) and run with
`npx tsx call.mts`, or compile with `tsc`. `fetch` and `crypto.randomUUID` are
built in, with no runtime dependencies. Set `GBX_DELIVERY=async` to accept and
poll, or leave it unset for synchronous delivery with a poll if the wait
returns `202`.

```ts
function requireEnv(name: string): string {
  const value = process.env[name];
  if (!value) {
    throw new Error(`Set ${name}`);
  }
  return value;
}

const baseUrl = requireEnv("GBX_URL");
const apiKey = requireEnv("GBX_API_KEY");
const authorization = "Bearer " + apiKey;
const delivery = process.env.GBX_DELIVERY === "async" ? "async" : "sync";
const idempotencyKey = crypto.randomUUID();
const maxAttempts = 5;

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

class HttpError extends Error {
  readonly problem: Problem;

  constructor(problem: Problem) {
    super(`${problem.status} ${problem.title}: ${problem.detail ?? problem.type}`);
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
    return problem.type !== "budget_exceeded";
  }
  if (status === 503 && problem.call_id !== undefined) {
    return false;
  }
  return status >= 500;
}

function terminal(state: string): boolean {
  return state === "succeeded" || state === "failed" || state === "cancelled";
}

async function pollCall(callId: string): Promise<Call> {
  let delay = 1;
  for (let attempt = 1; attempt <= maxAttempts; attempt += 1) {
    await sleep(delay);
    let response: Response;
    try {
      response = await fetch(`${baseUrl}/v1/calls/${callId}`, {
        method: "GET",
        headers: { Authorization: authorization },
      });
    } catch (error) {
      if (attempt === maxAttempts) {
        throw error;
      }
      delay = backoffSeconds(attempt + 1);
      continue;
    }
    if (response.ok) {
      const call = (await response.json()) as Call;
      if (terminal(call.state)) {
        return call;
      }
      delay = backoffSeconds(attempt + 1);
      continue;
    }
    const problem = await readProblem(response);
    const transient = response.status === 429 || response.status >= 500;
    if (!transient || attempt === maxAttempts) {
      throw new HttpError(problem);
    }
    if (response.status === 429 || response.status === 503) {
      delay = retryAfterSeconds(response) ?? backoffSeconds(attempt + 1);
    } else {
      delay = backoffSeconds(attempt + 1);
    }
  }
  throw new Error("poll attempts exhausted");
}

async function createCall(): Promise<Call> {
  for (let attempt = 1; attempt <= maxAttempts; attempt += 1) {
    let response: Response;
    try {
      response = await fetch(`${baseUrl}/v1/calls`, {
        method: "POST",
        headers: {
          Authorization: authorization,
          "Content-Type": "application/json",
          "Idempotency-Key": idempotencyKey,
        },
        body: JSON.stringify({
          model: { alias: "chat" },
          delivery: delivery,
          messages: [
            {
              role: "user",
              content: [{ type: "text", text: "Reply with one short sentence." }],
            },
          ],
        }),
      });
    } catch (error) {
      if (attempt === maxAttempts) {
        throw error;
      }
      await sleep(retryDelaySeconds(attempt, null));
      continue;
    }
    if (response.ok) {
      return (await response.json()) as Call;
    }
    const problem = await readProblem(response);
    if (response.status === 503 && problem.call_id !== undefined) {
      return await pollCall(problem.call_id);
    }
    if (!isRetryableCreate(response.status, problem) || attempt === maxAttempts) {
      throw new HttpError(problem);
    }
    await sleep(retryDelaySeconds(attempt, response));
  }
  throw new Error("create attempts exhausted");
}

async function main(): Promise<void> {
  let call = await createCall();
  if (!terminal(call.state)) {
    call = await pollCall(call.id);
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
    console.error(`${call.error.type}: ${call.error.detail ?? call.error.title}`);
  } else {
    console.error(`call ended ${call.state}`);
  }
  process.exitCode = 1;
}

await main();
```
