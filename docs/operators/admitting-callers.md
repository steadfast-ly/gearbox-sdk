# Admitting callers

For platform teams running a Gearbox Instance. Admission has three layers that
must agree: the Instance config (`callers`, `caller_rules`, `day_caps`), the
Instance's NetworkPolicy, and — for static-key Callers — the Instance's
static-key map.

## `callers` — explicit identities

A `callers` entry names one identity and its fixed policy:

- **Kubernetes identity**: `namespace` (the whole namespace) or `namespace` +
  `service_account` (one ServiceAccount, identity `namespace/service_account`).
- **Static key**: `name`, a literal dotted name such as `reporting.ext` that is
  not a valid DNS-1123 label, so the two key spaces stay disjoint.

`name` and `namespace` are mutually exclusive. The policy fields are shared
with `caller_rules`:

| Field | Meaning |
| --- | --- |
| `scopes` | `calls:write`, `calls:read`, or `operator`. `operator` must be the only scope, on a two-part ServiceAccount Caller; at most one Caller may hold it. |
| `aliases`, `allow`, `explicit_targets` | The Aliases, model families/versions and Deployments the Caller may call. |
| `priority` | Required: `interactive` or `bulk`. `queue_depth` is required (positive) on `bulk` and refused on `interactive`; `weight` (default 1, non-negative) applies to `bulk` only. |
| `credential_providers` | Providers the Caller supplies per Call. Supplied credentials win at dispatch. |
| `instance_credentials` | Providers the Instance supplies: Bedrock `role_arn`, API-key providers `secret_file` (absolute path of a Secret file mounted by the chart's `callerCredentials.secrets`). Explicit Callers only. |
| `audit`, `audit_retention` | `audit: none` (default) keeps metadata and digests; `audit: store` stores bodies for `audit_retention`. |
| `organisation_identities` | Provider-side identity checks for supplied credentials. |
| `reader`, `content_read`, `content_read_rate`, `grants` | Content-read policy; a Reader is a separate ServiceAccount. |

A Caller with any `allow`, `aliases` or `explicit_targets` grant must declare
either `credential_providers` or `instance_credentials`. `instance_credentials`
is refused on a `caller_rules` entry: a rule covers namespaces created on
demand, which have no per-Caller role or Secret.

## `caller_rules` — namespaces created on demand

A `caller_rules` entry grants ONE fixed policy to every namespace it matches.
It matches either `namespace` (an exact name, or a literal prefix ending in `*`
such as `pr-*`) or `label` (`{key, value}`, with the value exact or a trailing
`*`) — never both. A rule cannot set `operator` scope, `instance_credentials` or
`reader`.

- **Namespace rules** need no apiserver access.
- **Label rules** read the namespace from the apiserver, so the api
  ServiceAccount needs `get` on `namespaces`: the chart's ClusterRole grants it
  when `rbac.namespaceRead` is `auto` (inline `instance.config`) or `true`; with
  `instance.existingConfigMap` set it explicitly. The label key must carry a DNS
  prefix the platform owns — not `kubernetes.io`, `k8s.io`, or a subdomain of
  either — and all of an Instance's label rules use one key. Rules may not
  overlap. A label rule trusts whoever can write that label, so use a key only
  the platform controller writes.
- A failed namespace read matches no label rule (fail closed) and is counted in
  the namespace-read-failure metric.

Resolution order is deterministic: explicit `namespace/service_account`, then
explicit `namespace`, then a namespace-pattern rule, then a label rule. The
Caller identity recorded for a rule-admitted namespace is the **namespace**,
not the rule name; the rule name is recorded on the access line.

## `day_caps`

Each `day_caps` entry matches one exact Caller identity in `caller`: a static
key name, a namespace, or `namespace/service_account`. There is no prefix
matching, so there is no shared cap across rule-admitted namespaces: give each
namespace its own cap entry. `scope` is `caller` (default), `alias` (with
`alias`) or `selector` (with `family`, optional `version`/`provider`); `usd` is
a decimal USD amount. A cap bounds the worst-case reservation of a Call, not
only settled spend.

## Network admission must match

The chart's NetworkPolicy admits caller namespaces to the in-cluster port
(`api.inClusterPort`) through `networkPolicy.ingressNamespaces` (exact names) or
`networkPolicy.ingressNamespaceSelectors` (`namespaceSelector` entries with
`matchLabels`/`matchExpressions`). Add every admitted namespace, or the label
rule's selector, there as well. An in-cluster Caller (namespace or
ServiceAccount) configured in `callers` or `caller_rules` but not admitted by
the NetworkPolicy times out; network admission without a config grant
authenticates but has no scopes and answers `403 forbidden`. Static-key Callers
arrive through the ingress listener, admitted by
`networkPolicy.ingressController.*`. Callers in default-deny namespaces also
need egress to the Instance; see the [Kubernetes guide](../guides/kubernetes.md).
Kubernetes label selectors cannot express prefix matches: a prefix (`*`) label
rule needs a separate exact platform-controlled admission label on those
namespaces, or a controller-maintained explicit namespace list in the
NetworkPolicy.

## Static keys

Static keys are configured in the Instance's key map (`key material → Caller
name`), held in the chart's external Secret; key material must be at least 32
bytes and the Caller name must exist in `callers`. Static keys authenticate only
on the ingress listener (`api.ingressPort`): the in-cluster listener refuses
them, and the ingress listener refuses ServiceAccount tokens.

## Media sources

Image and document blocks are off until the Instance's media switch and media
Instance keys are turned on. S3 sources need a per-Caller `s3_sources`
allowlist and the API workload identity's S3 and KMS permissions. See
[S3 media sources](media-sources.md).

## Configuration contract

The full configuration contract, including every field and its validation, is
the chart README:

```sh
helm show readme oci://ghcr.io/steadfast-ly/charts/gearbox --version <version>
```
