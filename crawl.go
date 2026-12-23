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
// sends to the AI worker - a customer page this large is almost
// certainly not meant to be read as one document, and an unbounded read
// would let one misbehaving site stall/balloon memory for the whole
// crawl run.
const maxPageBodyBytes = 2 << 20 // 2 MiB

// schemaOrgSystemPrompt is deliberately generic across page types
// (article, product, local business, ...) rather than hardcoding one
// schema.org type - the AI worker picks the fitting type itself from
// the page content.
const schemaOrgSystemPrompt = `You generate Schema.org structured data as a single JSON-LD object (a <script type="application/ld+json"> payload, without the surrounding <script> tag). Pick the most fitting Schema.org type(s) for the page content given. Use any "Firmenwissen" (company background) context given to fill in organization/author/publisher details the page itself doesn't state outright. Respond with ONLY the JSON-LD object - no markdown fences, no commentary.`

// defaultCrawlBatchSize bounds how many pages one database round-trip
// pulls and processes before executeCrawl checks the remaining time
// budget and pulls the next chunk - it does NOT cap how many pages one
// "crawl" call processes in total. executeCrawl drains every currently
// due page (like a queue worker processing jobs back-to-back, not one
// chunk per scheduled tick), chunking only so a single huge domain
// doesn't hold one database query/crawl_runs row for its entire,
// possibly very long, crawl. See memory/project_schemaorg_generator_idea.md.
const defaultCrawlBatchSize = 15

// crawlDeadlineMargin is how much of the job's remaining time budget
// executeCrawl insists on having left before starting another chunk -
// below this, it stops and leaves the rest for the next scheduled run,
// rather than risk getting killed mid-chunk by the job's own deadline
// (DeadlineExceeded/Canceled, the exact production failure that
// crawlPageTimeout and this chunking already guard against per-page).
const crawlDeadlineMargin = 2 * crawlPageTimeout

// crawlPageTimeout bounds one page's own fetch+AI-worker work,
// independent of the overall job deadline passed down as ctx - without
// this, a single slow/hung page (HTTP fetch is already bounded by
// discoverHTTPTimeout, but the AI worker call isn't) can consume the
// whole batch's remaining time budget, failing the entire job with
// DeadlineExceeded/Canceled instead of just that one page.
const crawlPageTimeout = 120 * time.Second

// minRecrawlInterval is the floor below which a page is never
// considered "due" again, regardless of how often "crawl" itself runs
// (a tight cron interval, or repeated manual "Run now" clicks) - without
// it, every invocation's cutoff is simply "now", and since any
// previously-recorded last_crawled_at is always in the past relative to
// that, every page looks due on every single run, re-fetching a
// customer's entire site over HTTP every time even though crawlPage's
// own content-hash check already skips the costly AI call for anything
// unchanged. The one-click "Crawl again" button (crawlForceURL) is
// exempt by design - it never calls ListPagesDueForCrawl at all.
const minRecrawlInterval = time.Hour

// autoApproveInterval is the equivalent pacing floor for
// autoApproveDomainPages (see domain.LastAutoApprovedAt's doc comment) -
// kept as its own constant rather than reusing minRecrawlInterval, since
// the two gate conceptually different things (page re-crawl cadence vs.
// sitemap re-discovery cadence) that may need to diverge later even
// though they currently share the same value.
const autoApproveInterval = time.Hour

// crawlPayload is "crawl"'s own optional PayloadJSON shape - a job (or
// any other caller) may override the batch size; "" or batch_size <= 0
// keeps defaultCrawlBatchSize. RowActionValue is set instead, never
// together with BatchSize, when this call comes from the "Schema.org
// pages" list's per-row "Crawl again" button (pluginsdk.Block's
// ActionField/ActionButtonAction) - its key name is the host's generic
// row-action contract, not schemaorgplugin-specific.
type crawlPayload struct {
	BatchSize      int    `json:"batch_size"`
	RowActionValue string `json:"row_action_value"`
}

