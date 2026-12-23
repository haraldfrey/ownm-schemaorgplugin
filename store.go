package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // pure-Go driver: no CGO, same cross-compile constraint as the host (see internal/store/store.go)
)

// domain is one customer site this plugin manages - see
// memory/project_schemaorg_generator_idea.md's "one domain = one
// OwnMemory scope" decision.
type domain struct {
	ID               string
	Name             string
	Scope            string
	AIProfileID      string
	FirmenwissenText string
	ReadFromScope    bool
	// SitemapURL/ManualURLs are discover_pages' two candidate-URL
	// sources - SitemapURL is itself a newline-separated list of one or
	// more sitemap.xml URLs (fetched+parsed, e.g. separate per-language
	// sitemaps), ManualURLs a newline-separated list typed by the admin -
	// stored on the domain rather than re-asked on every discovery, so
	// the "Domain hinzufügen" action and the checklist block's
	// discover_pages call never duplicate input. All may be set;
	// discover_pages just unions whatever candidates any source yields.
	// See memory/project_schemaorg_generator_idea.md.
	SitemapURL string
	ManualURLs string
	// AutoApprovePages/ExcludePatterns let an admin opt a domain out of
	// discover_pages' manual-checklist-only default - needed for large
	// sites (many editors, tens of thousands of pages) where reviewing
	// every newly appeared sitemap page by hand doesn't scale. See
	// memory/project_schemaorg_generator_idea.md for why manual-only is
	// still the default (unwanted legal/internal pages, uncontrolled AI
	// worker cost). ExcludePatterns is newline-separated, each line a
	// case-insensitive substring matched against the URL - only consulted
	// on the automatic path, never hides a candidate from the manual
	// checklist.
	AutoApprovePages bool
	ExcludePatterns  string
	// LastAutoApprovedAt gates how often autoApproveDomainPages actually
	// re-fetches this domain's sitemap(s) - without it, a recurring crawl
	// schedule would re-download and re-parse every configured sitemap
	// (plus a full domain_pages scan) on every single tick forever, even
	// when nothing changed. Set after every attempt, success or failure,
	// so a broken/unreachable sitemap is retried at the same paced
	// interval too, not hammered every tick.
	LastAutoApprovedAt sql.NullTime
	CreatedAt          time.Time
}

// domainPage is one URL tracked under a domain - ContentHash/LastJSONLD
// are empty until the first crawl run actually processes it.
// ValidationErrors/ValidationWarnings are validateJSONLD's output for
// LastJSONLD (newline-separated, matching udg_ai_structureddata's own
// storage convention) - set even when LastJSONLD came from the one
// allowed correction attempt and still has issues, so the admin's
// crawl-log detail view can surface them.
type domainPage struct {
	ID                 string
	DomainID           string
	URL                string
	ContentHash        string
	LastJSONLD         string
	ValidationErrors   string
	ValidationWarnings string
	LastCrawledAt      sql.NullTime
	CreatedAt          time.Time
}

// crawlRun is one completed "crawl" action invocation for one domain -
// DetailJSON is a JSON-encoded []pageCrawlDetail, shown by get_crawl_detail.
type crawlRun struct {
	ID           string
	DomainID     string
	StartedAt    time.Time
	FinishedAt   time.Time
	PagesChecked int
	PagesChanged int
	Status       string
	DetailJSON   string
}

type pageCrawlDetail struct {
	URL                string   `json:"url"`
	Changed            bool     `json:"changed"`
	Error              string   `json:"error,omitempty"`
	ValidationErrors   []string `json:"validation_errors,omitempty"`
	ValidationWarnings []string `json:"validation_warnings,omitempty"`
}

type pluginStore struct {
	db *sql.DB
}

