# Environments

A Gearbox Instance belongs to one environment. An environment is a set of
services that share data and a release stage — not a cluster. One cluster can
host several environments and therefore several Instances.

Production, staging (or uat), and rc each call the Instance for their own
environment. On-demand preview environments call the Instance of the
environment they run beside, normally staging, and are never given an Instance
of their own.

## What changes per environment

| Setting | Per-environment value |
| --- | --- |
| Base URL | `https://gearbox.example.com` on the ingress listener, or `https://<gearbox-service>:<port>` in-cluster; [your platform team](getting-admitted.md) gives you the in-cluster host and port. |
| Token audience | `gearbox.<instance>` — a projected ServiceAccount token must be minted for the environment's Instance audience. |
| CA bundle | In-cluster Instances use a private CA; mount the Instance's CA bundle and trust it in your HTTP transport ([Kubernetes](kubernetes.md), [Trusting a private CA](private-ca.md)). The ingress listener normally presents a public certificate, so no CA bundle is needed. |
| Alias names | The Instance configures which Aliases each Caller may use. Keep the same alias names in every environment so code does not change; the examples read the alias from `GBX_ALIAS`. |
| Day caps | Each environment sets its own caps per Caller, optionally per Alias or Selector. A rule-admitted preview has no day cap unless the platform adds one for that exact namespace name. |
| Credentials | Each environment supplies or holds its own provider credentials; `credential_providers` and `instance_credentials` are per Instance. |

Keep the application environment-agnostic: read the base URL, token source or
file path, and CA bundle path from configuration, and use the same alias names
in every environment. Only the configuration changes between production,
staging, rc and preview; the Call code stays the same.

## Constructing a client per environment

### Go

```go
url := os.Getenv("GBX_URL")
tokenFile := os.Getenv("GBX_TOKEN_FILE")
caFile := os.Getenv("GBX_CA_FILE")

transport := http.DefaultTransport.(*http.Transport).Clone()
if caFile != "" {
    pem, err := os.ReadFile(caFile)
    if err != nil {
        log.Fatal(err)
    }
    roots := x509.NewCertPool()
    if !roots.AppendCertsFromPEM(pem) {
        log.Fatal("GBX_CA_FILE contains no certificate")
    }
    transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}
client, err := gearbox.New(url, gearbox.TokenFile(tokenFile), gearbox.WithTransport(transport))
if err != nil {
    log.Fatal(err)
}
fmt.Println(client)
```

### Python

```python
import os
import ssl

import httpx

import gearbox

verify: ssl.SSLContext | bool = True
ca_file = os.environ.get("GBX_CA_FILE")
if ca_file:
    verify = ssl.create_default_context(cafile=ca_file)

client = gearbox.Client(
    os.environ["GBX_URL"],
    token=gearbox.token_file(os.environ["GBX_TOKEN_FILE"]),
    transport=httpx.HTTPTransport(verify=verify),
)
view = client.aliases()
print(view.revision)
```

On the ingress listener, replace the token file with a static key from your
secret store; see [Static keys](static-keys.md). The token source is read for
every request, so a rotated ServiceAccount token is picked up without
rebuilding the client.

## Preview environments {: #preview-environments }

Preview environments are created on demand and call the Instance of the
environment they run beside, normally staging. They never get an Instance of
their own. How a preview is admitted to that Instance depends on the path:

| Preview path | Identity admission | Network admission | CA | Credentials | Cap |
| --- | --- | --- | --- | --- | --- |
| Label rule (`caller_rules` on a platform-owned namespace label) | the label | NetworkPolicy on that label | delivered into each preview namespace | each preview supplies its own provider credential | none shared: a cap names one exact identity |
| Namespace-name rule (`pr-*` style prefix) | the name prefix | not by prefix: NetworkPolicy selects labels, so the label is needed anyway | delivered into each preview namespace | each preview supplies its own provider credential | none shared: a cap names one exact identity |
| Explicit Caller per preview | added and removed with each environment | that namespace | delivered into each preview namespace | supplied or Instance-held | per preview |
| Shared static key over the ingress | one Caller for all previews | the ingress; no namespace admission | public certificate | Instance-held | one shared cap; every preview shares read/cancel authority and idempotency space |

### Which path to choose

A shared static key over the ingress is the least platform work and suits
short-lived previews whose Calls are low-value. Every preview then shares one
Caller, so one preview can read or cancel another preview's Calls and all
previews share one idempotency key space.

Choose a per-identity path — a label rule, a namespace-name rule, or an
explicit Caller per preview — when previews must not see each other's Calls.
A label rule suits previews created by a platform controller that sets a
namespace label it owns; a namespace-name rule needs no apiserver label read
but still needs the matching NetworkPolicy label; an explicit Caller per
preview gives each preview its own policy, credentials and cap, at the cost of
adding and removing it with each environment.

Rule-admitted previews have no day cap unless the platform adds one per exact
namespace name. Choose an explicit Caller per preview or the shared static key
when previews need a cap.
