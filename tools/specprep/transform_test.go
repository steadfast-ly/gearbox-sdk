package main

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/steadfast-ly/gearbox-sdk/internal/gen"
)

func TestTransformMaterialisesOpenEnums(t *testing.T) {
	doc := mustTransform(t, `
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    Call:
      type: object
      properties:
        state:
          type: string
          description: the state
          x-open-enum: [accepted, running]
        flags:
          type: array
          items:
            type: string
            x-open-enum: [a, b]
`)
	call := schemaOf(t, doc, "Call")
	state := propertyOf(t, call, "state")
	if got := refOf(t, state); got != "#/components/schemas/CallState" {
		t.Fatalf("state ref = %q", got)
	}
	flags := propertyOf(t, call, "flags")
	items := flags["items"].(map[string]any)
	if got := refOf(t, items); got != "#/components/schemas/CallFlag" {
		t.Fatalf("flags.items ref = %q", got)
	}
	callState := schemaOf(t, doc, "CallState")
	if callState["description"] != "the state" {
		t.Fatalf("CallState description = %v", callState["description"])
	}
	if got := enumOf(t, callState); strings.Join(got, ",") != "accepted,running" {
		t.Fatalf("CallState enum = %v", got)
	}
	if got := enumOf(t, schemaOf(t, doc, "CallFlag")); strings.Join(got, ",") != "a,b" {
		t.Fatalf("CallFlag enum = %v", got)
	}
	if strings.Contains(string(mustMarshal(t, doc)), "x-open-enum") {
		t.Fatal("x-open-enum survived the transform")
	}
}

func TestTransformReusesANamedEnumForAParameter(t *testing.T) {
	doc := mustTransform(t, `
openapi: 3.1.0
info: {title: t, version: "1"}
paths:
  /v1/calls:
    get:
      parameters:
        - name: state
          in: query
          schema:
            type: string
            x-open-enum: [accepted, running]
components:
  schemas:
    Call:
      type: object
      properties:
        state:
          type: string
          x-open-enum: [accepted, running]
`)
	param := doc["paths"].(map[string]any)["/v1/calls"].(map[string]any)["get"].(map[string]any)["parameters"].([]any)[0].(map[string]any)
	if got := refOf(t, param["schema"].(map[string]any)); got != "#/components/schemas/CallState" {
		t.Fatalf("parameter ref = %q", got)
	}
}

func TestTransformRefusesAnUnnamedParameterEnum(t *testing.T) {
	_, err := Transform([]byte(`
openapi: 3.1.0
info: {title: t, version: "1"}
paths:
  /v1/calls:
    get:
      parameters:
        - name: state
          in: query
          schema:
            type: string
            x-open-enum: [only, here]
components:
  schemas:
    Call:
      type: object
`))
	if err == nil || !strings.Contains(err.Error(), "no named schema") {
		t.Fatalf("error = %v", err)
	}
}

func TestTransformRewritesUntypedAdditionalProperties(t *testing.T) {
	doc := mustTransform(t, `
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    Call:
      type: object
      properties:
        output:
          description: any JSON value
          additionalProperties: true
        tags:
          type: object
          additionalProperties: {type: string}
    Problem:
      type: object
      properties:
        type: {type: string}
      additionalProperties: true
`)
	call := schemaOf(t, doc, "Call")
	output := propertyOf(t, call, "output")
	if _, ok := output["additionalProperties"]; ok {
		t.Fatal("untyped additionalProperties survived")
	}
	if output["description"] != "any JSON value" {
		t.Fatalf("description = %v", output["description"])
	}
	tags := propertyOf(t, call, "tags")
	if _, ok := tags["additionalProperties"]; !ok {
		t.Fatal("typed additionalProperties was removed")
	}
	if _, ok := schemaOf(t, doc, "Problem")["additionalProperties"]; !ok {
		t.Fatal("additionalProperties beside properties was removed")
	}
}

func TestTransformRefusesAnUnexpectedEnumMember(t *testing.T) {
	_, err := Transform([]byte(`
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    Call:
      type: object
      properties:
        state:
          type: string
          minLength: 1
          x-open-enum: [a]
`))
	if err == nil || !strings.Contains(err.Error(), "unexpected member") {
		t.Fatalf("error = %v", err)
	}
}