func openStore(path string) (*pluginStore, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // modernc.org/sqlite: avoid SQLITE_BUSY under concurrent Execute calls
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS domains (
			id                 TEXT PRIMARY KEY,
			name               TEXT NOT NULL,
			scope              TEXT NOT NULL UNIQUE,
			ai_profile_id      TEXT NOT NULL,
			firmenwissen_text  TEXT NOT NULL DEFAULT '',
			read_from_scope    INTEGER NOT NULL DEFAULT 0,
			sitemap_url        TEXT NOT NULL DEFAULT '',
			manual_urls        TEXT NOT NULL DEFAULT '',
			auto_approve_pages    INTEGER NOT NULL DEFAULT 0,
			exclude_patterns      TEXT NOT NULL DEFAULT '',
			last_auto_approved_at TEXT,
			created_at            TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS domain_pages (
			id                  TEXT PRIMARY KEY,
			domain_id           TEXT NOT NULL,
			url                 TEXT NOT NULL,
			content_hash        TEXT NOT NULL DEFAULT '',
			last_jsonld         TEXT NOT NULL DEFAULT '',
			validation_errors   TEXT NOT NULL DEFAULT '',
			validation_warnings TEXT NOT NULL DEFAULT '',
			last_crawled_at     TEXT,
			created_at          TEXT NOT NULL DEFAULT '',
			UNIQUE(domain_id, url)
		);
		CREATE TABLE IF NOT EXISTS crawl_runs (
			id            TEXT PRIMARY KEY,
			domain_id     TEXT NOT NULL,
			started_at    TEXT NOT NULL,
			finished_at   TEXT NOT NULL,
			pages_checked INTEGER NOT NULL,
			pages_changed INTEGER NOT NULL,
			status        TEXT NOT NULL,
			detail_json   TEXT NOT NULL DEFAULT '[]'
		);
	`); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	// Migration for domain_pages rows created before created_at existed -
	// same ignore-duplicate-column convention as internal/store/store.go.
	if _, err := db.Exec(`ALTER TABLE domain_pages ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("migrate domain_pages.created_at: %w", err)
	}
	// Migration for domains rows created before auto-approve existed -
	// same ignore-duplicate-column convention.
	if _, err := db.Exec(`ALTER TABLE domains ADD COLUMN auto_approve_pages INTEGER NOT NULL DEFAULT 0`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("migrate domains.auto_approve_pages: %w", err)
	}
	if _, err := db.Exec(`ALTER TABLE domains ADD COLUMN exclude_patterns TEXT NOT NULL DEFAULT ''`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("migrate domains.exclude_patterns: %w", err)
	}
	if _, err := db.Exec(`ALTER TABLE domains ADD COLUMN last_auto_approved_at TEXT`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("migrate domains.last_auto_approved_at: %w", err)
	}
	return &pluginStore{db: db}, nil
}

func (store *pluginStore) Close() error {
	return store.db.Close()
}

const domainColumns = "id, name, scope, ai_profile_id, firmenwissen_text, read_from_scope, sitemap_url, manual_urls, auto_approve_pages, exclude_patterns, last_auto_approved_at, created_at"

const domainPageColumns = "id, domain_id, url, content_hash, last_jsonld, validation_errors, validation_warnings, last_crawled_at, created_at"

func (store *pluginStore) CreateDomain(ctx context.Context, name, scope, aiProfileID, firmenwissenText string, readFromScope bool, sitemapURL, manualURLs string, autoApprovePages bool, excludePatterns string) (domain, error) {
	newDomain := domain{
		ID: uuid.NewString(), Name: name, Scope: scope, AIProfileID: aiProfileID,
		FirmenwissenText: firmenwissenText, ReadFromScope: readFromScope,
		SitemapURL: sitemapURL, ManualURLs: manualURLs,
		AutoApprovePages: autoApprovePages, ExcludePatterns: excludePatterns, CreatedAt: time.Now().UTC(),
	}
	_, err := store.db.ExecContext(ctx,
		`INSERT INTO domains (`+domainColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		newDomain.ID, newDomain.Name, newDomain.Scope, newDomain.AIProfileID, newDomain.FirmenwissenText, newDomain.ReadFromScope,
		newDomain.SitemapURL, newDomain.ManualURLs, newDomain.AutoApprovePages, newDomain.ExcludePatterns, nil, newDomain.CreatedAt.Format(time.RFC3339))
	if err != nil {
		return domain{}, fmt.Errorf("insert domain: %w", err)
	}
	return newDomain, nil
}

func (store *pluginStore) ListDomains(ctx context.Context) ([]domain, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT `+domainColumns+` FROM domains ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("query domains: %w", err)
	}
	defer rows.Close()
	var domains []domain
	for rows.Next() {
		d, err := scanDomain(rows)
		if err != nil {
			return nil, err
		}
		domains = append(domains, d)
	}
	return domains, rows.Err()
}

