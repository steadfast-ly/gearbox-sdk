# Supplied credentials and identity

By default the application supplies the provider credentials a Call may use.
The `Gearbox-Credentials` header is an RFC 9651 structured-field dictionary:
keys are provider names, and values are strings with a required `type`
parameter.

| `type` | Credential |
| --- | --- |
| `api-key` | A provider API key. |
| `bedrock-short-term` | A Bedrock short-term API key. |
| `federated` | A token the application minted from its own identity. |

The `Gearbox-Credentials` header on a Call must carry one credential for every
provider in the Call's chain, fallbacks included, except a provider the Caller
holds an instance credential for. Accept refuses otherwise with `422
credential_missing`, naming the Rungs; a credential whose expiry falls before
the expected queue wait is `422 credential_expired`. A Caller-scoped credential
stored with `PUT /v1/credentials/{provider}` does not satisfy this check: the
Call's own header must cover the chain. The header is capped by the Instance's
credential-header limit, 16 KiB by default, and is never logged, echoed or
stored in the clear.

## Per-Call and Caller-scoped

The header on a Call seals that credential for that Call. Two endpoints refresh
credentials for work that is already queued:

| Endpoint | Effect |
| --- | --- |
| `PUT /v1/credentials/{provider}` | Stores a Caller-scoped credential used by every queued and waiting Call of the Caller that has no valid credential of its own for that provider. Its TTL is its own expiry, so an API key — which carries none — is refused there; send it on each Call. |
| `PUT /v1/calls/{id}/credentials` | Replaces one Call's credential. A terminal Call is answered unchanged. |

At dispatch: the Call's own credential, if it exists and has not expired; else
the Caller-scoped credential, if it exists and has not expired; else an
Instance credential, if the Caller opted into one; else the Call ends
`credential_expired`. A credential the provider rejects is not replaced by a
Caller-scoped one: the Call falls over to the next Rung, with that Rung's
credential.

A Caller-scoped credential is one per provider per Caller, shared by every
queued and waiting Call of that Caller that has no valid credential of its own
for that provider. A multi-tenant Caller must not use it for tenant keys: send
each tenant's credential on every Call, or give each tenant its own Caller. A
Caller that sends per-tenant credentials for a provider must not store a
Caller-scoped credential for that provider and must not opt into an Instance
credential for it; otherwise a tenant's missing or expired credential falls
back to it at dispatch. Expiring tenant tokens are refreshed per Call with
`PUT /v1/calls/{id}/credentials`.

## Identity

On first sight of a credential, Gearbox resolves the organisation, workspace,
project or account it belongs to, where the provider exposes one, and compares
it with the identities the Caller declared. A verified identity outside them
ends the Call `failed` with `identity_mismatch`; the error names the credential
fingerprint, never the foreign identity.

A credential whose identity cannot be established proceeds with the
`identity_unverified` flag. A Caller that declares no identities has nothing to
check against, so a verified identity there is unchecked — and the Call still
carries `identity_unverified`.

A supplied credential is used only for its provider's Deployments and their
retries. Its rejection never disables a Rung for other Callers.

## Where to go next

- [Callers and authentication](callers.md) — the Caller's own bearer token.
- [Costs, usage and caps](costs.md) — every supplied credential is the
  Caller's organisation spend.
- [Adopting Gearbox](../guides/adopting.md) — per-tenant credentials.
