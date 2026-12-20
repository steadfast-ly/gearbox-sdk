---
name: gearbox
description: >
  Call an LLM through a Gearbox Instance with the Go or Python SDK or its
  native HTTP API. Use when: calling an LLM through a Gearbox Instance,
  integrating the Gearbox Go or Python SDK or its HTTP API, choosing an alias,
  handling Gearbox problem types, wiring a pod's ServiceAccount token or a
  static key.
---

# Gearbox

Gearbox is an LLM gateway. One **Call** is one model request, accepted at
`POST /v1/calls` and run as a durable job; the answer is read from `content`
or `output`. The API is native `/v1` with RFC 9457 problem documents, including
SSE streaming (`delivery: "stream"`); there is no OpenAI- or
Anthropic-compatible endpoint.

Skill: https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md ·
Docs: https://steadfast-ly.github.io/gearbox-sdk/ ·
OpenAPI: https://steadfast-ly.github.io/gearbox-sdk/openapi.yaml ·
Problem types: https://steadfast-ly.github.io/gearbox-sdk/problems/

## Get from the human, never invent

- the **base URL** — ingress `https://gearbox.example.com` with a static key,
  or in-cluster `https://<gearbox-service>:<port>` with a projected
  ServiceAccount token;
- the **credential kind** — static API key (`GBX_API_KEY`) on ingress, or
  token file (`GBX_TOKEN_FILE`) in-cluster;
- the **token audience** for in-cluster;
- the **CA bundle** (`GBX_CA_FILE`) whenever a listener is privately fronted:
  always in-cluster, and ingress when the platform fronts it with a private
  certificate;
- the **alias names** the Caller may call (`GBX_ALIAS` in the examples).

Never invent a base URL, credential, audience or alias. Ask when one is missing.

## Per environment

Production, staging (or uat) and rc each have their own Instance; a preview
calls the Instance of the environment it runs beside (normally staging)
through its admission path. Read every value — base URL, credential, token
audience, CA path, alias — from that deployment's configuration; never reuse
production values in another environment and never fall back to a default.
Only configuration changes between environments; the Call code stays the same.

See https://steadfast-ly.github.io/gearbox-sdk/guides/environments/ and
https://steadfast-ly.github.io/gearbox-sdk/guides/getting-admitted/ .

## Install

Install a released version and pin it exactly. The site serves this skill and
the OpenAPI document from `main`, which matches the latest release once the
release is tagged; for a pinned copy, fetch from the release tag you install:
https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/vX.Y.Z/skills/gearbox/SKILL.md
and
https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/vX.Y.Z/api/openapi.yaml .
See https://steadfast-ly.github.io/gearbox-sdk/guides/installing/ .

Go — in a fresh directory start the module (`go mod init <module>`; skip in an
existing module), write code that imports the SDK first, then fetch the module
and tidy:

```sh
go mod init <module>
go get github.com/steadfast-ly/gearbox-sdk@v0.3.0
go mod tidy
```

Python:

```sh
pip install steadfast-gearbox==0.3.0
```

The Python examples import `httpx` directly for CA trust; `httpx` is a runtime
dependency of the SDK and is installed with it.

## Minimal Call

`GBX_ALIAS` is the alias name the human gave you. `GBX_IDEMPOTENCY_KEY` is
optional: when set it is the Call's idempotency key; when unset the SDK
generates one. Work that can be retried or re-run — Jobs, queue consumers,
agent retries — must pass a stable key derived from the unit of work. The
snippets print the Call id with the charge, so a rerun with the same key
visibly replays the same Call.

### Go

```go
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

func main() {
	alias := os.Getenv("GBX_ALIAS")
	if alias == "" {
		log.Fatal("GBX_ALIAS must be set")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile := os.Getenv("GBX_CA_FILE"); caFile != "" {
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			log.Fatal(err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			log.Fatal(err)
		}
		if !roots.AppendCertsFromPEM(caPEM) {
			log.Fatal("GBX_CA_FILE contains no certificate")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	client, err := gearbox.New(
		os.Getenv("GBX_URL"),
		gearbox.StaticToken(os.Getenv("GBX_API_KEY")),
		gearbox.WithTransport(transport),
	)
	if err != nil {
		log.Fatal(err)
	}
	text := "Reply with one short sentence."
	result, err := client.Run(context.Background(), &gearbox.CallRequest{
		Model: gearbox.Alias(alias),
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
		}},
	}, gearbox.WithIdempotencyKey(os.Getenv("GBX_IDEMPOTENCY_KEY"))) // empty key: SDK generates one
	if err != nil {
		var problem *gearbox.Error
		if errors.As(err, &problem) {
			fmt.Fprintf(os.Stderr, "%s (%d): %s\n", problem.ProblemType(), problem.Status, problem.Detail)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
	fmt.Printf("call: %s\n", result.Call.Id.String())
	fmt.Printf("charge: %d micro-USD\n", result.Call.Charge)
	if result.Call.State != gearbox.CallStateSucceeded {
		if result.Call.Error != nil {
			code := result.Call.Error.ProblemType()
			switch code {
			case "policy_denied":
				fmt.Fprintln(os.Stderr, "policy_denied: check the alias and policy")
			default:
				fmt.Fprintf(os.Stderr, "%s: %s\n", code, result.Call.Error.Title)
			}
		} else {
			fmt.Fprintf(os.Stderr, "call ended %s\n", result.Call.State)
		}
		os.Exit(1)
	}
	if result.Call.Content != nil {
		for _, block := range *result.Call.Content {
			if block.Type == gearbox.ResponseBlockTypeText && block.Text != nil {
				fmt.Println(*block.Text)
			}
		}
	}
}
```