func TestTransformRefusesAnUnnamedArrayEnum(t *testing.T) {
	_, err := Transform([]byte(`
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    Other:
      type: object
      properties:
        things:
          type: array
          items:
            type: string
            x-open-enum: [a]
`))
	if err == nil || !strings.Contains(err.Error(), "arrayEnumNames") {
		t.Fatalf("error = %v", err)
	}
}

func TestTransformRefusesACollision(t *testing.T) {
	_, err := Transform([]byte(`
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    CallState:
      type: string
    Call:
      type: object
      properties:
        state:
          type: string
          x-open-enum: [a]
`))
	if err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("error = %v", err)
	}
}

func TestTransformIsDeterministicAndIdempotent(t *testing.T) {
	input := []byte(`
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    Call:
      type: object
      properties:
        state:
          type: string
          x-open-enum: [accepted, running]
        output:
          description: any
          additionalProperties: true
`)
	first, err := Transform(input)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Transform(first)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("second transform changed the document:\n%s\n---\n%s", first, second)
	}
}

func mustTransform(t *testing.T, doc string) map[string]any {
	t.Helper()
	out, err := Transform([]byte(doc))
	if err != nil {
		t.Fatalf("Transform: %v", err)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("parse output: %v", err)
	}
	return parsed
}

func schemaOf(t *testing.T, doc map[string]any, name string) map[string]any {
	t.Helper()
	components := doc["components"].(map[string]any)
	schemas := components["schemas"].(map[string]any)
	schema, ok := schemas[name].(map[string]any)
	if !ok {
		t.Fatalf("schema %s is missing", name)
	}
	return schema
}

func propertyOf(t *testing.T, schema map[string]any, name string) map[string]any {
	t.Helper()
	properties := schema["properties"].(map[string]any)
	property, ok := properties[name].(map[string]any)
	if !ok {
		t.Fatalf("property %s is missing", name)
	}
	return property
}

func refOf(t *testing.T, schema map[string]any) string {
	t.Helper()
	ref, _ := schema["$ref"].(string)
	return ref
}

func enumOf(t *testing.T, schema map[string]any) []string {
	t.Helper()
	raw, ok := schema["enum"].([]any)
	if !ok {
		t.Fatalf("schema has no enum: %v", schema)
	}
	values := make([]string, len(raw))
	for i, v := range raw {
		values[i] = v.(string)
	}
	return values
}

