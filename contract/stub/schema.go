package main

import "encoding/json"

// example builds a minimal JSON value the schema accepts. It covers the shapes
// a Call's output_schema and a tool's input_schema use: objects, arrays,
// strings, numbers, booleans, null, enum, const, $ref into $defs/definitions,
// and the allOf/oneOf/anyOf compositions. A schema it cannot read yields null.
func example(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	defs := map[string]any{}
	if root, ok := doc.(map[string]any); ok {
		collectDefs(root, defs)
	}
	return exampleOf(doc, defs, 0)
}

func collectDefs(root map[string]any, defs map[string]any) {
	for _, key := range []string{"$defs", "definitions"} {
		block, ok := root[key].(map[string]any)
		if !ok {
			continue
		}
		for name, schema := range block {
			defs["#/"+key+"/"+name] = schema
		}
	}
}

func exampleOf(schema any, defs map[string]any, depth int) any {
	if depth > 32 {
		return nil
	}
	obj, ok := schema.(map[string]any)
	if !ok {
		return nil
	}
	if ref, ok := obj["$ref"].(string); ok {
		return exampleOf(defs[ref], defs, depth+1)
	}
	if value, ok := obj["const"]; ok {
		return value
	}
	if values, ok := obj["enum"].([]any); ok && len(values) > 0 {
		return values[0]
	}
	if branches, ok := obj["allOf"].([]any); ok && len(branches) > 0 {
		merged := map[string]any{}
		for _, branch := range branches {
			if part, ok := exampleOf(branch, defs, depth+1).(map[string]any); ok {
				for key, value := range part {
					merged[key] = value
				}
			}
		}
		if len(merged) > 0 {
			return merged
		}
	}
	for _, key := range []string{"oneOf", "anyOf"} {
		if branches, ok := obj[key].([]any); ok && len(branches) > 0 {
			return exampleOf(branches[0], defs, depth+1)
		}
	}

	switch schemaType(obj) {
	case "object":
		properties, _ := obj["properties"].(map[string]any)
		out := make(map[string]any, len(properties))
		for name, property := range properties {
			out[name] = exampleOf(property, defs, depth+1)
		}
		return out
	case "array":
		items, ok := obj["items"]
		if !ok {
			return []any{}
		}
		return []any{exampleOf(items, defs, depth+1)}
	case "string":
		return "stub"
	case "integer":
		return integerValue(obj)
	case "number":
		return float64(integerValue(obj))
	case "boolean":
		return true
	case "null":
		return nil
	}
	if _, ok := obj["properties"]; ok {
		properties := obj["properties"].(map[string]any)
		out := make(map[string]any, len(properties))
		for name, property := range properties {
			out[name] = exampleOf(property, defs, depth+1)
		}
		return out
	}
	return nil
}

func schemaType(obj map[string]any) string {
	switch value := obj["type"].(type) {
	case string:
		return value
	case []any:
		for _, item := range value {
			if text, ok := item.(string); ok && text != "null" {
				return text
			}
		}
	}
	return ""
}

func integerValue(obj map[string]any) int {
	if minimum, ok := obj["minimum"].(float64); ok && minimum > 1 {
		return int(minimum)
	}
	return 1
}
