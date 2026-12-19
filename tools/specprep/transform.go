// Package main prepares the vendored contract for oapi-codegen.
//
// Two shapes in the vendored document do not survive generation as they are.
// `x-open-enum` marks an enum the contract keeps open; oapi-codegen
// ignores the extension, so the member is typed as a plain string and the
// client loses the type, its constants and its helpers. An untyped
// `additionalProperties: true` schema means "any JSON value"; oapi-codegen
// reads it as an object and would refuse a scalar. The transform rewrites both
// into equivalent schemas and refuses anything it does not recognise, so a
// spec change cannot silently drop a constraint.
package main

import (
	"bytes"
	"fmt"
	"go/token"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// arrayEnumNames names an open enum that sits on an array's items. A direct
// property derives its name from the property; an item needs one decided.
var arrayEnumNames = map[string]string{
	"Attempt.cost_flags.items":  "AttemptCostFlag",
	"Call.flags.items":          "CallFlag",
	"ContentRead.parts.items":   "ContentReadPart",
	"ContentRead.sources.items": "ContentReadSource",
}

// enumAliases maps a field onto an existing named open enum whose members
// equal its own. Only these fields reuse a name; nothing is matched by value.
var enumAliases = map[string]string{
	"StreamAttemptStartEvent.purpose":  "AttemptPurpose",
	"StreamCallStartEvent.flags.items": "CallFlag",
	"StreamCallStartEvent.state":       "CallState",
	"StreamCallStateEvent.state":       "CallState",
	"StreamResetEvent.purpose":         "AttemptPurpose",
}

// oneOfBranchNames overrides the name derived from a branch's discriminating
// required property. The key is the union's Go name plus that property, or the
// union's Go name alone for a branch with no required property. The generated
// name is the union name plus the suffix.
var oneOfBranchNames = map[string]string{
	"ModelRef.family":       "Selector",
	"CallRequestToolChoice": "Mode",
	"StreamEvent.type":      "Unknown",
}

// Transform rewrites the document and returns it as YAML.
func Transform(data []byte) ([]byte, error) {
	doc, _, err := transform(data)
	if err != nil {
		return nil, err
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	return out, nil
}

// transform returns the rewritten document and the names of the open enum
// schemas it materialised, sorted.
func transform(data []byte) (map[string]any, []string, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse: %w", err)
	}

	t := &transformer{
		doc:           doc,
		schemas:       map[string]any{},
		values:        map[string][]string{},
		source:        map[string]string{},
		hoistedOneOfs: map[string]bool{},
	}
	if err := t.loadSchemas(); err != nil {
		return nil, nil, err
	}
	if err := t.hoistOneOfBranches(); err != nil {
		return nil, nil, err
	}
	if err := t.validateOneOfs(); err != nil {
		return nil, nil, err
	}
	if err := t.materialiseComponentEnums(); err != nil {
		return nil, nil, err
	}
	if err := t.replaceRemainingEnums(); err != nil {
		return nil, nil, err
	}
	if err := rewriteAnyJSON(doc, nil); err != nil {
		return nil, nil, err
	}
	return doc, sortedEnumNames(t.values), nil
}

type transformer struct {
	doc     map[string]any
	schemas map[string]any
	// values holds the members of every named open enum, so a later
	// occurrence can be matched to one.
	values map[string][]string
	// source records where each name came from, for a collision message.
	source map[string]string
	// hoistedOneOfs records the pointer path of every oneOf the transform
	// hoisted, so the whole-document pass can refuse the rest.
	hoistedOneOfs map[string]bool
}

func (t *transformer) loadSchemas() error {
	components, _ := t.doc["components"].(map[string]any)
	if components == nil {
		return fmt.Errorf("the document has no components")
	}
	schemas, _ := components["schemas"].(map[string]any)
	if schemas == nil {
		return fmt.Errorf("the document has no components.schemas")
	}
	t.schemas = schemas
	return nil
}

// hoistOneOfBranches turns every inline oneOf branch into a named component
// schema and replaces the branch with a $ref. oapi-codegen names a referenced
// branch after the component, so the branch name no longer depends on its
// position; a reordered oneOf produces the same Go names.
func (t *transformer) hoistOneOfBranches() error {
	for _, name := range sortedKeys(t.schemas) {
		schema, ok := t.schemas[name].(map[string]any)
		if !ok {
			continue
		}
		if err := t.hoistOneOfs(schema, name, []string{"components", "schemas", name}); err != nil {
			return err
		}
	}
	return nil
}

// hoistOneOfs walks one schema. base is the Go name of the schema or property
// that holds a oneOf; a property extends it with the property's Camel name.
func (t *transformer) hoistOneOfs(node map[string]any, base string, path []string) error {
	if raw, ok := node["oneOf"]; ok {
		t.hoistedOneOfs[pointer(append(append([]string{}, path...), "oneOf"))] = true
		branches, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("%s: oneOf is not a list", pointer(path))
		}
		for i, rawBranch := range branches {
			branch, ok := rawBranch.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: oneOf branch %d is not a mapping", pointer(path), i)
			}
			if _, ok := branch["$ref"]; ok {
				continue
			}
			name, err := t.oneOfBranchName(base, branch, path, i)
			if err != nil {
				return err
			}
			if _, taken := t.schemas[name]; taken {
				return fmt.Errorf("%s: oneOf branch %s collides with an existing schema", pointer(path), name)
			}
			t.schemas[name] = branch
			nameBranchEnum(name, branch)
			if err := t.hoistOneOfs(branch, name, []string{"components", "schemas", name}); err != nil {
				return err
			}
			branches[i] = map[string]any{"$ref": "#/components/schemas/" + name}
		}
		node["oneOf"] = branches
	}
	props, _ := node["properties"].(map[string]any)
	for _, prop := range sortedKeys(props) {
		child, ok := props[prop].(map[string]any)
		if !ok {
			continue
		}
		if err := t.hoistOneOfs(child, base+camel(prop), append(path, "properties", prop)); err != nil {
			return err
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		if err := t.hoistOneOfs(items, base+"Item", append(path, "items")); err != nil {
			return err
		}
	}
	return nil
}

