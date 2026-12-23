package orm

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestPtRoutesRestore(t *testing.T) {
	ctx := context.Background()
	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "folders.sqlite")))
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
	runPtRoutesCases(t, ctx, ptRoutesTables{
		workspaces: db.GetWorkspaceRepository(),
		folders:    db.GetFolderRepository(),
		slips:      db.GetSlipRepository(),
		deletedAt: func(name, at string) error {
			_, err := raw.ExecContext(ctx, "UPDATE folder SET deleted_at = ?1 WHERE name = ?2", at, name)
			return err
		},
	})
}
