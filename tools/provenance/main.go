// Command provenance rewrites api/README.md's provenance table for the vendored
// contract. `spec-sync` calls it through `just provenance` in the same commit
// as the spec, so the record always describes the file it sits beside.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/steadfast-ly/gearbox-sdk/api"
)

// Gearbox's release trigger is vX.Y.Z only, so a prerelease tag is refused
// rather than guessed at. The initial vendor is recorded by its commit.
var revisionPattern = regexp.MustCompile(`^(v[0-9]+\.[0-9]+\.[0-9]+|[0-9a-f]{40})$`)

// A backtick cannot appear inside a raw string, so inline code spans use ~ as a
// stand-in and are substituted below.
const document = `# api/

~openapi.yaml~ is the Gearbox API contract, vendored verbatim from the Gearbox
repository and licensed under this repository's Apache-2.0 licence. Hand edits
are overwritten by the next sync; the file changes only through a Gearbox
release (see [Versioning](../docs/concepts/versioning.md)).

~spec.go~ embeds the document so a client can report the contract it was
generated from, and ~spec_test.go~ fails the build when the vendored file is
missing, is not OpenAPI 3.1, drops an operation the clients use, or disagrees
with the provenance table below.

## Provenance

Written by ~just provenance <revision> <date>~, which ~spec-sync~ runs in the
same commit as the file. For a release the revision is Gearbox's tag; the
initial vendor records the commit because no tag carried it yet. The date is
the source commit's, never the wall clock, so re-running a sync renders the same
document. ~just check~ fails if the SHA-256 or contract version here disagrees
with ~openapi.yaml~.

| Field | Value |
| --- | --- |
| Source repository | ~steadfast-ly/gearbox~ |
| Source revision | ~%s~ |
| Source path | ~api/openapi.yaml~ |
| SHA-256 | ~%s~ |
| Contract version | ~%s~ |
| Vendored on | %s |
`

func main() {
	revision := flag.String("revision", "", "gearbox release tag, or the commit of an untagged vendor")
	date := flag.String("date", "", "date of the source commit (YYYY-MM-DD)")
	flag.Parse()

	if err := validate(*revision, *date); err != nil {
		fmt.Fprintln(os.Stderr, err)
		flag.Usage()
		os.Exit(2)
	}

	if err := os.WriteFile("api/README.md", []byte(render(*revision, *date)), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("api/README.md: revision %s, contract %s\n", *revision, api.APIVersion())
}

func validate(revision, date string) error {
	if !revisionPattern.MatchString(revision) {
		return fmt.Errorf("revision %q is not a vX.Y.Z tag or a 40-character commit", revision)
	}
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return fmt.Errorf("date %q is not YYYY-MM-DD", date)
	}
	return nil
}

func render(revision, date string) string {
	sum := sha256.Sum256(api.OpenAPI)
	return strings.ReplaceAll(fmt.Sprintf(document,
		revision, hex.EncodeToString(sum[:]), api.APIVersion(), date,
	), "~", "`")
}
