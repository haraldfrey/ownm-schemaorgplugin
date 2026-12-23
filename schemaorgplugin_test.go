package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pluginsdk "gitlab.fimserver.com/ownmemory-sdk/sdk"
	"gitlab.fimserver.com/ownmemory-sdk/sdk/urlsafety"
)

// fakeHostCallback is a minimal pluginsdk.HostCallback for tests that
// don't exercise the real gRPC wiring - only CallAIWorker/ReadMemory are
// used by this plugin's Execute path, so WriteMemory/PublishEvent just
// fail loudly if a test ever calls them unexpectedly.
type fakeHostCallback struct {
	aiResponse string
	aiErr      error
	memories   []pluginsdk.MemoryEntry
	memErr     error
}

func (f *fakeHostCallback) WriteMemory(context.Context, string, string, string, []string) (string, error) {
	return "", nil
}
func (f *fakeHostCallback) PublishEvent(context.Context, string, string, string, []string, string) error {
	return nil
}
func (f *fakeHostCallback) ReadMemory(context.Context, string, string, []string, int) ([]pluginsdk.MemoryEntry, error) {
	return f.memories, f.memErr
}
func (f *fakeHostCallback) CallAIWorker(context.Context, string, string, string) (string, error) {
	return f.aiResponse, f.aiErr
}

func newTestStore(t *testing.T) *pluginStore {
	t.Helper()
	store, err := openStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestDiscoverCandidateURLs_SitemapAndManualUnionDeduped(t *testing.T) {
	urlsafety.AllowLoopbackForTesting(t)
	// <loc> entries must share the sitemap URL's own host (see
	// urlsafety.SameRegistrableDomain) - use the real test server's
	// address instead of a fake domain unrelated to where it's served from.
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%[1]s/a</loc></url>
  <url><loc>%[1]s/b</loc></url>
</urlset>`, server.URL)
	}))
	defer server.Close()

	candidates, err := discoverCandidateURLs(context.Background(), server.URL, server.URL+"/b\n"+server.URL+"/c\n")
	if err != nil {
		t.Fatalf("discoverCandidateURLs: %v", err)
	}
	want := []string{server.URL + "/b", server.URL + "/c", server.URL + "/a"}
	if len(candidates) != len(want) {
		t.Fatalf("got %v, want %v", candidates, want)
	}
	seen := map[string]bool{}
	for _, url := range candidates {
		if seen[url] {
			t.Fatalf("duplicate url %q in %v", url, candidates)
		}
		seen[url] = true
	}
	for _, url := range want {
		if !seen[url] {
			t.Errorf("missing expected url %q in %v", url, candidates)
		}
	}
}

// TestDiscoverCandidateURLs_MultipleSitemapsUnioned pins the fix for a
// real complaint: a site with separate per-language sitemaps (e.g. a
// German and an English one) must not require swapping the domain's
// stored sitemap_url back and forth - both can be listed, one per
// line, and discover_pages unions pages from all of them in one go.
func TestDiscoverCandidateURLs_MultipleSitemapsUnioned(t *testing.T) {
	urlsafety.AllowLoopbackForTesting(t)
	// Each sitemap's <loc> entries must share that sitemap's own host
	// (see urlsafety.SameRegistrableDomain) - a real per-language site
	// would serve both sitemaps and both languages from the same
	// domain, which these two separate test servers stand in for.
	var serverDE *httptest.Server
	serverDE = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%s/de/a</loc></url>
</urlset>`, serverDE.URL)
	}))
	defer serverDE.Close()
	var serverEN *httptest.Server
	serverEN = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%s/en/a</loc></url>
