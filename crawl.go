package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	pluginsdk "gitlab.fimserver.com/ownmemory-sdk/sdk"
	"gitlab.fimserver.com/ownmemory-sdk/sdk/urlsafety"
)

// maxPageBodyBytes caps how much of a page's HTML this plugin reads and
// sends to the AI worker - an unbounded read would let one misbehaving
// site stall or balloon memory for the whole crawl run.
const maxPageBodyBytes = 2 << 20 // 2 MiB

// schemaOrgSystemPrompt is deliberately generic across page types -
// the AI worker picks the fitting schema.org type from page content.
const schemaOrgSystemPrompt = `You generate Schema.org structured data as a single JSON-LD object (a <script type="application/ld+json"> payload, without the surrounding <script> tag). Pick the most fitting Schema.org type(s) for the page content given. Use any "Firmenwissen" (company background) context given to fill in organization/author/publisher details the page itself doesn't state outright. Respond with ONLY the JSON-LD object - no markdown fences, no commentary.`

// defaultCrawlBatchSize bounds pages per round-trip, not total pages per
// "crawl" call - executeCrawl drains the whole queue chunk by chunk.
const defaultCrawlBatchSize = 15

// crawlDeadlineMargin is how much time budget executeCrawl insists on
// before starting another chunk, rather than risk getting killed
// mid-chunk by the job's own deadline.
const crawlDeadlineMargin = 2 * crawlPageTimeout

// crawlPageTimeout bounds one page's own fetch+AI-worker work - without
// it, one slow/hung call could consume the whole batch's time budget.
const crawlPageTimeout = 120 * time.Second

// minRecrawlInterval is the floor below which a page is never due again,
// no matter how often "crawl" runs - without it every page would look
// due on every run. The "Crawl again" button is exempt by design.
const minRecrawlInterval = time.Hour

// autoApproveInterval is the equivalent pacing floor for
// autoApproveDomainPages - its own constant since the two may need to
// diverge later, even though they share a value today.
const autoApproveInterval = time.Hour

// crawlPayload is "crawl"'s own optional PayloadJSON shape - a caller
// may override the batch size. RowActionValue is set instead, never
// together with BatchSize, for the per-row "Crawl again" button.
type crawlPayload struct {
	BatchSize      int    `json:"batch_size"`
	RowActionValue string `json:"row_action_value"`
}

