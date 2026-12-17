# The API contract

Gearbox accepts a **Call** -- one model request -- and runs it as a durable job,
so the work continues without the client attached and the result can be fetched
later or replayed.

One OpenAPI 3.1 document describes the whole API: [`api/openapi.yaml`][spec].
It is the contract the server validates its own responses against, and the file
both clients are built from.

## One versioned surface

Every endpoint lives under `/v1`. Within `/v1` the contract only grows: new
endpoints, new optional fields and new enum values are additive, and an existing
field or endpoint is never repurposed. A change that cannot be expressed
additively ships as `/v2`; `/v1` stays served for at least six months after
`/v2` is released, answering with `Deprecation` and `Sunset` headers.

## Open enums

Response enums -- a Call's state, the flags on it, a problem's `type` -- are
**open**: a value the client does not know is passed through unchanged. The
document marks them with `x-open-enum` rather than a JSON Schema `enum`
constraint, so generated code types them as strings and a new server value never
breaks a client that was built before it existed.

Request enums are closed by default — an unknown value is refused at accept —
except where the document marks one `x-open-enum`. Today that is
`MediaSource.type` (`base64`, `s3`), so a later source kind is additive for
clients. See [Open enums and forward compatibility](open-enums.md).

## Errors

Every error is an [RFC 9457][rfc9457] problem document
(`application/problem+json`) with a stable `type` URI. Each response lists the
types that version can emit under `x-problem-types`. Branch on `type`; `title`
and `detail` are for humans.

## Authentication

`bearerAuth` covers both listeners:

| Listener | Credential |
| --- | --- |
| In-cluster (`https://gearbox`) | A projected ServiceAccount token. |
| Ingress (`https://gearbox.example.com`) | A static API key. |

One credential kind per listener: the other kind is refused. A client is given
one base URL and attaches the bearer token to every request.

## Caller and operator surfaces

`/v1/calls`, `/v1/sessions`, `/v1/usage`, `/v1/aliases` and the credential
endpoints are the Caller surface: what an application uses to submit and follow
its own work. `/v1/operator/` is the console surface, and every request there
carries the acting operator's `Operator-Subject` and `Operator-Role` headers.
The clients in this repository target the Caller surface.

[spec]: https://github.com/steadfast-ly/gearbox-sdk/blob/main/api/openapi.yaml
[rfc9457]: https://www.rfc-editor.org/rfc/rfc9457