func (store *pluginStore) GetDomain(ctx context.Context, id string) (domain, bool, error) {
	row := store.db.QueryRowContext(ctx, `SELECT `+domainColumns+` FROM domains WHERE id = ?`, id)
	d, err := scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain{}, false, nil
	}
	if err != nil {
		return domain{}, false, fmt.Errorf("query domain %q: %w", id, err)
	}
	return d, true, nil
}

// GetDomainByScope is get_schema's lookup - Call.Scope (resolved by the
// host from the caller's bearer token) names the domain, never a
// domain id the external caller would otherwise have to know.
func (store *pluginStore) GetDomainByScope(ctx context.Context, scope string) (domain, bool, error) {
	row := store.db.QueryRowContext(ctx, `SELECT `+domainColumns+` FROM domains WHERE scope = ?`, scope)
	d, err := scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain{}, false, nil
	}
	if err != nil {
		return domain{}, false, fmt.Errorf("query domain for scope %q: %w", scope, err)
	}
	return d, true, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanDomain(row rowScanner) (domain, error) {
	var d domain
	var lastAutoApprovedAtText sql.NullString
	var createdAtText string
	if err := row.Scan(&d.ID, &d.Name, &d.Scope, &d.AIProfileID, &d.FirmenwissenText, &d.ReadFromScope, &d.SitemapURL, &d.ManualURLs,
		&d.AutoApprovePages, &d.ExcludePatterns, &lastAutoApprovedAtText, &createdAtText); err != nil {
		return domain{}, err
	}
	if lastAutoApprovedAtText.Valid {
		parsed, err := time.Parse(time.RFC3339, lastAutoApprovedAtText.String)
		if err != nil {
			return domain{}, fmt.Errorf("parse last_auto_approved_at: %w", err)
		}
		d.LastAutoApprovedAt = sql.NullTime{Time: parsed, Valid: true}
	}
	createdAt, err := time.Parse(time.RFC3339, createdAtText)
	if err != nil {
		return domain{}, fmt.Errorf("parse created_at: %w", err)
	}
	d.CreatedAt = createdAt
	return d, nil
}

// AddDomainPages inserts one domain_pages row per url not already
// tracked for domainID - the discover_pages checklist's confirm step,
// idempotent so confirming the same selection twice is harmless.
// UpdateDomain overwrites every editable field (everything but Scope,
// see pluginsdk.Block.EditParameterSchema's doc comment on why Scope
// stays fixed after creation) for an existing domain.
func (store *pluginStore) UpdateDomain(ctx context.Context, id, name, aiProfileID, firmenwissenText string, readFromScope bool, sitemapURL, manualURLs string, autoApprovePages bool, excludePatterns string) error {
	result, err := store.db.ExecContext(ctx,
		`UPDATE domains SET name = ?, ai_profile_id = ?, firmenwissen_text = ?, read_from_scope = ?, sitemap_url = ?, manual_urls = ?, auto_approve_pages = ?, exclude_patterns = ? WHERE id = ?`,
		name, aiProfileID, firmenwissenText, readFromScope, sitemapURL, manualURLs, autoApprovePages, excludePatterns, id)
	if err != nil {
		return fmt.Errorf("update domain: %w", err)
	}
	if affected, err := result.RowsAffected(); err == nil && affected == 0 {
		return fmt.Errorf("domain %q not found", id)
	}
	return nil
}