func mustMarshal(t *testing.T, doc map[string]any) []byte {
	t.Helper()
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOneOfBranchNamesAreOrderIndependent(t *testing.T) {
	firstInput := []byte(`
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    ModelRef:
      oneOf:
        - type: object
          required: [alias]
          properties: {alias: {type: string}}
        - type: object
          required: [family]
          properties: {family: {type: string}, version: {type: string}, provider: {type: string}}
        - type: object
          required: [deployment]
          properties: {deployment: {type: string}}
    CallRequest:
      type: object
      properties:
        thinking:
          oneOf:
            - type: object
              required: [budget_tokens]
              properties: {budget_tokens: {type: integer}}
            - type: object
              required: [effort]
              properties: {effort: {type: string, enum: [low, medium, high]}}
        tool_choice:
          oneOf:
            - type: string
              enum: [auto, any, none]
            - type: object
              required: [name]
              properties: {name: {type: string}}
`)
	secondInput := []byte(`
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    ModelRef:
      oneOf:
        - type: object
          required: [deployment]
          properties: {deployment: {type: string}}
        - type: object
          required: [family]
          properties: {family: {type: string}, version: {type: string}, provider: {type: string}}
        - type: object
          required: [alias]
          properties: {alias: {type: string}}
    CallRequest:
      type: object
      properties:
        thinking:
          oneOf:
            - type: object
              required: [effort]
              properties: {effort: {type: string, enum: [low, medium, high]}}
            - type: object
              required: [budget_tokens]
              properties: {budget_tokens: {type: integer}}
        tool_choice:
          oneOf:
            - type: object
              required: [name]
              properties: {name: {type: string}}
            - type: string
              enum: [auto, any, none]
`)
	firstRaw, err := Transform(firstInput)
	if err != nil {
		t.Fatal(err)
	}
	first := mustParse(t, firstRaw)
	second := mustTransform(t, string(secondInput))

	modelRefs := map[string]string{
		"alias":      "ModelRefAlias",
		"family":     "ModelRefSelector",
		"deployment": "ModelRefDeployment",
	}
	thinking := map[string]string{
		"budget_tokens": "CallRequestThinkingBudgetTokens",
		"effort":        "CallRequestThinkingEffort",
	}
	toolChoice := map[string]string{
		"string": "CallRequestToolChoiceMode",
		"name":   "CallRequestToolChoiceName",
	}
	for name, doc := range map[string]map[string]any{"first": first, "second": second} {
		if got := oneOfNames(t, doc, "ModelRef"); !maps.Equal(got, modelRefs) {
			t.Fatalf("%s ModelRef names = %v, want %v", name, got, modelRefs)
		}
		if got := oneOfNames(t, doc, "CallRequest", "thinking"); !maps.Equal(got, thinking) {
			t.Fatalf("%s thinking names = %v, want %v", name, got, thinking)
		}
		if got := oneOfNames(t, doc, "CallRequest", "tool_choice"); !maps.Equal(got, toolChoice) {
			t.Fatalf("%s tool_choice names = %v, want %v", name, got, toolChoice)
		}
		effort := propertyOf(t, schemaOf(t, doc, "CallRequestThinkingEffort"), "effort")
		if got := effort["x-go-type-name"]; got != "CallRequestThinkingEffortValue" {
			t.Fatalf("%s effort x-go-type-name = %v", name, got)
		}
	}

	again, err := Transform(firstRaw)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(firstRaw) {
		t.Fatalf("second transform changed the document:\n%s\n---\n%s", firstRaw, again)
	}
}

func oneOfNames(t *testing.T, doc map[string]any, schemaName string, propertyPath ...string) map[string]string {
	t.Helper()
	schema := schemaOf(t, doc, schemaName)
	for _, prop := range propertyPath {
		schema = propertyOf(t, schema, prop)
	}
	branches, ok := schema["oneOf"].([]any)
	if !ok {
		t.Fatalf("%s has no oneOf", schemaName)
	}
	names := map[string]string{}
	for _, raw := range branches {
		branch, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("%s oneOf branch is not a mapping", schemaName)
		}
		ref := refOf(t, branch)
		name := strings.TrimPrefix(ref, "#/components/schemas/")
		key := "string"
		if prop, ok := discriminator(schemaOf(t, doc, name)); ok {
			key = prop
		}
		names[key] = name
	}
	return names
}

func TestOneOfTypeConstDiscriminator(t *testing.T) {
	doc := mustTransform(t, `
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    Vehicle:
      oneOf:
        - type: object
          required: [type, wheels]
          properties:
            type: {type: string, const: car}
            wheels: {type: integer}
        - type: object
          required: [type, sails]
          properties:
            type: {type: string, const: boat}
            sails: {type: integer}
`)
	want := map[string]string{"car": "VehicleCar", "boat": "VehicleBoat"}
	if got := oneOfNames(t, doc, "Vehicle"); !maps.Equal(got, want) {
		t.Fatalf("Vehicle names = %v, want %v", got, want)
	}
}

