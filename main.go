// schemaorgplugin is OwnMemory's first real (non-test-fixture) process
// plugin - the Schema.org-Generator pilot from
// memory/project_schemaorg_generator_idea.md. It crawls admin-configured
// URLs per customer domain on a schedule, asks an admin-chosen AI worker
// profile to generate Schema.org JSON-LD for changed pages, and lets the
// customer's own CMS pull the result back out through OwnMemory's
// generic, opt-in public extension endpoint. See manifest.go for the
// full action/page list this binary implements.
package main

import (
	"log"
	"os"
	"path/filepath"

	pluginsdk "gitlab.fimserver.com/ownmemory-sdk/sdk"
)

func main() {
	store, err := openStore(storePath())
	if err != nil {
		log.Fatalf("schemaorgplugin: open store: %v", err)
	}
	defer store.Close()
	vocab, err := loadVocabulary()
	if err != nil {
		log.Fatalf("schemaorgplugin: load schema.org vocabulary: %v", err)
	}
	pluginsdk.Serve(&schemaOrgPlugin{store: store, vocab: vocab})
}

// storePath puts the plugin's own SQLite file next to its own binary
// (not the host's data directory, which this process has no path to and
// shouldn't depend on) - same "own private storage" principle as every
// other extension's ConfigJSON, just for data too big/structured to fit
// a config value. See concept memory point 15.
func storePath() string {
	executablePath, err := os.Executable()
	if err != nil {
		return "schemaorgplugin.db"
	}
	return filepath.Join(filepath.Dir(executablePath), "schemaorgplugin.db")
}
