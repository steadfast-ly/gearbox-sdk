# Adopting Gearbox

An application moving from a direct provider integration — OpenAI chat
completions, Anthropic messages, or a provider SDK — keeps its own code and
changes what sits under the model call. The application builds one
`CallRequest`, sends it as a Call, and reads a validated answer. Gearbox owns
provider selection, retries, fallback, structured-output repair, idempotency
and cost accounting.

The move is safest behind a per-environment switch in the application's own
configuration: ship both paths, turn the Gearbox path on environment by
environment, and delete the old one once every environment has moved.

## 1. Map the request

| Provider request | Gearbox `CallRequest` |
| --- | --- |
| `model` | `model`: an Alias, a Selector, or an explicit Deployment |
| `messages` | `messages[]`: a `role` and content blocks |
| a system prompt | `system[]`: ordered text blocks |
| `tools` / `functions` | `tools[]`: `name`, `description`, `input_schema`, optional `strict` |
| a tool result | a `tool_result` block carrying the `tool_use_id`; `content_blocks` carries text, image or document blocks |
| image or document input | an `image` or `document` block with a `source`: inline base64 or an allowlisted S3 object |
| `response_format` or a pydantic model | `output_schema` |
| `max_tokens` / `max_output_tokens` | `max_tokens` |
| `temperature`, `top_p` | `temperature`, `top_p` |
| `thinking` / `reasoning` | `thinking`: `{"budget_tokens": N}` or `{"effort": "low" \| "medium" \| "high"}` |
| `stop` | `stop[]` |
| `stream` | not supported in this version; send `delivery: "async"` and poll |

Every content block is `{"type": ...}` plus the members its type uses: `text`,
`tool_use` (`id`, `name`, `input`), `tool_result` (`tool_use_id`, `content`,
`content_blocks`, `is_error`), `thinking` (`thinking`, `signature`),
`redacted_thinking` (`data`), and `image` or `document` (`source`), plus
optional `cache` on `text`, `tool_use`, `tool_result`, `image` and `document`.

Image and document blocks carry a `source`: `base64` with `media_type` and
`data`, or `s3` with `media_type`, `uri` and optional `version_id`. They are
accepted in `user` messages and inside a `tool_result`'s `content_blocks`, and
refused `400 unsupported` in `system` and `assistant`. Media works only on an
Instance whose operator turned it on. On an Instance with media off, a block
carrying `source` answers `400 request_invalid` with detail
`/source: unknown field`, a structured tool result answers `/content_blocks:
unknown field`, and a bare `image` or `document` block with no `source` answers
`400 unsupported` (`blocks are reserved for wave 3`). The operator enables
media and configures the S3 allowlist, IAM, KMS and region; see [Images and
documents](../concepts/media.md) and [S3 media sources](../operators/media-sources.md).

### Go

```go
model := gearbox.Alias("claude")
system := "You answer in one paragraph."
text := "Summarise this ticket."
maxTokens := 512
temperature := float32(0.2)
stop := []string{"\n\n"}
request := &gearbox.CallRequest{
	Model:    model,
	System:   &[]gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &system}},
	Messages: []gearbox.Message{{
		Role:    gearbox.MessageRoleUser,
		Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
	}},
	MaxTokens:   &maxTokens,
	Temperature: &temperature,
	Stop:        &stop,
}
result, err := client.Run(ctx, request)
if err != nil {
	return
}
fmt.Println(result.Call.State)
```

### Python

```python
import gearbox
from gearbox import CallRequest, ContentBlock, Message

client = gearbox.Client("https://gearbox.example.com", token="api-key")

request = CallRequest(
    model={"alias": "claude"},
    system=[ContentBlock(type="text", text="You answer in one paragraph.")],
    messages=[
        Message(
            role="user",
            content=[ContentBlock(type="text", text="Summarise this ticket.")],
        )
    ],
    max_tokens=512,
    temperature=0.2,
    stop=["\n\n"],
)
```

A tool-using app sends the transcript it already has. The assistant turn holds
the `tool_use` blocks, and the next user turn holds the matching
`tool_result` blocks:

```go
text := "Where is order 42?"
callID := "call_1"
toolName := "lookup_order"
description := "Read one order."
toolInput := map[string]any{"id": "42"}
toolOutput := "shipped"
inputSchema := map[string]any{
	"type": "object",
	"properties": map[string]any{"id": map[string]any{"type": "string"}},
	"required":   []string{"id"},
}
request := &gearbox.CallRequest{
	Model: gearbox.Alias("claude"),
	Messages: []gearbox.Message{
		{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}}},
		{Role: gearbox.MessageRoleAssistant, Content: []gearbox.ContentBlock{{
			Type:  gearbox.ContentBlockTypeToolUse,
			Id:    &callID,
			Name:  &toolName,
			Input: &toolInput,
		}}},
		{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{{
			Type:      gearbox.ContentBlockTypeToolResult,
			ToolUseId: &callID,
			Content:   &toolOutput,
		}}},
	},
	Tools: &[]gearbox.Tool{{
		Name:        "lookup_order",
		Description: &description,
		InputSchema: inputSchema,
	}},
}
result, err := client.Run(ctx, request)
if err != nil {
	return
}
fmt.Println(result.Call.State)
```

