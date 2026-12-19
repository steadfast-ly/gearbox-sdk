package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/steadfast-ly/gearbox-sdk/internal/retry"
)

// group is one reference page. The contract declares no tags, so operations
// are grouped by the resource their path names.
type group struct {
	Key         string
	Title       string
	File        string
	Description string
}

var groups = []group{
	{"calls", "Calls", "calls.md", "Accept a Call, read and list Calls, cancel one, and replace one Call's supplied credentials."},
	{"sessions", "Sessions", "sessions.md", "Read a Session's counts and charge, page its Calls, and cancel them."},
	{"usage", "Usage", "usage.md", "Read the Caller's cost and token totals per UTC day."},
	{"aliases", "Aliases", "aliases.md", "Read the Aliases, Selectors and explicit targets the Caller may call."},
	{"credentials", "Credentials", "credentials.md", "Store a Caller-scoped provider credential for queued and waiting Calls."},
}

// operatorProblemTypes are declared on the shared 400 and 401 responses, so
// they appear on every Caller operation's response list too. They are only
// emitted by /v1/operator/* and are not part of the Caller reference.
// `operator_not_console` stays: a Caller that presents the attribution headers
// on any route is answered 403 with it, so it is Caller-reachable.
var operatorProblemTypes = map[string]bool{
	"operator_header_invalid": true,
	"operator_required":       true,
}

// exampleOverrides supplies values a schema's `required` list cannot demand.
// The server refuses a text block whose `text` is empty even though only `type`
// is required, so the example fills it. The table is keyed by component schema
// name, and the tests assert that every key names a declared schema and that
// every generated body validates.
var exampleOverrides = map[string]func(map[string]any){
	"ContentBlock": func(block map[string]any) {
		if block["type"] == "text" {
			block["text"] = "<string>"
		}
	},
}

type renderer struct {
	doc          *document
	res          *resolver
	problems     map[string]*problemInfo
	problemOrder []string
}

type problemInfo struct {
	Statuses []int
	Text     string
	status   int
}

type operationRef struct {
	Method string
	Path   string
	Op     *operation
	Params []*parameter
}

func generate(doc *document, dir string) error {
	res := &resolver{doc: doc}
	r := &renderer{doc: doc, res: res}

	byGroup, err := r.operationsByGroup()
	if err != nil {
		return err
	}

	pages := map[string][]byte{
		"index.md":    r.renderIndex(byGroup),
		"schemas.md":  r.renderSchemas(),
		"problems.md": r.renderProblems(),
	}
	for _, g := range groups {
		pages[g.File] = r.renderGroup(g, byGroup[g.Key])
	}
	if res.err != nil {
		return res.err
	}

	// Replace the generator's whole tree: a page or example from a removed
	// operation must not survive in the published output.
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	names := sortedKeys(pages)
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), pages[name], 0o644); err != nil {
			return err
		}
	}
	if err := r.writeExamples(dir, byGroup); err != nil {
		return err
	}
	return res.err
}