func TestTransformRefusesUnhoistedOneOf(t *testing.T) {
	tests := map[string]string{
		"allOf": `
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    X:
      allOf:
        - type: object
        - oneOf:
            - type: object
              properties: {a: {type: string}}
`,
		"anyOf": `
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    X:
      anyOf:
        - type: object
        - oneOf:
            - type: object
              properties: {a: {type: string}}
`,
		"additionalProperties": `
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    X:
      type: object
      properties:
        p:
          additionalProperties:
            oneOf:
              - type: object
                properties: {a: {type: string}}
`,
		"path": `
openapi: 3.1.0
info: {title: t, version: "1"}
paths:
  /v1/x:
    get:
      responses:
        "200":
          content:
            application/json:
              schema:
                oneOf:
                  - type: object
                    properties: {a: {type: string}}
components:
  schemas:
    X:
      type: object
`,
	}
	for name, spec := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Transform([]byte(spec))
			if err == nil || !strings.Contains(err.Error(), "oneOf is not hoisted") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func mustParse(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestTransformAliasesWave2StreamFields(t *testing.T) {
	doc := mustTransform(t, string(loadWave2Fixture(t)))
	for _, tc := range []struct {
		schema string
		prop   string
		want   string
		items  bool
	}{
		{"StreamCallStartEvent", "state", "CallState", false},
		{"StreamCallStartEvent", "flags", "CallFlag", true},
		{"StreamCallStateEvent", "state", "CallState", false},
		{"StreamAttemptStartEvent", "purpose", "AttemptPurpose", false},
		{"StreamResetEvent", "purpose", "AttemptPurpose", false},
	} {
		prop := propertyOf(t, schemaOf(t, doc, tc.schema), tc.prop)
		if tc.items {
			prop = prop["items"].(map[string]any)
		}
		if got := refOf(t, prop); got != "#/components/schemas/"+tc.want {
			t.Errorf("%s.%s ref = %q, want %s", tc.schema, tc.prop, got, tc.want)
		}
	}
	for _, name := range []string{
		"StreamCallStartEventState",
		"StreamCallStartEventFlag",
		"StreamCallStateEventState",
		"StreamAttemptStartEventPurpose",
		"StreamResetEventPurpose",
	} {
		if _, ok := doc["components"].(map[string]any)["schemas"].(map[string]any)[name]; ok {
			t.Errorf("duplicate schema %s was materialised", name)
		}
	}
	names := oneOfNames(t, doc, "StreamEvent")
	if got := names["type"]; got != "StreamEventUnknown" {
		t.Fatalf("StreamEvent fallback branch = %q, want StreamEventUnknown", got)
	}
	_ = schemaOf(t, doc, "StreamEventUnknown")
}

func TestWave2TransformKeepsEveryOpenEnum(t *testing.T) {
	_, names, err := transform(loadWave2Fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, name := range names {
		set[name] = true
	}
	for _, name := range gen.OpenEnums {
		if !set[name] {
			t.Errorf("open enum %s did not survive the transform", name)
		}
	}
	if !set["RungValidityUsedMode"] {
		t.Error("RungValidityUsedMode was collapsed into RungValidityMode")
	}
	for _, name := range []string{
		"CallDelivery",
		"StreamGapEventReason",
		"StreamBlockStartEventBlockType",
		"StreamBlockDeltaEventDeltaType",
	} {
		if !set[name] {
			t.Errorf("new open enum %s was not materialised", name)
		}
	}
}

func TestTransformAliasKeepsSourceDescription(t *testing.T) {
	doc := mustTransform(t, `
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    Call:
      type: object
      properties:
        state:
          type: string
          description: the Call's state
          x-open-enum: [accepted, running]
    StreamCallStartEvent:
      type: object
      properties:
        state:
          type: string
          description: the state when the stream opened
          x-open-enum: [accepted, running]
`)
	state := propertyOf(t, schemaOf(t, doc, "StreamCallStartEvent"), "state")
	if got := refOf(t, state); got != "#/components/schemas/CallState" {
		t.Fatalf("state ref = %q", got)
	}
	if got := state["description"]; got != "the state when the stream opened" {
		t.Fatalf("state description = %v", got)
	}
	if got := schemaOf(t, doc, "CallState")["description"]; got != "the Call's state" {
		t.Fatalf("CallState description = %v", got)
	}
}

func TestTransformRefusesAnAliasWithDifferentValues(t *testing.T) {
	_, err := Transform([]byte(`
openapi: 3.1.0
info: {title: t, version: "1"}
paths: {}
components:
  schemas:
    Call:
      type: object
      properties:
        state:
          type: string
          x-open-enum: [accepted]
    StreamCallStartEvent:
      type: object
      properties:
        state:
          type: string
          x-open-enum: [running]
`))
	if err == nil || !strings.Contains(err.Error(), "aliases CallState with different values") {
		t.Fatalf("error = %v", err)
	}
}

func loadWave2Fixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/wave2-stream.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestEveryContractOpenEnumHasHelpers(t *testing.T) {
	data, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, names, err := transform(data)
	if err != nil {
		t.Fatal(err)
	}
	covered := append([]string{}, gen.OpenEnums...)
	slices.Sort(names)
	slices.Sort(covered)
	if !slices.Equal(names, covered) {
		t.Fatalf("named open enums = %v, helpers cover %v; add Known/String to internal/gen/openenums.go", names, covered)
	}
}
