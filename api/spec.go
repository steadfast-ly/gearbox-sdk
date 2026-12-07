// Package api vendors the Gearbox OpenAPI document and exposes the facts a
// client reports about the contract it was generated from.
//
// The document is the SOURCE for the generated clients, which are never
// hand-edited. Embedding the same bytes the generator consumed means a client
// reports the contract it was actually built against, not a constant somebody
// has to remember to bump.
package api

import (
	_ "embed"
	"sync"

	"gopkg.in/yaml.v3"
)

// OpenAPI is the vendored document, byte-identical to the file Gearbox's
// release publishes to api/openapi.yaml. The generated clients are produced
// from these bytes.
//
//go:embed openapi.yaml
var OpenAPI []byte

type document struct {
	OpenAPI string `yaml:"openapi"`
	Info    struct {
		Title   string `yaml:"title"`
		Version string `yaml:"version"`
	} `yaml:"info"`
}

var (
	once sync.Once
	doc  document
)

// The vendored document is proven to parse by spec_test.go; a parse failure
// here would mean the embedded bytes and the test disagree, which the suite
// catches.
func load() {
	once.Do(func() { _ = yaml.Unmarshal(OpenAPI, &doc) })
}

// APIVersion is the contract version from the document's info.version.
func APIVersion() string { load(); return doc.Info.Version }

// OpenAPIVersion is the OpenAPI dialect the document declares.
func OpenAPIVersion() string { load(); return doc.OpenAPI }

// Title is the document's title.
func Title() string { load(); return doc.Info.Title }