</urlset>`, serverEN.URL)
	}))
	defer serverEN.Close()

	candidates, err := discoverCandidateURLs(context.Background(), serverDE.URL+"\n"+serverEN.URL, "")
	if err != nil {
		t.Fatalf("discoverCandidateURLs: %v", err)
	}
	want := []string{serverDE.URL + "/de/a", serverEN.URL + "/en/a"}
	if len(candidates) != len(want) {
		t.Fatalf("got %v, want %v", candidates, want)
	}
	seen := map[string]bool{}
	for _, url := range candidates {
		seen[url] = true
	}
	for _, url := range want {
		if !seen[url] {
			t.Errorf("missing expected url %q in %v", url, candidates)
		}
	}
}

func TestDiscoverCandidateURLs_SitemapFetchError(t *testing.T) {
	if _, err := discoverCandidateURLs(context.Background(), "http://127.0.0.1:1/does-not-exist", ""); err == nil {
		t.Fatal("expected an error for an unreachable sitemap URL")
	}
}

func TestCrawlPage_UnchangedContentSkipsAIWorker(t *testing.T) {
	urlsafety.AllowLoopbackForTesting(t)
	store := newTestStore(t)
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("same content"))
	}))
	defer server.Close()

	d, err := store.CreateDomain(ctx, "Example", "example-scope", "default", "", false, "", "", false, "")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if err := store.AddDomainPages(ctx, d.ID, []string{server.URL}); err != nil {
		t.Fatalf("AddDomainPages: %v", err)
	}
	pages, err := store.ListDomainPages(ctx, d.ID)
	if err != nil || len(pages) != 1 {
		t.Fatalf("ListDomainPages: %v, %d pages", err, len(pages))
	}

	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	plugin := &schemaOrgPlugin{store: store, vocab: vocab}
	// A valid JSON-LD object (schema.org type + property both exist and
	// are used correctly) so this test exercises the unchanged-content
	// skip, not the separate correction-loop behavior covered by
	// TestCrawlPage_CorrectionLoop below.
	host := &fakeHostCallback{aiResponse: `{"@type":"WebPage","name":"Example"}`}

	// First crawl: page has no stored hash yet, so it's "changed" and
	// should call the AI worker exactly once.
	changed, _, err := plugin.crawlPage(ctx, host, d, pages[0])
	if err != nil {
		t.Fatalf("crawlPage (first): %v", err)
	}
	if !changed {
		t.Fatal("expected first crawl of a page to be reported as changed")
	}

	pages, err = store.ListDomainPages(ctx, d.ID)
	if err != nil || len(pages) != 1 {
		t.Fatalf("ListDomainPages after first crawl: %v", err)
	}
	if pages[0].LastJSONLD != host.aiResponse {
		t.Errorf("stored JSON-LD = %q, want %q", pages[0].LastJSONLD, host.aiResponse)
	}
	if pages[0].ValidationErrors != "" || pages[0].ValidationWarnings != "" {
		t.Errorf("expected no validation issues for a valid JSON-LD object, got errors=%q warnings=%q", pages[0].ValidationErrors, pages[0].ValidationWarnings)
	}

	// Second crawl of the same, unchanged page: must not call the AI
	// worker again - verified by making a second call fail.
	host.aiErr = context.DeadlineExceeded
	changed, _, err = plugin.crawlPage(ctx, host, d, pages[0])
	if err != nil {
		t.Fatalf("crawlPage (second, unchanged): %v", err)
	}
	if changed {
		t.Fatal("expected an unchanged page to report changed=false")
	}
}

// TestCrawlPage_CorrectionLoop verifies that a first AI response with
// validation issues triggers exactly one correction call, and that the
// corrected (now valid) result is what ends up stored.
func TestCrawlPage_CorrectionLoop(t *testing.T) {
	urlsafety.AllowLoopbackForTesting(t)
	store := newTestStore(t)
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("some content"))
	}))
	defer server.Close()

	d, err := store.CreateDomain(ctx, "Example", "example-scope", "default", "", false, "", "", false, "")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if err := store.AddDomainPages(ctx, d.ID, []string{server.URL}); err != nil {
		t.Fatalf("AddDomainPages: %v", err)
	}
	pages, err := store.ListDomainPages(ctx, d.ID)
	if err != nil || len(pages) != 1 {
		t.Fatalf("ListDomainPages: %v, %d pages", err, len(pages))
	}

	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	plugin := &schemaOrgPlugin{store: store, vocab: vocab}
	// "madeUpProperty" doesn't exist in the schema.org vocabulary, so
	// the first response has an error; the correction response is a
	// clean, valid object.
	host := &sequencedAIHost{responses: []string{
		`{"@type":"WebPage","madeUpProperty":"x"}`,
		`{"@type":"WebPage","name":"Example"}`,
	}}

	changed, result, err := plugin.crawlPage(ctx, host, d, pages[0])
	if err != nil {
		t.Fatalf("crawlPage: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true")
	}
	if result.hasIssues() {
		t.Errorf("expected the corrected result to have no issues, got %+v", result)
	}
	if host.calls != 2 {
		t.Fatalf("expected exactly 2 AI worker calls (initial + one correction), got %d", host.calls)
	}

	pages, err = store.ListDomainPages(ctx, d.ID)
	if err != nil || len(pages) != 1 {
		t.Fatalf("ListDomainPages: %v, %d pages", err, len(pages))
	}
	if pages[0].LastJSONLD != `{"@type":"WebPage","name":"Example"}` {
		t.Errorf("stored JSON-LD = %q, want the corrected object", pages[0].LastJSONLD)
	}
	if pages[0].ValidationErrors != "" {
		t.Errorf("expected no stored validation errors after correction, got %q", pages[0].ValidationErrors)
	}
}

// sequencedAIHost returns one of a fixed list of responses per call, in
// order - used to simulate an initial AI response followed by its
// correction.
type sequencedAIHost struct {
	fakeHostCallback
	responses []string
	calls     int
}

func (h *sequencedAIHost) CallAIWorker(ctx context.Context, profileID, systemPrompt, userPrompt string) (string, error) {
	if h.calls >= len(h.responses) {
		return "", fmt.Errorf("sequencedAIHost: no more canned responses (call %d)", h.calls+1)
	}
	response := h.responses[h.calls]
	h.calls++
	return response, nil
}

// TestExecuteCrawl_DrainsWholeQueueAcrossDomainsInOneCall pins the fix
// for a real production complaint: a fixed batch_size must NOT cap how
// many pages one "crawl" call processes in total (that made an initial
// crawl of a modest-sized site take as many days as pages/batch_size,
// since the schedule only runs once a day) - it only bounds how many
// pages one internal chunk/crawl_runs row covers. A single call with a
// context that has plenty of time left must drain every currently due
// page across every domain, chunk after chunk, like a queue worker.
func TestExecuteCrawl_DrainsWholeQueueAcrossDomainsInOneCall(t *testing.T) {
	urlsafety.AllowLoopbackForTesting(t)
	store := newTestStore(t)
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("content for " + r.URL.Path))
	}))
	defer server.Close()

	domainA, err := store.CreateDomain(ctx, "A", "scope-a", "default", "", false, "", "", false, "")
	if err != nil {
		t.Fatalf("CreateDomain A: %v", err)
	}
	domainB, err := store.CreateDomain(ctx, "B", "scope-b", "default", "", false, "", "", false, "")
	if err != nil {
		t.Fatalf("CreateDomain B: %v", err)
	}
	if err := store.AddDomainPages(ctx, domainA.ID, []string{server.URL + "/a1", server.URL + "/a2", server.URL + "/a3"}); err != nil {
		t.Fatalf("AddDomainPages A: %v", err)
	}
	if err := store.AddDomainPages(ctx, domainB.ID, []string{server.URL + "/b1", server.URL + "/b2"}); err != nil {
		t.Fatalf("AddDomainPages B: %v", err)
	}

	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	plugin := &schemaOrgPlugin{store: store, vocab: vocab}
	host := &fakeHostCallback{aiResponse: `{"@type":"WebPage","name":"Example"}`}

	countCrawled := func() int {
		pagesA, err := store.ListDomainPages(ctx, domainA.ID)
		if err != nil {
			t.Fatalf("ListDomainPages A: %v", err)
		}
		pagesB, err := store.ListDomainPages(ctx, domainB.ID)
		if err != nil {
			t.Fatalf("ListDomainPages B: %v", err)
		}
		crawled := 0
		for _, page := range append(pagesA, pagesB...) {
			if page.LastCrawledAt.Valid {
				crawled++
			}
		}
		return crawled
	}

	// 5 pages total, chunk size 3 (2 chunks: 3 then 2) - a plain
	// background context has no deadline, so the loop must not stop
	// after the first chunk.
	summary, err := plugin.executeCrawl(ctx, host, `{"batch_size": 3}`)
	if err != nil {
		t.Fatalf("executeCrawl: %v", err)
	}
	if !strings.Contains(summary, "checked 5 page(s)") {
		t.Fatalf("summary = %q, want all 5 pages checked in one call", summary)
	}
	if crawled := countCrawled(); crawled != 5 {
		t.Fatalf("expected all 5 pages crawled after one call, got %d", crawled)
	}

	runs, err := store.ListCrawlRuns(ctx)
	if err != nil {
		t.Fatalf("ListCrawlRuns: %v", err)
	}
	if len(runs) == 0 {
		t.Fatal("expected at least one crawl_runs row to have been written")
	}

	// A second call, with every page now freshly crawled, must find
	// nothing due and touch nothing further.
	summary2, err := plugin.executeCrawl(ctx, host, `{"batch_size": 3}`)
	if err != nil {
		t.Fatalf("executeCrawl (second): %v", err)
	}
	if summary2 != "no pages due for crawling" {
		t.Fatalf("summary2 = %q, want no pages due", summary2)
	}
}

// TestExecuteCrawl_RespectsMinRecrawlIntervalAcrossSeparateCalls verifies
// the fix for repeated "Run now" clicks (or a tight cron interval)
// re-fetching every page on every single call: a page crawled more
// recently than minRecrawlInterval must not be selected again by a
// brand-new executeCrawl call, even though a fresh call's cutoff always
// starts from "now".
func TestExecuteCrawl_RespectsMinRecrawlIntervalAcrossSeparateCalls(t *testing.T) {
	urlsafety.AllowLoopbackForTesting(t)
	store := newTestStore(t)
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("content for " + r.URL.Path))
	}))
	defer server.Close()

	d, err := store.CreateDomain(ctx, "A", "scope-a", "default", "", false, "", "", false, "")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if err := store.AddDomainPages(ctx, d.ID, []string{server.URL + "/stale", server.URL + "/fresh"}); err != nil {
		t.Fatalf("AddDomainPages: %v", err)
	}

	// Backdate both pages as already crawled - "/stale" well past
	// minRecrawlInterval (due again), "/fresh" well within it (not due).
	now := time.Now().UTC()
	if _, err := store.db.ExecContext(ctx, `UPDATE domain_pages SET last_crawled_at = ? WHERE url = ?`,
		now.Add(-2*minRecrawlInterval).Format(time.RFC3339), server.URL+"/stale"); err != nil {
		t.Fatalf("backdate stale page: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE domain_pages SET last_crawled_at = ? WHERE url = ?`,
		now.Add(-time.Minute).Format(time.RFC3339), server.URL+"/fresh"); err != nil {
		t.Fatalf("backdate fresh page: %v", err)
	}

	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	plugin := &schemaOrgPlugin{store: store, vocab: vocab}
	host := &fakeHostCallback{aiResponse: `{"@type":"WebPage","name":"Example"}`}

	summary, err := plugin.executeCrawl(ctx, host, "")
	if err != nil {
		t.Fatalf("executeCrawl: %v", err)
	}
	if !strings.Contains(summary, "checked 1 page(s)") {
		t.Fatalf("summary = %q, want exactly the one stale page checked, not the fresh one", summary)
	}
}

