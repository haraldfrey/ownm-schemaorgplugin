package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	pluginsdk "gitlab.fimserver.com/ownmemory-sdk/sdk"
)

// listPayload/listRow/detailPayload/detailField mirror the JSON shapes
// pluginsdk.Block documents for "list"/"checklist" and "detail" -
// this plugin builds them by hand (no shared helper package exists
// between the host and a plugin process) rather than depending on an
// internal/admin type it has no business importing.
type listPayload struct {
	Columns []string         `json:"columns"`
	Rows    []listPayloadRow `json:"rows"`
}

type listPayloadRow struct {
	ID     string            `json:"id"`
	Cells  []string          `json:"cells"`
	Fields map[string]string `json:"fields,omitempty"`
}

type detailPayload struct {
	Fields []detailField `json:"fields"`
}

type detailField struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

func (plugin *schemaOrgPlugin) Execute(ctx context.Context, call pluginsdk.Call, host pluginsdk.HostCallback) (string, error) {
	switch call.Action {
	case actionListDomains:
		return plugin.executeListDomains(ctx)
	case actionAddDomain:
		return plugin.executeAddDomain(ctx, call.PayloadJSON)
	case actionUpdateDomain:
		return plugin.executeUpdateDomain(ctx, call.PayloadJSON)
	case actionDeleteDomain:
		return plugin.executeDeleteDomain(ctx, call.PayloadJSON)
	case actionDiscoverPages:
		return plugin.executeDiscoverPages(ctx, call.PayloadJSON)
	case actionListCrawlRuns:
		return plugin.executeListCrawlRuns(ctx)
	case actionGetCrawlDetail:
		return plugin.executeGetCrawlDetail(ctx, call.PayloadJSON)
	case actionGetSchema:
		return plugin.executeGetSchema(ctx, call.Scope, call.PayloadJSON)
	case actionListPages:
		return plugin.executeListPages(ctx)
	case actionCrawl:
		return plugin.executeCrawl(ctx, host, call.PayloadJSON)
	default:
		return "", fmt.Errorf("schemaorgplugin: unsupported action %q", call.Action)
	}
}

func (plugin *schemaOrgPlugin) executeListDomains(ctx context.Context) (string, error) {
	domains, err := plugin.store.ListDomains(ctx)
	if err != nil {
		return "", err
	}
	payload := listPayload{Columns: []string{"Name", "Scope", "AI profile", "Pages tracked"}}
	for _, d := range domains {
		pages, err := plugin.store.ListDomainPages(ctx, d.ID)
		if err != nil {
			return "", err
		}
		payload.Rows = append(payload.Rows, listPayloadRow{
			ID:    d.ID,
			Cells: []string{d.Name, d.Scope, d.AIProfileID, fmt.Sprintf("%d", len(pages))},
			Fields: map[string]string{
				"name": d.Name, "ai_profile_id": d.AIProfileID,
				"firmenwissen_text": d.FirmenwissenText, "read_from_scope": fmt.Sprintf("%t", d.ReadFromScope),
				"sitemap_url": d.SitemapURL, "manual_urls": d.ManualURLs,
				"auto_approve_pages": fmt.Sprintf("%t", d.AutoApprovePages), "exclude_patterns": d.ExcludePatterns,
			},
		})
	}
	return marshalResult(payload)
}

type addDomainRequest struct {
	Name             string `json:"name"`
	Scope            string `json:"scope"`
	AIProfileID      string `json:"ai_profile_id"`
	FirmenwissenText string `json:"firmenwissen_text"`
	ReadFromScope    string `json:"read_from_scope"` // "true"/"false", see extensionpages.go's bool-param handling
	SitemapURL       string `json:"sitemap_url"`
	ManualURLs       string `json:"manual_urls"`
	AutoApprovePages string `json:"auto_approve_pages"`
	ExcludePatterns  string `json:"exclude_patterns"`
}

// updateDomainRequest mirrors addDomainRequest minus Scope, which
// EditParameterSchema deliberately excludes (see its doc comment).
type updateDomainRequest struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	AIProfileID      string `json:"ai_profile_id"`
	FirmenwissenText string `json:"firmenwissen_text"`
	ReadFromScope    string `json:"read_from_scope"`
	SitemapURL       string `json:"sitemap_url"`
	ManualURLs       string `json:"manual_urls"`
	AutoApprovePages string `json:"auto_approve_pages"`
	ExcludePatterns  string `json:"exclude_patterns"`
}

