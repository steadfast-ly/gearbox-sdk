# Getting admitted

Being admitted to a Gearbox Instance is two things:

- an entry in the Instance's configuration that gives your identity scopes and
  policy — a `callers` entry for a known identity, or a `caller_rules` entry for
  namespaces created on demand;
- a network path — the Instance's NetworkPolicy must admit your namespace or
  its labels on the in-cluster port, and your namespace must allow egress to the
  Instance if it is default-deny.

A configuration miss authenticates the identity but grants no scopes, which is
`403 forbidden`. A network miss is a connect timeout or connection refused. The
two are independent: fixing one does not fix the other.

## What to send your platform team

Send one request per Caller, covering every item in the table.

| Item | What to include |
| --- | --- |
| Identity | In-cluster: your namespace and ServiceAccount (`<your-namespace>` and `<your-service-account>`). Out-of-cluster: a static-key Caller name and a request for a key. |
| Environment(s) | Which environment's Instance — production, staging (or uat), rc, or a preview environment. See [Environments](environments.md). |
| Models or aliases | The Alias names (or model families and targets) the workload calls. Keep the same alias names in every environment. |
| Credential mode | Whether the workload supplies its own provider credential per Call or Caller, or uses an Instance-held credential (`instance_credentials`). |
| Expected daily spend | Your expected worst-case spend per UTC day in USD. This becomes the day cap (`day_caps`). |
| Audit and retention | Whether request and response bodies may be stored (`audit: store` versus `none`) and for how long (`audit_retention`). |
| Preview path | For an on-demand preview, which path from the [Environments](environments.md#preview-environments) table applies: a label rule, a namespace-name rule, an explicit Caller per preview, or a shared static key. |

## What comes back

- the **base URL(s)** — `https://<gearbox-service>:<port>` for the in-cluster
  listener, or `https://gearbox.example.com` on the ingress listener for static
  keys;
- the **token audience** `gearbox.<instance>` for a projected ServiceAccount
  token;
- the **CA bundle** for the in-cluster listener (the ingress listener presents
  a public certificate, so it needs no CA bundle);
- the **alias names** your Caller may call;
- your **day cap** — the amount and scope configured for your identity;
- a **static key** for an out-of-cluster Caller, of at least 32 bytes, delivered
  through a secret store.

## Next steps

- From a pod, follow [Kubernetes](kubernetes.md).
- From outside the cluster or without a ServiceAccount, follow
  [Static keys](static-keys.md).
- Platform teams running an Instance: [Admitting callers](../operators/admitting-callers.md).