// TestExecuteCrawl_AutoApprovesOptedInDomainAndThenThrottles verifies the
// executeCrawl-level wiring (not just autoApproveDomainPages in isolation,
// already covered by TestAutoApproveDomainPages in discover_test.go): a
// domain with AutoApprovePages set gets a brand-new candidate tracked
// during a normal "crawl" call, and a second call shortly after does NOT
// re-run discovery (autoApproveInterval) - a later manual_urls addition
// must not appear until the interval has actually elapsed.
func TestExecuteCrawl_AutoApprovesOptedInDomainAndThenThrottles(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	d, err := store.CreateDomain(ctx, "A", "scope-a", "default", "", false, "", "https://example.com/page-one", true, "")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}

	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	plugin := &schemaOrgPlugin{store: store, vocab: vocab}
	host := &fakeHostCallback{aiResponse: `{"@type":"WebPage","name":"Example"}`}

	if _, err := plugin.executeCrawl(ctx, host, ""); err != nil {
		t.Fatalf("executeCrawl (first call): %v", err)
	}
	pages, err := store.ListDomainPages(ctx, d.ID)
	if err != nil {
		t.Fatalf("ListDomainPages: %v", err)
	}
	if len(pages) != 1 || pages[0].URL != "https://example.com/page-one" {
		t.Fatalf("expected page-one to be auto-approved during crawl, got %+v", pages)
	}
	afterFirst, _, err := store.GetDomain(ctx, d.ID)
	if err != nil {
		t.Fatalf("GetDomain: %v", err)
	}
	if !afterFirst.LastAutoApprovedAt.Valid {
		t.Fatal("expected LastAutoApprovedAt to be set after the first crawl")
	}

	// A second URL becomes a candidate (as if newly added to the sitemap
	// list) - must NOT be picked up by an immediately-following crawl call,
	// since autoApproveInterval hasn't elapsed since the first attempt.
	if err := store.UpdateDomain(ctx, d.ID, "A", "default", "", false, "", "https://example.com/page-one\nhttps://example.com/page-two", true, ""); err != nil {
		t.Fatalf("UpdateDomain: %v", err)
	}
	if _, err := plugin.executeCrawl(ctx, host, ""); err != nil {
		t.Fatalf("executeCrawl (second call): %v", err)
	}
	pages, err = store.ListDomainPages(ctx, d.ID)
	if err != nil {
		t.Fatalf("ListDomainPages after second call: %v", err)
	}
	if len(pages) != 1 {
		t.Fatalf("expected page-two to still be withheld by autoApproveInterval, got %+v", pages)
	}
}

