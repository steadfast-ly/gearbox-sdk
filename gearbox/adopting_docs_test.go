package gearbox_test

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"regexp"
	"strings"
	"testing"
)

var goSnippet = regexp.MustCompile("(?s)```go\\n(.*?)```")

// The adoption guide's Go snippets are compiled here, so the guide cannot show
// code the client does not accept. Each block is wrapped in a function with a
// package-level context and client, the two values a real caller supplies.
func TestAdoptingGuideGoSnippetsCompile(t *testing.T) {
	data, err := os.ReadFile("../docs/guides/adopting.md")
	if err != nil {
		t.Fatalf("read the adoption guide: %v", err)
	}
	blocks := goSnippet.FindAllStringSubmatch(string(data), -1)
	if len(blocks) < 5 {
		t.Fatalf("the adoption guide has %d Go snippets, want at least 5", len(blocks))
	}
	for i, block := range blocks {
		source := snippetSource(block[1])
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, fmt.Sprintf("snippet_%d.go", i+1), source, parser.AllErrors)
		if err != nil {
			t.Fatalf("Go snippet %d does not parse: %v\n%s", i+1, err, source)
		}
		conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
		if _, err := conf.Check("snippet", fset, []*ast.File{file}, nil); err != nil {
			t.Fatalf("Go snippet %d does not compile: %v\n%s", i+1, err, source)
		}
	}
}

func snippetSource(block string) string {
	imports := []string{
		`"context"`,
		`"github.com/steadfast-ly/gearbox-sdk/gearbox"`,
	}
	if strings.Contains(block, "fmt.") {
		imports = append(imports, `"fmt"`)
	}
	if strings.Contains(block, "os.") {
		imports = append(imports, `"os"`)
	}
	return "package snippet\n\nimport (\n\t" + strings.Join(imports, "\n\t") +
		"\n)\n\nvar (\n\tctx context.Context\n\tclient *gearbox.Client\n)\n\nfunc snippet() {\n" +
		block + "\n}\n"
}
