# schemaorgplugin

An [OwnMemory](https://gitlab.fimserver.com/ki-tools/ownmemory) plugin: crawls your website's pages on a schedule and generates Schema.org structured data (JSON-LD) for each one as its content changes. Your site or CMS fetches the generated markup and embeds it directly in the page, helping search engines understand your content better and enabling rich snippets in search results.

Built against the [OwnMemory Plugin SDK](https://gitlab.fimserver.com/ownmemory-sdk/sdk) (`gitlab.fimserver.com/ownmemory-sdk/sdk`) - see that repo's README for the SDK itself and for the full CI/CD pipeline this repo's own `.gitlab-ci.yml` includes (tagging convention, signing, Generic Package Registry publishing, the `plugin-stage`/`plugin-live` deploy-website branches, `plugin.json` metadata embedding).

## Development

```bash
go vet ./...
go build ./...
go test ./...
```

## `plugin.json`

Metadata shown in the OwnMemory admin UI's Plugins list (description, author, license, cost type, ...) - embedded in the signed `.pkg` at build time, covered by its signature. See the SDK repo's README for the full field list and how a new field gets picked up without any CI change.