```python
from gearbox import Tool

request = CallRequest(
    model={"alias": "claude"},
    messages=[
        Message(
            role="user",
            content=[ContentBlock(type="text", text="Where is order 42?")],
        ),
        Message(
            role="assistant",
            content=[
                ContentBlock(
                    type="tool_use",
                    id="call_1",
                    name="lookup_order",
                    input={"id": "42"},
                )
            ],
        ),
        Message(
            role="user",
            content=[
                ContentBlock(
                    type="tool_result",
                    tool_use_id="call_1",
                    content="shipped",
                )
            ],
        ),
    ],
    tools=[
        Tool(
            name="lookup_order",
            description="Read one order.",
            input_schema={
                "type": "object",
                "properties": {"id": {"type": "string"}},
                "required": ["id"],
            },
        )
    ],
)
```


### Images and documents

Build an image or document block with the source constructors in Go or the
generated models in Python. The compiled Go example below and the executed
Python example send an inline image, an S3 document and a structured tool
result:

```go
image := gearbox.ImageBlock(gearbox.Base64Source("image/png", []byte("png-bytes")))
report := gearbox.DocumentBlock(gearbox.S3Source("application/pdf", "s3://example-bucket/media/report.pdf"))
versionID := "3HL4kqtJlcpXroDTDmJ+rmSpXd3dIbrHY+MTRCxf3vjVBH40Nr8X8gdRQBpUMLUo"
report.Source.VersionId = &versionID
text := "What does this report say?"
callID := "call_1"
toolName := "lookup_report"
description := "Fetch the report."
toolInput := map[string]any{"id": "42"}
chart := gearbox.ImageBlock(gearbox.Base64Source("image/png", []byte("chart-bytes")))
toolBlocks := []gearbox.ContentBlock{
	{Type: gearbox.ContentBlockTypeText, Text: &text},
	chart,
}
request := &gearbox.CallRequest{
	Model: gearbox.Alias("claude"),
	Messages: []gearbox.Message{
		{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{
			{Type: gearbox.ContentBlockTypeText, Text: &text},
			image,
			report,
		}},
		{Role: gearbox.MessageRoleAssistant, Content: []gearbox.ContentBlock{{
			Type:  gearbox.ContentBlockTypeToolUse,
			Id:    &callID,
			Name:  &toolName,
			Input: &toolInput,
		}}},
		{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{{
			Type:          gearbox.ContentBlockTypeToolResult,
			ToolUseId:     &callID,
			ContentBlocks: &toolBlocks,
		}}},
	},
	Tools: &[]gearbox.Tool{{
		Name:        "lookup_report",
		Description: &description,
		InputSchema: map[string]any{"type": "object"},
	}},
}
result, err := client.Run(ctx, request)
if err != nil {
	return
}
fmt.Println(result.Call.State)
```

```python
from gearbox import MediaSource, Tool

image = ContentBlock(
    type="image",
    source=MediaSource(
        type="base64",
        media_type="image/png",
        data="iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
    ),
)
report = ContentBlock(
    type="document",
    source=MediaSource(
        type="s3",
        media_type="application/pdf",
        uri="s3://example-bucket/media/report.pdf",
        version_id="3HL4kqtJlcpXroDTDmJ+rmSpXd3dIbrHY+MTRCxf3vjVBH40Nr8X8gdRQBpUMLUo",
    ),
)
request = CallRequest(
    model={"alias": "claude"},
    messages=[
        Message(
            role="user",
            content=[
                ContentBlock(type="text", text="What does this report say?"),
                image,
                report,
            ],
        ),
        Message(
            role="assistant",
            content=[
                ContentBlock(
                    type="tool_use",
                    id="call_1",
                    name="lookup_report",
                    input={"id": "42"},
                )
            ],
        ),
        Message(
            role="user",
            content=[
                ContentBlock(
                    type="tool_result",
                    tool_use_id="call_1",
                    content_blocks=[
                        ContentBlock(type="text", text="Chart attached."),
                        image,
                    ],
                )
            ],
        ),
    ],
    tools=[
        Tool(
            name="lookup_report",
            description="Fetch the report.",
            input_schema={"type": "object"},
        )
    ],
)
result = client.run(request)
print(result.call.state)
```

