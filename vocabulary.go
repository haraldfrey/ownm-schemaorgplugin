package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

// schemaOrgVocabularyJSON is a point-in-time snapshot of the schema.org
// vocabulary, bundled via go:embed since it changes only a few times a
// year. Re-fetch from https://schema.org/version/latest/schemaorg-current-https.jsonld.
//
//go:embed schemaorg-vocabulary.jsonld
var schemaOrgVocabularyJSON []byte

// vocabulary is the parsed subset of the schema.org vocabulary the
// validator needs: each Class's parent types and DataType flag, and
// each Property's declared domain/range.
type vocabulary struct {
	types      map[string]*vocabType
	properties map[string]*vocabProperty
}

type vocabType struct {
	ParentIDs  []string
	IsDataType bool
}

type vocabProperty struct {
	DomainIncludes []string
	RangeIncludes  []string
}

// vocabRawNode mirrors one @graph entry as schema.org publishes it -
// "@type" and the rdfs/schema reference fields each appear as either a
// single value or a JSON array, hence `any` here, normalized below.
type vocabRawNode struct {
	ID             string `json:"@id"`
	Type           any    `json:"@type"`
	SubClassOf     any    `json:"rdfs:subClassOf"`
	DomainIncludes any    `json:"schema:domainIncludes"`
	RangeIncludes  any    `json:"schema:rangeIncludes"`
}

type vocabRawGraph struct {
	Graph []vocabRawNode `json:"@graph"`
}

// loadVocabulary parses schemaOrgVocabularyJSON into a vocabulary -
// called once at plugin startup (see main.go), never per-call.
func loadVocabulary() (*vocabulary, error) {
	return parseVocabulary(schemaOrgVocabularyJSON)
}

// canonicalID strips the "schema:" prefix the vocabulary file always
// uses, so lookups work for both the bare form ("Person") and the
// prefixed form ("schema:Person") - both occur in practice.
func canonicalID(id string) string {
	return strings.TrimPrefix(id, "schema:")
}

func canonicalIDs(ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = canonicalID(id)
	}
	return out
}

func parseVocabulary(data []byte) (*vocabulary, error) {
	var raw vocabRawGraph
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse schema.org vocabulary: %w", err)
	}
	vocab := &vocabulary{types: map[string]*vocabType{}, properties: map[string]*vocabProperty{}}
	for _, node := range raw.Graph {
		nodeTypes := stringOrArray(node.Type)
		isClass, isProperty, isDataType := false, false, false
		for _, t := range nodeTypes {
			switch t {
			case "rdfs:Class":
				isClass = true
			case "rdf:Property":
				isProperty = true
			case "schema:DataType":
				isDataType = true
			}
		}
		id := canonicalID(node.ID)
		if isClass {
			vocab.types[id] = &vocabType{ParentIDs: canonicalIDs(idRefs(node.SubClassOf)), IsDataType: isDataType}
		}
		if isProperty {
			vocab.properties[id] = &vocabProperty{DomainIncludes: canonicalIDs(idRefs(node.DomainIncludes)), RangeIncludes: canonicalIDs(idRefs(node.RangeIncludes))}
		}
	}
	// query-input/result-input are action-template properties schema.org
	// documents but never added to the RDF vocabulary - accept them anyway,
	// mirroring udg_ai_structureddata's own special case.
	for _, actionTemplateProperty := range []string{"query-input", "result-input"} {
		if _, exists := vocab.properties[actionTemplateProperty]; !exists {
			vocab.properties[actionTemplateProperty] = &vocabProperty{}
		}
	}
	return vocab, nil
}

// stringOrArray normalizes a JSON-LD field that may be either a single
// string or a JSON array of strings (schema.org's "@type" field uses
// both forms depending on how many types a node has).
func stringOrArray(v any) []string {
	switch val := v.(type) {
	case string:
		return []string{val}
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// idRefs normalizes a JSON-LD field that may be either a single
// {"@id": "..."} object or a JSON array of such objects into a flat
// slice of the referenced IDs.
func idRefs(v any) []string {
	switch val := v.(type) {
	case map[string]any:
		if id, ok := val["@id"].(string); ok {
			return []string{id}
		}
		return nil
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if id, ok := m["@id"].(string); ok {
					out = append(out, id)
				}
			}
		}
		return out
	default:
		return nil
	}
}

// hasType reports whether id names a known type, regardless of whether
// id is given in bare ("Person") or "schema:"-prefixed form.
func (vocab *vocabulary) hasType(id string) bool {
	_, ok := vocab.types[canonicalID(id)]
	return ok
}

// hasProperty reports whether id names a known property (same
// bare/prefixed tolerance as hasType) and returns it.
func (vocab *vocabulary) hasProperty(id string) (*vocabProperty, bool) {
	p, ok := vocab.properties[canonicalID(id)]
	return p, ok
}

// ancestorIDs returns typeID itself plus every type reachable from it
// via rdfs:subClassOf, breadth-first, visiting each type at most once -
// the shared traversal isSubClassOf and isPrimitiveType both build on.
func (vocab *vocabulary) ancestorIDs(typeID string) []string {
	typeID = canonicalID(typeID)
	visited := map[string]bool{typeID: true}
	queue := []string{typeID}
	var all []string
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		all = append(all, current)
		t, ok := vocab.types[current]
		if !ok {
			continue
		}
		for _, parent := range t.ParentIDs {
			if !visited[parent] {
				visited[parent] = true
				queue = append(queue, parent)
			}
		}
	}
	return all
}

// isSubClassOf reports whether typeID is ancestorID itself or descends
// from it via rdfs:subClassOf.
func (vocab *vocabulary) isSubClassOf(typeID, ancestorID string) bool {
	ancestorID = canonicalID(ancestorID)
	for _, id := range vocab.ancestorIDs(typeID) {
		if id == ancestorID {
			return true
		}
	}
	return false
}

// isPrimitiveType reports whether typeID is a schema:DataType itself or
// descends from one - falls out of the vocabulary data itself (e.g.
// Quantity-derived types), never a hardcoded list.
func (vocab *vocabulary) isPrimitiveType(typeID string) bool {
	for _, id := range vocab.ancestorIDs(typeID) {
		if t, ok := vocab.types[id]; ok && t.IsDataType {
			return true
		}
	}
	return false
}