// executeCrawl drains every currently due page (stalest first), chunk by
// chunk, until the queue is empty or the deadline nears. One broken
// page/domain never blocks the rest.
func (plugin *schemaOrgPlugin) executeCrawl(ctx context.Context, host pluginsdk.HostCallback, payloadJSON string) (string, error) {
	batchSize := defaultCrawlBatchSize
	if payloadJSON != "" {
		var payload crawlPayload
		if err := json.Unmarshal([]byte(payloadJSON), &payload); err == nil {
			if payload.RowActionValue != "" {
				return plugin.crawlForceURL(ctx, host, payload.RowActionValue)
			}
			if payload.BatchSize > 0 {
				batchSize = payload.BatchSize
			}
		}
	}

	// Opt-in auto-approval runs once per "crawl" call, before the due-queue
	// drain below, so newly approved pages are immediately eligible this
	// same run - never for the single-URL "Crawl again" path above.
	allDomains, err := plugin.store.ListDomains(ctx)
	if err != nil {
		return "", err
	}
	for _, d := range allDomains {
		if !d.AutoApprovePages {
			continue
		}
		// autoApproveInterval paces the (comparatively expensive) sitemap
		// re-check to once per interval, not once per crawl tick.
		if d.LastAutoApprovedAt.Valid && time.Since(d.LastAutoApprovedAt.Time) < autoApproveInterval {
			continue
		}
		// Same budget check as the due-queue drain further down - without
		// it, several domains' sitemap fetches could exhaust a job's whole
		// time budget, leaving nothing for the actual page crawl.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < crawlDeadlineMargin {
			break
		}
		approved, approveErr := plugin.autoApproveDomainPages(ctx, d)
		now := time.Now().UTC()
		if touchErr := plugin.store.TouchDomainAutoApproved(ctx, d.ID, now); touchErr != nil {
			// Best-effort bookkeeping only - must not fail the whole crawl.
			_ = touchErr
		}
		switch {
		case approveErr != nil:
			// Recorded in the same crawl log as page-crawl failures - a
			// silently-broken sitemap must be visible, not swallowed.
			_ = plugin.store.CreateCrawlRun(ctx, crawlRun{
				ID: uuid.NewString(), DomainID: d.ID, StartedAt: now, FinishedAt: now,
				Status: "auto-approve failed: " + approveErr.Error(), DetailJSON: "[]",
			})
		case approved > 0:
			_ = plugin.store.CreateCrawlRun(ctx, crawlRun{
				ID: uuid.NewString(), DomainID: d.ID, StartedAt: now, FinishedAt: now,
				PagesChanged: approved, Status: fmt.Sprintf("ok (auto-approved %d new page(s))", approved), DetailJSON: "[]",
			})
		}
	}

	// cutoff lets repeated chunks drain the queue within this call, and
	// minRecrawlInterval keeps a page from immediately looking due again.
	cutoff := time.Now().UTC().Add(-minRecrawlInterval)

	totalChecked, totalChanged := 0, 0
	domainsTouched := map[string]bool{}
	for {
		pages, err := plugin.store.ListPagesDueForCrawl(ctx, batchSize, cutoff)
		if err != nil {
			return "", err
		}
		if len(pages) == 0 {
			break // queue drained for this run
		}

		domains, err := plugin.store.ListDomains(ctx)
		if err != nil {
			return "", err
		}
		domainByID := make(map[string]domain, len(domains))
		for _, d := range domains {
			domainByID[d.ID] = d
		}

		// Group this chunk's pages by domain - each domain touched gets
		// its own crawl_runs row, same one-row-per-domain-per-run shape
		// the crawl log already shows, just scoped to this chunk now.
		pagesByDomain := make(map[string][]domainPage)
		var domainOrder []string
		for _, page := range pages {
			if _, ok := pagesByDomain[page.DomainID]; !ok {
				domainOrder = append(domainOrder, page.DomainID)
			}
			pagesByDomain[page.DomainID] = append(pagesByDomain[page.DomainID], page)
		}

		for _, domainID := range domainOrder {
			d, found := domainByID[domainID]
			if !found {
				continue // domain was deleted after this page was queued for crawling
			}
			checked, changed, err := plugin.crawlPageBatch(ctx, host, d, pagesByDomain[domainID])
			totalChecked += checked
			totalChanged += changed
			domainsTouched[domainID] = true
			if err != nil {
				// Logged via the crawl_runs row crawlPageBatch itself writes
				// (status captures the error) - nothing more to do here
				// than move on to the next domain.
				continue
			}
		}

		// Checked after a chunk, not before the first one, so a job
		// timeout shorter than crawlDeadlineMargin can still finish one
		// chunk instead of draining zero pages at a time.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < crawlDeadlineMargin {
			break // not enough time left for another chunk - rest is for the next scheduled run
		}
	}
	if totalChecked == 0 {
		return "no pages due for crawling", nil
	}
	return fmt.Sprintf("checked %d page(s) across %d domain(s), %d page(s) changed", totalChecked, len(domainsTouched), totalChanged), nil
}

// crawlForceURL is the per-row "Crawl again" button path - recrawls
// exactly this one URL right now, bypassing the due-ness check entirely
// regardless of when the page was last crawled.
func (plugin *schemaOrgPlugin) crawlForceURL(ctx context.Context, host pluginsdk.HostCallback, targetURL string) (string, error) {
	domains, err := plugin.store.ListDomains(ctx)
	if err != nil {
		return "", err
	}
	for _, d := range domains {
		pages, err := plugin.store.ListDomainPages(ctx, d.ID)
		if err != nil {
			return "", err
		}
		for _, page := range pages {
			if page.URL != targetURL {
				continue
			}
			checked, changed, err := plugin.crawlPageBatch(ctx, host, d, []domainPage{page})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("checked %d page(s), %d page(s) changed", checked, changed), nil
		}
	}
	return "", fmt.Errorf("page %q is not tracked by any domain", targetURL)
}