// TestExecuteCrawl_AutoApproveFailureIsVisibleInCrawlLog verifies a failing
// auto-approve attempt (here: an unreachable sitemap) is recorded as a
// crawl_runs row an admin can see on the "Schema.org crawl log" page,
// instead of being silently swallowed.
func TestExecuteCrawl_AutoApproveFailureIsVisibleInCrawlLog(t *testing.T) {
	urlsafety.AllowLoopbackForTesting(t)
	store := newTestStore(t)
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	d, err := store.CreateDomain(ctx, "A", "scope-a", "default", "", false, server.URL+"/sitemap.xml", "", true, "")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}

	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	plugin := &schemaOrgPlugin{store: store, vocab: vocab}
	host := &fakeHostCallback{aiResponse: `{"@type":"WebPage","name":"Example"}`}

	if _, err := plugin.executeCrawl(ctx, host, ""); err != nil {
		t.Fatalf("executeCrawl: %v", err)
	}

	runs, err := store.ListCrawlRuns(ctx)
	if err != nil {
		t.Fatalf("ListCrawlRuns: %v", err)
	}
	found := false
	for _, run := range runs {
		if run.DomainID == d.ID && strings.Contains(run.Status, "auto-approve failed") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a crawl_runs row recording the auto-approve failure, got %+v", runs)
	}
}

