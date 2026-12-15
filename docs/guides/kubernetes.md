# Kubernetes

Call Gearbox from a pod on the in-cluster listener. The pod authenticates with
a projected Kubernetes ServiceAccount token and trusts the Instance's private CA.

## What your platform team gives you

Ask for these through [Getting admitted](getting-admitted.md):

- the **in-cluster base URL**, `https://<gearbox-service>:<port>` — the Service
  name and port of your environment's Instance on its in-cluster listener;
- the **token audience**, `gearbox.<instance>` — the projected ServiceAccount
  token must be minted for this audience;
- the **CA bundle** — the in-cluster listener serves TLS signed by a private
  CA. How the bundle reaches your namespace is your platform team's choice: a
  Secret or ConfigMap that you mount into the pod;
- the **alias names** your Caller may call. Use the same names in every
  environment so the code does not change.

## Projected ServiceAccount token

Project a short-lived ServiceAccount token with the Instance's audience and
mount it read-only:

```yaml title="projected-token"
- name: gearbox-token
  projected:
    sources:
      - serviceAccountToken:
          audience: "gearbox.<instance>"
          expirationSeconds: 3600
          path: token
```

Point `GBX_TOKEN_FILE` at the mounted file (`<mountPath>/<path>`). The kubelet
rotates the file before it expires. The SDK calls the token source for every
attempt — `gearbox.TokenFile` in Go and `gearbox.token_file` in Python — and
reads the file again each time, so a rotated token is used without rebuilding
the client.

## Trust the Instance CA {: #trust-the-instance-ca }

The in-cluster listener presents a certificate signed by the Instance's private
CA, which no public root signs. Add the mounted bundle to a cloned default
transport and pass it to the client.

### Go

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

client, err = gearbox.New(
	os.Getenv("GBX_URL"),
	gearbox.TokenFile(os.Getenv("GBX_TOKEN_FILE")),
	gearbox.WithTransport(transport),
)
if err != nil {
	log.Fatal(err)
}
```

Clone `http.DefaultTransport` rather than constructing a bare
`&http.Transport{}`: the clone keeps the default proxy settings, dialer,
timeouts, HTTP/2 support and connection pool, and replaces only the TLS root
pool. A bare transport starts from zero values and silently drops all of them.

### Python

```python
import os
import ssl

import httpx

import gearbox

verify = ssl.create_default_context(cafile=os.environ["GBX_CA_FILE"])
client = gearbox.Client(
    os.environ["GBX_URL"],
    token=gearbox.token_file(os.environ["GBX_TOKEN_FILE"]),
    transport=httpx.HTTPTransport(verify=verify),
)
```

Pass the transport as `transport=`. On the ingress listener, replace the token
file with a static key; see [Static keys](static-keys.md).

## Egress NetworkPolicy

If your namespace is default-deny, allow egress to the Gearbox namespace on the
in-cluster port. A policy miss is a connect timeout, not an HTTP error. The
Instance side must also admit your namespace or its labels; that is the
NetworkPolicy half of [Getting admitted](getting-admitted.md).

```yaml title="networkpolicy-egress.yaml"
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: allow-gearbox-egress
  namespace: <your-namespace>
spec:
  podSelector: {}
  policyTypes:
    - Egress
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kube-system
      ports:
        - protocol: UDP
          port: 53
        - protocol: TCP
          port: 53
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: <gearbox-namespace>
      ports:
        - protocol: TCP
          port: <port>
```

## Full example

The complete example lives in
[`docs/examples/kubernetes/`](https://github.com/steadfast-ly/gearbox-sdk/tree/main/docs/examples/kubernetes):
[`serviceaccount.yaml`](https://github.com/steadfast-ly/gearbox-sdk/blob/main/docs/examples/kubernetes/serviceaccount.yaml),
[`deployment.yaml`](https://github.com/steadfast-ly/gearbox-sdk/blob/main/docs/examples/kubernetes/deployment.yaml),
[`networkpolicy-egress.yaml`](https://github.com/steadfast-ly/gearbox-sdk/blob/main/docs/examples/kubernetes/networkpolicy-egress.yaml),
the Go program [`main.go`](https://github.com/steadfast-ly/gearbox-sdk/blob/main/docs/examples/kubernetes/main.go)
and the Python script [`client.py`](https://github.com/steadfast-ly/gearbox-sdk/blob/main/docs/examples/kubernetes/client.py).
Each program reads `GBX_URL`, `GBX_TOKEN_FILE` and `GBX_CA_FILE` and makes one
Call against the alias `chat`.

### serviceaccount.yaml

```yaml title="serviceaccount.yaml"
apiVersion: v1
kind: ServiceAccount
metadata:
  name: <your-service-account>
  namespace: <your-namespace>
```

### deployment.yaml

```yaml title="deployment.yaml"
apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: <your-namespace>
spec:
  replicas: 1
  selector:
    matchLabels:
      app: app
  template:
    metadata:
      labels:
        app: app
    spec:
      serviceAccountName: <your-service-account>
      containers:
        - name: app
          image: "<your-image>"
          env:
            - name: GBX_URL
              value: "https://<gearbox-service>:<port>"
            - name: GBX_TOKEN_FILE
              value: /var/run/secrets/gearbox/token/token
            - name: GBX_CA_FILE
              value: /etc/gearbox/ca/ca.crt
          volumeMounts:
            - name: gearbox-token
              mountPath: /var/run/secrets/gearbox/token
              readOnly: true
            - name: gearbox-ca
              mountPath: /etc/gearbox/ca
              readOnly: true
      volumes:
        - name: gearbox-token
          projected:
            sources:
              - serviceAccountToken:
                  audience: "gearbox.<instance>"
                  expirationSeconds: 3600
                  path: token
        - name: gearbox-ca
          secret:
            secretName: <ca-secret>
            defaultMode: 0444
            items:
              - key: ca.crt
                path: ca.crt
```