// crawlPageBatch processes pages (already known to belong to d) and
// writes one crawl_runs row for this batch.
func (plugin *schemaOrgPlugin) crawlPageBatch(ctx context.Context, host pluginsdk.HostCallback, d domain, pages []domainPage) (checked, changed int, err error) {
	startedAt := time.Now().UTC()
	var details []pageCrawlDetail
	for _, page := range pages {
		pageChanged, validation, pageErr := plugin.crawlPage(ctx, host, d, page)
		checked++
		detail := pageCrawlDetail{URL: page.URL, Changed: pageChanged, ValidationErrors: validation.Errors, ValidationWarnings: validation.Warnings}
		if pageErr != nil {
			detail.Error = pageErr.Error()
			// Touch the page even on failure - otherwise a page that fails
			// every time would crowd out every other due page forever.
			if touchErr := plugin.store.TouchDomainPageCrawled(ctx, page.ID, time.Now().UTC()); touchErr != nil {
				detail.Error += fmt.Sprintf(" (also failed to record attempt: %v)", touchErr)
			}
		} else if pageChanged {
			changed++
		}
		details = append(details, detail)
	}
	detailJSON, jsonErr := json.Marshal(details)
	if jsonErr != nil {
		detailJSON = []byte("[]")
	}
	runErr := plugin.store.CreateCrawlRun(ctx, crawlRun{
		ID: uuid.NewString(), DomainID: d.ID, StartedAt: startedAt, FinishedAt: time.Now().UTC(),
		PagesChecked: checked, PagesChanged: changed, Status: "ok", DetailJSON: string(detailJSON),
	})
	return checked, changed, runErr
}

// crawlPage fetches one page, compares its content hash, and - only on
// a change - regenerates and validates its JSON-LD via the AI worker,
// with one bounded correction attempt.
func (plugin *schemaOrgPlugin) crawlPage(ctx context.Context, host pluginsdk.HostCallback, d domain, page domainPage) (changed bool, result validationResult, err error) {
	// Bounded independently of ctx (the overall job/batch deadline) - see
	// crawlPageTimeout's doc comment.
	pageCtx, cancel := context.WithTimeout(ctx, crawlPageTimeout)
	defer cancel()

	body, err := fetchPageBody(pageCtx, page.URL)
	if err != nil {
		return false, validationResult{}, fmt.Errorf("fetch page: %w", err)
	}
	// Hash/prompt on the cleaned text, not the raw HTML - see
	// cleanPageText's doc comment for why.
	pageText, err := cleanPageText(body)
	if err != nil {
		return false, validationResult{}, fmt.Errorf("clean page content: %w", err)
	}
	hash := sha256.Sum256([]byte(pageText))
	contentHash := hex.EncodeToString(hash[:])
	now := time.Now().UTC()
	if contentHash == page.ContentHash {
		return false, validationResult{}, plugin.store.TouchDomainPageCrawled(pageCtx, page.ID, now)
	}

	userPrompt, err := buildSchemaOrgUserPrompt(pageCtx, host, d, page.URL, pageText)
	if err != nil {
		return false, validationResult{}, err
	}
	jsonLD, err := host.CallAIWorker(pageCtx, d.AIProfileID, schemaOrgSystemPrompt, userPrompt)
	if err != nil {
		return false, validationResult{}, fmt.Errorf("generate schema.org data: %w", err)
	}
	sanitizedJSONLD, err := sanitizeJSONLD(jsonLD)
	if err != nil {
		return false, validationResult{}, fmt.Errorf("AI worker returned invalid JSON-LD: %w", err)
	}

	validation := validateJSONLD(plugin.vocab, sanitizedJSONLD)
	if validation.hasIssues() {
		sanitizedJSONLD, validation = plugin.correctJSONLD(pageCtx, host, d.AIProfileID, sanitizedJSONLD, validation)
	}

	if err := plugin.store.UpdateDomainPageResult(pageCtx, page.ID, contentHash, sanitizedJSONLD,
		strings.Join(validation.Errors, "\n"), strings.Join(validation.Warnings, "\n"), now); err != nil {
		return false, validationResult{}, err
	}
	return true, validation, nil
}

// correctJSONLD runs exactly one correction attempt, never a loop - a
// failing correction call just falls back to the original jsonLD.
func (plugin *schemaOrgPlugin) correctJSONLD(ctx context.Context, host pluginsdk.HostCallback, aiProfileID, jsonLD string, original validationResult) (string, validationResult) {
	correctionPrompt := buildCorrectionPrompt(jsonLD, original)
	// No system prompt - the correction template is self-contained, no
	// global/site prefix worth separating out.
	corrected, err := host.CallAIWorker(ctx, aiProfileID, "", correctionPrompt)
	if err != nil {
		return jsonLD, original
	}
	correctedSanitized, err := sanitizeJSONLD(corrected)
	if err != nil {
		return jsonLD, original
	}
	return correctedSanitized, validateJSONLD(plugin.vocab, correctedSanitized)
}