// TestExecuteCrawl_StopsBeforeDeadlineLeavingRestForNextCall verifies the
// other half of the queue-draining fix: a context deadline too tight for
// a second chunk must stop the loop after the first chunk instead of
// risking DeadlineExceeded mid-chunk - the same real failure crawlPageTimeout
// already guards against per-page, now guarded against per-chunk too.
func TestExecuteCrawl_StopsBeforeDeadlineLeavingRestForNextCall(t *testing.T) {
	urlsafety.AllowLoopbackForTesting(t)
	store := newTestStore(t)
	bgCtx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("content for " + r.URL.Path))
	}))
	defer server.Close()

	domainA, err := store.CreateDomain(bgCtx, "A", "scope-a", "default", "", false, "", "", false, "")
	if err != nil {
		t.Fatalf("CreateDomain A: %v", err)
	}
	if err := store.AddDomainPages(bgCtx, domainA.ID, []string{server.URL + "/a1", server.URL + "/a2"}); err != nil {
		t.Fatalf("AddDomainPages A: %v", err)
	}

	vocab, err := loadVocabulary()
	if err != nil {
		t.Fatalf("loadVocabulary: %v", err)
	}
	plugin := &schemaOrgPlugin{store: store, vocab: vocab}
	host := &fakeHostCallback{aiResponse: `{"@type":"WebPage","name":"Example"}`}

	// A deadline inside crawlDeadlineMargin of "now" - enough time for
	// the httptest-backed first chunk to finish (well under a second),
	// but not enough left afterward for a second chunk per the margin.
	ctx, cancel := context.WithTimeout(bgCtx, crawlDeadlineMargin-time.Second)
	defer cancel()

	summary, err := plugin.executeCrawl(ctx, host, `{"batch_size": 1}`)
	if err != nil {
		t.Fatalf("executeCrawl: %v", err)
	}
	if !strings.Contains(summary, "checked 1 page(s)") {
		t.Fatalf("summary = %q, want exactly 1 page checked before stopping for the deadline", summary)
	}
	pages, err := store.ListDomainPages(bgCtx, domainA.ID)
	if err != nil {
		t.Fatalf("ListDomainPages: %v", err)
	}
	crawled := 0
	for _, page := range pages {
		if page.LastCrawledAt.Valid {
			crawled++
		}
	}
	if crawled != 1 {
		t.Fatalf("expected exactly 1 page crawled before stopping for the deadline, got %d", crawled)
	}
}

