package gearbox_test

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var goSnippet = regexp.MustCompile("(?s)```go\\n(.*?)```")

// The Go blocks on the guides are compiled here, so a guide cannot show code
// the client does not accept. A whole-file block is built as a real program in
// a temporary module; a fragment is wrapped in a function with a package-level
// context and client, the two values a real caller supplies.
var goDocPages = []struct {
	path string
	min  int
}{
	{"../docs/guides/adopting.md", 5},
	{"../docs/guides/quickstart.md", 1},
	{"../docs/guides/environments.md", 1},
	{"../docs/guides/kubernetes.md", 1},
	{"../docs/guides/private-ca.md", 1},
	{"../docs/guides/static-keys.md", 1},
	{"../skills/gearbox/SKILL.md", 1},
	{"../docs/guides/agents.md", 0},
}

func TestGoDocSnippetsCompile(t *testing.T) {
	for _, page := range goDocPages {
		page := page
		t.Run(filepath.Base(page.path), func(t *testing.T) {
			data, err := os.ReadFile(page.path)
			if err != nil {
				t.Fatalf("read %s: %v", page.path, err)
			}
			blocks := goSnippet.FindAllStringSubmatch(string(data), -1)
			if len(blocks) < page.min {
				t.Fatalf("%s has %d Go snippets, want at least %d", page.path, len(blocks), page.min)
			}
			for i, block := range blocks {
				snippet := block[1]
				if strings.HasPrefix(strings.TrimSpace(snippet), "package ") {
					compileWholeFile(t, i+1, snippet)
					continue
				}
				compileSnippet(t, i+1, snippetSource(snippet))
			}
		})
	}
}

func compileSnippet(t *testing.T, n int, source string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, fmt.Sprintf("snippet_%d.go", n), source, parser.AllErrors)
	if err != nil {
		t.Fatalf("Go snippet %d does not parse: %v\n%s", n, err, source)
	}
	conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
	if _, err := conf.Check("snippet", fset, []*ast.File{file}, nil); err != nil {
		t.Fatalf("Go snippet %d does not compile: %v\n%s", n, err, source)
	}
}

func TestSkillGoSnippetReportsFailedCall(t *testing.T) {
	data, err := os.ReadFile("../skills/gearbox/SKILL.md")
	if err != nil {
		t.Fatalf("read SKILL.md: %v", err)
	}
	var source string
	for _, block := range goSnippet.FindAllStringSubmatch(string(data), -1) {
		if strings.HasPrefix(strings.TrimSpace(block[1]), "package ") {
			source = block[1]
			break
		}
	}
	if source == "" {
		t.Fatal("SKILL.md has no whole-file Go snippet")
	}
	binary := compileWholeFile(t, 1, source)

	const failedBody = `{"id":"11111111-1111-4111-8111-111111111111","state":"failed","charge":7,"ambiguous":false,"flags":[],"resolved":{"chain":[],"catalog_revision":"r1","price_revision":"p1"},"attempts":[],"error":{"type":"https://steadfast-ly.github.io/gearbox-sdk/problems/policy_denied","title":"Policy denied","status":403}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/calls" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(failedBody))
	}))
	defer server.Close()

	cmd := exec.Command(binary)
	cmd.Env = append(
		os.Environ(),
		"GBX_URL="+server.URL,
		"GBX_API_KEY=api-key",
		"GBX_ALIAS=chat",
		"GBX_IDEMPOTENCY_KEY=idempotency-key",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("snippet exited %v, want exit 1\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "charge: 7 micro-USD") {
		t.Errorf("stdout missing charge:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "policy_denied: check the alias and policy") {
		t.Errorf("stderr missing policy_denied line:\n%s", stderr.String())
	}
}

func compileWholeFile(t *testing.T, n int, source string) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	goMod := fmt.Sprintf("module snippet\n\ngo 1.26.0\n\nrequire github.com/steadfast-ly/gearbox-sdk v0.0.0\n\nreplace github.com/steadfast-ly/gearbox-sdk => %s\n", root)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatalf("read go.sum: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "snippet")
	cmd := exec.Command("go", "build", "-o", binary, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Go whole-file snippet %d does not build: %v\n%s\n%s", n, err, out, source)
	}
	return binary
}

func snippetSource(block string) string {
	imports := []string{
		`"context"`,
		`"github.com/steadfast-ly/gearbox-sdk/gearbox"`,
	}
	for _, optional := range []struct{ token, path string }{
		{"fmt.", `"fmt"`},
		{"os.", `"os"`},
		{"errors.", `"errors"`},
		{"log.", `"log"`},
		{"http.", `"net/http"`},
		{"tls.", `"crypto/tls"`},
		{"x509.", `"crypto/x509"`},
		{"time.", `"time"`},
		{"strings.", `"strings"`},
	} {
		if strings.Contains(block, optional.token) {
			imports = append(imports, optional.path)
		}
	}
	return "package snippet\n\nimport (\n\t" + strings.Join(imports, "\n\t") +
		"\n)\n\nvar (\n\tctx context.Context\n\tclient *gearbox.Client\n)\n\nfunc snippet() {\n" +
		block + "\n\t_ = client\n}\n"
}