// executeCrawl is the "crawl" action's Execute implementation - run by
// the one scheduled internal/jobs entry an admin sets up, or by "Run
// now". It drains every currently due page across every domain
// (ListPagesDueForCrawl, stalest first), one chunk of up to batchSize at
// a time, continuing chunk after chunk like a queue worker until either
// the queue is empty or the job's own deadline is getting close - not
// just one chunk per invocation (see defaultCrawlBatchSize's doc
// comment: a fixed chunk count was never meant to cap total throughput,
// only how much one database round-trip/crawl_runs row covers). One
// broken page/domain never blocks the rest, same degrade-independently
// principle as the admin's own per-block rendering.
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

	// Opt-in auto-approval (see memory/project_schemaorg_generator_idea.md)
	// runs once per "crawl" call, before the due-queue drain below, so
	// newly approved pages are immediately eligible this same run - never
	// for the single-URL "Crawl again" path above, which already returned.
	allDomains, err := plugin.store.ListDomains(ctx)
	if err != nil {
		return "", err
	}
	for _, d := range allDomains {
		if !d.AutoApprovePages {
			continue
		}
		// autoApproveInterval paces the (comparatively expensive, one or
		// more full sitemap HTTP fetches plus a domain_pages scan) re-check
		// to once per interval, not once per crawl tick - see
		// domain.LastAutoApprovedAt's doc comment.
		if d.LastAutoApprovedAt.Valid && time.Since(d.LastAutoApprovedAt.Time) < autoApproveInterval {
			continue
		}
		// Same budget check as the due-queue drain further down - without
		// it, several AutoApprovePages domains' sitemap fetches could by
		// themselves exhaust a job's whole time budget, leaving nothing
		// for the actual page crawl this run. Stop and leave the rest
		// (this domain included) for the next scheduled run.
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
			// Recorded in the same crawl log an admin already checks for
			// page-crawl failures - a silently-broken sitemap (the
			// observability gap this feature could otherwise reintroduce)
			// must be visible, not just swallowed.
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

	// cutoff does two jobs at once: within this one call, it makes
	// repeated chunks actually drain the queue (ListPagesDueForCrawl
	// excludes anything touched at or after call start, so a page this
	// run just crawled can never come back as a LIMIT filler once every
	// genuinely-due page is gone); across separate calls, subtracting
	// minRecrawlInterval keeps a page recently crawled by an earlier
	// call from immediately looking due again on this one too.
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
		// chunk instead of draining the queue zero pages at a time -
		// only a SECOND chunk risks getting killed mid-flight by it.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < crawlDeadlineMargin {
			break // not enough time left for another chunk - rest is for the next scheduled run
		}
	}
	if totalChecked == 0 {
		return "no pages due for crawling", nil
	}
	return fmt.Sprintf("checked %d page(s) across %d domain(s), %d page(s) changed", totalChecked, len(domainsTouched), totalChanged), nil
}

// crawlForceURL is the "Schema.org pages" list's per-row "Crawl again"
// button path - recrawls exactly this one URL right now, bypassing
// ListPagesDueForCrawl's due-ness check entirely (unlike the normal
// queue-drain path above, this always runs regardless of when the page
// was last crawled).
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
			// Touch the page even on failure - ListPagesDueForCrawl sorts
			// NULL last_crawled_at first, so a page that fails every time
			// (dead link, misconfigured AI worker) would otherwise crowd
			// out every other due page in every future batch forever.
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
// a change - asks the AI worker to regenerate its JSON-LD, validates
// the result against the schema.org vocabulary, and runs one bounded
// correction attempt if validateJSONLD found issues. Returns
// changed=false, a zero validationResult, err=nil for an unchanged page
// (the common case once a domain has been crawled once) - validation
// only re-runs when the page's content actually changed, same as the
// AI call itself.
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

// correctJSONLD runs exactly one correction attempt - mirrors
// udg_ai_structureddata's own "never a loop" design: whatever the
// single retry leaves (errors included) is returned as final, rather
// than retried further. A correction call that itself fails (network
// error, invalid JSON back) just falls back to the original
// jsonLD/original, since one failed correction attempt is not a reason
// to lose an otherwise-generated result.
func (plugin *schemaOrgPlugin) correctJSONLD(ctx context.Context, host pluginsdk.HostCallback, aiProfileID, jsonLD string, original validationResult) (string, validationResult) {
	correctionPrompt := buildCorrectionPrompt(jsonLD, original)
	// No system prompt - the correction template is self-contained and
	// has no global/site prefix worth separating out, same reasoning as
	// udg_ai_structureddata's buildCorrectionPrompt.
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

// sanitizeJSONLD validates that raw is well-formed JSON and re-encodes
// it through encoding/json, which HTML-escapes "<", ">" and "&"
// (\u003c, \u003e, \u0026) by default. This is the same protection
// udg_ai_structureddata applies by hand-replacing "</" and "<!--"
// before embedding JSON-LD inline in a <script> tag - a page value
// that happened to contain a literal "</script>" could otherwise end
// the script element early wherever a CMS embeds get_schema's result
// verbatim. Reusing Go's standard encoder gets this for free, plus a
// free validation that the AI worker actually returned parseable JSON
// before it's ever stored.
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
// admin's "View JSON-LD" modal - the stored value and get_schema's API
// response stay compact (sanitizeJSONLD's canonical form); this is purely
// a display convenience, so a stored value that somehow fails to parse
// (shouldn't happen - it already passed sanitizeJSONLD once) falls back
// to showing it verbatim rather than hiding it.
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

// stripMarkdownFence removes a wrapping ```json / ``` code fence - despite
// schemaOrgSystemPrompt explicitly asking for none, some AI backends
// (observed with Anthropic Haiku) add one anyway. A no-op if raw isn't
// fenced.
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
	// Re-checked here, not only at discovery time (discover.go) - this
	// runs on a recurring cron job, long after a page URL was first
	// accepted, so a DNS answer that changes in between can't slip a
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

// buildSchemaOrgUserPrompt assembles the page content (already cleaned
// by cleanPageText - plain text, not HTML) plus both of a domain's
// independent, combinable "Firmenwissen" sources - the free text field
// (always available) and, if enabled, the domain's own OwnMemory scope
// (needs the admin to have granted this plugin read access to that
// scope - see the admin's generic "grant scope" action; if it hasn't
// been granted yet, ReadMemory below degrades to a normal per-page
// error rather than failing differently from any other fetch error).
// See memory/project_schemaorg_generator_idea.md.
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
