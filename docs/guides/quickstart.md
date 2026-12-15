# Quickstart

Make a first Call in about ten minutes. The same flow works in Go and Python;
pick the section for your language.

!!! note "Before you start"

    [Ask your platform team](getting-admitted.md) for two things:

    - the **base URL** of your environment's Instance — `https://gearbox.example.com`
      on the ingress listener, or `https://<gearbox-service>:<port>` in-cluster;
    - a **credential** — a static API key on the ingress listener, or a
      projected ServiceAccount token in-cluster.

    [Static keys](static-keys.md) covers the ingress path,
    [Kubernetes](kubernetes.md) covers calling from a pod, and
    [Callers and authentication](../concepts/callers.md) covers both listeners.
    The examples read the alias from `GBX_ALIAS`; use one your platform team
    configured for your Caller. See [Environments](environments.md).

## 1. Install the client

Install the Gearbox SDK for your language: the Go module
`github.com/steadfast-ly/gearbox-sdk` (package `gearbox`), or the Python package
`steadfast-gearbox` (import `gearbox`). Follow [Installing](installing.md) for
the pinned versions.

## 2. Set the connection settings

The examples read `GBX_URL`, `GBX_API_KEY` and `GBX_ALIAS` from the environment:

```sh
export GBX_URL="https://gearbox.example.com"
export GBX_ALIAS="chat"
export GBX_API_KEY="<your-api-key>"
```

For the in-cluster listener, use `https://<gearbox-service>:<port>` and set
`GBX_CA_FILE` to the CA bundle as described in
[Trusting a private CA](private-ca.md); a privately fronted ingress also needs
that bundle with a static key. Point the client at the projected token file
instead of a static key.

## 3. Go

Write `main.go` with the program below; it imports the SDK and creates a
synchronous Call with `Run`, trusting `GBX_CA_FILE` when it is set, prints the
Call id, the answer text and the Call's charge, and handles a problem error.
Then run the commands below from that directory: start the module in a fresh
directory (skip `go mod init` in an existing module), fetch the pinned module,
tidy, and run.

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
	request := &gearbox.CallRequest{
		Model: gearbox.Alias(os.Getenv("GBX_ALIAS")),
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
		}},
	}

	result, err := client.Run(context.Background(), request)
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
	fmt.Printf("call: %s\n", result.Call.Id.String())
	fmt.Printf("charge: %d micro-USD\n", result.Call.Charge)
}
```

```sh
go mod init <module>   # fresh directory only; skip in an existing module
go get github.com/steadfast-ly/gearbox-sdk@ec0427121e290111c591efa4e16841621798b713
go mod tidy
go run .
```

`go mod tidy` must run after the code imports the SDK: with no such import it
removes the requirement, and a later tidy resolves the import to the branch tip
instead of the pin.

## 4. Python

Install the package first (the pin is on [Installing](installing.md)):

```sh
pip install "steadfast-gearbox @ git+https://github.com/steadfast-ly/gearbox-sdk@ec0427121e290111c591efa4e16841621798b713#subdirectory=python"
```

The Python client has the same flow. `run` accepts the Call and waits for a
terminal state.

```python
import os
import ssl

import httpx

import gearbox
from gearbox import CallRequest, ContentBlock, Message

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
        model={"alias": os.environ["GBX_ALIAS"]},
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
    print(f"call: {result.call.id}")
    print(f"charge: {result.call.charge} micro-USD")
```

A `failed` Call is returned, not raised: check `result.call.state` and
`result.call.error`. An HTTP problem such as `401 unauthenticated` or
`429 budget_exceeded` is raised as an error carrying `problem_type` (Python)
or matched with `errors.As` (Go).

## Next steps

- [Environments](environments.md) — one Instance per environment and how
  previews are admitted.
- [Static keys](static-keys.md) — authenticate from outside the cluster.
- [Go client](go.md) and [Python client](python.md) — the full client surface.
- [Other languages (HTTP)](http.md) — the raw flow in curl and TypeScript.
- [Troubleshooting](troubleshooting.md) — diagnose connection, auth and Call
  failures.
- [Sync and async](../concepts/delivery.md) and
  [idempotency](../concepts/idempotency.md) — choose how you wait and retry.
- [Costs, usage and caps](../concepts/costs.md) — read charges and usage.
- [Errors and problem types](../concepts/errors.md) — branch on problem types.
