# Trusting a private CA

The in-cluster listener always presents a certificate signed by the Instance's
private CA. The ingress listener normally presents a public certificate; you
need the CA bundle for it only when your platform fronts the ingress with a
private certificate. Your platform team gives you the bundle path, and the
examples read it from `GBX_CA_FILE`.

Load the bundle once at startup: a CA rotation needs a bundle that trusts both
the old and new CA during the switch, and a process restart to pick up the new
bundle.

## Go

```go
transport := http.DefaultTransport.(*http.Transport).Clone()
caPEM, err := os.ReadFile(os.Getenv("GBX_CA_FILE"))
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

client, err := gearbox.New(
	os.Getenv("GBX_URL"),
	gearbox.StaticToken(os.Getenv("GBX_API_KEY")),
	gearbox.WithTransport(transport),
)
if err != nil {
	log.Fatal(err)
}
fmt.Println(client)
```

`WithTransport` takes a `http.RoundTripper`; clone `http.DefaultTransport` so
the proxy settings, dialer, timeouts, HTTP/2 support and connection pool
survive, and replace only the TLS root pool. The pool adds the mounted private
CA to the system roots. This is also the static-key plus private-CA
combination: present `GBX_API_KEY` as the bearer credential on a privately
fronted ingress while trusting the bundle.

## Python

```python
import os
import ssl

import httpx

import gearbox

verify = ssl.create_default_context(cafile=os.environ["GBX_CA_FILE"])
client = gearbox.Client(
    os.environ["GBX_URL"],
    token=gearbox.static_token(os.environ["GBX_API_KEY"]),
    transport=httpx.HTTPTransport(verify=verify),
)
view = client.aliases()
print(view.revision)
```

Pass the transport as `transport=`. The static-key plus private-CA combination
uses `gearbox.static_token` and the same transport.

## Node and TypeScript

Point Node's trust store at the bundle for the process:

```sh
export NODE_EXTRA_CA_CERTS="$GBX_CA_FILE"
node call.mts
```

`NODE_EXTRA_CA_CERTS` adds the private CA for every `fetch` in the process, so
the program in [Other languages (HTTP)](http.md) verifies the Instance
certificate without a code change. The static-key plus private-CA combination
is the same process setting with `GBX_API_KEY` in the `Authorization` header.

## curl

```bash
curl -sS --cacert "$GBX_CA_FILE" \
  -H "Authorization: Bearer $GBX_API_KEY" \
  "$GBX_URL/v1/aliases"
```

Add `--cacert "$GBX_CA_FILE"` when the endpoint presents a private certificate
(the in-cluster listener, or a privately fronted ingress); omit it for the
public ingress certificate. With a static key, `GBX_API_KEY` is the bearer
credential.