// DeleteDomain removes a domain and every page tracked under it - crawl
// run history is deliberately left alone (same "logs stay" convention as
// the rest of OwnMemory), even though its domain_id no longer resolves to
// anything afterwards.
func (store *pluginStore) DeleteDomain(ctx context.Context, id string) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete domain: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM domain_pages WHERE domain_id = ?`, id); err != nil {
		return fmt.Errorf("delete domain pages: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM domains WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete domain: %w", err)
	}
	if affected, err := result.RowsAffected(); err == nil && affected == 0 {
		return fmt.Errorf("domain %q not found", id)
	}
	return tx.Commit()
}

func (store *pluginStore) AddDomainPages(ctx context.Context, domainID string, urls []string) error {
	for _, url := range urls {
		if _, err := store.db.ExecContext(ctx,
			`INSERT OR IGNORE INTO domain_pages (id, domain_id, url, created_at) VALUES (?, ?, ?, ?)`,
			uuid.NewString(), domainID, url, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("insert domain page %q: %w", url, err)
		}
	}
	return nil
}

func (store *pluginStore) ListDomainPages(ctx context.Context, domainID string) ([]domainPage, error) {
	rows, err := store.db.QueryContext(ctx,
		`SELECT `+domainPageColumns+` FROM domain_pages WHERE domain_id = ? ORDER BY url`, domainID)
	if err != nil {
		return nil, fmt.Errorf("query domain pages: %w", err)
	}
	defer rows.Close()
	var pages []domainPage
	for rows.Next() {
		page, err := scanDomainPage(rows)
		if err != nil {
			return nil, err
		}
		pages = append(pages, page)
	}
	return pages, rows.Err()
}

// ListPagesDueForCrawl returns up to limit pages across every domain
// whose last_crawled_at is before cutoff (or never set), stalest first -
// executeCrawl's chunking query, see defaultCrawlBatchSize's doc comment
// for why this is global rather than per-domain. The cutoff (executeCrawl
// passes its own start time) is what makes repeated calls within one
// invocation actually drain the queue instead of looping forever: once a
// page is touched, its last_crawled_at moves to "now" (after cutoff), so
// it stops qualifying as due for the rest of this run, even if it's still
// the single stalest row in the table and would otherwise be returned
// again as a LIMIT filler once every genuinely-due row is gone.
func (store *pluginStore) ListPagesDueForCrawl(ctx context.Context, limit int, cutoff time.Time) ([]domainPage, error) {
	rows, err := store.db.QueryContext(ctx,
		`SELECT `+domainPageColumns+` FROM domain_pages WHERE last_crawled_at IS NULL OR last_crawled_at < ? ORDER BY last_crawled_at ASC LIMIT ?`,
		cutoff.Format(time.RFC3339), limit)
	if err != nil {
		return nil, fmt.Errorf("query pages due for crawl: %w", err)
	}
	defer rows.Close()
	var pages []domainPage
	for rows.Next() {
		page, err := scanDomainPage(rows)
		if err != nil {
			return nil, err
		}
		pages = append(pages, page)
	}
	return pages, rows.Err()
}

// GetDomainPageByURL is get_schema's row lookup, once the domain itself
// is resolved via GetDomainByScope.
func (store *pluginStore) GetDomainPageByURL(ctx context.Context, domainID, url string) (domainPage, bool, error) {
	row := store.db.QueryRowContext(ctx,
		`SELECT `+domainPageColumns+` FROM domain_pages WHERE domain_id = ? AND url = ?`, domainID, url)
	page, err := scanDomainPage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domainPage{}, false, nil
	}
	if err != nil {
		return domainPage{}, false, fmt.Errorf("query domain page: %w", err)
	}
	return page, true, nil
}

func scanDomainPage(row rowScanner) (domainPage, error) {
	var page domainPage
	var lastCrawledAtText sql.NullString
	var createdAtText string
	if err := row.Scan(&page.ID, &page.DomainID, &page.URL, &page.ContentHash, &page.LastJSONLD,
		&page.ValidationErrors, &page.ValidationWarnings, &lastCrawledAtText, &createdAtText); err != nil {
		return domainPage{}, err
	}
	if lastCrawledAtText.Valid {
		parsed, err := time.Parse(time.RFC3339, lastCrawledAtText.String)
		if err != nil {
			return domainPage{}, fmt.Errorf("parse last_crawled_at: %w", err)
		}
		page.LastCrawledAt = sql.NullTime{Time: parsed, Valid: true}
	}
	// createdAtText is "" for rows inserted before this column existed
	// (the ALTER TABLE migration backfills no value) - CreatedAt just
	// stays its zero value then, shown as "-" by the checklist.
	if createdAtText != "" {
		parsed, err := time.Parse(time.RFC3339, createdAtText)
		if err != nil {
			return domainPage{}, fmt.Errorf("parse created_at: %w", err)
		}
		page.CreatedAt = parsed
	}
	return page, nil
}

// UpdateDomainPageResult stores a page's freshly generated JSON-LD
// (plus the validateJSONLD issues found for it, if any - see
// domainPage.ValidationErrors' doc comment) after a successful crawl of
// a changed page.
func (store *pluginStore) UpdateDomainPageResult(ctx context.Context, pageID, contentHash, jsonLD, validationErrors, validationWarnings string, crawledAt time.Time) error {
	_, err := store.db.ExecContext(ctx,
		`UPDATE domain_pages SET content_hash = ?, last_jsonld = ?, validation_errors = ?, validation_warnings = ?, last_crawled_at = ? WHERE id = ?`,
		contentHash, jsonLD, validationErrors, validationWarnings, crawledAt.Format(time.RFC3339), pageID)
	if err != nil {
		return fmt.Errorf("update domain page %q: %w", pageID, err)
	}
	return nil
}

// TouchDomainPageCrawled records that a page was checked but found
// unchanged - content_hash stays the same, only last_crawled_at moves.
func (store *pluginStore) TouchDomainPageCrawled(ctx context.Context, pageID string, crawledAt time.Time) error {
	_, err := store.db.ExecContext(ctx,
		`UPDATE domain_pages SET last_crawled_at = ? WHERE id = ?`, crawledAt.Format(time.RFC3339), pageID)
	if err != nil {
		return fmt.Errorf("touch domain page %q: %w", pageID, err)
	}
	return nil
}

// TouchDomainAutoApproved records that autoApproveDomainPages just attempted
// this domain, success or failure - paces how often the (comparatively
// expensive, see domain.LastAutoApprovedAt's doc comment) sitemap re-fetch
// happens, same purpose as TouchDomainPageCrawled above for individual pages.
func (store *pluginStore) TouchDomainAutoApproved(ctx context.Context, domainID string, at time.Time) error {
	_, err := store.db.ExecContext(ctx,
		`UPDATE domains SET last_auto_approved_at = ? WHERE id = ?`, at.Format(time.RFC3339), domainID)
	if err != nil {
		return fmt.Errorf("touch domain auto-approved %q: %w", domainID, err)
	}
	return nil
}

func (store *pluginStore) CreateCrawlRun(ctx context.Context, run crawlRun) error {
	_, err := store.db.ExecContext(ctx,
		`INSERT INTO crawl_runs (id, domain_id, started_at, finished_at, pages_checked, pages_changed, status, detail_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		run.ID, run.DomainID, run.StartedAt.Format(time.RFC3339), run.FinishedAt.Format(time.RFC3339),
		run.PagesChecked, run.PagesChanged, run.Status, run.DetailJSON)
	if err != nil {
		return fmt.Errorf("insert crawl run: %w", err)
	}
	return nil
}