func (plugin *schemaOrgPlugin) executeAddDomain(ctx context.Context, payloadJSON string) (string, error) {
	var req addDomainRequest
	if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
		return "", fmt.Errorf("parse add_domain payload: %w", err)
	}
	req.Name = strings.TrimSpace(req.Name)
	req.SitemapURL = strings.TrimSpace(req.SitemapURL)
	if req.Name == "" || req.Scope == "" || req.AIProfileID == "" {
		return "", fmt.Errorf("name, scope and ai_profile_id are required")
	}
	d, err := plugin.store.CreateDomain(ctx, req.Name, req.Scope, req.AIProfileID, req.FirmenwissenText, req.ReadFromScope == "true",
		req.SitemapURL, req.ManualURLs, req.AutoApprovePages == "true", req.ExcludePatterns)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("domain %q created (id=%s) - open it from the list above to select which pages to crawl. "+
		"Before the first crawl, also grant this plugin access to the chosen AI worker profile on the plugin's own detail page "+
		"(\"Grant AI worker profile access\") - otherwise CallAIWorker will reject every page in this domain with a permission error.", d.Name, d.ID), nil
}

func (plugin *schemaOrgPlugin) executeUpdateDomain(ctx context.Context, payloadJSON string) (string, error) {
	var req updateDomainRequest
	if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
		return "", fmt.Errorf("parse update_domain payload: %w", err)
	}
	req.Name = strings.TrimSpace(req.Name)
	req.SitemapURL = strings.TrimSpace(req.SitemapURL)
	if req.ID == "" || req.Name == "" || req.AIProfileID == "" {
		return "", fmt.Errorf("id, name and ai_profile_id are required")
	}
	if err := plugin.store.UpdateDomain(ctx, req.ID, req.Name, req.AIProfileID, req.FirmenwissenText, req.ReadFromScope == "true",
		req.SitemapURL, req.ManualURLs, req.AutoApprovePages == "true", req.ExcludePatterns); err != nil {
		return "", err
	}
	return "domain updated", nil
}

// executeDeleteDomain is the "list" block's inline per-row Delete button
// (pluginsdk.Block.DeleteAction) - payload is always just {"id": ...},
// the same shape renderDataBlock already sends a "detail"/"checklist"
// block for its row context.
func (plugin *schemaOrgPlugin) executeDeleteDomain(ctx context.Context, payloadJSON string) (string, error) {
	var req idRequest
	if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
		return "", fmt.Errorf("parse delete_domain payload: %w", err)
	}
	if req.ID == "" {
		return "", fmt.Errorf("missing domain id")
	}
	if err := plugin.store.DeleteDomain(ctx, req.ID); err != nil {
		return "", err
	}
	return "domain deleted", nil
}

func (plugin *schemaOrgPlugin) executeListCrawlRuns(ctx context.Context) (string, error) {
	runs, err := plugin.store.ListCrawlRuns(ctx)
	if err != nil {
		return "", err
	}
	domainNames := map[string]string{}
	payload := listPayload{Columns: []string{"Started", "Domain", "Checked", "Changed", "Status"}}
	for _, run := range runs {
		name, ok := domainNames[run.DomainID]
		if !ok {
			if d, found, err := plugin.store.GetDomain(ctx, run.DomainID); err == nil && found {
				name = d.Name
			} else {
				name = run.DomainID
			}
			domainNames[run.DomainID] = name
		}
		payload.Rows = append(payload.Rows, listPayloadRow{
			ID: run.ID,
			Cells: []string{
				run.StartedAt.Format("2006-01-02 15:04"), name,
				fmt.Sprintf("%d", run.PagesChecked), fmt.Sprintf("%d", run.PagesChanged), run.Status,
			},
		})
	}
	return marshalResult(payload)
}