// buildCorrectionPrompt asks the AI worker to fix a JSON-LD document
// validateJSONLD found issues with.
func buildCorrectionPrompt(jsonLD string, result validationResult) string {
	var b strings.Builder
	b.WriteString("The following Schema.org JSON-LD has validation issues. Fix them and respond with ONLY the corrected JSON-LD object - no markdown fences, no commentary.\n\nJSON-LD:\n")
	b.WriteString(jsonLD)
	b.WriteString("\n\nIssues found:\n")
	for _, issue := range result.Errors {
		b.WriteString("- ERROR: " + issue + "\n")
	}
	for _, issue := range result.Warnings {
		b.WriteString("- WARNING: " + issue + "\n")
	}
	return b.String()
}

// sanitizeJSONLD validates raw is well-formed JSON and re-encodes it,
// which HTML-escapes "<", ">" and "&" - so a literal "</script>" can't
// end the script element early wherever a CMS embeds the result.
func sanitizeJSONLD(raw string) (string, error) {
	var parsed any
	if err := json.Unmarshal([]byte(stripMarkdownFence(raw)), &parsed); err != nil {
		return "", err
	}
	escaped, err := json.Marshal(parsed)
	if err != nil {
		return "", fmt.Errorf("re-marshal: %w", err)
	}
	return string(escaped), nil
}

// prettyPrintJSONLD re-indents an already-sanitized JSON-LD value for the
// admin's "View JSON-LD" modal only - stored/API values stay compact.
// A value that somehow fails to parse falls back to showing it verbatim.
func prettyPrintJSONLD(stored string) string {
	if stored == "" {
		return ""
	}
	var parsed any
	if err := json.Unmarshal([]byte(stored), &parsed); err != nil {
		return stored
	}
	indented, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return stored
	}
	return string(indented)
}

// stripMarkdownFence removes a wrapping ```json / ``` code fence - some
// AI backends add one despite being asked not to. No-op if unfenced.
func stripMarkdownFence(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "```") {
		return raw
	}
	trimmed = strings.TrimPrefix(trimmed, "```")
	if newline := strings.IndexByte(trimmed, '\n'); newline != -1 && strings.TrimSpace(trimmed[:newline]) != "" {
		trimmed = trimmed[newline+1:]
	}
	trimmed = strings.TrimSuffix(strings.TrimSpace(trimmed), "```")
	return strings.TrimSpace(trimmed)
}

func fetchPageBody(ctx context.Context, url string) ([]byte, error) {
	// Re-checked here, not only at discovery time - this runs long after
	// a URL was first accepted, so a changed DNS answer can't slip a
	// request through to a private/internal address.
	if err := urlsafety.RejectPrivateTarget(url); err != nil {
		return nil, fmt.Errorf("page url: %w", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, discoverHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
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
	return io.ReadAll(io.LimitReader(resp.Body, maxPageBodyBytes))
}

// buildSchemaOrgUserPrompt assembles the cleaned page text plus both of
// a domain's combinable "Firmenwissen" sources - the free text field
// and, if enabled, the domain's own OwnMemory scope.
func buildSchemaOrgUserPrompt(ctx context.Context, host pluginsdk.HostCallback, d domain, url, pageText string) (string, error) {
	prompt := fmt.Sprintf("Page URL: %s\n\nPage content:\n%s", url, pageText)
	if d.FirmenwissenText != "" {
		prompt += "\n\nFirmenwissen (company background, manually maintained):\n" + d.FirmenwissenText
	}
	if d.ReadFromScope {
		entries, err := host.ReadMemory(ctx, d.Scope, "", nil, 20)
		if err != nil {
			return "", fmt.Errorf("read firmenwissen from scope %q: %w", d.Scope, err)
		}
		if len(entries) > 0 {
			prompt += "\n\nFirmenwissen (from OwnMemory scope " + d.Scope + "):"
			for _, entry := range entries {
				prompt += "\n- " + entry.Content
			}
		}
	}
	return prompt, nil
}
