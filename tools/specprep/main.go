// Command specprep prepares the vendored contract for oapi-codegen.
//
// `just generate` and `just check-generated` run it; neither edits the
// vendored file.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	in := flag.String("in", "api/openapi.yaml", "the vendored contract")
	out := flag.String("out", "", "where to write the prepared contract (default stdout)")
	flag.Parse()

	data, err := os.ReadFile(*in)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	prepared, err := Transform(data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "specprep: %s: %v\n", *in, err)
		os.Exit(1)
	}
	if *out == "" {
		if _, err := os.Stdout.Write(prepared); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := os.WriteFile(*out, prepared, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