func (t *transformer) oneOfBranchName(base string, branch map[string]any, path []string, index int) (string, error) {
	if prop, ok := discriminator(branch); ok {
		suffix, overridden := oneOfBranchNames[base+"."+prop]
		if !overridden {
			suffix = camel(prop)
		}
		return oneOfName(base+suffix, path, index)
	}
	if isStringEnum(branch) {
		suffix, ok := oneOfBranchNames[base]
		if !ok {
			return "", fmt.Errorf("%s: oneOf branch %d has no required property; add it to oneOfBranchNames", pointer(path), index)
		}
		return oneOfName(base+suffix, path, index)
	}
	return "", fmt.Errorf("%s: oneOf branch %d has no single required property and is not a string enum", pointer(path), index)
}

func oneOfName(name string, path []string, index int) (string, error) {
	if !token.IsIdentifier(name) {
		return "", fmt.Errorf("%s: oneOf branch %d name %q is not a Go identifier", pointer(path), index, name)
	}
	return name, nil
}

func discriminator(branch map[string]any) (string, bool) {
	props, _ := branch["properties"].(map[string]any)
	if typ, ok := props["type"].(map[string]any); ok {
		if value, ok := typ["const"].(string); ok && value != "" && hasRequired(branch, "type") {
			return value, true
		}
	}
	return singleRequired(branch)
}

func hasRequired(branch map[string]any, name string) bool {
	raw, _ := branch["required"].([]any)
	for _, value := range raw {
		if value == name {
			return true
		}
	}
	return false
}

func singleRequired(branch map[string]any) (string, bool) {
	raw, ok := branch["required"].([]any)
	if !ok || len(raw) != 1 {
		return "", false
	}
	prop, ok := raw[0].(string)
	return prop, ok && prop != ""
}

func isStringEnum(branch map[string]any) bool {
	if branch["type"] != "string" {
		return false
	}
	_, ok := branch["enum"]
	return ok
}

// nameBranchEnum gives a hoisted branch's discriminating enum a name derived
// from the branch, so the generated type does not repeat the branch name.
func nameBranchEnum(branchName string, branch map[string]any) {
	prop, ok := singleRequired(branch)
	if !ok {
		return
	}
	props, _ := branch["properties"].(map[string]any)
	schema, _ := props[prop].(map[string]any)
	if schema == nil {
		return
	}
	if _, ok := schema["enum"]; !ok {
		return
	}
	if _, ok := schema["x-go-type-name"]; ok {
		return
	}
	schema["x-go-type-name"] = branchName + "Value"
}

func (t *transformer) materialiseComponentEnums() error {
	names := sortedKeys(t.schemas)
	for _, name := range names {
		schema, ok := t.schemas[name].(map[string]any)
		if !ok {
			continue
		}
		if err := t.walkSchema(name, schema, nil, false); err != nil {
			return err
		}
	}
	return nil
}