func (store *pluginStore) ListCrawlRuns(ctx context.Context) ([]crawlRun, error) {
	rows, err := store.db.QueryContext(ctx,
		`SELECT id, domain_id, started_at, finished_at, pages_checked, pages_changed, status, detail_json FROM crawl_runs ORDER BY started_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("query crawl runs: %w", err)
	}
	defer rows.Close()
	var runs []crawlRun
	for rows.Next() {
		run, err := scanCrawlRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

func (store *pluginStore) GetCrawlRun(ctx context.Context, id string) (crawlRun, bool, error) {
	row := store.db.QueryRowContext(ctx,
		`SELECT id, domain_id, started_at, finished_at, pages_checked, pages_changed, status, detail_json FROM crawl_runs WHERE id = ?`, id)
	run, err := scanCrawlRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return crawlRun{}, false, nil
	}
	if err != nil {
		return crawlRun{}, false, fmt.Errorf("query crawl run %q: %w", id, err)
	}
	return run, true, nil
}

func scanCrawlRun(row rowScanner) (crawlRun, error) {
	var run crawlRun
	var startedAtText, finishedAtText string
	if err := row.Scan(&run.ID, &run.DomainID, &startedAtText, &finishedAtText, &run.PagesChecked, &run.PagesChanged, &run.Status, &run.DetailJSON); err != nil {
		return crawlRun{}, err
	}
	startedAt, err := time.Parse(time.RFC3339, startedAtText)
	if err != nil {
		return crawlRun{}, fmt.Errorf("parse started_at: %w", err)
	}
	finishedAt, err := time.Parse(time.RFC3339, finishedAtText)
	if err != nil {
		return crawlRun{}, fmt.Errorf("parse finished_at: %w", err)
	}
	run.StartedAt = startedAt
	run.FinishedAt = finishedAt
	return run, nil
}
