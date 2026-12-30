package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gitlab.fimserver.com/ownmemory-sdk/sdk/urlsafety"
)

// discoverHTTPTimeout bounds both the sitemap fetch here and every page
// fetch in crawl.go - an unreachable or slow customer site must not hang
// an entire crawl/discovery run.
const discoverHTTPTimeout = 15 * time.Second

// crawlerHTTPClient is shared by the sitemap and page fetches -
// urlsafety.SafeTransport re-validates the address at dial time,
// including across redirects, the real SSRF boundary here.
var crawlerHTTPClient = &http.Client{Transport: urlsafety.SafeTransport()}

// sitemapURLSet mirrors just enough of the sitemap.xml schema to pull
// out <loc> values - every other element is intentionally ignored.
type sitemapURLSet struct {
	URLs []struct {
		Loc string `xml:"loc"`
	} `xml:"url"`
}

// discoverCandidateURLs unions a domain's sitemaps and manual URL list
// (both newline-separated), deduplicated, first-seen order.
func discoverCandidateURLs(ctx context.Context, sitemapURLs, manualURLs string) ([]string, error) {
	seen := map[string]bool{}
	var candidates []string
	add := func(url string) {
		url = strings.TrimSpace(url)
		if url == "" || seen[url] {
			return
		}
		seen[url] = true
		candidates = append(candidates, url)
	}

	for _, line := range strings.Split(manualURLs, "\n") {
		line = strings.TrimSpace(line)
		// Skip (not error out on) a manual entry pointing at a private/
		// internal address, so one bad line doesn't block the rest of
		// an admin's list.
		if line != "" && urlsafety.RejectPrivateTarget(line) != nil {
			continue
		}
		add(line)
	}

	for _, sitemapURL := range strings.Split(sitemapURLs, "\n") {
		sitemapURL = strings.TrimSpace(sitemapURL)
		if sitemapURL == "" {
			continue
		}
		locs, err := fetchSitemapLocs(ctx, sitemapURL)
		if err != nil {
			return candidates, fmt.Errorf("fetch sitemap %q: %w", sitemapURL, err)
		}
		for _, loc := range locs {
			// A sitemap's <loc> entries are third-party content - only
			// accept ones on the same registrable domain, never one
			// resolving to a private address.
			if sameDomain, err := urlsafety.SameRegistrableDomain(loc, sitemapURL); err != nil || !sameDomain {
				continue
			}
			if urlsafety.RejectPrivateTarget(loc) != nil {
				continue
			}
			add(loc)
		}
	}
	return candidates, nil
}

func fetchSitemapLocs(ctx context.Context, sitemapURL string) ([]string, error) {
	if err := urlsafety.RejectPrivateTarget(sitemapURL); err != nil {
		return nil, fmt.Errorf("sitemap url: %w", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, discoverHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, sitemapURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := crawlerHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20)) // 10 MiB cap, a sitemap this large is almost certainly wrong
	if err != nil {
		return nil, err
	}
	var urlSet sitemapURLSet
	if err := xml.Unmarshal(body, &urlSet); err != nil {
		return nil, fmt.Errorf("parse sitemap xml: %w", err)
	}
	locs := make([]string, 0, len(urlSet.URLs))
	for _, entry := range urlSet.URLs {
		locs = append(locs, entry.Loc)
	}
	return locs, nil
}

// matchesExcludePattern reports whether url contains any non-empty line
// of patterns (newline-separated) as a case-insensitive substring -
// deliberately simple, no glob/regex syntax to learn.
func matchesExcludePattern(url, patterns string) bool {
	lowerURL := strings.ToLower(url)
	for _, line := range strings.Split(patterns, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if line == "" {
			continue
		}
		if strings.Contains(lowerURL, line) {
			return true
		}
	}
	return false
}

// autoApproveDomainPages is executeCrawl's opt-in replacement for the
// manual discover_pages checklist - adds every not-yet-tracked,
// non-excluded candidate straight to domain_pages.
func (plugin *schemaOrgPlugin) autoApproveDomainPages(ctx context.Context, d domain) (int, error) {
	candidates, err := discoverCandidateURLs(ctx, d.SitemapURL, d.ManualURLs)
	if err != nil {
		return 0, err
	}
	tracked, err := plugin.store.ListDomainPages(ctx, d.ID)
	if err != nil {
		return 0, err
	}
	alreadyTracked := make(map[string]bool, len(tracked))
	for _, page := range tracked {
		alreadyTracked[page.URL] = true
	}
	var toApprove []string
	for _, url := range candidates {
		if alreadyTracked[url] || matchesExcludePattern(url, d.ExcludePatterns) {
			continue
		}
		toApprove = append(toApprove, url)
	}
	if len(toApprove) == 0 {
		return 0, nil
	}
	if err := plugin.store.AddDomainPages(ctx, d.ID, toApprove); err != nil {
		return 0, err
	}
	return len(toApprove), nil
}

type discoverPagesRequest struct {
	ID          string   `json:"id"`
	SelectedIDs []string `json:"selected_ids"`
}

func (plugin *schemaOrgPlugin) executeDiscoverPages(ctx context.Context, payloadJSON string) (string, error) {
	var req discoverPagesRequest
	if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
		return "", fmt.Errorf("parse discover_pages payload: %w", err)
	}
	if req.ID == "" {
		return "", fmt.Errorf("open this block from the domain list above (it needs to know which domain)")
	}
	// The checklist block's confirm step POSTs back to this same Action
	// with "selected_ids" set (one Action serves both the candidate
	// listing and the confirmed selection) - handle that here instead.
	if len(req.SelectedIDs) > 0 {
		if err := plugin.store.AddDomainPages(ctx, req.ID, req.SelectedIDs); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d page(s) added - they'll get their Schema.org JSON-LD on the next crawl run", len(req.SelectedIDs)), nil
	}

	d, found, err := plugin.store.GetDomain(ctx, req.ID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("domain %q not found", req.ID)
	}
	candidates, err := discoverCandidateURLs(ctx, d.SitemapURL, d.ManualURLs)
	if err != nil {
		return "", err
	}
	alreadyTracked, err := plugin.store.ListDomainPages(ctx, d.ID)
	if err != nil {
		return "", err
	}
	trackedSince := make(map[string]time.Time, len(alreadyTracked))
	for _, page := range alreadyTracked {
		trackedSince[page.URL] = page.CreatedAt
	}
	payload := listPayload{Columns: []string{"URL", "Tracked since"}}
	for _, url := range candidates {
		status := "-"
		if since, ok := trackedSince[url]; ok {
			status = "tracked (date unknown)"
			if !since.IsZero() {
				status = since.Format("2006-01-02 15:04")
			}
		}
		payload.Rows = append(payload.Rows, listPayloadRow{ID: url, Cells: []string{url, status}})
	}
	return marshalResult(payload)
}