// walkSchema finds open enums under one component schema. Only `properties`
// and `items` are followed: an enum anywhere else is caught by the whole-
// document pass, which has no name to give it.
func (t *transformer) walkSchema(schemaName string, node map[string]any, path []string, items bool) error {
	if raw, ok := node["x-open-enum"]; ok {
		values, err := enumValues(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", schemaName, err)
		}
		if err := checkEnumSchema(node); err != nil {
			return fmt.Errorf("%s: %w", schemaName, err)
		}
		source := schemaName + "." + strings.Join(path, ".")
		if alias, ok := enumAliases[enumKey(schemaName, path, items)]; ok {
			return t.replaceWithAlias(node, alias, values, source)
		}
		name, err := t.enumName(schemaName, path, items)
		if err != nil {
			return err
		}
		description, _ := node["description"].(string)
		if err := t.addEnum(name, values, description, source); err != nil {
			return err
		}
		replaceWithRef(node, name)
		return nil
	}

	props, _ := node["properties"].(map[string]any)
	for _, prop := range sortedKeys(props) {
		child, ok := props[prop].(map[string]any)
		if !ok {
			continue
		}
		next := append(append([]string{}, path...), prop)
		if err := t.walkSchema(schemaName, child, next, false); err != nil {
			return err
		}
	}
	if child, ok := node["items"].(map[string]any); ok {
		if err := t.walkSchema(schemaName, child, path, true); err != nil {
			return err
		}
	}
	return nil
}

func enumKey(schemaName string, path []string, items bool) string {
	key := schemaName + "." + strings.Join(path, ".")
	if items {
		key += ".items"
	}
	return key
}

func (t *transformer) replaceWithAlias(node map[string]any, target string, values []string, source string) error {
	known, ok := t.values[target]
	if !ok {
		return fmt.Errorf("open enum at %s aliases %s, which is not an open enum", source, target)
	}
	if !sameValues(known, values) {
		return fmt.Errorf("open enum at %s aliases %s with different values", source, target)
	}
	description, _ := node["description"].(string)
	replaceWithRef(node, target)
	// oapi-codegen prefers a $ref sibling description over the target's.
	if description != "" {
		node["description"] = description
	}
	return nil
}

func (t *transformer) enumName(schemaName string, path []string, items bool) (string, error) {
	if items {
		key := enumKey(schemaName, path, true)
		name, ok := arrayEnumNames[key]
		if !ok {
			return "", fmt.Errorf("open enum on %s has no Go name; add it to arrayEnumNames or enumAliases", key)
		}
		return name, nil
	}
	if len(path) == 0 {
		return "", fmt.Errorf("schema %s is an open enum itself and has no Go name", schemaName)
	}
	var b strings.Builder
	b.WriteString(schemaName)
	for _, p := range path {
		b.WriteString(camel(p))
	}
	return b.String(), nil
}

func (t *transformer) addEnum(name string, values []string, description, source string) error {
	if !token.IsIdentifier(name) {
		return fmt.Errorf("open enum at %s: generated name %q is not a Go identifier", source, name)
	}
	if existing, ok := t.values[name]; ok {
		if !sameValues(existing, values) {
			return fmt.Errorf("open enum %s is defined by both %s and %s with different values",
				name, t.source[name], source)
		}
		if description != "" {
			schema := t.schemas[name].(map[string]any)
			if _, ok := schema["description"]; !ok {
				schema["description"] = description
			}
		}
		return nil
	}
	if _, taken := t.schemas[name]; taken {
		return fmt.Errorf("open enum %s at %s collides with an existing schema", name, source)
	}
	schema := map[string]any{"type": "string", "enum": stringsToAny(values)}
	if description != "" {
		schema["description"] = description
	}
	t.schemas[name] = schema
	t.values[name] = values
	t.source[name] = source
	return nil
}

// replaceRemainingEnums handles an open enum outside components.schemas -- the
// query filters today. It reuses the named enum with the same members; a value
// set with no name is refused rather than left as a plain string.
func (t *transformer) replaceRemainingEnums() error {
	return walk(t.doc, nil, func(node map[string]any, path []string) error {
		raw, ok := node["x-open-enum"]
		if !ok {
			return nil
		}
		values, err := enumValues(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", pointer(path), err)
		}
		if err := checkEnumSchema(node); err != nil {
			return fmt.Errorf("%s: %w", pointer(path), err)
		}
		var matches []string
		for name, known := range t.values {
			if sameValues(known, values) {
				matches = append(matches, name)
			}
		}
		sort.Strings(matches)
		switch len(matches) {
		case 0:
			return fmt.Errorf("%s: open enum has no named schema with its values", pointer(path))
		case 1:
			replaceWithRef(node, matches[0])
			return nil
		default:
			return fmt.Errorf("%s: open enum matches several named schemas: %s",
				pointer(path), strings.Join(matches, ", "))
		}
	})
}

