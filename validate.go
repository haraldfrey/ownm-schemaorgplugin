package main

import (
	"encoding/json"
	"fmt"
)

// validationResult holds validateJSONLD's issues, classified like
// udg_ai_structureddata: Errors for a missing type/property, Warnings
// for a known property used on the wrong type or range.
type validationResult struct {
	Errors   []string
	Warnings []string
}

func (r validationResult) hasIssues() bool {
	return len(r.Errors) > 0 || len(r.Warnings) > 0
}

// validateJSONLD checks raw against vocab - a single JSON-LD node or a
// top-level "@graph" array; within a graph, {"@id": "..."} values
// resolve against other nodes' declared types instead of being skipped.
func validateJSONLD(vocab *vocabulary, raw string) validationResult {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return validationResult{Errors: []string{fmt.Sprintf("not a JSON object: %v", err)}}
	}

	var nodes []map[string]any
	if graph, ok := parsed["@graph"].([]any); ok {
		for _, item := range graph {
			if node, ok := item.(map[string]any); ok {
				nodes = append(nodes, node)
			}
		}
	} else {
		nodes = []map[string]any{parsed}
	}

	graphTypeIndex := map[string][]string{}
	for _, node := range nodes {
		if id, ok := node["@id"].(string); ok {
			graphTypeIndex[id] = stringOrArray(node["@type"])
		}
	}

	var result validationResult
	for _, node := range nodes {
		validateNode(vocab, node, graphTypeIndex, &result)
	}
	return result
}

func validateNode(vocab *vocabulary, node map[string]any, graphTypeIndex map[string][]string, result *validationResult) {
	nodeTypes := stringOrArray(node["@type"])
	if len(nodeTypes) == 0 {
		result.Errors = append(result.Errors, "node has no @type")
		return
	}
	for _, nodeType := range nodeTypes {
		if !vocab.hasType(nodeType) {
			result.Errors = append(result.Errors, fmt.Sprintf("unknown type %q", nodeType))
		}
	}

	for key, value := range node {
		if key == "@context" || key == "@id" || key == "@type" {
			continue
		}
		property, known := vocab.hasProperty(key)
		if !known {
			result.Errors = append(result.Errors, fmt.Sprintf("unknown property %q", key))
			continue
		}
		if len(property.DomainIncludes) > 0 && !nodeTypesMatchDomain(vocab, nodeTypes, property.DomainIncludes) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("property %q used on type %v, not in its domain %v", key, nodeTypes, property.DomainIncludes))
		}
		for _, oneValue := range valuesOf(value) {
			checkRange(vocab, key, property, oneValue, graphTypeIndex, result)
		}
	}
}

func nodeTypesMatchDomain(vocab *vocabulary, nodeTypes, domainIncludes []string) bool {
	for _, nodeType := range nodeTypes {
		for _, domainType := range domainIncludes {
			if vocab.isSubClassOf(nodeType, domainType) {
				return true
			}
		}
	}
	return false
}

// valuesOf normalizes a JSON-LD property value - which may be a single
// value or a JSON array of values - into a flat slice, so checkRange
// only needs one code path.
func valuesOf(v any) []any {
	if arr, ok := v.([]any); ok {
		return arr
	}
	return []any{v}
}

func checkRange(vocab *vocabulary, key string, property *vocabProperty, value any, graphTypeIndex map[string][]string, result *validationResult) {
	if len(property.RangeIncludes) == 0 {
		return // no declared range to check against (e.g. our query-input/result-input special case)
	}
	switch v := value.(type) {
	case string, float64, bool:
		if !rangeAcceptsPrimitive(vocab, property.RangeIncludes) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("property %q given a plain value, expected one of %v", key, property.RangeIncludes))
		}
	case map[string]any:
		valueTypes := stringOrArray(v["@type"])
		if len(valueTypes) == 0 {
			id, hasID := v["@id"].(string)
			if !hasID {
				return
			}
			resolved, found := graphTypeIndex[id]
			if !found {
				return // reference to a node outside this @graph - can't verify, not a reason to warn
			}
			valueTypes = resolved
		}
		if !valueTypesMatchRange(vocab, valueTypes, property.RangeIncludes) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("property %q given value of type %v, expected one of %v", key, valueTypes, property.RangeIncludes))
		}
	}
}

func rangeAcceptsPrimitive(vocab *vocabulary, rangeIncludes []string) bool {
	for _, rangeType := range rangeIncludes {
		if vocab.isPrimitiveType(rangeType) {
			return true
		}
	}
	return false
}

func valueTypesMatchRange(vocab *vocabulary, valueTypes, rangeIncludes []string) bool {
	for _, valueType := range valueTypes {
		for _, rangeType := range rangeIncludes {
			if vocab.isSubClassOf(valueType, rangeType) {
				return true
			}
		}
	}
	return false
}
