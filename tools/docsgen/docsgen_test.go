package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/steadfast-ly/gearbox-sdk/internal/retry"
	"gopkg.in/yaml.v3"
)

const (
	specPath = "../../api/openapi.yaml"
	docsRoot = "../.."
)

var (
	anchorPattern = regexp.MustCompile(`\{: #([A-Za-z0-9_.-]+) \}`)
	linkPattern   = regexp.MustCompile(`\]\(((?:\.\./)*[a-z0-9_-]+(?:/[a-z0-9_-]+)*\.md)(?:#([A-Za-z0-9_.-]+))?\)`)
)

// canonicalFailureCodes is the server's failed-Call classifier.
var canonicalFailureCodes = []string{
	"ambiguous", "attempt_ceiling_exhausted", "budget_exceeded",
	"capability_rejected", "capability_unavailable", "credential_expired",
	"deadline_exceeded", "empty_output", "identity_mismatch", "no_final_call",
	"not_executed", "parse", "policy_denied", "provider_error",
	"quota_exhausted", "refused", "regex_timeout", "request_error",
	"retry_quota_exhausted", "rung_misconfigured", "schema_rejected",
	"truncated", "unsupported_by_worker", "validation",
}

func mustLoad(t *testing.T) *document {
	t.Helper()
	doc, err := load(specPath)
	if err != nil {
		t.Fatalf("load %s: %v", specPath, err)
	}
	return doc
}

func mustLoadProblems(t *testing.T) map[string]problemEntry {
	t.Helper()
	entries, err := loadProblems("problems.yaml")
	if err != nil {
		t.Fatalf("load problems.yaml: %v", err)
	}
	return entries
}

func generateProblemPages(t *testing.T) map[string]string {
	t.Helper()
	dir := t.TempDir()
	if err := generateProblems(mustLoadProblems(t), dir); err != nil {
		t.Fatalf("generate problems: %v", err)
	}
	return readTree(t, dir)
}

func copyDocsTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(filePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(src, filePath)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if relative == "problems" || relative == filepath.Join("reference", "api") {
				return filepath.SkipDir
			}
			return nil
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, relative)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(filePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(dir, filePath)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(relative)] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func generatePages(t *testing.T) map[string]string {
	t.Helper()
	dir := t.TempDir()
	if err := generate(mustLoad(t), dir); err != nil {
		t.Fatalf("generate: %v", err)
	}
	return readTree(t, dir)
}

func TestReferenceRendersAllOfMembers(t *testing.T) {
	doc, err := load("testdata/allof.yaml")
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	dir := t.TempDir()
	if err := generate(doc, dir); err != nil {
		t.Fatalf("generate: %v", err)
	}
	page := readTree(t, dir)["schemas.md"]
	for _, want := range []string{
		"{: #schema-StreamCallEndEvent }",
		"| `id` | string | yes |",
		"| `state` | string, one of `accepted`, `running` (OPEN) | yes |",
		"| `type` | one of `call.end` | yes |",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("schemas.md does not contain %q", want)
		}
	}
}

func TestReferenceMergesNestedAllOf(t *testing.T) {
	doc, err := load("testdata/allof.yaml")
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	dir := t.TempDir()
	if err := generate(doc, dir); err != nil {
		t.Fatalf("generate: %v", err)
	}
	page := readTree(t, dir)["schemas.md"]
	anchor := "{: #schema-Outer }"
	outer := page[strings.Index(page, anchor)+len(anchor):]
	if next := strings.Index(outer, "{: #schema-"); next >= 0 {
		outer = outer[:next]
	}
	last := -1
	for _, name := range []string{"own", "base", "inner", "middle", "extra"} {
		row := "| `" + name + "` | string | yes |"
		index := strings.Index(outer, row)
		if index < 0 {
			t.Errorf("Outer section does not contain %q", row)
			continue
		}
		if index < last {
			t.Errorf("Outer property %s is out of merge order", name)
		}
		last = index
	}
}

func declaredStatuses(t *testing.T, doc *document) map[string][]int {
	t.Helper()
	r := &renderer{doc: doc, res: &resolver{doc: doc}}
	statuses := map[string][]int{}
	for _, path := range sortedKeys(doc.Paths) {
		for _, m := range doc.Paths[path].methods() {
			if m.op == nil {
				continue
			}
			for _, code := range sortedStatuses(m.op.Responses) {
				resp := r.res.response(m.op.Responses[code])
				if resp == nil {
					continue
				}
				status, err := strconv.Atoi(code)
				if err != nil {
					continue
				}
				for _, name := range resp.ProblemTypes {
					if !containsInt(statuses[name], status) {
						statuses[name] = append(statuses[name], status)
					}
				}
			}
		}
	}
	return statuses
}

