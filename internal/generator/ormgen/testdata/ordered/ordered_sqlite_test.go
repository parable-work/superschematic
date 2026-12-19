package orm

// fixture-ordered-db's tables on a SQLite file (#1316): ordered_cases_test.go's
// cases over the generated repositories on SQLite, which read a page that
// names no sort in the order the repositories on Postgres do.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	_ "modernc.org/sqlite"
)

var orderedPlaceholder = regexp.MustCompile(`\$(\d+)`)

func TestOrderedTablesOnSQLite(t *testing.T) {
	ctx := context.Background()
	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read the SQLite DDL: %v", err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "ordered.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("apply the SQLite DDL: %v", err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatalf("open the generated orm on SQLite: %v", err)
	}

	runOrderedCases(t, ctx, orderedTables{
		sheets: db.GetSheetRepository(),
		rows:   db.GetRowRepository(),
		views:  db.GetViewRepository(),
		tasks:  db.GetTaskRepository(),
		exec: func(ctx context.Context, query string, args ...any) error {
			_, err := raw.ExecContext(ctx, orderedPlaceholder.ReplaceAllString(query, "?$1"), args...)
			return err
		},
	})
}