### Python

```python
import os
import ssl

import httpx

import gearbox
from gearbox import CallRequest, ContentBlock, Message

alias = os.environ.get("GBX_ALIAS", "").strip()
if not alias:
    raise SystemExit("GBX_ALIAS must be set")
verify: ssl.SSLContext | bool = True
ca_file = os.environ.get("GBX_CA_FILE")
if ca_file:
    verify = ssl.create_default_context(cafile=ca_file)
with gearbox.Client(
    os.environ["GBX_URL"],
    token=os.environ["GBX_API_KEY"],
    transport=httpx.HTTPTransport(verify=verify),
) as client:
    request = CallRequest(
        model={"alias": alias},
        messages=[
            Message(
                role="user",
                content=[ContentBlock(type="text", text="Reply with one short sentence.")],
            )
        ],
    )
    try:
        result = client.run(request, idempotency_key=os.environ.get("GBX_IDEMPOTENCY_KEY"))
    except gearbox.GearboxError as error:
        print(f"{error.problem_type} ({error.status}): {error.detail}")
        raise SystemExit(1) from error
    print(f"call: {result.call.id}")
    print(f"charge: {result.call.charge} micro-USD")
    if result.call.state != "succeeded":
        if result.call.error is not None:
            code = result.call.error.problem_type
            if code == "policy_denied":
                print("policy_denied: check the alias and policy")
            else:
                print(f"{code}: {result.call.error.title}")
        else:
            print(f"call ended {result.call.state}")
        raise SystemExit(1)
    for block in result.call.content or []:
        if block.type == "text" and block.text is not None:
            print(block.text)
```

In-cluster, use the token file and trust the CA bundle; a privately fronted
ingress also needs the CA bundle with a static key. See
https://steadfast-ly.github.io/gearbox-sdk/guides/kubernetes/ and
https://steadfast-ly.github.io/gearbox-sdk/guides/private-ca/ .

## Images and documents

An `image` or `document` content block carries a `source`: either `base64`
with `media_type` and `data`, or `s3` with `media_type`, `uri` and optional
`version_id`. Media blocks are accepted in `user` messages and inside a
`tool_result`'s `content_blocks`; they are refused `400 unsupported` in
`system` and `assistant`. A `tool_result` carries either `content` or
`content_blocks`, never both.

Media works only on an Instance whose operator turned it on. On an Instance
with media off, a block carrying `source` answers `400 request_invalid` with
detail `/source: unknown field`, a `tool_result` with `content_blocks` answers
`/content_blocks: unknown field`, and a bare `image` or `document` block with
no `source` answers `400 unsupported` (`blocks are reserved for wave 3`). An
S3 source is permitted only under the Caller's `s3_sources` allowlist and is
read by the Instance; allowlist, missing object/version, bucket-owner, access,
region, KMS, requester-pays and SSE-C failures answer `422 source_unavailable`
at `/source/uri`. Do not fetch a Caller URL or reuse a provider file id: send
bytes as base64 or an allowlisted S3 reference. See
https://steadfast-ly.github.io/gearbox-sdk/concepts/media/ and
https://steadfast-ly.github.io/gearbox-sdk/operators/media-sources/ .

Go builds a source with `gearbox.Base64Source(mediaType, data)` or
`gearbox.S3Source(mediaType, uri)` (set `VersionId` on the returned value) and
wraps it with `gearbox.ImageBlock(src)` or `gearbox.DocumentBlock(src)`. Python
uses the generated `MediaSource` and `ContentBlock` models:

```python
from gearbox import MediaSource

media_image = ContentBlock(
    type="image",
    source=MediaSource(
        type="base64",
        media_type="image/png",
        data="iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
    ),
)
media_report = ContentBlock(
    type="document",
    source=MediaSource(
        type="s3",
        media_type="application/pdf",
        uri="s3://example-bucket/media/report.pdf",
    ),
)
media_request = CallRequest(
    model={"alias": alias},
    messages=[
        Message(
            role="user",
            content=[
                ContentBlock(type="text", text="Summarise this report."),
                media_report,
                media_image,
            ],
        )
    ],
)
```

