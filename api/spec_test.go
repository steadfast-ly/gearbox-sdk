package api

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The vendored document is what both clients are generated from. A truncated
// or wrong-file vendoring must fail here, not in a generated client.
func TestVendoredSpecIsTheGearboxContract(t *testing.T) {
	if len(OpenAPI) == 0 {
		t.Fatal("the vendored spec is empty")
	}
	if got := Title(); got != "Gearbox API" {
		t.Fatalf("title = %q, want %q", got, "Gearbox API")
	}
	if got := OpenAPIVersion(); !strings.HasPrefix(got, "3.1") {
		t.Fatalf("openapi dialect = %q, want 3.1.x", got)
	}
	if APIVersion() == "" {
		t.Fatal("info.version is empty")
	}
}

// The clients are generated against exactly these operations. A server that
// drops one is a breaking change the release's breaking-change check must
// catch, not a runtime 404.
func TestSpecDeclaresTheCallerAPI(t *testing.T) {
	var doc struct {
		Paths      map[string]map[string]yaml.Node `yaml:"paths"`
		Components struct {
			SecuritySchemes map[string]any `yaml:"securitySchemes"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}

	for _, want := range []struct{ path, method, op string }{
		{"/v1/calls", "get", "listCalls"},
		{"/v1/calls", "post", "acceptCall"},
		{"/v1/calls/{id}", "get", "getCall"},
		{"/v1/calls/{id}", "delete", "cancelCall"},
		{"/v1/calls/{id}/events", "get", "streamCallEvents"},
		{"/v1/sessions/{id}", "get", "getSession"},
		{"/v1/sessions/{id}/calls", "get", "listSessionCalls"},
		{"/v1/sessions/{id}/calls", "delete", "cancelSession"},
		{"/v1/usage", "get", "getUsage"},
		{"/v1/aliases", "get", "listAliases"},
		{"/v1/credentials/{provider}", "put", "putCallerCredential"},
	} {
		ops, ok := doc.Paths[want.path]
		if !ok {
			t.Fatalf("the spec no longer declares %s", want.path)
		}
		node, ok := ops[want.method]
		if !ok {
			t.Fatalf("the spec no longer declares %s %s", want.method, want.path)
		}
		var op struct {
			OperationID string `yaml:"operationId"`
		}
		if err := node.Decode(&op); err != nil {
			t.Fatalf("%s %s: %v", want.method, want.path, err)
		}
		if op.OperationID != want.op {
			t.Fatalf("%s %s operationId = %q, want %q",
				want.method, want.path, op.OperationID, want.op)
		}
	}

	// The bearer scheme is what makes a non-browser client possible at all.
	if _, ok := doc.Components.SecuritySchemes["bearerAuth"]; !ok {
		t.Fatal("the spec no longer declares bearerAuth")
	}
}

// The provenance table is the only record of what the vendored bytes are. A
// hand edit to the spec, or a sync that forgot `just provenance`, must fail CI
// rather than ship a table that contradicts the file.
func TestProvenanceMatchesTheVendoredSpec(t *testing.T) {
	data, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("api/README.md: %v", err)
	}
	sum := sha256.Sum256(OpenAPI)
	for _, want := range []struct{ row, value string }{
		{"SHA-256", hex.EncodeToString(sum[:])},
		{"Contract version", APIVersion()},
	} {
		if got := provenanceRow(t, string(data), want.row); got != want.value {
			t.Fatalf("api/README.md records %s %q, openapi.yaml is %q; run `just provenance <revision>`",
				want.row, got, want.value)
		}
	}
}

func provenanceRow(t *testing.T, doc, field string) string {
	t.Helper()
	prefix := "| " + field + " | "
	for _, line := range strings.Split(doc, "\n") {
		if value, ok := strings.CutPrefix(line, prefix); ok {
			return strings.Trim(strings.TrimSuffix(value, " |"), "`")
		}
	}
	t.Fatalf("api/README.md has no %q row", field)
	return ""
}
