# The OpenAPI document

`api/openapi.yaml` is the Gearbox API contract, vendored verbatim from the
Gearbox repository. It is OpenAPI 3.1, in YAML, and it is the single source for
the clients in this repository.

`api/README.md` records the revision the current copy came from -- Gearbox's
release tag, or the commit of the initial vendor -- and the file's SHA-256. Hand
edits are overwritten by the next sync; the file changes only through a Gearbox
release (see [versioning](../concepts/versioning.md)).

## Reading it from Go

The `api` package embeds the document, so a program can report the contract it
was built against:

| Symbol | Value |
| --- | --- |
| `api.OpenAPI` | The document's bytes. |
| `api.Title()` | `info.title`. |
| `api.APIVersion()` | `info.version`, the contract version. |
| `api.OpenAPIVersion()` | The declared OpenAPI dialect. |

```go
import "github.com/steadfast-ly/gearbox-sdk/api"

fmt.Println(api.Title(), api.APIVersion())
```

## The generated API reference

The site's [API reference](api/index.md) is rendered from this document by
`tools/docsgen` when the site is built. The pages are not committed: the
contract is the source, and `just docsgen-check` fails if any Caller
operation, schema or problem type is missing from the generated output.

## The document itself

| Property | Value |
| --- | --- |
| Dialect | OpenAPI 3.1 |
| Base paths | `/v1` |
| Security | `bearerAuth` (HTTP bearer) |
| Error format | RFC 9457 problem documents |

The contract test in `api/spec_test.go` fails the build when the file is
missing, is not OpenAPI 3.1, or drops an operation the clients use.
