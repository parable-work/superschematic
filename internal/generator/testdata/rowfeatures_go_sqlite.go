package fixturereferencesapi_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	orm "example.com/schemas/orm/fixture-references-db"
)

func openDatabase(t *testing.T) orm.DatabaseInterface {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "references.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("apply sqlite.sql: %v", err)
	}
	db, err := orm.OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}