func (plugin *schemaOrgPlugin) executeListPages(ctx context.Context) (string, error) {
	domains, err := plugin.store.ListDomains(ctx)
	if err != nil {
		return "", err
	}
	payload := listPayload{Columns: []string{"URL", "Domain", "Last crawled", "Status"}}
	for _, d := range domains {
		pages, err := plugin.store.ListDomainPages(ctx, d.ID)
		if err != nil {
			return "", err
		}
		for _, page := range pages {
			lastCrawled := "never"
			if page.LastCrawledAt.Valid {
				lastCrawled = page.LastCrawledAt.Time.Format("2006-01-02 15:04")
			}
			status := "pending"
			if page.LastCrawledAt.Valid {
				status = "ok"
			}
			if page.ValidationErrors != "" {
				status = "validation errors"
			}
			// Pretty-printed for this modal only - the stored value and
			// get_schema's API response both stay compact (sanitizeJSONLD's
			// canonical form), this is purely a display convenience.
			jsonld := prettyPrintJSONLD(page.LastJSONLD)
			if jsonld == "" {
				jsonld = "(not yet crawled, or the last crawl failed - see the crawl log)"
			}
			if page.ValidationErrors != "" {
				jsonld += "\n\nValidation errors:\n" + page.ValidationErrors
			}
			if page.ValidationWarnings != "" {
				jsonld += "\n\nValidation warnings:\n" + page.ValidationWarnings
			}
			payload.Rows = append(payload.Rows, listPayloadRow{
				// No ID: this page has no "detail" block for a row-0
				// drill-down link to point at, unlike crawl-log's list -
				// the modal/link columns below (keyed by loop index, not
				// ID) are this list's only per-row actions.
				Cells: []string{page.URL, d.Name, lastCrawled, status},
				Fields: map[string]string{
					"url": page.URL, "jsonld": jsonld,
				},
			})
		}
	}
	return marshalResult(payload)
}

type idRequest struct {
	ID string `json:"id"`
}

func (plugin *schemaOrgPlugin) executeGetCrawlDetail(ctx context.Context, payloadJSON string) (string, error) {
	var req idRequest
	if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
		return "", fmt.Errorf("parse get_crawl_detail payload: %w", err)
	}
	run, found, err := plugin.store.GetCrawlRun(ctx, req.ID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("crawl run %q not found", req.ID)
	}
	var details []pageCrawlDetail
	if err := json.Unmarshal([]byte(run.DetailJSON), &details); err != nil {
		return "", fmt.Errorf("parse stored crawl detail: %w", err)
	}
	payload := detailPayload{Fields: []detailField{
		{Label: "Started", Value: run.StartedAt.Format("2006-01-02 15:04:05")},
		{Label: "Finished", Value: run.FinishedAt.Format("2006-01-02 15:04:05")},
		{Label: "Status", Value: run.Status},
		{Label: "Pages checked", Value: fmt.Sprintf("%d", run.PagesChecked)},
		{Label: "Pages changed", Value: fmt.Sprintf("%d", run.PagesChanged)},
	}}
	for _, detail := range details {
		value := "unchanged"
		switch {
		case detail.Error != "":
			value = "error: " + detail.Error
		case detail.Changed:
			value = "changed - regenerated"
			if len(detail.ValidationErrors) > 0 || len(detail.ValidationWarnings) > 0 {
				value += fmt.Sprintf(" (%d validation error(s), %d warning(s))", len(detail.ValidationErrors), len(detail.ValidationWarnings))
			}
		}
		payload.Fields = append(payload.Fields, detailField{Label: detail.URL, Value: value})
	}
	return marshalResult(payload)
}

type getSchemaRequest struct {
	URL string `json:"url"`
}

// executeGetSchema is the only PubliclyCallableActions entry - scope is
// already resolved by the host from the caller's bearer token (see
// apiextensions.go's handleAPIExtensionCall), so it alone picks the
// domain; an external caller never gets to specify one directly.
func (plugin *schemaOrgPlugin) executeGetSchema(ctx context.Context, scope, payloadJSON string) (string, error) {
	var req getSchemaRequest
	if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
		return "", fmt.Errorf("parse get_schema payload: %w", err)
	}
	if req.URL == "" {
		return "", fmt.Errorf(`"url" is required`)
	}
	d, found, err := plugin.store.GetDomainByScope(ctx, scope)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("no domain configured for scope %q", scope)
	}
	page, found, err := plugin.store.GetDomainPageByURL(ctx, d.ID, req.URL)
	if err != nil {
		return "", err
	}
	if !found || page.LastJSONLD == "" {
		return "", fmt.Errorf("no schema.org data for %q yet - it may not be tracked, or hasn't been crawled yet", req.URL)
	}
	// Re-run sanitizeJSONLD here rather than trusting that every write
	// path already did - this is the only action an external caller's
	// browser/CMS ever embeds directly into a <script> tag, so the
	// break-out protection sanitizeJSONLD's own doc comment describes
	// must hold regardless of how LastJSONLD was written.
	sanitized, err := sanitizeJSONLD(page.LastJSONLD)
	if err != nil {
		return "", fmt.Errorf("stored schema.org data for %q is not valid JSON: %w", req.URL, err)
	}
	return sanitized, nil
}

func marshalResult(payload any) (string, error) {
	resultJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal result: %w", err)
	}
	return string(resultJSON), nil
}