// validateOneOfs refuses a oneOf the hoisting pass did not record. A oneOf in a
// path, under allOf/anyOf/additionalProperties, or anywhere else would fall
// back to oapi-codegen's position-based names.
func (t *transformer) validateOneOfs() error {
	return walk(t.doc, nil, func(node map[string]any, path []string) error {
		if _, ok := node["oneOf"]; !ok {
			return nil
		}
		union := append(append([]string{}, path...), "oneOf")
		if !t.hoistedOneOfs[pointer(union)] {
			return fmt.Errorf("%s: oneOf is not hoisted; specprep only hoists oneOf under component properties and items", pointer(union))
		}
		return nil
	})
}

// rewriteAnyJSON turns an untyped `additionalProperties: true` schema into an
// empty schema, which oapi-codegen types as `interface{}`. The flag only
// constrains objects, so a schema without `type` or `properties` accepts any
// JSON value; typing it as a map would refuse an array or a scalar.
func rewriteAnyJSON(node any, path []string) error {
	switch n := node.(type) {
	case map[string]any:
		if ap, ok := n["additionalProperties"]; ok && ap == true && !typedSchema(n) {
			for key := range n {
				if key != "additionalProperties" && key != "description" && !strings.HasPrefix(key, "x-") {
					return fmt.Errorf("%s: untyped additionalProperties schema has unexpected member %q",
						pointer(path), key)
				}
			}
			delete(n, "additionalProperties")
		}
		for _, key := range sortedKeys(n) {
			next := append(append([]string{}, path...), key)
			if err := rewriteAnyJSON(n[key], next); err != nil {
				return err
			}
		}
	case []any:
		for i, v := range n {
			next := append(append([]string{}, path...), fmt.Sprintf("[%d]", i))
			if err := rewriteAnyJSON(v, next); err != nil {
				return err
			}
		}
	}
	return nil
}

func typedSchema(node map[string]any) bool {
	for _, key := range []string{
		"type", "properties", "$ref", "oneOf", "anyOf", "allOf", "not",
		"items", "enum", "const", "x-open-enum",
	} {
		if _, ok := node[key]; ok {
			return true
		}
	}
	return false
}

// walk visits every mapping in the document, in a deterministic order.
func walk(node any, path []string, fn func(map[string]any, []string) error) error {
	switch n := node.(type) {
	case map[string]any:
		if err := fn(n, path); err != nil {
			return err
		}
		for _, key := range sortedKeys(n) {
			if key == "x-open-enum" {
				continue
			}
			next := append(append([]string{}, path...), key)
			if err := walk(n[key], next, fn); err != nil {
				return err
			}
		}
	case []any:
		for i, v := range n {
			next := append(append([]string{}, path...), fmt.Sprintf("[%d]", i))
			if err := walk(v, next, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

func enumValues(raw any) ([]string, error) {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("x-open-enum must be a non-empty list")
	}
	values := make([]string, len(list))
	for i, v := range list {
		s, ok := v.(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("x-open-enum member %d is not a non-empty string", i)
		}
		values[i] = s
	}
	return values, nil
}

// checkEnumSchema refuses a member the rewrite would drop.
func checkEnumSchema(node map[string]any) error {
	for key := range node {
		switch key {
		case "type", "description", "x-open-enum":
		default:
			return fmt.Errorf("open enum schema has unexpected member %q", key)
		}
	}
	if raw, ok := node["type"]; ok && raw != "string" {
		return fmt.Errorf("open enum schema type is %v, want string", raw)
	}
	return nil
}

func replaceWithRef(node map[string]any, name string) {
	for key := range node {
		delete(node, key)
	}
	node["$ref"] = "#/components/schemas/" + name
}

func sameValues(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
		if seen[v] < 0 {
			return false
		}
	}
	return true
}

func camel(s string) string {
	var b strings.Builder
	upper := true
	for _, r := range s {
		if r == '_' || r == '-' || r == '.' {
			upper = true
			continue
		}
		if upper {
			b.WriteString(strings.ToUpper(string(r)))
			upper = false
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sortedEnumNames(m map[string][]string) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func stringsToAny(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func pointer(path []string) string {
	var b bytes.Buffer
	for _, p := range path {
		b.WriteByte('/')
		b.WriteString(p)
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}