// writeExamples exports every operation's request-body example as JSON. A live
// contract test can POST the file without extracting it from a page.
func (r *renderer) writeExamples(dir string, byGroup map[string][]operationRef) error {
	examples := filepath.Join(dir, "examples")
	if err := os.MkdirAll(examples, 0o755); err != nil {
		return err
	}
	for _, g := range groups {
		for _, op := range byGroup[g.Key] {
			if op.Op.RequestBody == nil {
				continue
			}
			media := op.Op.RequestBody.Content["application/json"]
			if media == nil || media.Schema == nil {
				continue
			}
			value := r.exampleValue(media.Schema, 0)
			if value == nil {
				continue
			}
			data, err := marshalExample(value)
			if err != nil {
				return err
			}
			name := filepath.Join(examples, op.Op.OperationID+".json")
			if err := os.WriteFile(name, data, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *renderer) operationsByGroup() (map[string][]operationRef, error) {
	byGroup := map[string][]operationRef{}
	for _, path := range sortedKeys(r.doc.Paths) {
		item := r.doc.Paths[path]
		for _, m := range item.methods() {
			if m.op == nil || strings.HasPrefix(path, "/v1/operator/") {
				continue
			}
			key, err := groupKey(path)
			if err != nil {
				return nil, err
			}
			params := make([]*parameter, 0, len(item.Parameters)+len(m.op.Parameters))
			for _, p := range append(append([]*parameter{}, item.Parameters...), m.op.Parameters...) {
				if resolved := r.res.parameter(p); resolved != nil {
					params = append(params, resolved)
				}
			}
			byGroup[key] = append(byGroup[key], operationRef{m.method, path, m.op, params})
		}
	}
	for key := range byGroup {
		ops := byGroup[key]
		sort.SliceStable(ops, func(i, j int) bool {
			if ops[i].Path != ops[j].Path {
				return ops[i].Path < ops[j].Path
			}
			return methodRank(ops[i].Method) < methodRank(ops[j].Method)
		})
		byGroup[key] = ops
	}
	return byGroup, nil
}

func groupKey(path string) (string, error) {
	switch {
	case path == "/v1/calls" || strings.HasPrefix(path, "/v1/calls/"):
		return "calls", nil
	case strings.HasPrefix(path, "/v1/sessions/"):
		return "sessions", nil
	case path == "/v1/usage":
		return "usage", nil
	case path == "/v1/aliases":
		return "aliases", nil
	case strings.HasPrefix(path, "/v1/credentials/"):
		return "credentials", nil
	}
	return "", fmt.Errorf("path %s belongs to no reference group; add one to tools/docsgen/render.go", path)
}

func methodRank(method string) int {
	switch method {
	case "GET":
		return 0
	case "POST":
		return 1
	case "PUT":
		return 2
	case "DELETE":
		return 3
	case "PATCH":
		return 4
	case "HEAD":
		return 5
	default:
		return 6
	}
}

func (r *renderer) renderGroup(g group, ops []operationRef) []byte {
	var b strings.Builder
	writeHeading(&b, 1, g.Title, "")
	writeParagraph(&b, g.Description)
	for _, op := range ops {
		r.writeOperation(&b, op)
	}
	return []byte(b.String())
}

func (r *renderer) renderIndex(byGroup map[string][]operationRef) []byte {
	var b strings.Builder
	writeHeading(&b, 1, "API reference", "")
	b.WriteString("Generated from [`api/openapi.yaml`](../spec.md) by `tools/docsgen` when the site is built. Do not edit these pages.\n\n")
	fmt.Fprintf(&b, "**Contract version** `%s` · **OpenAPI** `%s`\n\n", r.doc.Info.Version, r.doc.OpenAPI)
	b.WriteString("Examples use placeholders such as `<string>`; replace them with real values.\n\n")
	writeParagraph(&b, r.doc.Info.Description)

	writeHeading(&b, 2, "Operations", "")
	rows := [][]string{{"Group", "Operations"}}
	for _, g := range groups {
		var ops []string
		for _, op := range byGroup[g.Key] {
			ops = append(ops, fmt.Sprintf("`%s %s`", op.Method, op.Path))
		}
		rows = append(rows, []string{fmt.Sprintf("[%s](%s)", g.Title, g.File), strings.Join(ops, ", ")})
	}
	writeTable(&b, rows)

	writeHeading(&b, 2, "Operator endpoints", "")
	b.WriteString("The contract also declares `/v1/operator/*` endpoints for Gearbox's console; they are not part of the Caller API and are not documented here.\n\n")

	writeHeading(&b, 2, "Other pages", "")
	b.WriteString("- [Schemas](schemas.md) — the schemas the Caller API uses, plus the webhook payload.\n")
	b.WriteString("- [Problem types](problems.md) — the Caller API's problem `type` values, the statuses that carry them, and whether the clients retry them.\n")
	return []byte(b.String())
}

func (r *renderer) writeOperation(b *strings.Builder, op operationRef) {
	writeHeading(b, 2, strings.TrimSuffix(op.Op.Summary, "."), op.Op.OperationID)
	fmt.Fprintf(b, "`%s %s` · `%s`\n\n", op.Method, op.Path, op.Op.OperationID)
	writeParagraph(b, op.Op.Description)
	r.writeParameters(b, op)
	r.writeRequestBody(b, op)
	r.writeResponses(b, op)
	r.writeExample(b, op)
}

func (r *renderer) writeParameters(b *strings.Builder, op operationRef) {
	if len(op.Params) == 0 {
		return
	}
	writeHeading(b, 3, "Parameters", "params-"+op.Op.OperationID)
	rows := [][]string{{"Name", "In", "Required", "Type", "Description"}}
	for _, p := range op.Params {
		rows = append(rows, []string{
			"`" + p.Name + "`",
			p.In,
			yesNo(p.Required),
			cell(r.typeCell(p.Schema)),
			cell(p.Description),
		})
	}
	writeTable(b, rows)
}

func (r *renderer) writeRequestBody(b *strings.Builder, op operationRef) {
	if op.Op.RequestBody == nil {
		return
	}
	media := op.Op.RequestBody.Content["application/json"]
	if media == nil {
		return
	}
	writeHeading(b, 3, "Request body", "body-"+op.Op.OperationID)
	if media.Schema != nil && media.Schema.Ref != "" {
		name := schemaName(media.Schema.Ref)
		fmt.Fprintf(b, "Schema: [%s](schemas.md#schema-%s).\n\n", name, name)
	}
	target := r.res.schema(media.Schema)
	switch {
	case target != nil && target.Properties != nil && len(target.Properties.Order) > 0:
		variant := hasInlineUnion(target)
		header := []string{"Field", "Type", "Required", "Description"}
		if variant {
			header = append(header, "Variant")
		}
		rows := [][]string{header}
		for _, name := range target.Properties.Order {
			prop := target.Properties.Map[name]
			row := []string{
				"`" + name + "`",
				cell(r.typeCell(prop)),
				yesNo(contains(target.Required, name)),
				cell(prop.Description),
			}
			if variant {
				row = append(row, "")
			}
			rows = append(rows, row)
			for _, child := range r.fieldRows(prop, name, "", 1) {
				if !variant {
					child = child[:4]
				}
				rows = append(rows, child)
			}
		}
		writeTable(b, rows)
	case target != nil:
		fmt.Fprintf(b, "Type: %s.\n\n", r.typeCell(target))
	}
	if target != nil && target.AdditionalProperties != nil &&
		!target.AdditionalProperties.Allowed && target.AdditionalProperties.Schema == nil {
		b.WriteString("Unknown members are refused with `400 request_invalid`.\n\n")
	}
}

func (r *renderer) writeResponses(b *strings.Builder, op operationRef) {
	writeHeading(b, 3, "Responses", "responses-"+op.Op.OperationID)
	rows := [][]string{{"Status", "Body", "Problem types", "Description"}}
	for _, code := range sortedStatuses(op.Op.Responses) {
		resp := r.res.response(op.Op.Responses[code])
		if resp == nil {
			continue
		}
		desc := resp.Description
		if len(resp.Headers) > 0 {
			names := sortedKeys(resp.Headers)
			for i, name := range names {
				names[i] = "`" + name + "`"
			}
			desc = strings.TrimSpace(desc) + " Headers: " + strings.Join(names, ", ") + "."
		}
		rows = append(rows, []string{
			code,
			r.bodyCell(resp.Content),
			r.problemCell(resp.ProblemTypes),
			cell(desc),
		})
	}
	writeTable(b, rows)
}

func (r *renderer) bodyCell(content map[string]*mediaType) string {
	if media := content["application/json"]; media != nil {
		if media.Schema == nil {
			return "—"
		}
		if media.Schema.Ref != "" {
			name := schemaName(media.Schema.Ref)
			return fmt.Sprintf("[%s](schemas.md#schema-%s)", name, name)
		}
		return cell(r.typeCell(media.Schema))
	}
	if content["application/problem+json"] != nil {
		return "[Problem](schemas.md#schema-Problem)"
	}
	return "—"
}

func (r *renderer) problemCell(types []string) string {
	links := make([]string, 0, len(types))
	for _, t := range types {
		if operatorProblemTypes[t] {
			continue
		}
		links = append(links, fmt.Sprintf("[`%s`](problems.md#type-%s)", t, t))
	}
	if len(links) == 0 {
		return "—"
	}
	return strings.Join(links, ", ")
}

func (r *renderer) writeExample(b *strings.Builder, op operationRef) {
	writeHeading(b, 3, "Example", "example-"+op.Op.OperationID)
	b.WriteString("Values in angle brackets are placeholders; replace them with real values.\n\n")
	b.WriteString("```sh\n")
	b.WriteString(r.curl(op, nil, false))
	b.WriteString("\n```\n\n")
	if hasHeader(op, "Idempotency-Key") {
		b.WriteString("`KEY` is generated once. Rerun only the curl line to retry the same Call; a new `KEY` means a new Call.\n\n")
	}
	if hasQuery(op, "content") {
		writeHeading(b, 3, "Content read", "example-"+op.Op.OperationID+"-content")
		b.WriteString("Values in angle brackets are placeholders; replace them with real values.\n\n")
		b.WriteString("```sh\n")
		b.WriteString(r.curl(op, map[string]string{"content": "true"}, true))
		b.WriteString("\n```\n\n")
	}
}

func (r *renderer) curl(op operationRef, query map[string]string, contentRead bool) string {
	url := "https://gearbox.example.com" + op.Path
	for _, p := range op.Params {
		if p.In == "path" {
			url = strings.ReplaceAll(url, "{"+p.Name+"}", pathValue(p))
		}
	}
	var values []string
	for _, p := range op.Params {
		if p.In != "query" {
			continue
		}
		if value, ok := query[p.Name]; ok {
			values = append(values, p.Name+"="+value)
		} else if p.Required {
			values = append(values, p.Name+"="+queryPlaceholder(p))
		}
	}
	if len(values) > 0 {
		url += "?" + strings.Join(values, "&")
	}

	lines := []string{fmt.Sprintf("curl -X %s '%s'", op.Method, url)}
	lines = append(lines, "  -H \"Authorization: Bearer $TOKEN\"")
	for _, p := range op.Params {
		if p.In != "header" {
			continue
		}
		// The header is ignored without ?content=true, so the metadata example
		// must not send it; the content-read example does.
		if p.Name == "On-Behalf-Of" && !contentRead {
			continue
		}
		if p.Name == "Idempotency-Key" {
			lines = append(lines, fmt.Sprintf("  -H \"%s: %s\"", p.Name, headerValue(op, p.Name)))
			continue
		}
		lines = append(lines, fmt.Sprintf("  -H '%s: %s'", p.Name, headerValue(op, p.Name)))
	}
	if op.Op.RequestBody != nil {
		if media := op.Op.RequestBody.Content["application/json"]; media != nil {
			lines = append(lines, "  -H 'Content-Type: application/json'")
			if body := r.exampleJSON(media.Schema); body != "" {
				lines = append(lines, "  -d '"+body+"'")
			}
		}
	}
	command := strings.Join(lines, " \\\n")
	if hasHeader(op, "Idempotency-Key") {
		return "KEY=$(uuidgen)\n" + command
	}
	return command
}

func (r *renderer) exampleJSON(s *schema) string {
	data, err := marshalExample(r.exampleValue(s, 0))
	if err != nil {
		return ""
	}
	return string(data)
}

func marshalExample(value any) ([]byte, error) {
	if value == nil {
		return nil, nil
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func hasHeader(op operationRef, name string) bool {
	for _, p := range op.Params {
		if p.In == "header" && p.Name == name {
			return true
		}
	}
	return false
}

func hasQuery(op operationRef, name string) bool {
	for _, p := range op.Params {
		if p.In == "query" && p.Name == name {
			return true
		}
	}
	return false
}

func queryPlaceholder(p *parameter) string {
	if p.Schema != nil {
		switch p.Schema.Type {
		case "boolean":
			return "true"
		case "integer":
			return "1"
		}
	}
	return "value"
}

func (r *renderer) exampleValue(s *schema, depth int) any {
	if s == nil || depth > 5 {
		return nil
	}
	name := ""
	if s.Ref != "" {
		name = schemaName(s.Ref)
	}
	target := r.res.schema(s)
	if target == nil {
		return nil
	}
	switch {
	case len(target.OpenEnum) > 0:
		return target.OpenEnum[0]
	case len(target.Enum) > 0:
		return target.Enum[0]
	case len(target.OneOf) > 0:
		return r.exampleValue(target.OneOf[0], depth+1)
	case len(target.AnyOf) > 0:
		return r.exampleValue(target.AnyOf[0], depth+1)
	}
	switch target.Type {
	case "string":
		switch target.Format {
		case "uuid":
			return "11111111-1111-4111-8111-111111111111"
		case "date-time":
			return "2026-01-01T00:00:00Z"
		case "date":
			return "2026-01-01"
		case "uri-reference":
			return "/v1/calls/11111111-1111-4111-8111-111111111111"
		}
		return "<string>"
	case "integer", "number":
		if target.Minimum != nil {
			return numberValue(*target.Minimum)
		}
		return 0
	case "boolean":
		return false
	case "array":
		if target.Items == nil {
			return []any{}
		}
		return []any{r.exampleValue(target.Items, depth+1)}
	case "object", "":
		if target.Properties == nil || len(target.Properties.Map) == 0 {
			return map[string]any{}
		}
		out := map[string]any{}
		for _, field := range target.Required {
			prop, ok := target.Properties.Map[field]
			if !ok {
				continue
			}
			if value := r.exampleValue(prop, depth+1); value != nil {
				out[field] = value
			}
		}
		if override, ok := exampleOverrides[name]; ok {
			override(out)
		}
		return out
	}
	return nil
}

func (r *renderer) typeCell(s *schema) string {
	if s == nil {
		return "any JSON value"
	}
	if s.Ref != "" {
		name := schemaName(s.Ref)
		return fmt.Sprintf("[%s](schemas.md#schema-%s)", name, name)
	}
	switch {
	case len(s.OpenEnum) > 0:
		return "string, one of " + enumList(s.OpenEnum) + " (OPEN)"
	case len(s.Enum) > 0:
		return "one of " + enumList(s.Enum)
	case len(s.AllOf) > 0:
		return r.typeCell(r.mergedAllOf(s))
	case len(s.OneOf) > 0:
		parts := make([]string, 0, len(s.OneOf))
		for _, alt := range s.OneOf {
			parts = append(parts, r.alternative(alt))
		}
		return "one of " + strings.Join(parts, " or ")
	case len(s.AnyOf) > 0:
		parts := make([]string, 0, len(s.AnyOf))
		for _, alt := range s.AnyOf {
			parts = append(parts, r.alternative(alt))
		}
		return "one of " + strings.Join(parts, " or ")
	case s.Type == "array":
		return r.arrayCell(s)
	case s.Type == "object" || s.Type == "":
		if s.Properties != nil && len(s.Properties.Order) > 0 {
			return "object" + r.constraints(s)
		}
		if s.Type == "object" && s.AdditionalProperties != nil {
			if s.AdditionalProperties.Schema != nil {
				return "map of " + r.typeCell(s.AdditionalProperties.Schema)
			}
			if s.AdditionalProperties.Allowed {
				return "map of any JSON value"
			}
			return "object"
		}
		if s.Type == "object" {
			return "object" + r.constraints(s)
		}
		return "any JSON value"
	}
	base := s.Type
	if s.Format != "" {
		base += " (" + s.Format + ")"
	}
	return base + r.constraints(s)
}

func (r *renderer) arrayCell(s *schema) string {
	if s.Items == nil {
		return "array" + r.constraints(s)
	}
	items := s.Items
	item := r.typeCell(items)
	if items.Ref == "" && len(items.OneOf) == 0 && len(items.AnyOf) == 0 && len(items.Enum) == 0 && len(items.OpenEnum) == 0 {
		bare := *items
		bare.MinLength, bare.MaxLength = nil, nil
		bare.Minimum, bare.Maximum = nil, nil
		bare.MinItems, bare.MaxItems = nil, nil
		bare.Pattern, bare.Default = "", nil
		item = r.typeCell(&bare)
		if parts := r.constraintParts(items); len(parts) > 0 {
			item += " (each " + strings.Join(parts, ", ") + ")"
		}
	}
	return "array of " + item + r.constraints(s)
}

func (r *renderer) alternative(s *schema) string {
	if s == nil {
		return "any JSON value"
	}
	if s.Ref != "" {
		return r.typeCell(s)
	}
	if len(s.OpenEnum) > 0 {
		return enumList(s.OpenEnum) + " (OPEN)"
	}
	if len(s.Enum) > 0 {
		return enumList(s.Enum)
	}
	if s.Properties != nil && len(s.Properties.Order) > 0 {
		members := make([]string, 0, len(s.Properties.Order))
		for _, name := range s.Properties.Order {
			prop := s.Properties.Map[name]
			member := "`" + name + "`: " + r.typeCell(prop)
			if contains(s.Required, name) {
				member += " (required)"
			}
			if prop.Description != "" {
				member += " — " + cell(prop.Description)
			}
			members = append(members, member)
		}
		return "{" + strings.Join(members, ", ") + "}"
	}
	return r.typeCell(s)
}

// hasInlineUnion reports whether a schema has an inline union branch with
// members that the table must show as separate groups.
func hasInlineUnion(s *schema) bool {
	if s == nil || s.Ref != "" {
		return false
	}
	for _, branch := range append(append([]*schema{}, s.OneOf...), s.AnyOf...) {
		if branch != nil && branch.Ref == "" && branch.Properties != nil && len(branch.Properties.Order) > 0 {
			return true
		}
	}
	if s.Properties != nil {
		for _, name := range s.Properties.Order {
			if hasInlineUnion(s.Properties.Map[name]) {
				return true
			}
		}
	}
	if s.Items != nil && hasInlineUnion(s.Items) {
		return true
	}
	return false
}

// mergedAllOf returns an allOf schema with its members' properties and
// required fields merged, following member references.
func (r *renderer) mergedAllOf(s *schema) *schema {
	merged := &schema{
		Description:          s.Description,
		AdditionalProperties: s.AdditionalProperties,
	}
	properties := &orderedSchemas{Map: map[string]*schema{}}
	seenRequired := map[string]bool{}
	for _, name := range s.Required {
		seenRequired[name] = true
		merged.Required = append(merged.Required, name)
	}
	if s.Properties != nil {
		for _, name := range s.Properties.Order {
			properties.Order = append(properties.Order, name)
			properties.Map[name] = s.Properties.Map[name]
		}
	}
	var add func(*schema)
	add = func(member *schema) {
		member = r.res.schema(member)
		if member == nil {
			return
		}
		for _, sub := range member.AllOf {
			add(sub)
		}
		if member.Properties != nil {
			for _, name := range member.Properties.Order {
				if _, ok := properties.Map[name]; !ok {
					properties.Order = append(properties.Order, name)
				}
				properties.Map[name] = member.Properties.Map[name]
			}
		}
		for _, name := range member.Required {
			if !seenRequired[name] {
				seenRequired[name] = true
				merged.Required = append(merged.Required, name)
			}
		}
		if merged.AdditionalProperties == nil {
			merged.AdditionalProperties = member.AdditionalProperties
		}
	}
	for _, member := range s.AllOf {
		add(member)
	}
	if len(properties.Order) > 0 {
		merged.Properties = properties
	}
	return merged
}

// fieldRows renders a schema's inline members. A referenced schema is
// documented on its own page, so it is not expanded here; inline objects and
// union branches are, with their types, constraints, required flags and
// descriptions. A union branch is its own group, labelled in the Variant
// column, and its members are never merged with another branch's.
func (r *renderer) fieldRows(s *schema, prefix, variant string, depth int) [][]string {
	if s == nil || depth > 3 || s.Ref != "" {
		return nil
	}
	var rows [][]string
	if s.Properties != nil && len(s.Properties.Order) > 0 {
		for _, name := range s.Properties.Order {
			label := name
			if prefix != "" {
				label = prefix + "." + name
			}
			prop := s.Properties.Map[name]
			rows = append(rows, []string{
				"`" + label + "`",
				cell(r.typeCell(prop)),
				yesNo(contains(s.Required, name)),
				cell(prop.Description),
				variant,
			})
			rows = append(rows, r.fieldRows(prop, label, variant, depth+1)...)
		}
		return rows
	}
	branches := s.OneOf
	if len(branches) == 0 {
		branches = s.AnyOf
	}
	for i, branch := range branches {
		rows = append(rows, r.fieldRows(branch, prefix, branchLabel(prefix, branch, i), depth+1)...)
	}
	if s.Type == "array" && s.Items != nil {
		rows = append(rows, r.fieldRows(s.Items, prefix+"[]", variant, depth+1)...)
	}
	return rows
}

// branchLabel names one union branch: its single-value discriminator when it
// has one, otherwise its position in the union.
func branchLabel(prefix string, branch *schema, index int) string {
	if branch != nil && branch.Properties != nil {
		for _, name := range branch.Properties.Order {
			prop := branch.Properties.Map[name]
			if len(prop.Enum) == 1 {
				return fmt.Sprintf("%s=%v", name, prop.Enum[0])
			}
		}
	}
	return fmt.Sprintf("%s one of %d", prefix, index+1)
}

func (r *renderer) constraintParts(s *schema) []string {
	var parts []string
	switch {
	case s.MinLength != nil && s.MaxLength != nil:
		parts = append(parts, fmt.Sprintf("%d–%d characters", *s.MinLength, *s.MaxLength))
	case s.MinLength != nil:
		parts = append(parts, fmt.Sprintf("at least %d %s", *s.MinLength, plural(*s.MinLength, "character")))
	case s.MaxLength != nil:
		parts = append(parts, fmt.Sprintf("at most %d %s", *s.MaxLength, plural(*s.MaxLength, "character")))
	}
	switch {
	case s.Minimum != nil && s.Maximum != nil:
		parts = append(parts, "between "+number(*s.Minimum)+" and "+number(*s.Maximum))
	case s.Minimum != nil:
		parts = append(parts, "at least "+number(*s.Minimum))
	case s.Maximum != nil:
		parts = append(parts, "at most "+number(*s.Maximum))
	}
	if s.MinItems != nil {
		parts = append(parts, fmt.Sprintf("at least %d %s", *s.MinItems, plural(*s.MinItems, "item")))
	}
	if s.MaxItems != nil {
		parts = append(parts, fmt.Sprintf("at most %d %s", *s.MaxItems, plural(*s.MaxItems, "item")))
	}
	if s.Pattern != "" {
		parts = append(parts, "pattern `"+s.Pattern+"`")
	}
	if s.Default != nil {
		parts = append(parts, "default "+literal(s.Default))
	}
	return parts
}

func (r *renderer) constraints(s *schema) string {
	parts := r.constraintParts(s)
	if len(parts) == 0 {
		return ""
	}
	return " — " + strings.Join(parts, ", ")
}

func plural(count int, word string) string {
	if count == 1 {
		return word
	}
	return word + "s"
}

func (r *renderer) renderSchemas() []byte {
	var b strings.Builder
	writeHeading(&b, 1, "Schemas", "")
	b.WriteString("Every schema the Caller API uses, plus the webhook payload. Operation pages link here for a body, a response or a nested type.\n\n")
	reachable := r.callerSchemas()
	for _, name := range sortedKeys(reachable) {
		writeHeading(&b, 2, name, "schema-"+name)
		r.writeSchema(&b, r.doc.Components.Schemas[name])
	}
	return []byte(b.String())
}

// callerSchemas is the set of component schemas reachable from the Caller
// operations. The webhook payload is public but no operation references it, so
// it is included explicitly. Operator-only schemas are not rendered.
func (r *renderer) callerSchemas() map[string]bool {
	reachable := map[string]bool{}
	var walk func(*schema)
	walk = func(s *schema) {
		if s == nil {
			return
		}
		if s.Ref != "" {
			name := schemaName(s.Ref)
			if reachable[name] {
				return
			}
			target, ok := r.doc.Components.Schemas[name]
			if !ok {
				r.res.fail("schema %q is referenced but not declared", name)
				return
			}
			reachable[name] = true
			walk(target)
			return
		}
		if s.Properties != nil {
			for _, name := range s.Properties.Order {
				walk(s.Properties.Map[name])
			}
		}
		walk(s.Items)
		for _, alt := range s.OneOf {
			walk(alt)
		}
		for _, alt := range s.AnyOf {
			walk(alt)
		}
		for _, alt := range s.AllOf {
			walk(alt)
		}
		if s.AdditionalProperties != nil {
			walk(s.AdditionalProperties.Schema)
		}
	}
	for _, path := range sortedKeys(r.doc.Paths) {
		if strings.HasPrefix(path, "/v1/operator/") {
			continue
		}
		item := r.doc.Paths[path]
		for _, m := range item.methods() {
			if m.op == nil {
				continue
			}
			for _, p := range append(append([]*parameter{}, item.Parameters...), m.op.Parameters...) {
				if resolved := r.res.parameter(p); resolved != nil {
					walk(resolved.Schema)
				}
			}
			if m.op.RequestBody != nil {
				for _, media := range m.op.RequestBody.Content {
					walk(media.Schema)
				}
			}
			for _, resp := range m.op.Responses {
				resolved := r.res.response(resp)
				if resolved == nil {
					continue
				}
				for _, media := range resolved.Content {
					walk(media.Schema)
				}
			}
		}
	}
	for _, item := range r.doc.Webhooks {
		for _, m := range item.methods() {
			if m.op == nil {
				continue
			}
			if m.op.RequestBody != nil {
				for _, media := range m.op.RequestBody.Content {
					walk(media.Schema)
				}
			}
			for _, resp := range m.op.Responses {
				resolved := r.res.response(resp)
				if resolved == nil {
					continue
				}
				for _, media := range resolved.Content {
					walk(media.Schema)
				}
			}
		}
	}
	return reachable
}

func (r *renderer) writeSchema(b *strings.Builder, s *schema) {
	if s.Ref != "" {
		name := schemaName(s.Ref)
		fmt.Fprintf(b, "Alias of [%s](schemas.md#schema-%s).\n\n", name, name)
		return
	}
	writeParagraph(b, s.Description)
	if len(s.AllOf) > 0 {
		s = r.mergedAllOf(s)
		s.Description = ""
	}
	if len(s.OneOf) > 0 {
		b.WriteString("One of:\n\n")
		for _, alt := range s.OneOf {
			line := "- " + r.alternative(alt)
			if alt.Description != "" {
				line += " — " + cell(alt.Description)
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}
	if s.Properties != nil && len(s.Properties.Order) > 0 {
		variant := hasInlineUnion(s)
		header := []string{"Property", "Type", "Required", "Description"}
		if variant {
			header = append(header, "Variant")
		}
		rows := [][]string{header}
		for _, name := range s.Properties.Order {
			prop := s.Properties.Map[name]
			row := []string{
				"`" + name + "`",
				cell(r.typeCell(prop)),
				yesNo(contains(s.Required, name)),
				cell(prop.Description),
			}
			if variant {
				row = append(row, "")
			}
			rows = append(rows, row)
			for _, child := range r.fieldRows(prop, name, "", 1) {
				if !variant {
					child = child[:4]
				}
				rows = append(rows, child)
			}
		}
		writeTable(b, rows)
	} else if len(s.OneOf) == 0 {
		fmt.Fprintf(b, "Type: %s.\n\n", r.typeCell(s))
	}
	if s.AdditionalProperties != nil {
		switch {
		case s.AdditionalProperties.Schema != nil:
			fmt.Fprintf(b, "Additional members: map of %s.\n\n", r.typeCell(s.AdditionalProperties.Schema))
		case s.AdditionalProperties.Allowed:
			b.WriteString("Additional members are allowed.\n\n")
		default:
			b.WriteString("Unknown members are refused.\n\n")
		}
	}
}

func (r *renderer) renderProblems() []byte {
	r.collectProblems()
	var b strings.Builder
	writeHeading(&b, 1, "Problem types", "")
	b.WriteString("Every error response is an [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem document (`application/problem+json`) with a stable `type` URI. Branch on `type`; `title` and `detail` are for humans.\n\n")
	b.WriteString("The table lists every `type` the Caller API's responses declare under `x-problem-types`, the statuses that carry it, and whether the Go and Python clients retry it automatically. A problem the clients return is still yours to handle.\n\n")
	rows := [][]string{{"Type", "Statuses", "Clients retry"}}
	for _, name := range r.problemOrder {
		info := r.problems[name]
		verdict, _ := retry.Lookup(name)
		automatic := "No"
		if verdict.Automatic {
			automatic = "Yes"
		}
		rows = append(rows, []string{
			fmt.Sprintf("[`%s`](../../problems/%s.md)", name, name),
			joinInts(info.Statuses),
			automatic,
		})
	}
	writeTable(&b, rows)

	for _, name := range r.problemOrder {
		info := r.problems[name]
		verdict, _ := retry.Lookup(name)
		writeHeading(&b, 2, "`"+name+"`", "type-"+name)
		fmt.Fprintf(&b, "**Statuses:** %s\n\n", joinInts(info.Statuses))
		if verdict.Automatic {
			fmt.Fprintf(&b, "**Clients retry:** yes — %s.\n\n", verdict.Why)
		} else {
			fmt.Fprintf(&b, "**Clients retry:** no — %s.\n\n", verdict.Why)
		}
		writeParagraph(&b, info.Text)
		fmt.Fprintf(&b, "See the [`%s` problem page](../../problems/%s.md) for what the caller sees and what to do.\n\n", name, name)
	}
	b.WriteString("A `failed` Call is not an HTTP error: it answers `200` with an embedded problem whose `type` is the failure code. See [Errors and problem types](../../concepts/errors.md).\n")
	return []byte(b.String())
}

func (r *renderer) collectProblems() { r.collectProblemsFor(false) }

// collectProblemsFor walks responses and records their problem types.
// includeOperator also walks `/v1/operator/*`; the public reference and its
// tests use the Caller-only set.
func (r *renderer) collectProblemsFor(includeOperator bool) {
	r.problems = map[string]*problemInfo{}
	for _, path := range sortedKeys(r.doc.Paths) {
		if !includeOperator && strings.HasPrefix(path, "/v1/operator/") {
			continue
		}
		for _, m := range r.doc.Paths[path].methods() {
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
					if !includeOperator && operatorProblemTypes[name] {
						continue
					}
					info := r.problems[name]
					if info == nil {
						info = &problemInfo{}
						r.problems[name] = info
					}
					if !containsInt(info.Statuses, status) {
						info.Statuses = append(info.Statuses, status)
					}
					if info.Text == "" || status < info.status {
						info.Text = resp.Description
						info.status = status
					}
				}
			}
		}
	}
	r.problemOrder = sortedKeys(r.problems)
	for _, name := range r.problemOrder {
		info := r.problems[name]
		sort.Ints(info.Statuses)
		if _, ok := retry.Lookup(name); !ok {
			r.res.fail("problem type %q has no entry in internal/retry/retryability.json", name)
		}
	}
}

// The rest is Markdown plumbing.

func writeHeading(b *strings.Builder, level int, text, id string) {
	fmt.Fprintf(b, "%s %s", strings.Repeat("#", level), text)
	if id != "" {
		fmt.Fprintf(b, " {: #%s }", id)
	}
	b.WriteString("\n\n")
}

func writeParagraph(b *strings.Builder, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	b.WriteString(text)
	b.WriteString("\n\n")
}

func writeTable(b *strings.Builder, rows [][]string) {
	if len(rows) == 0 {
		return
	}
	for i, row := range rows {
		b.WriteString("| ")
		b.WriteString(strings.Join(row, " | "))
		b.WriteString(" |\n")
		if i == 0 {
			for range row {
				b.WriteString("| --- ")
			}
			b.WriteString("|\n")
		}
	}
	b.WriteString("\n")
}

// cell makes a value safe inside a table cell.
func cell(text string) string {
	text = strings.ReplaceAll(text, "\r", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	text = strings.Join(strings.Fields(text), " ")
	return strings.ReplaceAll(text, "|", "\\|")
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func containsInt(values []int, want int) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func enumList(values []any) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, literal(value))
	}
	return strings.Join(parts, ", ")
}

func literal(value any) string {
	text, ok := value.(string)
	if !ok {
		data, _ := json.Marshal(value)
		return "`" + string(data) + "`"
	}
	if text == "" {
		return "`\"\"`"
	}
	return "`" + text + "`"
}

func number(value float64) string {
	if value == math.Trunc(value) {
		return strconv.FormatInt(int64(value), 10)
	}
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func numberValue(value float64) any {
	if value == math.Trunc(value) {
		return int64(value)
	}
	return value
}

func joinInts(values []int) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, strconv.Itoa(value))
	}
	return strings.Join(parts, ", ")
}

func sortedStatuses(responses map[string]*response) []string {
	keys := make([]string, 0, len(responses))
	for key := range responses {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		left, right := statusRank(keys[i]), statusRank(keys[j])
		if left != right {
			return left < right
		}
		return keys[i] < keys[j]
	})
	return keys
}

func statusRank(code string) int {
	value, err := strconv.Atoi(code)
	if err != nil {
		return 1000
	}
	return value
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func pathValue(p *parameter) string {
	if p.Schema != nil && p.Schema.Format == "uuid" {
		return "11111111-1111-4111-8111-111111111111"
	}
	switch p.Name {
	case "provider":
		return "anthropic"
	case "caller":
		return "example"
	}
	return "value"
}

func headerValue(op operationRef, name string) string {
	switch name {
	case "Idempotency-Key":
		return "$KEY"
	case "Gearbox-Credentials":
		// The Caller-scoped endpoint stores a credential whose TTL is its own
		// expiry, so an API key (which carries none) is refused there.
		if op.Op.OperationID == "putCallerCredential" {
			return `anthropic="<token>";type="federated"`
		}
		return `anthropic="sk-ant-example";type="api-key"`
	case "On-Behalf-Of":
		return "user-1"
	case "If-None-Match":
		return `"r1"`
	case "Operator-Subject":
		return "operator@example.com"
	case "Operator-Role":
		return "viewer"
	}
	return "value"
}