func allProblemTypes(t *testing.T, doc *document) map[string]bool {
	t.Helper()
	r := &renderer{doc: doc, res: &resolver{doc: doc}}
	r.collectProblemsFor(true)
	if r.res.err != nil {
		t.Fatal(r.res.err)
	}
	names := map[string]bool{}
	for name := range r.problems {
		names[name] = true
	}
	return names
}

// Every Caller operation and every schema and problem type it can reach must
// appear in the generated reference, and the operator-only surface must not.
func TestReferenceCoversTheSpec(t *testing.T) {
	doc := mustLoad(t)
	pages := generatePages(t)

	var operations strings.Builder
	for name, page := range pages {
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		switch name {
		case "index.md", "schemas.md", "problems.md":
			continue
		}
		operations.WriteString(page)
	}
	operationPages := operations.String()

	for _, path := range sortedKeys(doc.Paths) {
		for _, m := range doc.Paths[path].methods() {
			if m.op == nil {
				continue
			}
			if strings.HasPrefix(path, "/v1/operator/") {
				if strings.Contains(operationPages, m.op.OperationID) {
					t.Errorf("%s %s: operator operation %q leaked into the Caller reference",
						m.method, path, m.op.OperationID)
				}
				continue
			}
			if !strings.Contains(operationPages, "{: #"+m.op.OperationID+" }") {
				t.Errorf("%s %s: operation %q has no section", m.method, path, m.op.OperationID)
			}
			if !strings.Contains(operationPages, m.method+" "+path) {
				t.Errorf("%s %s: the section does not name the method and path", m.method, path)
			}
		}
	}

	r := &renderer{doc: doc, res: &resolver{doc: doc}}
	reachable := r.callerSchemas()
	if r.res.err != nil {
		t.Fatal(r.res.err)
	}
	for name := range doc.Components.Schemas {
		anchor := "{: #schema-" + name + " }"
		switch {
		case reachable[name] && !strings.Contains(pages["schemas.md"], anchor):
			t.Errorf("schema %q is reachable from the Caller API but has no section", name)
		case !reachable[name] && strings.Contains(pages["schemas.md"], anchor):
			t.Errorf("operator-only schema %q appears in the public reference", name)
		}
	}

	r.collectProblems()
	if r.res.err != nil {
		t.Fatal(r.res.err)
	}
	for name := range r.problems {
		if !strings.Contains(pages["problems.md"], "{: #type-"+name+" }") {
			t.Errorf("problem type %q has no section on the problem-types page", name)
		}
	}
	for name := range allProblemTypes(t, doc) {
		if _, ok := r.problems[name]; ok {
			continue
		}
		if strings.Contains(pages["problems.md"], "{: #type-"+name+" }") {
			t.Errorf("operator-only problem type %q appears in the public reference", name)
		}
	}

	if !strings.Contains(pages["index.md"], "Operator endpoints") {
		t.Error("the index does not say operator endpoints exist")
	}
	if !strings.Contains(pages["index.md"], "`/v1/operator/*`") {
		t.Error("the index does not name the operator path prefix")
	}
}

// The public pages must not carry a schema or problem type that only the
// operator surface can reach.
func TestReferenceExcludesOperatorOnlySurface(t *testing.T) {
	doc := mustLoad(t)
	pages := generatePages(t)

	r := &renderer{doc: doc, res: &resolver{doc: doc}}
	reachable := r.callerSchemas()
	for name := range doc.Components.Schemas {
		if reachable[name] {
			continue
		}
		if strings.Contains(pages["schemas.md"], "{: #schema-"+name+" }") {
			t.Errorf("operator-only schema %q appears in schemas.md", name)
		}
	}
	for _, name := range []string{"operator_header_invalid", "operator_required"} {
		if strings.Contains(pages["problems.md"], "{: #type-"+name+" }") {
			t.Errorf("operator-only problem type %q appears in problems.md", name)
		}
	}
	// A non-console Caller that presents the attribution headers is answered
	// 403 with this type on any route, so it is part of the Caller reference.
	if !strings.Contains(pages["problems.md"], "{: #type-operator_not_console }") {
		t.Error("operator_not_console is Caller-reachable and should be documented")
	}
}

