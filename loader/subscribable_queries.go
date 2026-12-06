package loader

import (
	"encoding/json"
	"os"
	"path/filepath"

	ir "github.com/parable-work/superschematic/ir"
)

// databaseQueryTables reads the watched DB table names recorded in the sibling
// DB service's queries.lock (#696), when schema declares @subscribable
// operations over database. Returns nil when no queries.lock is present or
// unreadable, in which case verification falls back to scanning the @query SQL.
// Decoded locally to avoid an import cycle with queryverify tests.
func databaseQueryTables(servicePath string, schema, database *ir.Schema) map[string][]string {
	if database == nil || !schema.HasSubscribableOperations() || len(database.Queries()) == 0 {
		return nil
	}
	db, _, ok := schema.Database()
	if !ok {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(servicePath, "..", db, "queries.lock"))
	if err != nil {
		return nil
	}
	var lock struct {
		Version int `json:"version"`
		Queries []struct {
			Name   string   `json:"name"`
			Tables []string `json:"tables"`
		} `json:"queries"`
	}
	if err := json.Unmarshal(data, &lock); err != nil || lock.Version != 1 {
		return nil
	}
	var out map[string][]string
	for _, q := range lock.Queries {
		if q.Name == "" || len(q.Tables) == 0 {
			continue
		}
		if out == nil {
			out = make(map[string][]string, len(lock.Queries))
		}
		out[q.Name] = append([]string(nil), q.Tables...)
	}
	return out
}
