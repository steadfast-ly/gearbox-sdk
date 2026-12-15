package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/steadfast-ly/gearbox-sdk/internal/retry"
	"gopkg.in/yaml.v3"
)

// problemBaseURI is the documentation root problem `type` URIs use.
const problemBaseURI = "https://steadfast-ly.github.io/gearbox-sdk/problems"

// problemEntry is one problem type's public description.
type problemEntry struct {
	Title string        `yaml:"title"`
	Cases []problemCase `yaml:"cases"`
}

// problemCase is one context a problem type can appear in: an HTTP refusal or
// a failed Call's embedded problem.
type problemCase struct {
	Context string `yaml:"context"`
	Status  int    `yaml:"status"`
	Meaning string `yaml:"meaning"`
	Action  string `yaml:"action"`
}

const (
	contextRequest    = "request"
	contextFailedCall = "failed_call"
)

func loadProblems(path string) (map[string]problemEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entries map[string]problemEntry
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&entries); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%s: declares no problem types", path)
	}
	for code, entry := range entries {
		if err := validateProblem(path, code, entry); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func validateProblem(path, code string, entry problemEntry) error {
	if code == "" || strings.ContainsAny(code, " \t/") {
		return fmt.Errorf("%s: invalid problem code %q", path, code)
	}
	if strings.TrimSpace(entry.Title) == "" {
		return fmt.Errorf("%s: %s has no title", path, code)
	}
	if len(entry.Cases) == 0 {
		return fmt.Errorf("%s: %s has no cases", path, code)
	}
	seen := map[string]bool{}
	for i, c := range entry.Cases {
		switch c.Context {
		case contextRequest:
			if c.Status < 100 || c.Status > 599 {
				return fmt.Errorf("%s: %s case %d: request case needs a status", path, code, i+1)
			}
		case contextFailedCall:
			if c.Status != 0 {
				return fmt.Errorf("%s: %s case %d: failed_call case must not carry a status", path, code, i+1)
			}
		default:
			return fmt.Errorf("%s: %s case %d: unknown context %q", path, code, i+1, c.Context)
		}
		if seen[c.Context] {
			return fmt.Errorf("%s: %s repeats the %s context", path, code, c.Context)
		}
		seen[c.Context] = true
		if strings.TrimSpace(c.Meaning) == "" {
			return fmt.Errorf("%s: %s case %d has no meaning", path, code, i+1)
		}
		if strings.TrimSpace(c.Action) == "" {
			return fmt.Errorf("%s: %s case %d has no action", path, code, i+1)
		}
	}
	return nil
}

// generateProblems writes one page per registry code plus an index. It owns
// its output tree: a page for a removed code must not survive a regeneration.
func generateProblems(entries map[string]problemEntry, dir string) error {
	pages := map[string][]byte{"index.md": renderProblemsIndex(entries)}
	for _, code := range sortedKeys(entries) {
		pages[code+".md"] = renderProblemPage(code, entries[code])
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range sortedKeys(pages) {
		if err := os.WriteFile(filepath.Join(dir, name), pages[name], 0o644); err != nil {
			return err
		}
	}
	return nil
}

func renderProblemsIndex(entries map[string]problemEntry) []byte {
	var b strings.Builder
	writeHeading(&b, 1, "Problem types", "")
	fmt.Fprintf(&b, "Every Gearbox problem `type` URI has the form `%s/<code>`, where `<code>` is one of the suffixes below. Each code has a page describing what the caller sees and what to do.\n\n", problemBaseURI)
	b.WriteString("A code can appear in two contexts: an HTTP refusal carries it in an `application/problem+json` response, and a `failed` Call carries it in the embedded `error` problem while answering `200`.\n\n")

	var requestRows = [][]string{{"Code", "Status", "Title"}}
	var failedRows = [][]string{{"Code", "Title"}}
	for _, code := range sortedKeys(entries) {
		entry := entries[code]
		if c, ok := caseFor(entry, contextRequest); ok {
			requestRows = append(requestRows, []string{
				fmt.Sprintf("[`%s`](%s.md)", code, code),
				fmt.Sprintf("`%d`", c.Status),
				cell(entry.Title),
			})
		}
		if _, ok := caseFor(entry, contextFailedCall); ok {
			failedRows = append(failedRows, []string{
				fmt.Sprintf("[`%s`](%s.md)", code, code),
				cell(entry.Title),
			})
		}
	}

	writeHeading(&b, 2, "HTTP responses", "")
	writeTable(&b, requestRows)
	writeHeading(&b, 2, "Failed Calls", "")
	writeTable(&b, failedRows)
	b.WriteString("See [Errors and problem types](../concepts/errors.md) and the [API reference](../reference/api/problems.md).\n")
	return []byte(b.String())
}

func renderProblemPage(code string, entry problemEntry) []byte {
	var b strings.Builder
	writeHeading(&b, 1, entry.Title, "")
	fmt.Fprintf(&b, "**Problem type URI:** `%s/%s`\n\n", problemBaseURI, code)

	if c, ok := caseFor(entry, contextRequest); ok {
		writeHeading(&b, 2, "HTTP response", "")
		fmt.Fprintf(&b, "**Status:** `%d`\n\n", c.Status)
		writeParagraph(&b, c.Meaning)
		fmt.Fprintf(&b, "**What to do:** %s\n\n", c.Action)
	}
	if c, ok := caseFor(entry, contextFailedCall); ok {
		writeHeading(&b, 2, "Failed Call", "")
		writeParagraph(&b, c.Meaning)
		fmt.Fprintf(&b, "**What to do:** %s\n\n", c.Action)
	}

	writeHeading(&b, 2, "Retry behaviour", "")
	_, failedCall := caseFor(entry, contextFailedCall)
	if verdict, ok := retry.Lookup(code); ok {
		prefix := "The Go and Python clients"
		if failedCall {
			prefix = "For the HTTP response, the Go and Python clients"
		}
		if verdict.Automatic {
			fmt.Fprintf(&b, "%s retry this problem automatically — %s.\n\n", prefix, verdict.Why)
		} else {
			fmt.Fprintf(&b, "%s do not retry this problem automatically — %s.\n\n", prefix, verdict.Why)
		}
		if failedCall {
			writeParagraph(&b, failedCallRetry)
		}
	} else if failedCall {
		writeParagraph(&b, failedCallRetry)
	} else {
		b.WriteString("The clients' retry classification is not listed for this problem type; the status-based rules are in [Errors and problem types](../concepts/errors.md).\n\n")
	}

	b.WriteString("See [Errors and problem types](../concepts/errors.md) and the [API reference](../reference/api/problems.md).\n")
	return []byte(b.String())
}

// failedCallRetry is the retry guidance for a failed Call, which is not an HTTP
// error and is never retried automatically by the clients.
const failedCallRetry = "A failed Call is terminal and the Go and Python clients do not retry it automatically. Follow **What to do** above before submitting another Call with a new idempotency key."

func caseFor(entry problemEntry, context string) (problemCase, bool) {
	for _, c := range entry.Cases {
		if c.Context == context {
			return c, true
		}
	}
	return problemCase{}, false
}