A `tool_result` carries either `content` or `content_blocks`, never both. Media
in `content_blocks` is served only where the provider places it natively; a
`400 unsupported` is a media type or placement Gearbox never accepts, while
`422 capability_unavailable` is a supported type or placement no Deployment
can serve. An S3 source outside the allowlist or that the Instance cannot read
is `422 source_unavailable`; a malformed URI, bad bytes or an over-limit S3
object is `400 request_invalid`. See
[Images and documents](../concepts/media.md).

## 2. Structured output

Replace `response_format`, a pydantic model passed to the provider, or a
hand-rolled JSON parser with `output_schema`. Send the schema once; Gearbox
compiles it, repairs the answer and validates it against the original schema.
The answer arrives in `output`, whatever shape the schema allows.

```go
schema := map[string]any{
	"type": "object",
	"properties": map[string]any{
		"title":  map[string]any{"type": "string"},
		"points": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	},
	"required": []string{"title", "points"},
}
text := "Summarise this ticket."
request := &gearbox.CallRequest{
	Model:        gearbox.Alias("claude"),
	Messages:     []gearbox.Message{{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}}}},
	OutputSchema: &schema,
}
result, err := client.Run(ctx, request)
if err != nil {
	return
}
if result.Call.State == gearbox.CallStateSucceeded {
	fmt.Println(result.Call.Output)
}
```

```python
schema = {
    "type": "object",
    "properties": {
        "title": {"type": "string"},
        "points": {"type": "array", "items": {"type": "string"}},
    },
    "required": ["title", "points"],
}
request = CallRequest(
    model={"alias": "claude"},
    messages=[
        Message(
            role="user",
            content=[ContentBlock(type="text", text="Summarise this ticket.")],
        )
    ],
    output_schema=schema,
)
result = client.run(request)
if result.call.state == "succeeded":
    print(result.call.output["title"])
```

Do not add a validation retry around the Call. A schema Call that cannot
produce a valid answer ends `failed` with a typed code; asking again duplicates
a loop Gearbox already ran. See
[Structured output and validity](../concepts/structured-output.md).

## 3. Delete what Gearbox owns

| Delete from the application | Because |
| --- | --- |
| Retry and backoff loops around provider calls | Gearbox retries transport failures and provider errors, honours `Retry-After`, and bounds every Attempt. |
| Provider fallback and model routing | The chain is resolved at accept and each Attempt falls over inside it. |
| JSON repair and validation retry loops | Gearbox repairs locally and with the model, then validates against the original schema. |
| Token and cost accounting | `usage` and `charge` are on the Call and in `GET /v1/usage`. |
| Multiple provider SDK clients | One HTTP client and one credential header. |
| Idempotency bookkeeping around the provider call | The `Idempotency-Key` makes the Call itself re-attachable. |

Keep the application's own durable state, its domain-level decisions about a
failed Call, and the persisted idempotency key. A provider `429` is no longer
the application's problem; a `validation` failure still is.

## 4. Idempotency for durable workers

Generate the key before the request and persist it with the work item. A
restarted worker then re-attaches to the same Call instead of paying twice.

```go
text := "Summarise this ticket."
delivery := gearbox.CallRequestDeliveryAsync
request := &gearbox.CallRequest{
	Model:    gearbox.Alias("claude"),
	Messages: []gearbox.Message{{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}}}},
	Delivery: &delivery,
}
key, err := gearbox.NewIdempotencyKey()
if err != nil {
	return
}
// persist key before the request
result, err := client.CreateCall(ctx, request, gearbox.WithIdempotencyKey(key))
if err != nil {
	return
}
fmt.Println(result.IdempotencyKey)
```

```python
key = gearbox.new_idempotency_key()
# persist `key` before the request
accepted = client.create_call(request, idempotency_key=key)
assert accepted.idempotency_key == key
```

An async worker should not hold a request open: accept with
`delivery: "async"`, record the Call id, and poll `GET /v1/calls/{id}` or wait
for a [webhook](../concepts/webhooks.md). A restarted worker that finds an open
key re-attaches to the Call the key already accepted.

## 5. Supplied credentials for per-tenant keys

If the application brings its own provider keys — one per tenant, or one per
environment — attach them to every Call. Gearbox never logs or echoes the
header.

```go
text := "Summarise this ticket."
request := &gearbox.CallRequest{
	Model:    gearbox.Alias("claude"),
	Messages: []gearbox.Message{{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}}}},
}
credentials := gearbox.Credentials{
	"anthropic": gearbox.APIKey(os.Getenv("ANTHROPIC_API_KEY")),
}
result, err := client.CreateCall(ctx, request, gearbox.WithCallCredentials(credentials))
if err != nil {
	return
}
fmt.Println(result.Call.State)
```

