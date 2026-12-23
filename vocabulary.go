package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

// schemaOrgVocabularyJSON is a point-in-time snapshot of the official
// schema.org vocabulary (schemaorg-current-https.jsonld), bundled into
// the binary via go:embed rather than fetched at runtime - the
// vocabulary changes only a few times a year, and embedding avoids a
// network dependency (plus cache-staleness handling) for something
// this binary already needs at every validateJSONLD call. Re-fetch from
// https://schema.org/version/latest/schemaorg-current-https.jsonld and
// replace this file to pick up a newer release.
//
//go:embed schemaorg-vocabulary.jsonld
var schemaOrgVocabularyJSON []byte

// vocabulary is the parsed subset of the schema.org vocabulary this
// plugin's validator needs: every Class's parent types (rdfs:subClassOf)
// and whether it's a primitive DataType, and every Property's declared
// domain/range (schema:domainIncludes/schema:rangeIncludes).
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

// vocabRawNode mirrors one @graph entry's fields exactly as schema.org
// publishes them - see the fetched sample in this session for the exact
// shape (confirmed against the live file, not guessed): "@type",
// "rdfs:subClassOf", "schema:domainIncludes" and "schema:rangeIncludes"
// each appear as either a single {"@id": "..."} object or a JSON array
// of such objects, depending on cardinality, hence `any` here and
// idRefs/stringOrArray below to normalize both forms.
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

// canonicalID strips the "schema:" prefix the vocabulary file's own
// node IDs always use, so a type/property can be looked up regardless
// of whether a parsed JSON-LD document wrote the compact bare form
// ("Person", the common convention once "@context" is set to
// "https://schema.org") or the fully-prefixed form ("schema:Person") -
// both occur in practice, and comparing them inconsistently would make
// the validator reject perfectly valid documents.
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
	// documents but never added to the RDF vocabulary itself (confirmed
	// absent from the embedded file) - accept them as known anyway,
	// mirroring udg_ai_structureddata's own special case for the same
	// two properties.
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
// {"@id": "..."} object or a JSON array of such objects (schema.org's
// rdfs:subClassOf/domainIncludes/rangeIncludes fields all use both
// forms depending on cardinality) into a flat slice of the referenced
// IDs.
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
// the shared traversal isSubClassOf and isPrimitiveType below both
// build on. typeID is canonicalized first so bare and "schema:"-prefixed
// forms of the same type always agree.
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
// descends from one via rdfs:subClassOf - true for Text/URL/Boolean/
// Date/DateTime/Time/Number/Integer/Float, and, since schema:Quantity
// is itself marked schema:DataType in the vocabulary, also for
// Duration/Mass/Distance/Energy (udg_ai_structureddata hand-maintains
// that last group as a special case; here it falls out of the
// vocabulary data itself, so a future Quantity-derived type schema.org
// adds is covered automatically).
func (vocab *vocabulary) isPrimitiveType(typeID string) bool {
	for _, id := range vocab.ancestorIDs(typeID) {
		if t, ok := vocab.types[id]; ok && t.IsDataType {
			return true
		}
	}
	return false
}
