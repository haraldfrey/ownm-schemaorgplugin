package main

import (
	"context"
	"encoding/json"
	"testing"
)

// TestExecuteDiscoverPages_ConfirmSelectionAddsPages verifies the
// checklist block's confirm step - a second call to the same
// discover_pages action, now with "selected_ids" set, per
// pluginsdk.Block.Action's "checklist" doc comment - actually adds
// the selected pages, instead of just re-listing candidates.
func TestExecuteDiscoverPages_ConfirmSelectionAddsPages(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	plugin := &schemaOrgPlugin{store: store}

	d, err := store.CreateDomain(ctx, "Example", "example-scope", "default", "", false, "", "https://example.com/a\nhttps://example.com/b", false, "")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}

	payload, err := json.Marshal(map[string]any{"id": d.ID, "selected_ids": []string{"https://example.com/a"}})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	result, err := plugin.executeDiscoverPages(ctx, string(payload))
	if err != nil {
		t.Fatalf("executeDiscoverPages (confirm): %v", err)
	}
	if result == "" {
		t.Error("expected a non-empty confirmation message")
	}

	pages, err := store.ListDomainPages(ctx, d.ID)
	if err != nil {
		t.Fatalf("ListDomainPages: %v", err)
	}
	if len(pages) != 1 || pages[0].URL != "https://example.com/a" {
		t.Fatalf("expected exactly the selected page to be tracked, got %+v", pages)
	}
}

func TestMatchesExcludePattern(t *testing.T) {
	cases := []struct {
		name     string
		url      string
		patterns string
		want     bool
	}{
		{"no patterns", "https://example.com/impressum", "", false},
		{"matching substring", "https://example.com/impressum", "/impressum", true},
		{"case-insensitive", "https://example.com/Impressum", "/impressum", true},
		{"one of several lines", "https://example.com/datenschutz", "/impressum\n/datenschutz\n/agb", true},
		{"no match among several lines", "https://example.com/products/1", "/impressum\n/datenschutz", false},
		{"blank lines ignored", "https://example.com/impressum", "\n\n/impressum\n\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := matchesExcludePattern(c.url, c.patterns); got != c.want {
				t.Errorf("matchesExcludePattern(%q, %q) = %v, want %v", c.url, c.patterns, got, c.want)
			}
		})
	}
}

// TestAutoApproveDomainPages verifies the opt-in automatic path: a new
// candidate gets tracked, an already-tracked one is skipped (no duplicate
// insert), and one matching ExcludePatterns never gets auto-tracked even
// though discoverCandidateURLs still returns it as a candidate.
func TestAutoApproveDomainPages(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	plugin := &schemaOrgPlugin{store: store}

	manualURLs := "https://example.com/new-page\nhttps://example.com/already-tracked\nhttps://example.com/impressum"
	d, err := store.CreateDomain(ctx, "Example", "example-scope", "default", "", false, "", manualURLs, true, "/impressum")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if err := store.AddDomainPages(ctx, d.ID, []string{"https://example.com/already-tracked"}); err != nil {
		t.Fatalf("seed AddDomainPages: %v", err)
	}

	approved, err := plugin.autoApproveDomainPages(ctx, d)
	if err != nil {
		t.Fatalf("autoApproveDomainPages: %v", err)
	}
	if approved != 1 {
		t.Errorf("expected exactly 1 newly approved page, got %d", approved)
	}

	pages, err := store.ListDomainPages(ctx, d.ID)
	if err != nil {
		t.Fatalf("ListDomainPages: %v", err)
	}
	var urls []string
	for _, page := range pages {
		urls = append(urls, page.URL)
	}
	if len(pages) != 2 {
		t.Fatalf("expected exactly 2 tracked pages (already-tracked + new-page, impressum excluded), got %+v", urls)
	}
	for _, url := range urls {
		if url == "https://example.com/impressum" {
			t.Errorf("excluded URL %q must not be auto-tracked", url)
		}
	}
}
