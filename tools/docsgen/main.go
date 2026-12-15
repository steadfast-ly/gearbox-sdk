// Command docsgen renders the vendored OpenAPI document into the API reference
// pages of the documentation site and the problem-type registry into one page
// per problem type.
//
// The pages are generated at docs-build time and are not committed: the spec
// and registry are the sources, so a reference page cannot disagree with them.
// `just docsgen` writes them into the site source; `just docsgen-check` proves
// that the output covers every operation, schema and problem type the contract
// declares.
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
	problems := flag.String("problems", "tools/docsgen/problems.yaml", "problem-type registry to render")
	problemsOut := flag.String("problems-out", "docs/problems", "directory for the generated problem pages")
	flag.Parse()

	doc, err := load(*spec)
	if err != nil {
		log.Fatalf("docsgen: %v", err)
	}
	if err := generate(doc, *out); err != nil {
		log.Fatalf("docsgen: %v", err)
	}
	entries, err := loadProblems(*problems)
	if err != nil {
		log.Fatalf("docsgen: %v", err)
	}
	if err := generateProblems(entries, *problemsOut); err != nil {
		log.Fatalf("docsgen: %v", err)
	}
	fmt.Fprintf(os.Stderr, "docsgen: wrote the API reference to %s and the problem types to %s\n", *out, *problemsOut)
}