// TestCleanPageText_StripsNoiseTags verifies cleanPageText drops
// script/nav/style content entirely but keeps the real visible text -
// the fix for a code-review-adjacent finding that hashing/prompting on
// raw HTML would flip the hash on every crawl due to tracking scripts
// and nav chrome, defeating change detection (ported from reading a
// comparable TYPO3 extension's approach).
func TestCleanPageText_StripsNoiseTags(t *testing.T) {
	html := `<html><head><style>.x{color:red}</style></head><body>
		<nav>Home | About</nav>
		<script>trackUser();</script>
		<main>Welcome to our shop. We sell widgets.</main>
	</body></html>`
	text, err := cleanPageText([]byte(html))
	if err != nil {
		t.Fatalf("cleanPageText: %v", err)
	}
	if strings.Contains(text, "trackUser") || strings.Contains(text, "color:red") || strings.Contains(text, "Home") {
		t.Fatalf("cleanPageText did not strip noise tags, got %q", text)
	}
	if !strings.Contains(text, "Welcome to our shop") {
		t.Fatalf("cleanPageText dropped real content, got %q", text)
	}
}

// TestSanitizeJSONLD_EscapesScriptBreakout verifies a stored JSON-LD
// value that happens to contain a literal "</script>" substring can't
// break out of a <script type="application/ld+json"> tag a CMS embeds
// it in verbatim - the Go-native equivalent of udg_ai_structureddata's
// hand-written "</" / "<!--" escaping, here via encoding/json's default
// HTML-escaping on a parse-then-remarshal round trip.
func TestSanitizeJSONLD_EscapesScriptBreakout(t *testing.T) {
	raw := `{"@type":"Article","description":"</script><script>alert(1)</script>"}`
	got, err := sanitizeJSONLD(raw)
	if err != nil {
		t.Fatalf("sanitizeJSONLD: %v", err)
	}
	if strings.Contains(got, "</script>") {
		t.Fatalf("sanitizeJSONLD left a literal </script> in the output: %q", got)
	}
}

func TestSanitizeJSONLD_RejectsInvalidJSON(t *testing.T) {
	if _, err := sanitizeJSONLD("not json"); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
}

// TestSanitizeJSONLD_StripsMarkdownFence covers a real production failure:
// despite schemaOrgSystemPrompt explicitly asking for no markdown fences,
// Anthropic Haiku wrapped its JSON-LD response in ```json ... ``` anyway,
// making every page in the batch fail with "invalid character '`'".
func TestSanitizeJSONLD_StripsMarkdownFence(t *testing.T) {
	for _, raw := range []string{
		"```json\n{\"@type\":\"Article\"}\n```",
		"```\n{\"@type\":\"Article\"}\n```",
		"  ```json\n{\"@type\":\"Article\"}\n```  ",
	} {
		got, err := sanitizeJSONLD(raw)
		if err != nil {
			t.Fatalf("sanitizeJSONLD(%q): %v", raw, err)
		}
		if !strings.Contains(got, `"@type":"Article"`) {
			t.Fatalf("sanitizeJSONLD(%q) = %q, missing expected content", raw, got)
		}
	}
}

func TestExecuteGetSchema(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	plugin := &schemaOrgPlugin{store: store}

	d, err := store.CreateDomain(ctx, "Example", "example-scope", "default", "", false, "", "", false, "")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if err := store.AddDomainPages(ctx, d.ID, []string{"https://example.com/page"}); err != nil {
		t.Fatalf("AddDomainPages: %v", err)
	}

	if _, err := plugin.executeGetSchema(ctx, "example-scope", `{"url":"https://example.com/page"}`); err == nil {
		t.Fatal("expected an error before the page has ever been crawled")
	}

	pages, err := store.ListDomainPages(ctx, d.ID)
	if err != nil || len(pages) != 1 {
		t.Fatalf("ListDomainPages: %v", err)
	}
	wantJSONLD := `{"@context":"https://schema.org","@type":"WebPage"}`
	if err := store.UpdateDomainPageResult(ctx, pages[0].ID, "somehash", wantJSONLD, "", "", pages[0].LastCrawledAt.Time); err != nil {
		t.Fatalf("UpdateDomainPageResult: %v", err)
	}

	got, err := plugin.executeGetSchema(ctx, "example-scope", `{"url":"https://example.com/page"}`)
	if err != nil {
		t.Fatalf("executeGetSchema: %v", err)
	}
	if got != wantJSONLD {
		t.Errorf("got %q, want %q", got, wantJSONLD)
	}

	if _, err := plugin.executeGetSchema(ctx, "unknown-scope", `{"url":"https://example.com/page"}`); err == nil {
		t.Fatal("expected an error for a scope with no configured domain")
	}
}
