package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type document struct {
	OpenAPI    string               `yaml:"openapi"`
	Info       info                 `yaml:"info"`
	Servers    []server             `yaml:"servers"`
	Paths      map[string]*pathItem `yaml:"paths"`
	Webhooks   map[string]*pathItem `yaml:"webhooks"`
	Components components           `yaml:"components"`
}

type info struct {
	Title       string `yaml:"title"`
	Summary     string `yaml:"summary"`
	Description string `yaml:"description"`
	Version     string `yaml:"version"`
}

type server struct {
	URL         string `yaml:"url"`
	Description string `yaml:"description"`
}

type pathItem struct {
	Parameters []*parameter `yaml:"parameters"`
	Get        *operation   `yaml:"get"`
	Post       *operation   `yaml:"post"`
	Put        *operation   `yaml:"put"`
	Delete     *operation   `yaml:"delete"`
	Patch      *operation   `yaml:"patch"`
	Head       *operation   `yaml:"head"`
	Options    *operation   `yaml:"options"`
}

// methods returns the item's operations in a fixed order, so the rendered
// reference does not depend on map iteration.
func (p *pathItem) methods() []methodOperation {
	return []methodOperation{
		{"GET", p.Get},
		{"POST", p.Post},
		{"PUT", p.Put},
		{"DELETE", p.Delete},
		{"PATCH", p.Patch},
		{"HEAD", p.Head},
		{"OPTIONS", p.Options},
	}
}

type methodOperation struct {
	method string
	op     *operation
}

type operation struct {
	OperationID string               `yaml:"operationId"`
	Summary     string               `yaml:"summary"`
	Description string               `yaml:"description"`
	Parameters  []*parameter         `yaml:"parameters"`
	RequestBody *requestBody         `yaml:"requestBody"`
	Responses   map[string]*response `yaml:"responses"`
}

type parameter struct {
	Ref         string  `yaml:"$ref"`
	Name        string  `yaml:"name"`
	In          string  `yaml:"in"`
	Required    bool    `yaml:"required"`
	Description string  `yaml:"description"`
	Style       string  `yaml:"style"`
	Explode     *bool   `yaml:"explode"`
	Schema      *schema `yaml:"schema"`
}

type requestBody struct {
	Required bool                  `yaml:"required"`
	Content  map[string]*mediaType `yaml:"content"`
}

type mediaType struct {
	Schema *schema `yaml:"schema"`
}

type response struct {
	Ref          string                `yaml:"$ref"`
	Description  string                `yaml:"description"`
	Headers      map[string]*header    `yaml:"headers"`
	Content      map[string]*mediaType `yaml:"content"`
	ProblemTypes []string              `yaml:"x-problem-types"`
}

type header struct {
	Ref         string  `yaml:"$ref"`
	Description string  `yaml:"description"`
	Schema      *schema `yaml:"schema"`
}

type components struct {
	Headers    map[string]*header    `yaml:"headers"`
	Parameters map[string]*parameter `yaml:"parameters"`
	Responses  map[string]*response  `yaml:"responses"`
	Schemas    map[string]*schema    `yaml:"schemas"`
}

// schema is the part of a JSON Schema the reference renders. Unknown keywords
// are ignored: the document is the contract, and a keyword the reference does
// not explain is still linked from its parent.
type schema struct {
	Ref                  string              `yaml:"$ref"`
	Type                 string              `yaml:"type"`
	Format               string              `yaml:"format"`
	Description          string              `yaml:"description"`
	Enum                 []any               `yaml:"enum"`
	OpenEnum             []any               `yaml:"x-open-enum"`
	Properties           *orderedSchemas     `yaml:"properties"`
	Required             []string            `yaml:"required"`
	Items                *schema             `yaml:"items"`
	AdditionalProperties *additionalProperty `yaml:"additionalProperties"`
	OneOf                []*schema           `yaml:"oneOf"`
	AnyOf                []*schema           `yaml:"anyOf"`
	AllOf                []*schema           `yaml:"allOf"`
	Minimum              *float64            `yaml:"minimum"`
	Maximum              *float64            `yaml:"maximum"`
	MinLength            *int                `yaml:"minLength"`
	MaxLength            *int                `yaml:"maxLength"`
	MinItems             *int                `yaml:"minItems"`
	MaxItems             *int                `yaml:"maxItems"`
	Pattern              string              `yaml:"pattern"`
	Default              any                 `yaml:"default"`
}

