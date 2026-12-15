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

Docs: https://steadfast-ly.github.io/gearbox-sdk/ ·
OpenAPI: https://github.com/steadfast-ly/gearbox-sdk/blob/main/api/openapi.yaml ·
Problem types: https://steadfast-ly.github.io/gearbox-sdk/problems/

## Get from the human, never invent

- the **base URL** — ingress `https://gearbox.example.com` with a static key,
  or in-cluster `https://<gearbox-service>:<port>` with a projected
  ServiceAccount token;
- the **credential kind** — static API key (`GBX_API_KEY`) on ingress, or
  token file (`GBX_TOKEN_FILE`) in-cluster;
- for in-cluster, the **token audience** and **CA bundle** (`GBX_CA_FILE`);
- the **alias names** the Caller may call.

Never invent a base URL, credential, audience or alias. Ask when one is missing.

## Install

No tagged release yet: install from the pinned commit in
https://steadfast-ly.github.io/gearbox-sdk/guides/installing/ .

## Minimal Call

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
	client, err := gearbox.New(
		os.Getenv("GBX_URL"),
		gearbox.StaticToken(os.Getenv("GBX_API_KEY")),
	)
	if err != nil {
		log.Fatal(err)
	}
	text := "Reply with one short sentence."
	result, err := client.Run(context.Background(), &gearbox.CallRequest{
		Model: gearbox.Alias("chat"),
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
		}},
	})
	if err != nil {
		var problem *gearbox.Error
		if errors.As(err, &problem) {
			fmt.Fprintf(os.Stderr, "%s (%d): %s\n", problem.ProblemType(), problem.Status, problem.Detail)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		if result.Call.Error != nil {
			fmt.Fprintf(os.Stderr, "%s: %s\n", result.Call.Error.Type, result.Call.Error.Title)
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
	fmt.Printf("charge: %d micro-USD\n", result.Call.Charge)
}
```

### Python

```python
import os

import gearbox
from gearbox import CallRequest, ContentBlock, Message

with gearbox.Client(os.environ["GBX_URL"], token=os.environ["GBX_API_KEY"]) as client:
    request = CallRequest(
        model={"alias": "chat"},
        messages=[
            Message(
                role="user",
                content=[ContentBlock(type="text", text="Reply with one short sentence.")],
            )
        ],
    )
    try:
        result = client.run(request)
    except gearbox.GearboxError as error:
        print(f"{error.problem_type} ({error.status}): {error.detail}")
        raise SystemExit(1) from error
    if result.call.state != "succeeded":
        print(f"call ended {result.call.state}: {result.call.error}")
        raise SystemExit(1)
    for block in result.call.content or []:
        if block.type == "text" and block.text is not None:
            print(block.text)
    print(f"charge: {result.call.charge} micro-USD")
```

In-cluster, use the token file and trust the CA bundle:
https://steadfast-ly.github.io/gearbox-sdk/guides/kubernetes/

## Rules that prevent expensive mistakes

- **One idempotency key per new Call.** When resending after a transient error
  (network failure, retryable `5xx` or `429`), send the **same** key and body;
  a new key can start a second charged Call. The clients generate and reuse a
  key across transport retries; persist your own key before sending when the
  work must survive a restart.
- **Never resend a failed sync wait's `503`.** A `503 unavailable` from a sync
  wait carries `call_id` (and `Location`): poll or cancel that Call instead.
- **A `failed` Call is terminal.** It answers `200` with `error`; read its
  `charge` first. Replaying its key returns the same failure, never a rerun;
  run new work only with a new key.
- **`429 budget_exceeded` waits for the cap.** Do not retry it like another
  `429`: wait for `Retry-After` (the next UTC midnight) or ask for the cap to
  be raised.

See https://steadfast-ly.github.io/gearbox-sdk/concepts/idempotency/ ,
https://steadfast-ly.github.io/gearbox-sdk/concepts/delivery/ and
https://steadfast-ly.github.io/gearbox-sdk/concepts/costs/ .

## Problem types

HTTP errors are `application/problem+json`; a `failed` Call carries the same
problem in `error`. `type` is a stable URI such as
`https://steadfast-ly.github.io/gearbox-sdk/problems/<code>`. Read the page at
that URI for what to do; do not branch on `title`, `detail` or the whole URI.
Start from the index: https://steadfast-ly.github.io/gearbox-sdk/problems/ .

- On `401 unauthenticated` or `403 forbidden`, ask the human to check the
  credential, admission and scopes.
- Do not repeat a `4xx` other than `429` unchanged; the clients already retry
  `429` (except `budget_exceeded`) and `5xx`.
