package main

import (
	"context"
	"strconv"

	pluginsdk "gitlab.fimserver.com/ownmemory-sdk/sdk"
)

// Action names - also referenced by execute.go's dispatch switch and by
// admin.go's Page/Block declarations below, kept as constants so a typo
// in one place fails to compile instead of silently never matching.
const (
	actionCrawl          = "crawl"
	actionListDomains    = "list_domains"
	actionAddDomain      = "add_domain"
	actionUpdateDomain   = "update_domain"
	actionDeleteDomain   = "delete_domain"
	actionDiscoverPages  = "discover_pages"
	actionListCrawlRuns  = "list_crawl_runs"
	actionGetCrawlDetail = "get_crawl_detail"
	actionGetSchema      = "get_schema"
	actionListPages      = "list_pages"
)

type schemaOrgPlugin struct {
	store *pluginStore
	// vocab backs validateJSONLD's schema.org vocabulary checks - loaded
	// once at startup (see main.go), nil only in tests that don't
	// exercise the crawl/validation path.
	vocab *vocabulary
}

func (plugin *schemaOrgPlugin) Describe() (pluginsdk.Manifest, error) {
	return pluginsdk.Manifest{
		Name:    "schemaorgplugin",
		Version: pluginsdk.Version,
		// No ReadScopes/WriteScopes at install time - every domain's
		// scope is granted individually, after the fact, via the admin's
		// generic "grant additional read/write scope" action once a
		// domain is created (see memory/project_schemaorg_generator_idea.md).
		SupportedActions: []string{
			actionCrawl, actionListDomains, actionAddDomain, actionUpdateDomain, actionDeleteDomain, actionDiscoverPages,
			actionListCrawlRuns, actionGetCrawlDetail, actionGetSchema, actionListPages,
		},
		// get_schema is the only action a customer's own CMS ever calls
		// directly (GET /api/extensions/plugin/schemaorgplugin/get_schema) -
		// everything else stays admin-only.
		PubliclyCallableActions: []string{actionGetSchema},
		Pages: []pluginsdk.Page{
			{Label: "Schema.org domains", Slug: "domains", Blocks: []pluginsdk.Block{
				{Type: "action", Action: actionAddDomain, Label: "Add domain", Description: "Track a customer domain - its subpages get crawled on a schedule and get fresh Schema.org JSON-LD generated whenever their content changes.", ParameterSchema: []pluginsdk.ConfigField{
					{Key: "name", Label: "Domain name", Required: true},
					{Key: "scope", Label: "OwnMemory scope", Type: "scope", Required: true},
					{Key: "ai_profile_id", Label: "AI worker profile", Type: "ai_worker_profile", Required: true},
					{Key: "firmenwissen_text", Label: "Firmenwissen (free text)", Type: "textarea"},
					{Key: "read_from_scope", Label: "Also read Firmenwissen from this domain's scope", Type: "bool"},
					{Key: "sitemap_url", Label: "Sitemap URL(s), one per line (optional)", Type: "textarea"},
					{Key: "manual_urls", Label: "Pages to crawl, one URL per line (optional)", Type: "textarea"},
					{Key: "auto_approve_pages", Label: "Automatically track new sitemap/manual pages found during crawl (instead of manual approval below)", Type: "bool"},
					{Key: "exclude_patterns", Label: "Never auto-track URLs containing (one substring per line, e.g. /impressum) - only applies to automatic tracking, manual approval still shows everything", Type: "textarea"},
				}},
				{Type: "list", Action: actionListDomains, DeleteAction: actionDeleteDomain, EditAction: actionUpdateDomain, EditParameterSchema: []pluginsdk.ConfigField{
					{Key: "name", Label: "Domain name", Required: true},
					{Key: "ai_profile_id", Label: "AI worker profile", Type: "ai_worker_profile", Required: true},
					{Key: "firmenwissen_text", Label: "Firmenwissen (free text)", Type: "textarea"},
					{Key: "read_from_scope", Label: "Also read Firmenwissen from this domain's scope", Type: "bool"},
					{Key: "sitemap_url", Label: "Sitemap URL(s), one per line (optional)", Type: "textarea"},
					{Key: "manual_urls", Label: "Pages to crawl, one URL per line (optional)", Type: "textarea"},
					{Key: "auto_approve_pages", Label: "Automatically track new sitemap/manual pages found during crawl (instead of manual approval below)", Type: "bool"},
					{Key: "exclude_patterns", Label: "Never auto-track URLs containing (one substring per line, e.g. /impressum) - only applies to automatic tracking, manual approval still shows everything", Type: "textarea"},
				}},
				{Type: "checklist", Action: actionDiscoverPages},
			}},
			{Label: "Schema.org crawl log", Slug: "crawl-log", Blocks: []pluginsdk.Block{
				{Type: "list", Action: actionListCrawlRuns},
				{Type: "detail", Action: actionGetCrawlDetail},
			}},
			{Label: "Schema.org pages", Slug: "pages", Blocks: []pluginsdk.Block{
				{Type: "list", Action: actionListPages,
					LinkField: "url", LinkLabel: "Open page",
					ModalField: "jsonld", ModalLabel: "View JSON-LD",
					ActionField: "url", ActionButtonAction: actionCrawl, ActionButtonLabel: "Crawl again"},
			}},
		},
	}, nil
}

func (plugin *schemaOrgPlugin) DashboardCard(ctx context.Context) (pluginsdk.Card, error) {
	domains, err := plugin.store.ListDomains(ctx)
	if err != nil {
		return pluginsdk.Card{}, err
	}
	status, color := "ok", "#2e7d32"
	if len(domains) == 0 {
		status, color = "no domains yet", "#999999"
	}
	return pluginsdk.Card{
		Title: "Schema.org-Generator", Value: strconv.Itoa(len(domains)) + " domains", Status: status, Color: color,
	}, nil
}
