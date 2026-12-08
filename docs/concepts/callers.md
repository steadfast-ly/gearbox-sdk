# Callers and authentication

A **Caller** is the identity whose credential authenticated the request. It owns
the Calls, Sessions, usage, day caps and credentials the API exposes. One
workload is one Caller: a service whose workloads differ in priority or spend
uses one Caller each.

## Two listeners, one credential kind each

| Listener | Base URL | Credential |
| --- | --- | --- |
| In-cluster | `https://gearbox` | A projected Kubernetes ServiceAccount token. |
| Ingress | `https://gearbox.example.com` | A static API key. |

Each listener accepts one kind and refuses the other. Every request carries the
credential as a bearer token:

```
Authorization: Bearer <token>
```

The token is read per request, so a projected token file that the kubelet
rotates is picked up without rebuilding the client. Clients never follow a
redirect, so a token cannot travel to another URL.

## What the answers mean

| Answer | Meaning |
| --- | --- |
| `401 unauthenticated` | The credential itself was rejected. |
| `403 forbidden` | The credential is valid, but the identity has no scope for the route. An identity with no configured access is refused before any route. |
| `503 unavailable` | Gearbox could not decide — for a ServiceAccount token, a review timed out or its budget is full. Retry after `Retry-After`; the answer is not cached. |

## Caller and operator

The endpoints documented here are the **Caller** surface: what an application
uses to submit and follow its own work. Gearbox's console uses a separate
`/v1/operator/*` surface, which the [API reference](../reference/api/index.md)
does not document.

`principal` and `tags` on a Call are recorded, never used for authorization.
Reading another Caller's metadata needs a grant in the Instance's
configuration; a grant read returns the other Caller's `principal` and personal
tag values as Instance-keyed pseudonyms.

## Where to go next

- [Calls and their states](calls.md) — what a Call is and how it moves.
- [Supplied credentials and identity](credentials.md) — provider credentials
  and the identity checks around them.
- [The API contract](contract.md) — the document both clients are built from.