```python
from gearbox import Credentials, api_key

credentials = Credentials({"anthropic": api_key("sk-ant-example")})
result = client.create_call(request, credentials=credentials)
print(result.call.state)
```

Do not store a per-tenant key Caller-scoped. `PUT /v1/credentials/{provider}`
stores one credential per provider per Caller, and it is the dispatch fallback
for every queued and waiting Call of that Caller that has no valid credential
of its own for that provider. In a multi-tenant Caller, tenant B's Call could
therefore run on tenant A's key. Either send each tenant's credential on every
Call, or give each tenant its own Caller. A Caller that sends per-tenant
credentials for a provider must not store a Caller-scoped credential for that
provider and must not opt into an Instance credential for it; otherwise a
tenant's missing or expired credential falls back to it at dispatch. Expiring
tenant tokens are refreshed per Call with `PUT /v1/calls/{id}/credentials`. A
Caller-scoped credential also does not satisfy the accept-time
`credential_missing` check: the Call's own header must cover its chain.

Caller-scoped storage is for one Caller's own expiring `federated` or
`bedrock-short-term` token, where every Call of the Caller may use it. An
`api-key` carries no expiry and is refused there. To replace one Call's
credential, use `PUT /v1/calls/{id}/credentials`; a same-key attach (Go
`CreateCall` with `WithIdempotencyKey`, Python `create_call` with
`idempotency_key`) refreshes that Call's credentials too. A key the provider
rejects is never a reason to disable a model for other tenants.

## 6. pydantic-ai users

An agent built on pydantic-ai changes one line: swap the provider model for
`GearboxModel`, and build the agent with `make_agent`. The adapter sends
pydantic-ai's output schema as `output_schema` and returns Gearbox's validated
`output`; `make_agent` sets pydantic-ai's own output retries to 0, because a
second validation request would ask the model twice for one Call.

```python
from pydantic import BaseModel

from gearbox.pydantic_ai import GearboxModel, make_agent


class TicketSummary(BaseModel):
    title: str
    points: list[str]


model = GearboxModel(client, "claude")
agent = make_agent(model, output_type=TicketSummary)
result = agent.run_sync("Summarise this ticket.")
print(result.output.title)
```

Tool calls keep the normal pydantic-ai decorators. `NativeOutput` and
`PromptedOutput` are supported. Multiple output types are not: one Gearbox Call
carries one output schema. `request_stream` is buffered: it opens a streamed
Call and yields the terminal answer after `call.end` (pydantic-ai 2.79, #4140).
See [Streaming Calls](../concepts/streaming.md).

pydantic-ai `BinaryContent` with an image or document media type maps to an
`image` or `document` block with a base64 source, in user prompts and in tool
returns. A tool return's text becomes the `tool_result` block and its files
become image/document blocks in a user turn placed after the request's tool
results, with a framing caption naming the file; each provider's and
Deployment's media capabilities still apply. The adapter raises
`NotImplementedError` for `ImageUrl`, `DocumentUrl`, `AudioUrl`, `VideoUrl` and
`UploadedFile` (Gearbox never fetches a Caller URL), for audio and video
`BinaryContent`, and for text-like `BinaryContent` outside Gearbox's nine
document types. Other image or document types in user prompts go to the server,
which refuses them `400 unsupported`; see [Images and documents](../concepts/media.md).

## 7. Checklist

- [ ] One Caller per workload, with a token source that reads the rotated
      token file.
- [ ] Messages mapped to content blocks; tool results carry their
      `tool_use_id`, and media blocks use `source` in `user` messages or
      `tool_result.content_blocks` on an Instance where the operator turned
      media on.
- [ ] `output_schema` replaces `response_format` and the pydantic output model.
- [ ] `max_tokens`, `temperature`, `stop` and `thinking` mapped, or left unset
      deliberately.
- [ ] `delivery` chosen: sync for an interactive caller, async plus polling for
      a durable worker, or stream for live output.
- [ ] The idempotency key is generated and persisted before the request.
- [ ] Retry, backoff, fallback, JSON repair and cost tracking removed.
- [ ] Supplied credentials attached per Call, or stored Caller-scoped.
- [ ] `max_cost` set from the work item's budget.
- [ ] A Session id per unit of work; the Session is cancelled when the work is.
- [ ] Error handling branches on the problem `type`, and treats a `failed`
      Call as a `200`.
- [ ] Tests cover a succeeded Call, a failed Call, and a replayed key.

The Go snippets in this guide are compiled by `go test ./gearbox`; the Python
snippets are executed against a local mock server by the Python test suite.
Neither can drift from the clients it documents.

## Next

- [Calls and their states](../concepts/calls.md)
- [Structured output and validity](../concepts/structured-output.md)
- [Idempotency and replay](../concepts/idempotency.md)
- [The Go guide](go.md) and [the Python guide](python.md)
