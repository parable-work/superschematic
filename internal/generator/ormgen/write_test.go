package ormgen

import (
	"os"
	"path/filepath"
	"testing"
)

// Regenerate into the same directory after removing the notifier, agents
// and SQLite, and moving the filters and search into the query package.
func TestWriteORMRemovesStaleFiles(t *testing.T) {
	_, dir := crossTablesOutput(t, "fixture-agent-runs-db")
	stale := []string{
		"access.go", "access_sqlite.go", "queues.go", "queues_sqlite.go",
		"notifications.go", "notifications_sqlite.go",
		"orchestration.go", "orchestration_sqlite.go",
		"rowrefs.go", "crosstable.go", "rules.go", "sqlite.go", "query.go",
	}
	for _, file := range stale {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			t.Fatal(err)
		}
	}

	output := generateFixture(t, "fixture-db", func(o *Options) { o.Naming = queryPackageOn })
	if err := WriteORM(output, dir); err != nil {
		t.Fatal(err)
	}
	for _, file := range stale {
		if _, err := os.Stat(filepath.Join(dir, file)); !os.IsNotExist(err) {
			t.Errorf("expected stale %s to be removed, stat returned %v", file, err)
		}
	}
	for _, file := range []string{"query.go", "search.go", "exports.go"} {
		if _, err := os.Stat(filepath.Join(dir, "query", file)); err != nil {
			t.Error(err)
		}
	}
}
