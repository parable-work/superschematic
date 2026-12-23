package orm

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestPtTreeCopy(t *testing.T) {
	ctx := context.Background()
	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "sheets.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	runPtTreeCases(t, ctx, ptTreeTables{
		workspaces: db.GetWorkspaceRepository(),
		sheets:     db.GetSheetRepository(),
		binders:    db.GetBinderRepository(),
		version:    2, // the trigger that keeps effective_audience writes the row it was made as
	})
}