// orderedSchemas keeps the document's property order. A reference page reads
// better with `model` first, and decoding into a map would lose the order.
type orderedSchemas struct {
	Order []string
	Map   map[string]*schema
}

func (o *orderedSchemas) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("properties: expected a mapping, got %s", node.ShortTag())
	}
	o.Map = make(map[string]*schema, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		name := node.Content[i].Value
		var s schema
		if err := node.Content[i+1].Decode(&s); err != nil {
			return fmt.Errorf("property %q: %w", name, err)
		}
		o.Order = append(o.Order, name)
		o.Map[name] = &s
	}
	return nil
}

// additionalProperty decodes JSON Schema's two spellings of
// `additionalProperties`: a boolean or a schema.
type additionalProperty struct {
	Allowed bool
	Schema  *schema
}

func (a *additionalProperty) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		return node.Decode(&a.Allowed)
	}
	var s schema
	if err := node.Decode(&s); err != nil {
		return err
	}
	a.Allowed = true
	a.Schema = &s
	return nil
}

func load(path string) (*document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc document
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if doc.OpenAPI == "" || doc.Info.Version == "" {
		return nil, fmt.Errorf("%s: not an OpenAPI document", path)
	}
	if len(doc.Paths) == 0 {
		return nil, fmt.Errorf("%s: declares no paths", path)
	}
	if len(doc.Components.Schemas) == 0 {
		return nil, fmt.Errorf("%s: declares no schemas", path)
	}
	return &doc, nil
}

// resolver follows local `$ref`s. A missing target is recorded once and the
// renderer returns nil for it; generate reports the recorded error, so a
// broken document fails the command instead of producing a half-empty page.
type resolver struct {
	doc *document
	err error
}

func (r *resolver) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf(format, args...)
	}
}

func (r *resolver) schema(s *schema) *schema {
	for depth := 0; s != nil && s.Ref != ""; depth++ {
		if depth > 16 {
			r.fail("schema reference chain is too deep at %q", s.Ref)
			return nil
		}
		name := strings.TrimPrefix(s.Ref, "#/components/schemas/")
		if name == s.Ref {
			r.fail("unsupported schema reference %q", s.Ref)
			return nil
		}
		next, ok := r.doc.Components.Schemas[name]
		if !ok {
			r.fail("schema %q is referenced but not declared", name)
			return nil
		}
		s = next
	}
	return s
}

func (r *resolver) parameter(p *parameter) *parameter {
	if p == nil || p.Ref == "" {
		return p
	}
	name := strings.TrimPrefix(p.Ref, "#/components/parameters/")
	next, ok := r.doc.Components.Parameters[name]
	if !ok {
		r.fail("parameter %q is referenced but not declared", name)
		return nil
	}
	return next
}

func (r *resolver) response(resp *response) *response {
	if resp == nil || resp.Ref == "" {
		return resp
	}
	name := strings.TrimPrefix(resp.Ref, "#/components/responses/")
	next, ok := r.doc.Components.Responses[name]
	if !ok {
		r.fail("response %q is referenced but not declared", name)
		return nil
	}
	return next
}

func (r *resolver) header(h *header) *header {
	if h == nil || h.Ref == "" {
		return h
	}
	name := strings.TrimPrefix(h.Ref, "#/components/headers/")
	next, ok := r.doc.Components.Headers[name]
	if !ok {
		r.fail("header %q is referenced but not declared", name)
		return nil
	}
	return next
}

func schemaName(ref string) string {
	return strings.TrimPrefix(ref, "#/components/schemas/")
}