In pydantic-ai, `GearboxModel` maps `BinaryContent` with an image or document
media type to a base64 `image` or `document` block in user prompts and tool
returns. A tool return's text becomes the `tool_result` block and its files
become image/document blocks in a user turn placed after the request's tool
results, with a framing caption naming the file. The adapter raises
`NotImplementedError` for `ImageUrl`, `DocumentUrl`, `AudioUrl`, `VideoUrl` and
`UploadedFile` (Gearbox never fetches a Caller URL), audio and video
`BinaryContent`, and text-like `BinaryContent` outside the nine document
types; other image/document types in user prompts go to Gearbox and are
refused `400 unsupported`.

## Rules that prevent expensive mistakes

- **One idempotency key per new Call.** The SDK generates a key when none is
  given; the snippets pass `GBX_IDEMPOTENCY_KEY` when it is set and otherwise
  let the SDK generate one. Work that can be retried or re-run — Jobs, queue
  consumers, agent retries — MUST pass a stable key derived from the unit of
  work (`client.Run(ctx, req, gearbox.WithIdempotencyKey(key))` in Go;
  `client.run(request, idempotency_key=key)` in Python), and send the **same**
  key and body when resending after a transient error; a new key can start a
  second charged Call.
- **Failed sync wait `503`.** A sync wait that fails before reading the Call
  answers `503 unavailable` with `call_id` and `Location`. `Run`/`run` already
  poll that accepted Call for you. A caller using `CreateCall`/`create_call`
  directly reads `Error.CallID` (Go) or `error.call_id` (Python) and polls with
  `WaitCall`/`wait_call` or cancels with `CancelCall`/`cancel_call`; never
  resend that `503`.
- **A `failed` Call is terminal.** It answers `200` with `error`; read its
  `charge` first. Replaying its key returns the same failure, or
  `result_expired` after the Replay window; never a rerun. Run new work only
  with a new key.
- **`429 budget_exceeded` waits for the cap.** Do not retry it like another
  `429`: stop and report; never block until midnight inside a request path.
  Wait for `Retry-After` outside the request path, or ask for the cap to be
  raised.
- **Transient retries.** The clients retry transient `5xx` and `429`
  automatically with the same key, EXCEPT `429 budget_exceeded` and a `503`
  that names an accepted Call (`Run`/`run` poll that Call instead). A `4xx`
  other than `429` will not change by repeating the request.

See https://steadfast-ly.github.io/gearbox-sdk/concepts/idempotency/ ,
https://steadfast-ly.github.io/gearbox-sdk/concepts/delivery/ and
https://steadfast-ly.github.io/gearbox-sdk/concepts/costs/ .

## Streaming

Stream a Call with `delivery: "stream"` through the streaming methods: Go
`client.StreamCall(ctx, req, gearbox.WithIdempotencyKey(key))` and
`client.AttachStream(ctx, callID, cursor)`; Python
`with client.stream_call(request) as stream:` and
`client.attach_stream(call_id, after=cursor)`. The JSON methods (`CreateCall` /
`Run`, `create_call` / `run`) refuse `delivery: "stream"` locally.

- Choose and persist the idempotency key before the stream; replaying the POST
  with the same key and body re-attaches to the same Call. Errors carry the
  key, Call id and cursor: Go `*gearbox.StreamError`, Python exception
  attributes `idempotency_key`, `call_id`, `cursor`.
- Streamed output is provisional until `call.end`. On `reset`, discard what was
  shown since the previous `reset`; on `gap`, discard that Attempt's state; on
  `call.detached`, re-attach with the cursor. Reasoning is not streamed.
- Leaving the stream, `break`, context exit or task cancel only detaches: the
  Call keeps running. `DELETE /v1/calls/{id}` (`CancelCall` / `cancel_call`) is
  the cancel.
- A Deployment with `capabilities.streaming: false` relays whole blocks marked
  `degraded_rung`; `on_degraded: "fail"` refuses that. Operators gate streaming
  with `GEARBOX_ENABLE_STREAMING` (off by default).
- In pydantic-ai, `GearboxModel.request_stream` is buffered: it yields the
  terminal answer after `call.end` (pydantic-ai 2.79, #4140).

See https://steadfast-ly.github.io/gearbox-sdk/concepts/streaming/ .

## Problem types

HTTP errors are `application/problem+json`; a `failed` Call carries the same
problem in `error`. `type` is a stable URI such as
`https://steadfast-ly.github.io/gearbox-sdk/problems/<code>`. Branch on the
problem code — `ProblemType()` in Go, `problem_type` in Python, or the last
path segment of `type` over HTTP — never on `title`, `detail` or the whole URI.
The page at the `type` URI is for reading while writing the code, not for
fetching at runtime; rerunning a `failed` Call is a decision for the code's
page or the human, never an automatic loop. Start from the index:
https://steadfast-ly.github.io/gearbox-sdk/problems/ .

- On `401 unauthenticated` or `403 forbidden`, ask the human to check the
  credential, admission and scopes.
- On `422 source_unavailable`, check the S3 URI, version and the Caller's
  allowlist and permissions; see
  https://steadfast-ly.github.io/gearbox-sdk/operators/media-sources/ .