// A generated link must resolve inside the generated site; mkdocs strict would
// otherwise fail the docs build after generation had already succeeded. Both
// generated trees and the hand-written docs are assembled in one temporary
// root, so the test does not depend on generated files already being on disk.
func TestReferenceLinksResolve(t *testing.T) {
	doc := mustLoad(t)
	entries := mustLoadProblems(t)
	root := t.TempDir()
	copyDocsTree(t, filepath.Join(docsRoot, "docs"), root)
	if err := generate(doc, filepath.Join(root, "reference", "api")); err != nil {
		t.Fatalf("generate reference: %v", err)
	}
	if err := generateProblems(entries, filepath.Join(root, "problems")); err != nil {
		t.Fatalf("generate problems: %v", err)
	}
	if err := publishPinned(
		filepath.Join(docsRoot, "skills", "gearbox", "SKILL.md"),
		filepath.Join(root, "skill"),
		specPath,
		filepath.Join(root, "openapi.yaml"),
	); err != nil {
		t.Fatalf("publish pinned files: %v", err)
	}

	files := readTree(t, root)
	anchors := map[string]map[string]bool{}
	for name, page := range files {
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		anchors[name] = map[string]bool{}
		for _, match := range anchorPattern.FindAllStringSubmatch(page, -1) {
			anchors[name][match[1]] = true
		}
	}

	for name, page := range files {
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		for _, match := range linkPattern.FindAllStringSubmatch(page, -1) {
			target, anchor := match[1], match[2]
			resolved := path.Clean(path.Join(path.Dir(name), target))
			if strings.HasPrefix(resolved, "../") {
				t.Errorf("%s links to %s, outside the docs tree", name, target)
				continue
			}
			if _, ok := files[resolved]; !ok {
				t.Errorf("%s links to %s, which is not in the docs tree", name, target)
				continue
			}
			if anchor != "" && !anchors[resolved][anchor] {
				t.Errorf("%s links to %s#%s, which does not exist", name, target, anchor)
			}
		}
	}
}

// The coding-agent skill and guide must point at pages that exist, and the
// skill must carry the front matter agents use to discover it.
func TestAgentDocsLinksAndSkillFrontMatter(t *testing.T) {
	doc := mustLoad(t)
	entries := mustLoadProblems(t)
	root := t.TempDir()
	copyDocsTree(t, filepath.Join(docsRoot, "docs"), root)
	if err := generate(doc, filepath.Join(root, "reference", "api")); err != nil {
		t.Fatalf("generate reference: %v", err)
	}
	if err := generateProblems(entries, filepath.Join(root, "problems")); err != nil {
		t.Fatalf("generate problems: %v", err)
	}
	if err := publishPinned(
		filepath.Join(docsRoot, "skills", "gearbox", "SKILL.md"),
		filepath.Join(root, "skill"),
		specPath,
		filepath.Join(root, "openapi.yaml"),
	); err != nil {
		t.Fatalf("publish pinned files: %v", err)
	}
	files := readTree(t, root)

	skillPath := filepath.Join(docsRoot, "skills", "gearbox", "SKILL.md")
	skillData, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read %s: %v", skillPath, err)
	}
	skill := string(skillData)
	if !strings.HasPrefix(skill, "---\n") {
		t.Fatal("SKILL.md has no front matter")
	}
	rest := skill[len("---\n"):]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		t.Fatal("SKILL.md front matter is not closed")
	}
	var meta struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(rest[:end]), &meta); err != nil {
		t.Fatalf("SKILL.md front matter: %v", err)
	}
	if meta.Name != "gearbox" {
		t.Errorf("SKILL.md name = %q, want gearbox", meta.Name)
	}
	if strings.TrimSpace(meta.Description) == "" {
		t.Error("SKILL.md description is empty")
	}

	const sitePrefix = "https://steadfast-ly.github.io/gearbox-sdk/"
	siteURL := regexp.MustCompile(`https://steadfast-ly\.github\.io/gearbox-sdk/[A-Za-z0-9_./#-]*`)
	agentPages := []struct {
		name string
		dir  string
		text string
	}{
		{"skills/gearbox/SKILL.md", filepath.Join(docsRoot, "skills", "gearbox"), skill},
		{"docs/guides/agents.md", "", ""},
		{"docs/guides/installing.md", "", ""},
	}
	agentsData, err := os.ReadFile(filepath.Join(docsRoot, "docs", "guides", "agents.md"))
	if err != nil {
		t.Fatalf("read agents.md: %v", err)
	}
	agentPages[1].text = string(agentsData)
	installingData, err := os.ReadFile(filepath.Join(docsRoot, "docs", "guides", "installing.md"))
	if err != nil {
		t.Fatalf("read installing.md: %v", err)
	}
	agentPages[2].text = string(installingData)

	for _, page := range agentPages {
		for _, raw := range siteURL.FindAllString(page.text, -1) {
			target := strings.TrimPrefix(raw, sitePrefix)
			if i := strings.IndexByte(target, '#'); i >= 0 {
				target = target[:i]
			}
			trimmed := strings.Trim(target, "/")
			candidates := []string{"index.md"}
			if trimmed != "" {
				candidates = []string{trimmed, trimmed + ".md", trimmed + "/index.md"}
			}
			found := false
			for _, name := range candidates {
				if _, ok := files[name]; ok {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s links to %s, but docs/%s does not exist", page.name, raw, candidates[0])
			}
		}
		for _, match := range linkPattern.FindAllStringSubmatch(page.text, -1) {
			target, anchor := match[1], match[2]
			if page.name == "skills/gearbox/SKILL.md" {
				if _, err := os.Stat(filepath.Join(page.dir, target)); err != nil {
					t.Errorf("%s links to %s, which does not exist", page.name, target)
				}
				continue
			}
			resolved := path.Clean(path.Join("guides", target))
			if _, ok := files[resolved]; !ok {
				t.Errorf("%s links to %s, which is not in the docs tree", page.name, target)
				continue
			}
			if anchor != "" && !strings.Contains(files[resolved], "{: #"+anchor+" }") {
				t.Errorf("%s links to %s#%s, which does not exist", page.name, target, anchor)
			}
		}
	}
}

