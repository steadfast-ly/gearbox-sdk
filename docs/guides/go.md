# Go client

The Go client is the package `github.com/steadfast-ly/gearbox-sdk/gearbox`. It
is built from the vendored [contract](../reference/spec.md) and adds the parts
the contract cannot express: idempotency keys, supplied-credential attachment,
open enums, sync/async/stream handling and Session cancel. It covers the Caller
surface: Calls, Sessions, usage, aliases and Caller-scoped credential refresh.

The compiled examples this guide refers to live in
[`gearbox/example_test.go`](https://github.com/steadfast-ly/gearbox-sdk/blob/main/gearbox/example_test.go).

## Install

See [Installing](installing.md) for the release install command and pinning an
exact version.

```go
import "github.com/steadfast-ly/gearbox-sdk/gearbox"
```

## Authenticate

`gearbox.New` takes the base URL and a token source. The source is called for
every attempt, so a projected ServiceAccount token is re-read rather than
cached at construction.

```go
client, err := gearbox.New("https://gearbox.example.com", gearbox.StaticToken("api-key"))
if err != nil {
    return err
}
```

On the in-cluster listener, read the projected token file:

```go
client, err := gearbox.New("https://gearbox", gearbox.TokenFile("/var/run/secrets/gearbox/token"))
```

The client never follows a redirect: the bearer token must not travel to
another URL.

## Create a Call

`CreateCall` returns a `*gearbox.CreateResult`: the Call, the idempotency key
the request carried, and the HTTP status. `200` is a terminal Call (including
`failed`); `202` is a Call that is still running.

```go
model := gearbox.Alias("claude")
// The other two model refs:
// model = gearbox.Selector("claude", gearbox.SelectorVersion("2026-01-01"), gearbox.SelectorProvider("anthropic"))
// model = gearbox.Deployment("anthropic-prod")
text := "Summarise this ticket."
result, err := client.CreateCall(ctx, &gearbox.CallRequest{
    Model: model,
    Messages: []gearbox.Message{{
        Role:    gearbox.MessageRoleUser,
        Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
    }},
})
if err != nil {
    return err
}
fmt.Println(result.Call.State, result.StatusCode)
```

A UUIDv4 key is generated when none is supplied, and `CreateCall` returns it
with any error after that point. A durable worker should generate and persist
the key *before* the request, so a restart can re-attach instead of accepting a
second Call:

```go
key, err := gearbox.NewIdempotencyKey()
if err != nil {
    return err
}
// persist key before the request
result, err := client.CreateCall(ctx, req, gearbox.WithIdempotencyKey(key))
```

The transport reuses the same key when it repeats a network error, `429` or
`5xx`.

## Images and documents

`Base64Source(mediaType, data)` encodes bytes as an inline `base64` media
source; `S3Source(mediaType, uri)` returns an `s3` source, and setting
`VersionId` on the returned value pins an object version. `ImageBlock(src)`
and `DocumentBlock(src)` wrap a source in an `image` or `document` block.

Put those blocks in a `user` message's `Content`, or inside a `tool_result`
block's `ContentBlocks` (`&[]gearbox.ContentBlock{...}`); `Content` and
`ContentBlocks` are mutually exclusive on a `tool_result`. Media is accepted in
`user` turns and `tool_result.content_blocks`, and refused `400 unsupported`
in `system` and `assistant`. Media works only on an Instance whose operator
turned it on: on an Instance with media off, a block with `source` answers
`400 request_invalid` (`/source: unknown field`), a structured tool result
answers `/content_blocks: unknown field`, and a bare `image` or `document`
block with no `source` answers `400 unsupported`. S3 sources are read by the
Instance under the Caller's allowlist; allowlist, access denied (`403`), KMS,
region and owner problems are `422 source_unavailable`. See [Images and
documents](../concepts/media.md), [S3 media
sources](../operators/media-sources.md), the compiled media example in
[Adopting Gearbox](adopting.md), and `Example_media` in
[`gearbox/example_test.go`](https://github.com/steadfast-ly/gearbox-sdk/blob/main/gearbox/example_test.go).

## Wait for a Call

`WaitCall` polls `GET /v1/calls/{id}` until the Call reaches a terminal state.
It retries transport errors and `429`/`5xx` problems while the context is live,
ends on any other `4xx` problem, and returns at once on a decode, body-cap or
TLS error. It honours `Retry-After` exactly and jitters its own backoff.

```go
call, err := client.WaitCall(ctx, "11111111-1111-4111-8111-111111111111")
if err != nil {
    return err
}
fmt.Println(call.State)
```

`Run` is the convenience form: accept, then wait. It returns the same
`*gearbox.CreateResult`, so the key is not lost.

```go
result, err := client.Run(ctx, req)
if err != nil {
    return err
}
fmt.Println(result.Call.State, result.IdempotencyKey)
```

## Sync and async

`delivery` defaults to `sync`: the Call waits up to `wait_seconds` for a
terminal state, and a wait that runs out answers `202` while the Call keeps
running. `Run` handles that `202` by polling. Set `delivery: async` to accept
and return immediately; the Call continues without the client attached.

```go
delivery := gearbox.CallRequestDeliveryAsync
req.Delivery = &delivery
```

## Stream a Call

`StreamCall` returns `iter.Seq2[StreamEvent, error]` on its own request path:
it sets `delivery: stream` on a copy of the request, sends `Accept:
text/event-stream`, yields each `StreamEvent`, and closes the body when the
iterator ends or the loop `break`s. `event.Decode()` returns the typed event
for its `type` (or `StreamEventUnknown`). It sends lazily on the first range
and is single use. A generated key is exposed only on a `*StreamError`, so
pass `WithIdempotencyKey` to recover by key after a crash or a successful
stream. Every yielded
error is a `*StreamError` carrying `IdempotencyKey`, `CallID` and `Cursor`;
`errors.Is` matches the sentinel errors (`ErrStreamInterrupted`,
`ErrStreamEventTooLarge`, problem-type sentinels such as `ErrRateLimited`) and
context errors, and `errors.As` reaches the `*gearbox.StreamError` or a
problem `*gearbox.Error`.

```go
text := "Stream this answer."
key, err := gearbox.NewIdempotencyKey()
if err != nil {
	return
}
for event, err := range client.StreamCall(ctx, &gearbox.CallRequest{
	Model: gearbox.Alias("claude"),
	Messages: []gearbox.Message{{
		Role:    gearbox.MessageRoleUser,
		Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
	}},
}, gearbox.WithIdempotencyKey(key)) {
	if err != nil {
		var streamErr *gearbox.StreamError
		if errors.As(err, &streamErr) {
			fmt.Fprintf(os.Stderr, "stream interrupted at %q: %v\n", streamErr.Cursor, streamErr.Err)
		}
		return
	}
	decoded, decodeErr := event.Decode()
	if decodeErr != nil {
		return
	}
	switch ev := decoded.(type) {
	case *gearbox.StreamCallStartEvent:
		fmt.Println(ev.Id)
	case *gearbox.StreamBlockDeltaEvent:
		if ev.Delta.Text != nil {
			fmt.Print(*ev.Delta.Text)
		}
	case *gearbox.StreamCallEndEvent:
		fmt.Println(ev.State, ev.Charge)
	}
}
```

The event type is open: `event.Decode()` returns `StreamEventUnknown` for a
type this client does not know. Treat streamed output as provisional until a
successful `call.end`; a `reset` means discard what was shown since the last
`reset`, and a `gap` means discard that Attempt's provisional state. Reasoning
is not streamed; it arrives in `call.end.content`. See [Streaming
Calls](../concepts/streaming.md).

To resume after a drop, re-attach by Call id and cursor with `AttachStream`,
which sends `GET /v1/calls/{id}/events` and `Last-Event-ID` when the cursor is
non-empty. The cursor starts at the supplied value and advances only on
numbered frames. Replaying the POST with the same key and body attaches too.

```go
for event, err := range client.AttachStream(ctx, "11111111-1111-4111-8111-111111111111", "1.2") {
	if err != nil {
		return
	}
	decoded, decodeErr := event.Decode()
	if decodeErr != nil {
		return
	}
	if end, ok := decoded.(*gearbox.StreamCallEndEvent); ok {
		fmt.Println(end.State, end.Charge)
	}
}
```

Leaving the loop or cancelling the context only detaches: the body closes, no
`DELETE` is sent, and the Call keeps running. Call `CancelCall` to record a
cancel intent. `CreateCall` and `Run` refuse `delivery: stream` with
`ErrStreamDelivery` before choosing a key or sending a request.

## Thinking and tool choice

`ThinkingBudget`, `ThinkingEffort`, `ToolChoiceMode` and `ToolChoiceName` build
the request's union values. The compiled form is `Example_constructors` in
[`gearbox/example_test.go`](https://github.com/steadfast-ly/gearbox-sdk/blob/main/gearbox/example_test.go).

```go
thinking := gearbox.ThinkingBudget(1024)
thinking = gearbox.ThinkingEffort(gearbox.CallRequestThinkingEffortValueHigh)
request.Thinking = &thinking

choice := gearbox.ToolChoiceMode(gearbox.CallRequestToolChoiceModeAuto)
choice = gearbox.ToolChoiceName("lookup")
request.ToolChoice = &choice
```

## List Calls

`ListCalls` returns one page; `EachCall` follows `CallList.Next` for you.

```go
err := client.EachCall(ctx, gearbox.ListCallsParams{
    Alias: new("claude"),
    State: new(gearbox.CallStateSucceeded),
    Tags:  []string{"team=search"},
    Limit: new(100),
}, func(call gearbox.Call) error {
    fmt.Println(call.Id, call.State)
    return nil
})
```

Use `ListCalls` directly when you want to page yourself; it returns
`*gearbox.CallList` with `Calls` and the opaque `Next` cursor. `EachCall` stops
on a repeated cursor rather than looping.

## Usage

`Usage` returns the Caller's cost and token totals per UTC day. It is not
paginated.

```go
from := time.Now().Add(-7 * 24 * time.Hour)
report, err := client.Usage(ctx, gearbox.UsageParams{
    From: &from,
    Tags: []string{"team=search"},
})
if err != nil {
    return err
}
for _, day := range report.Days {
    fmt.Println(day.Day, day.Calls, day.Cost)
}
```

## Session Calls

`SessionCalls` returns one page of a Session's Calls, metadata only.

```go
page, err := client.SessionCalls(ctx, "session-1", gearbox.SessionCallsParams{
    Limit: new(100),
})
if err != nil {
    return err
}
// page.Next is the `after` cursor for the next page.
```

## Aliases

`Aliases` returns the Aliases, Selectors and explicit targets the Caller may
use, with their effective capability profiles.

```go
view, err := client.Aliases(ctx)
if err != nil {
    return err
}
for _, model := range view.Models {
    fmt.Println(model.Alias, model.Capabilities.ContextWindow)
}
```

## Read one Call

`GetCall` reads one Call. `WithContent` reads the stored request and response
bodies through the Caller's Reader; `WithOnBehalfOf` names the end user the
read is for and must equal the Call's `principal` unless the Reader is
configured for any principal.

```go
call, err := client.GetCall(ctx, id)
if err != nil {
    return err
}
call, err = client.GetCall(ctx, id, gearbox.WithContent(), gearbox.WithOnBehalfOf("user-1"))
```

## Cancel one Call

`CancelCall` records a cancel intent. A disconnect never cancels; only this
method, `CancelSession` or an operator cancel does. A terminal Call is answered
unchanged.

```go
call, err := client.CancelCall(ctx, id)
if err != nil {
    return err
}
fmt.Println(call.State, call.Charge)
```

## Session summary

`GetSession` answers per-state counts and the Session's total charge.

```go
session, err := client.GetSession(ctx, "session-1")
if err != nil {
    return err
}
fmt.Println(session.Count, session.Charge, session.States)
```

## Cancel a Session

`CancelSession` cancels every non-terminal Call of a Session. The server
processes a bounded batch per request and sets `more` while intent-less Calls
remain, so the client repeats the `DELETE` until `more` is false.

```go
result, err := client.CancelSession(ctx, "session-1")
if err != nil {
    return err
}
fmt.Println(result.Cancelled, result.More)
```

`gearbox.WithMaxPages` bounds the loop. Reaching the bound returns the partial
result and `gearbox.ErrCancelSessionIncomplete`; call again to continue. The
Python client raises `CancelSessionIncompleteError` instead, with the same
partial result on `.result`.
`SessionCancel.Calls` is deduplicated by Call id, keeping the last state, so
`len(result.Calls)` is the number of distinct Calls the loop touched.

## Refresh a Caller credential

`RefreshCredential` stores a Caller-scoped credential used by every queued and
waiting Call of the Caller. The set must carry exactly the named provider's
credential.

```go
err := client.RefreshCredential(ctx, "anthropic", gearbox.Credentials{
    "anthropic": gearbox.APIKey(os.Getenv("ANTHROPIC_API_KEY")),
})
```

`PUT /v1/calls/{id}/credentials` is deliberately not wrapped: a same-key
attach, `CreateCall(..., gearbox.WithIdempotencyKey(key))`, refreshes that
Call's credentials too.

## Schema output

Set `OutputSchema` to a JSON Schema and the validated answer arrives in
`Call.Output`. It is `any` because the schema may allow an object, an array or
a scalar.

```go
schema := map[string]any{
    "type": "object",
    "properties": map[string]any{
        "summary": map[string]any{"type": "string"},
    },
    "required": []string{"summary"},
}
req.OutputSchema = &schema
```

## Supplied credentials

Attach the provider credentials the Call may dispatch with. The set is
serialised as the RFC 9651 `Gearbox-Credentials` dictionary the contract
defines.

```go
client, err := gearbox.New(baseURL, token, gearbox.WithCredentials(gearbox.Credentials{
    "anthropic": gearbox.APIKey(os.Getenv("ANTHROPIC_API_KEY")),
    "bedrock":   gearbox.BedrockShortTermKey(os.Getenv("BEDROCK_API_KEY")),
}))
```

Use `gearbox.FederatedToken` for a token the application minted from its own
identity, and `gearbox.WithCallCredentials` to override the set for one Call.
The values are redacted in every formatting path, including `fmt`, JSON and
structured logs; the client never logs a credential.

## Errors

Every HTTP failure is an RFC 9457 problem document decoded into
`*gearbox.Error`: `Type`, `Title`, `Detail`, `Status`, `Extensions`, `Location`,
`CallID` and `RetryAfter`. Switch on a sentinel rather than on a status code:

```go
if errors.Is(err, gearbox.ErrIdempotencyConflict) {
    // the key was reused with a different body
}
```

The sentinels cover the contract's stable `x-problem-types`. A failed sync wait
is `503` with the accepted Call's `call_id`; `Run` follows it, and `WaitCall`
can be given the id.

A `failed` Call is not an error: it is a `200` with `Call.Error`, and `Run`
returns it with a nil error. The embedded problem answers the same sentinels:

```go
result, err := client.Run(ctx, req)
if err != nil {
    return err
}
if errors.Is(result.Call.Error, gearbox.ErrPolicyDenied) {
    // the Call ended failed with policy_denied
}
```

## Open enums

Response enums are open. A value this client does not know decodes unchanged;
`Known()` reports whether the contract defines it and `String()` returns it.

```go
if !call.State.Known() {
    log.Printf("new Call state: %s", call.State)
}
```

## Limits

`WithMaxResponseBytes` bounds a decoded response; the default is 64 MiB, and a
body over the bound returns an explicit error naming the option.
`WithTimeout` bounds one HTTP exchange; a zero timeout leaves the deadline to
the context.

## Compiled examples

`ExampleNew`, `ExampleClient_CreateCall`, `ExampleClient_WaitCall` and
`ExampleClient_CancelSession` in `gearbox/example_test.go` are compiled and run
by `go test`; the snippets above follow their shape.

## Next

- [The API contract](../concepts/contract.md)
- [The OpenAPI document](../reference/spec.md)
- [Installing](installing.md)
