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
or `output`. The API is native `/v1` with RFC 9457 problem documents: there is
no streaming and no OpenAI- or Anthropic-compatible endpoint.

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
- for in-cluster, the **token audience** and **CA bundle** (`GBX_CA_FILE`);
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

No tagged release yet: install the version given on the Installing page:
https://steadfast-ly.github.io/gearbox-sdk/guides/installing/ . The site serves
this skill and the OpenAPI document from the same pinned SDK; after the first
release, pin to the release tag instead of `main`.

## Minimal Call

`GBX_ALIAS` is the alias name the human gave you; `GBX_IDEMPOTENCY_KEY` is a
key persisted per logical operation.

### Go

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

func main() {
	alias := os.Getenv("GBX_ALIAS")
	if alias == "" {
		log.Fatal("GBX_ALIAS must be set")
	}
	key := os.Getenv("GBX_IDEMPOTENCY_KEY")
	if key == "" {
		log.Fatal("GBX_IDEMPOTENCY_KEY must be set per logical operation")
	}
	client, err := gearbox.New(
		os.Getenv("GBX_URL"),
		gearbox.StaticToken(os.Getenv("GBX_API_KEY")),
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
	}, gearbox.WithIdempotencyKey(key))
	if err != nil {
		var problem *gearbox.Error
		if errors.As(err, &problem) {
			fmt.Fprintf(os.Stderr, "%s (%d): %s\n", problem.ProblemType(), problem.Status, problem.Detail)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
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

import gearbox
from gearbox import CallRequest, ContentBlock, Message

alias = os.environ.get("GBX_ALIAS", "").strip()
if not alias:
    raise SystemExit("GBX_ALIAS must be set")
idempotency_key = os.environ.get("GBX_IDEMPOTENCY_KEY", "").strip()
if not idempotency_key:
    raise SystemExit("GBX_IDEMPOTENCY_KEY must be set per logical operation")
with gearbox.Client(os.environ["GBX_URL"], token=os.environ["GBX_API_KEY"]) as client:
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
        result = client.run(request, idempotency_key=idempotency_key)
    except gearbox.GearboxError as error:
        print(f"{error.problem_type} ({error.status}): {error.detail}")
        raise SystemExit(1) from error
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

In-cluster, use the token file and trust the CA bundle:
https://steadfast-ly.github.io/gearbox-sdk/guides/kubernetes/

## Rules that prevent expensive mistakes

- **One idempotency key per new Call.** Supply a key persisted for the logical
  operation — `GBX_IDEMPOTENCY_KEY` in the examples — and send the **same** key
  and body when resending after a transient error; a new key can start a second
  charged Call. In Go: `client.Run(ctx, req, gearbox.WithIdempotencyKey(key))`;
  in Python: `client.run(request, idempotency_key=key)`.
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
