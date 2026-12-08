// Command docsgen renders the vendored OpenAPI document into the API reference
// pages of the documentation site.
//
// The pages are generated at docs-build time and are not committed: the spec is
// the source, so a reference page cannot disagree with it. `just docsgen`
// writes them into the site source; `just docsgen-check` proves that the output
// covers every operation, schema and problem type the contract declares.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
)

func main() {
	spec := flag.String("spec", "api/openapi.yaml", "OpenAPI document to render")
	out := flag.String("out", "docs/reference/api", "directory for the generated pages")
	flag.Parse()

	doc, err := load(*spec)
	if err != nil {
		log.Fatalf("docsgen: %v", err)
	}
	if err := generate(doc, *out); err != nil {
		log.Fatalf("docsgen: %v", err)
	}
	fmt.Fprintf(os.Stderr, "docsgen: wrote the API reference to %s\n", *out)
}
