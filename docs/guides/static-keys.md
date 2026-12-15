# Static keys

Use a static API key when the caller runs outside the cluster or in a workload
that has no Kubernetes ServiceAccount. A workload in the cluster with a
projected ServiceAccount token should use the in-cluster listener instead; see
[Callers and authentication](../concepts/callers.md) and
[Environments](environments.md).

## The ingress listener

Static keys are accepted only on the ingress listener, at
`https://gearbox.example.com`. Every request presents the key as a bearer
credential:

```
Authorization: Bearer <key>
```

The ingress listener refuses a ServiceAccount token, and the in-cluster
listener refuses a static key. Each listener serves TLS; the ingress normally
presents a public certificate, so clients trust it with normal system roots
and need no CA bundle. If your platform fronts the ingress with a private
certificate, combine the static key with the CA bundle in
[Trusting a private CA](private-ca.md). Your platform team issues a key of at
least 32 bytes for a static-key Caller.

## Where the key lives

Keep the key in a secret store or inject it into the process environment at
runtime. Never put it in an image, a repository, or a log. Use a separate key
per environment and per Caller, and give it to the application as a secret
rather than baking it into configuration committed to source control.

## Rotate a key

Ask your platform team to add the new key for the same Caller while the old
key remains configured. An Instance accepts multiple static keys mapping to
one Caller, so both keys are valid during the switch. Move callers to the new
key, then have the old key removed.

## Construct a client

### Go

```go
client, err := gearbox.New(
	"https://gearbox.example.com",
	gearbox.StaticToken(os.Getenv("GBX_API_KEY")),
)
if err != nil {
	return
}
fmt.Println(client)
```

### Python

```python
import os

import gearbox

client = gearbox.Client(os.environ["GBX_URL"], token=os.environ["GBX_API_KEY"])
```

The client sends the key on every request and never follows a redirect, so the
key cannot travel to another URL. Call examples read the alias name from
`GBX_ALIAS`. See [Installing](installing.md) for the client install, and
[Other languages (HTTP)](http.md) for the raw header.