// The site serves the skill and the OpenAPI document from the generated tree.
func TestPinnedSiteFiles(t *testing.T) {
	root := t.TempDir()
	skillPath := filepath.Join(docsRoot, "skills", "gearbox", "SKILL.md")
	if err := publishPinned(
		skillPath,
		filepath.Join(root, "skill"),
		specPath,
		filepath.Join(root, "openapi.yaml"),
	); err != nil {
		t.Fatalf("publish pinned files: %v", err)
	}
	files := readTree(t, root)
	skill, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatal(err)
	}
	if files["skill/SKILL.md"] != string(skill) {
		t.Error("skill/SKILL.md does not match skills/gearbox/SKILL.md")
	}
	spec, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	if files["openapi.yaml"] != string(spec) {
		t.Error("openapi.yaml does not match api/openapi.yaml")
	}
}

// A reference generated twice from one spec must be byte-identical, or the
// docs build would show a diff that no author made.
func TestReferenceIsDeterministic(t *testing.T) {
	doc := mustLoad(t)
	dirs := []string{t.TempDir(), t.TempDir()}
	for _, dir := range dirs {
		if err := generate(doc, dir); err != nil {
			t.Fatal(err)
		}
	}
	first, second := readTree(t, dirs[0]), readTree(t, dirs[1])
	if len(first) != len(second) {
		t.Fatalf("two runs wrote %d and %d files", len(first), len(second))
	}
	for name, page := range first {
		if page != second[name] {
			t.Errorf("%s differs between two runs", name)
		}
	}
}

