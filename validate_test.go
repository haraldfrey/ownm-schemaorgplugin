package main

import (
	"testing"
)

// newFakeVocabulary builds a small, self-contained vocabulary for unit
// tests that exercise validateJSONLD's logic in isolation, independent
// of the real embedded schema.org data (which TestRealVocabulary_* below
// covers separately). Keys/references use the canonical (bare, no
// "schema:" prefix) form parseVocabulary itself normalizes to - see
// canonicalID's doc comment.
func newFakeVocabulary() *vocabulary {
	return &vocabulary{
		types: map[string]*vocabType{
			"Thing":        {},
			"CreativeWork": {ParentIDs: []string{"Thing"}},
			"Article":      {ParentIDs: []string{"CreativeWork"}},
			"Person":       {ParentIDs: []string{"Thing"}},
			"Text":         {IsDataType: true},
			"URL":          {ParentIDs: []string{"Text"}},
		},
		properties: map[string]*vocabProperty{
			"name":   {DomainIncludes: []string{"Thing"}, RangeIncludes: []string{"Text"}},
			"author": {DomainIncludes: []string{"CreativeWork"}, RangeIncludes: []string{"Person"}},
		},
	}
}

func TestValidateJSONLD_ValidObjectHasNoIssues(t *testing.T) {
	vocab := newFakeVocabulary()
	result := validateJSONLD(vocab, `{"@type":"Article","name":"Hello","author":{"@type":"Person","name":"Jane"}}`)
	if result.hasIssues() {
		t.Fatalf("expected no issues, got %+v", result)
	}
}

func TestValidateJSONLD_UnknownTypeIsError(t *testing.T) {
	vocab := newFakeVocabulary()
	result := validateJSONLD(vocab, `{"@type":"DoesNotExist"}`)
	if len(result.Errors) == 0 {
		t.Fatalf("expected an error for an unknown type, got %+v", result)
	}
}

func TestValidateJSONLD_UnknownPropertyIsError(t *testing.T) {
	vocab := newFakeVocabulary()
	result := validateJSONLD(vocab, `{"@type":"Article","madeUp":"x"}`)
	if len(result.Errors) == 0 {
		t.Fatalf("expected an error for an unknown property, got %+v", result)
	}
}

func TestValidateJSONLD_PropertyOutsideDomainIsWarning(t *testing.T) {
	vocab := newFakeVocabulary()
	// author's domain is CreativeWork, not Person.
	result := validateJSONLD(vocab, `{"@type":"Person","author":{"@type":"Person","name":"Jane"}}`)
	if len(result.Warnings) == 0 {
		t.Fatalf("expected a warning for a property used outside its domain, got %+v", result)
	}
	if len(result.Errors) != 0 {
		t.Errorf("expected no errors, got %+v", result.Errors)
	}
}

func TestValidateJSONLD_WrongRangeIsWarning(t *testing.T) {
	vocab := newFakeVocabulary()
	// author's range is Person, not a plain string.
	result := validateJSONLD(vocab, `{"@type":"Article","author":"just a string"}`)
	if len(result.Warnings) == 0 {
		t.Fatalf("expected a warning for a value outside the property's range, got %+v", result)
	}
}

func TestValidateJSONLD_PlainStringAcceptedForPrimitiveRange(t *testing.T) {
	vocab := newFakeVocabulary()
	// name's range is schema:Text, a primitive DataType - a plain
	// string must be accepted without a warning.
	result := validateJSONLD(vocab, `{"@type":"Article","name":"Hello"}`)
	if result.hasIssues() {
		t.Fatalf("expected no issues for a plain string against a primitive range, got %+v", result)
	}
}

func TestValidateJSONLD_GraphIDReferenceResolvedAgainstOtherNode(t *testing.T) {
	vocab := newFakeVocabulary()
	// author references another node in the same @graph by @id -
	// that node's declared @type (Person) should be used for the range
	// check instead of being skipped as unresolvable.
	result := validateJSONLD(vocab, `{
		"@graph": [
			{"@id": "#article", "@type": "Article", "author": {"@id": "#jane"}},
			{"@id": "#jane", "@type": "Person", "name": "Jane"}
		]
	}`)
	if result.hasIssues() {
		t.Fatalf("expected no issues for a resolvable @graph @id reference, got %+v", result)
	}
}

func TestValidateJSONLD_UnresolvableGraphReferenceIsNotAWarning(t *testing.T) {
	vocab := newFakeVocabulary()
	// "#external" isn't declared anywhere in this @graph - not a reason
	// to warn, since we genuinely can't verify it either way.
	result := validateJSONLD(vocab, `{"@type":"Article","author":{"@id":"#external"}}`)
	if result.hasIssues() {
		t.Fatalf("expected no issues for an unresolvable external @id reference, got %+v", result)
	}
}

// TestRealVocabulary_ParsesWithExpectedShape sanity-checks the embedded
// schema.org vocabulary parses into roughly the expected number of
// types/properties and that the Quantity-derived "primitive" rule
// (see vocabulary.go's isPrimitiveType doc comment) actually holds
// against the real data, not just the fake fixture above.
func TestRealVocabulary_ParsesWithExpectedShape(t *testing.T) {
	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	if len(vocab.types) < 900 {
		t.Errorf("got %d types, want at least 900 (schema.org has 1000+)", len(vocab.types))
	}
	if len(vocab.properties) < 1500 {
		t.Errorf("got %d properties, want at least 1500 (schema.org has 1600+)", len(vocab.properties))
	}
	for _, primitive := range []string{"Text", "URL", "schema:Boolean", "schema:Date", "schema:Duration", "schema:Mass", "schema:Distance", "schema:Energy"} {
		if !vocab.isPrimitiveType(primitive) {
			t.Errorf("expected %q to be classified as a primitive type", primitive)
		}
	}
	if !vocab.isSubClassOf("Person", "Thing") {
		t.Error("expected schema:Person to be a subclass of schema:Thing")
	}
	if _, ok := vocab.properties["query-input"]; !ok {
		t.Error("expected the query-input action-template special case to be present")
	}
}

func TestRealVocabulary_ValidatesKnownGoodExample(t *testing.T) {
	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	result := validateJSONLD(vocab, `{"@type":"Article","author":{"@type":"Person","name":"Jane Doe"},"headline":"Example"}`)
	if result.hasIssues() {
		t.Errorf("expected no issues for a valid real-world example, got %+v", result)
	}
}
