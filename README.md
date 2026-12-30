# schemaorgplugin

An OwnMemory plugin: crawls your website's pages on a schedule and generates Schema.org structured data (JSON-LD) for each one as its content changes. Your site or CMS fetches the generated markup and embeds it directly in the page, helping search engines understand your content better and enabling rich snippets in search results.

Built against OwnMemory's plugin SDK (`gitlab.fimserver.com/ownmemory-sdk/sdk`), using the standard SDK CI pipeline (tagging convention, signing, package registry publishing, staged deploy branches, `plugin.json` metadata embedding).

The SDK's GitLab repo is private - it isn't reachable via `go get`. Approved developers download it as a versioned zip from the OwnMemory developer portal (ownmemory.de, after registration) and point `go.mod` at the local copy via a `replace` directive to build this plugin.

## Development

```bash
go vet ./...
go build ./...
go test ./...
```

## `plugin.json`

Metadata shown in the OwnMemory admin UI's Plugins list (description, author, license, cost type, ...) - embedded in the signed `.pkg` at build time, covered by its signature.