// The reference is public. It must not cite the internal design, an ADR, a
// delivery slice or a server environment variable.
func TestReferenceUsesPublicLanguage(t *testing.T) {
	forbidden := []*regexp.Regexp{
		regexp.MustCompile(`DESIGN §`),
		regexp.MustCompile(`\bADR\b`),
		regexp.MustCompile(`slice \d`),
		regexp.MustCompile(`GEARBOX_`),
	}
	// The streaming operator switch is public; other GEARBOX_ names are internal.
	public := func(text string) string {
		return strings.ReplaceAll(text, "GEARBOX_ENABLE_STREAMING", "")
	}
	for name, page := range generatePages(t) {
		for _, pattern := range forbidden {
			if pattern.MatchString(public(page)) {
				t.Errorf("%s contains %q", name, pattern.String())
			}
		}
	}
	for name, page := range generateProblemPages(t) {
		for _, pattern := range forbidden {
			if pattern.MatchString(public(page)) {
				t.Errorf("problems/%s contains %q", name, pattern.String())
			}
		}
	}
	registry, err := os.ReadFile("problems.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, pattern := range forbidden {
		if pattern.MatchString(public(string(registry))) {
			t.Errorf("tools/docsgen/problems.yaml contains %q", pattern.String())
		}
	}
	err = filepath.WalkDir(filepath.Join(docsRoot, "docs"), func(filePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(filePath, ".md") {
			return nil
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		for _, pattern := range forbidden {
			if pattern.MatchString(public(string(data))) {
				relative, _ := filepath.Rel(docsRoot, filePath)
				t.Errorf("%s contains %q", relative, pattern.String())
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The registry must cover every problem type the contract declares, and every
// request case's status must be one the contract declares for it. The retry
// table covers the Caller's declared problem types; failed-Call codes and the
// two HTTP refusals the Caller contract does not declare have no entry.
func TestProblemRegistryCoversTheContract(t *testing.T) {
	doc := mustLoad(t)
	reg := mustLoadProblems(t)
	r := &renderer{doc: doc, res: &resolver{doc: doc}}
	r.collectProblemsFor(true)
	if r.res.err != nil {
		t.Fatal(r.res.err)
	}
	for name := range allProblemTypes(t, doc) {
		entry, ok := reg[name]
		if !ok {
			t.Errorf("the contract declares problem type %q, which the registry does not list", name)
			continue
		}
		c, ok := caseFor(entry, contextRequest)
		if !ok {
			t.Errorf("the contract declares problem type %q, but the registry has no request case", name)
			continue
		}
		info := r.problems[name]
		if info == nil {
			t.Errorf("the contract declares problem type %q, but no response collected it", name)
			continue
		}
		if !containsInt(info.Statuses, c.Status) {
			t.Errorf("%s: registry request status %d, contract declares %v", name, c.Status, info.Statuses)
		}
	}
	for code, want := range map[string]int{"bad_gateway": 502, "method_not_allowed": 405} {
		c, ok := caseFor(reg[code], contextRequest)
		if !ok {
			t.Errorf("%s: registry has no request case", code)
			continue
		}
		if c.Status != want {
			t.Errorf("%s: registry status %d, want %d", code, c.Status, want)
		}
		if r.problems[code] != nil {
			t.Errorf("%s: contract unexpectedly declares this extra problem type", code)
		}
	}

	r = &renderer{doc: doc, res: &resolver{doc: doc}}
	r.collectProblemsFor(false)
	if r.res.err != nil {
		t.Fatal(r.res.err)
	}
	requestWithoutRetry := map[string]bool{
		// The Caller contract does not declare these two HTTP refusals, so
		// collectProblemsFor never requires an entry for them.
		"bad_gateway":        true,
		"method_not_allowed": true,
	}
	for code, entry := range reg {
		if _, ok := retry.Lookup(code); ok {
			continue
		}
		if r.problems[code] != nil {
			t.Errorf("registry code %q is a Caller problem type but has no retryability entry", code)
			continue
		}
		if _, ok := caseFor(entry, contextRequest); ok && !requestWithoutRetry[code] {
			t.Errorf("registry request code %q has no retryability entry", code)
		}
	}
}

// Every contract problem type has a request case, and exactly the canonical
// failed-Call codes have a failed_call case; dropping a context fails here.
func TestProblemRegistryContextsMatchTheContract(t *testing.T) {
	doc := mustLoad(t)
	reg := mustLoadProblems(t)
	wantRequest := map[string]bool{}
	for name := range allProblemTypes(t, doc) {
		wantRequest[name] = true
	}
	wantRequest["bad_gateway"] = true
	wantRequest["method_not_allowed"] = true
	wantFailed := map[string]bool{}
	for _, code := range canonicalFailureCodes {
		wantFailed[code] = true
	}
	gotRequest := map[string]bool{}
	gotFailed := map[string]bool{}
	for code, entry := range reg {
		if _, ok := caseFor(entry, contextRequest); ok {
			gotRequest[code] = true
		}
		if _, ok := caseFor(entry, contextFailedCall); ok {
			gotFailed[code] = true
		}
	}
	for code := range wantRequest {
		if !gotRequest[code] {
			t.Errorf("%q has no request case", code)
		}
	}
	for code := range gotRequest {
		if !wantRequest[code] {
			t.Errorf("%q has an unexpected request case", code)
		}
	}
	for _, code := range canonicalFailureCodes {
		if !gotFailed[code] {
			t.Errorf("%q has no failed_call case", code)
		}
	}
	for code := range gotFailed {
		if !wantFailed[code] {
			t.Errorf("%q has an unexpected failed_call case", code)
		}
	}
}

// The registry is the frozen public set of problem type suffixes; a code added
// or removed without updating it must fail here.
func TestProblemRegistryHasTheFrozenSet(t *testing.T) {
	reg := mustLoadProblems(t)
	frozen := []string{
		"ambiguous", "attempt_ceiling_exhausted", "bad_gateway", "body_too_large",
		"budget_exceeded", "capability_rejected", "capability_unavailable",
		"context_exceeded", "credential_expired", "credential_header_too_large",
		"credential_missing", "deadline_exceeded", "empty_output", "forbidden",
		"idempotency_conflict", "idempotency_key_missing", "identity_mismatch",
		"internal", "max_cost_too_low", "method_not_allowed", "no_final_call",
		"not_executed", "not_found", "operator_header_invalid",
		"operator_not_console", "operator_required", "parse", "policy_denied",
		"provider_error", "queue_full", "quota_exhausted", "rate_limited",
		"refused", "regex_timeout", "request_error", "request_invalid",
		"retry_quota_exhausted", "rung_misconfigured", "schema_invalid",
		"schema_rejected", "selector_unavailable", "source_unavailable",
		"truncated", "unauthenticated", "unavailable", "unsupported",
		"unsupported_by_worker", "validation",
	}
	for _, code := range frozen {
		if _, ok := reg[code]; !ok {
			t.Errorf("the registry is missing problem type %q", code)
		}
	}
	for code := range reg {
		if !contains(frozen, code) {
			t.Errorf("the registry has unexpected problem type %q", code)
		}
	}
}

// Every registry code has a generated page naming its URI and linking to the
// hand-written error guide and the API reference.
func TestProblemsGenerateAPagePerCode(t *testing.T) {
	reg := mustLoadProblems(t)
	pages := generateProblemPages(t)
	if _, ok := pages["index.md"]; !ok {
		t.Error("problems/index.md is missing")
	}
	for code := range reg {
		page, ok := pages[code+".md"]
		if !ok {
			t.Errorf("no generated page for %q", code)
			continue
		}
		if !strings.Contains(page, "`https://steadfast-ly.github.io/gearbox-sdk/problems/"+code+"`") {
			t.Errorf("%s does not name its problem type URI", code)
		}
		if !strings.Contains(page, "../concepts/errors.md") {
			t.Errorf("%s does not link to the errors guide", code)
		}
		if !strings.Contains(page, "../reference/api/problems.md") {
			t.Errorf("%s does not link to the API reference", code)
		}
	}
}

// The problem pages must be byte-identical between two runs.
func TestProblemsAreDeterministic(t *testing.T) {
	entries := mustLoadProblems(t)
	dirs := []string{t.TempDir(), t.TempDir()}
	for _, dir := range dirs {
		if err := generateProblems(entries, dir); err != nil {
			t.Fatal(err)
		}
	}
	first, second := readTree(t, dirs[0]), readTree(t, dirs[1])
	if len(first) != len(second) {
		t.Fatalf("two runs wrote %d and %d files", len(first), len(second))
	}
	for name, page := range first {
		if page != second[name] {
			t.Errorf("%s differs between two runs", name)
		}
	}
}

// The retry table is the single source the Go and Python client tests check
// against their own classification. Here it must still cover the contract:
// every entry names a declared type, and every Caller type has an entry.
func TestRetryabilityTableCoversTheContract(t *testing.T) {
	doc := mustLoad(t)
	all := allProblemTypes(t, doc)
	declared := declaredStatuses(t, doc)
	for name, entry := range retry.Entries() {
		if !all[name] {
			t.Errorf("retryability lists %q, but no response declares it", name)
			continue
		}
		if !containsInt(declared[name], entry.Status) {
			t.Errorf("%s: retryability says status %d, the contract declares %v", name, entry.Status, declared[name])
		}
	}
	r := &renderer{doc: doc, res: &resolver{doc: doc}}
	r.collectProblems()
	for name := range r.problems {
		if _, ok := retry.Lookup(name); !ok {
			t.Errorf("problem type %q has no entry in internal/retry/retryability.json", name)
		}
	}
}

// A generated request body is copy-pasteable. Validate every exported example
// against the schema the operation declares, with the validator the server
// uses, so a body the server would refuse cannot ship.
func TestRequestExamplesValidate(t *testing.T) {
	doc := mustLoad(t)
	pages := generatePages(t)
	checked := 0
	for _, path := range sortedKeys(doc.Paths) {
		for _, m := range doc.Paths[path].methods() {
			if m.op == nil || m.op.RequestBody == nil {
				continue
			}
			media := m.op.RequestBody.Content["application/json"]
			if media == nil || media.Schema == nil {
				continue
			}
			if media.Schema.Ref == "" {
				t.Fatalf("%s %s: the request body is inline; teach the example test to validate it",
					m.method, path)
			}
			raw, ok := pages["examples/"+m.op.OperationID+".json"]
			if !ok {
				t.Errorf("%s %s: no exported example body", m.method, path)
				continue
			}
			var body any
			if err := json.Unmarshal([]byte(raw), &body); err != nil {
				t.Fatalf("%s: %v", m.op.OperationID, err)
			}
			if err := validateAgainstDocument(t, media.Schema.Ref, body); err != nil {
				t.Errorf("%s %s: the example does not validate: %v", m.method, path, err)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no request-body example was validated")
	}
}

func validateAgainstDocument(t *testing.T, ref string, body any) error {
	t.Helper()
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	const base = "https://gearbox.test/openapi.json"
	if err := compiler.AddResource(base, doc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(base + ref)
	if err != nil {
		return err
	}
	return schema.Validate(body)
}

// The schema's `required` list cannot express every server rule: a text block
// with an empty `text` is refused even though only `type` is required.
func TestAcceptExampleFillsTextBlocks(t *testing.T) {
	pages := generatePages(t)
	var body struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(pages["examples/acceptCall.json"]), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Messages) == 0 || len(body.Messages[0].Content) == 0 {
		t.Fatal("the accept example has no message content")
	}
	block := body.Messages[0].Content[0]
	if block["type"] != "text" {
		t.Fatalf("the accept example's first block is %v, want text", block["type"])
	}
	if text, _ := block["text"].(string); text == "" {
		t.Fatal("the accept example's text block has no text; the server refuses it")
	}
}

func TestExampleOverridesNameDeclaredSchemas(t *testing.T) {
	doc := mustLoad(t)
	for name := range exampleOverrides {
		if _, ok := doc.Components.Schemas[name]; !ok {
			t.Errorf("exampleOverrides names %q, which the contract does not declare", name)
		}
	}
}

// The metadata example must not send a header the contract ignores without
// ?content=true, and the content-read example must show the query.
func TestGetCallExamplesShowTheContentRead(t *testing.T) {
	pages := generatePages(t)
	page := pages["calls.md"]

	metadata := section(page, "example-getCall")
	if metadata == "" {
		t.Fatal("the getCall example is missing")
	}
	if strings.Contains(metadata, "On-Behalf-Of") {
		t.Error("the metadata example sends On-Behalf-Of without ?content=true")
	}

	content := section(page, "example-getCall-content")
	if content == "" {
		t.Fatal("the getCall content-read example is missing")
	}
	if !strings.Contains(content, "content=true") {
		t.Error("the content-read example does not carry ?content=true")
	}
	if !strings.Contains(content, "On-Behalf-Of: user-1") {
		t.Error("the content-read example does not carry On-Behalf-Of")
	}
}

// The Caller-scoped credential endpoint refuses a credential with no expiry.
func TestCallerCredentialExampleUsesExpiryBearingType(t *testing.T) {
	pages := generatePages(t)
	example := section(pages["credentials.md"], "example-putCallerCredential")
	if example == "" {
		t.Fatal("the putCallerCredential example is missing")
	}
	if strings.Contains(example, `type="api-key"`) {
		t.Error("the putCallerCredential example sends an api-key, which has no expiry")
	}
	if !strings.Contains(example, `type="federated"`) && !strings.Contains(example, `type="bedrock-short-term"`) {
		t.Error("the putCallerCredential example does not send an expiry-bearing credential type")
	}
}

// A copied example must authenticate: the token is double-quoted so the shell
// expands it, and the key is generated rather than fixed.
func TestCurlExamplesQuoteTheTokenAndGenerateAKey(t *testing.T) {
	pages := generatePages(t)
	example := section(pages["calls.md"], "example-acceptCall")
	for _, want := range []string{
		"KEY=$(uuidgen)\ncurl -X POST",
		`-H "Authorization: Bearer $TOKEN"`,
		`-H "Idempotency-Key: $KEY"`,
		"Rerun only the curl line",
		`-H 'Gearbox-Credentials: anthropic="sk-ant-example";type="api-key"'`,
	} {
		if !strings.Contains(example, want) {
			t.Errorf("the accept example does not contain %q", want)
		}
	}
	if strings.Contains(example, "KEY=$(uuidgen) \\") {
		t.Error("the key assignment continues into the curl; it would not set a shell variable")
	}
}

// Inline objects and union branches are rendered with their members, types,
// constraints, required flags and descriptions.
func TestInlineMembersAreRendered(t *testing.T) {
	pages := generatePages(t)
	for _, check := range []struct {
		page string
		want string
	}{
		{"calls.md", "| `tool_choice.name` | string — at least 1 character | yes |  | tool_choice one of 2 |"},
		{"calls.md", "| `thinking.budget_tokens` | integer — at least 1 | yes |  | thinking one of 1 |"},
		{"calls.md", "| `thinking.effort` | one of `low`, `medium`, `high` | yes |  | thinking one of 2 |"},
		{"schemas.md", "| `structured_output.repairs.min` | integer | yes |  |"},
		{"schemas.md", "| `structured_output.repairs.default` | integer | yes |  |"},
		{"schemas.md", "{`alias`: string"},
	} {
		if !strings.Contains(pages[check.page], check.want) {
			t.Errorf("%s does not contain %q", check.page, check.want)
		}
	}
	// The two thinking members are separate groups, not siblings with one
	// branch's Required flag.
	budget := strings.Index(pages["calls.md"], "thinking one of 1")
	effort := strings.Index(pages["calls.md"], "thinking one of 2")
	if budget < 0 || effort < 0 || budget > effort {
		t.Error("the thinking union branches are not rendered as ordered groups")
	}
}

// Generation owns its output tree: a page or example from a removed operation
// must not survive a regeneration.
func TestGenerationReplacesTheOutputTree(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "examples"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{"stale.md", "examples/stale.json"} {
		if err := os.WriteFile(filepath.Join(dir, stale), []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := generate(mustLoad(t), dir); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{"stale.md", "examples/stale.json"} {
		if _, err := os.Stat(filepath.Join(dir, stale)); !os.IsNotExist(err) {
			t.Errorf("%s survived regeneration", stale)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "calls.md")); err != nil {
		t.Errorf("the regenerated calls page is missing: %v", err)
	}
}

// The failure-code table is hand-written because the contract does not
// enumerate failed-Call codes. This test pins the server's documented set.
func TestFailureCodeTableCoversTheSet(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(docsRoot, "docs/concepts/errors.md"))
	if err != nil {
		t.Fatal(err)
	}
	const heading = "## What a failed Call carries"
	text := string(data)
	start := strings.Index(text, heading)
	if start < 0 {
		t.Fatalf("errors.md has no %q section", heading)
	}
	found := map[string]bool{}
	for _, line := range strings.Split(text[start:], "\n") {
		if strings.HasPrefix(line, "| ") {
			if start := strings.Index(line, "`"); start >= 0 {
				rest := line[start+1:]
				code, _, ok := strings.Cut(rest, "`")
				if ok {
					found[code] = true
				}
			}
			continue
		}
		if len(found) > 0 && !strings.HasPrefix(line, "|") {
			break
		}
	}
	for _, code := range canonicalFailureCodes {
		if !found[code] {
			t.Errorf("the failure-code table is missing %q", code)
		}
	}
	for code := range found {
		if !contains(canonicalFailureCodes, code) {
			t.Errorf("the failure-code table has an unexpected code %q", code)
		}
	}
}

// The webhook page is hand-written, so pin it to the contract's webhooks
// section: event names, signature headers and the default attempt count.
func TestWebhookDocsMatchTheContract(t *testing.T) {
	doc := mustLoad(t)
	pages := generatePages(t)
	if !strings.Contains(pages["schemas.md"], "{: #schema-WebhookEvent }") {
		t.Error("the webhook payload schema is not rendered")
	}
	data, err := os.ReadFile(filepath.Join(docsRoot, "docs/concepts/webhooks.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)

	webhook := doc.Webhooks["callEvent"]
	if webhook == nil || webhook.Post == nil {
		t.Fatal("the contract has no callEvent webhook operation")
	}
	event := doc.Components.Schemas["WebhookEvent"]
	if event == nil || event.Properties == nil || event.Properties.Map["type"] == nil {
		t.Fatal("the contract has no WebhookEvent.type enum")
	}
	for _, value := range event.Properties.Map["type"].OpenEnum {
		name, _ := value.(string)
		if !strings.Contains(text, name) {
			t.Errorf("webhooks.md does not document event %q", name)
		}
	}
	for _, p := range webhook.Post.Parameters {
		if !strings.Contains(text, p.Name) {
			t.Errorf("webhooks.md does not document header %q", p.Name)
		}
	}
	matches := regexp.MustCompile(`(\d+) by default`).FindStringSubmatch(webhook.Post.Description)
	if matches == nil {
		t.Fatal("the contract no longer states the default attempt count")
	}
	if !strings.Contains(text, matches[1]) {
		t.Errorf("webhooks.md does not document the default attempt count %s", matches[1])
	}
	for _, internal := range []string{"caller_rules", "replica", "subscribe"} {
		if strings.Contains(text, internal) {
			t.Errorf("webhooks.md exposes %q", internal)
		}
	}
}

// The built site must not render the theme's source component, whose script
// fetches release and counter data from api.github.com.
func TestDocsSourcePartialDropsThirdPartyCounters(t *testing.T) {
	partial, err := os.ReadFile(filepath.Join(docsRoot, "overrides/partials/source.html"))
	if err != nil {
		t.Fatalf("read the source partial: %v", err)
	}
	if strings.Contains(string(partial), `data-md-component="source"`) {
		t.Error("the source partial still renders the component that fetches api.github.com")
	}
	if !strings.Contains(string(partial), "config.repo_url") {
		t.Error("the source partial no longer links the repository")
	}
	mkdocs, err := os.ReadFile(filepath.Join(docsRoot, "mkdocs.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mkdocs), "custom_dir: overrides") {
		t.Error("mkdocs.yml does not load the overrides directory")
	}
}

// section returns the Markdown from an anchored heading to the next heading.
func section(page, anchor string) string {
	start := strings.Index(page, "{: #"+anchor+" }")
	if start < 0 {
		return ""
	}
	rest := page[start:]
	for _, marker := range []string{"\n## ", "\n### "} {
		if end := strings.Index(rest, marker); end >= 0 {
			rest = rest[:end]
		}
	}
	return rest
}
