// schemaorgplugin crawls admin-configured URLs on a schedule, asks an AI
// worker to generate Schema.org JSON-LD for changed pages, and lets the
// customer's own CMS pull the result via OwnMemory's public endpoint.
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

// storePath puts the plugin's own SQLite file next to its own binary,
// not the host's data directory (this process has no path to that and
// shouldn't depend on it).
func storePath() string {
	executablePath, err := os.Executable()
	if err != nil {
		return "schemaorgplugin.db"
	}
	return filepath.Join(filepath.Dir(executablePath), "schemaorgplugin.db")
}
