package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	_ "modernc.org/sqlite"
)

func TestTenantStoreSQLiteIsolation(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
		CREATE TABLE "invoice_number_counts" (
			"tenant_id" TEXT NOT NULL,
			"scope" TEXT NOT NULL,
			"_version" INTEGER NOT NULL,
			"last" INTEGER NOT NULL,
			PRIMARY KEY ("tenant_id", "scope")
		);
	`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}

	type ctxKey struct{}
	errNoTenant := errors.New("no tenant")
	resolver := func(ctx context.Context) (string, bool, bool, error) {
		if tid, ok := ctx.Value(ctxKey{}).(string); ok && tid != "" {
			return tid, true, false, nil
		}
		return "", false, false, errNoTenant
	}
	tables := map[string]bool{"invoice_number_counts": true}

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	st := NewTenantStore(tx, tables, resolver)
	ctxA := context.WithValue(context.Background(), ctxKey{}, "tenant-a")
	ctxB := context.WithValue(context.Background(), ctxKey{}, "tenant-b")

	// Missing tenant fails closed.
	if _, err := st.Query(context.Background(), `SELECT "last" FROM "invoice_number_counts" WHERE "scope" = ?1`, "2026"); !errors.Is(err, errNoTenant) {
		t.Fatalf("expected errNoTenant, got %v", err)
	}

	// Tenant A inserts scope "2026" with last = 10.
	ok, err := st.Apply(ctxA, []rules.Statement{{
		Text:   `INSERT INTO "invoice_number_counts" ("scope", "_version", "last") VALUES (?1, ?2, ?3) ON CONFLICT ("scope") DO NOTHING`,
		Values: []any{"2026", int64(1), int64(10)},
		Expect: 1,
	}})
	if err != nil || !ok {
		t.Fatalf("tenant A insert: ok=%v err=%v", ok, err)
	}

	// Tenant B inserts the exact same scope "2026" with last = 1 without conflict!
	ok, err = st.Apply(ctxB, []rules.Statement{{
		Text:   `INSERT INTO "invoice_number_counts" ("scope", "_version", "last") VALUES (?1, ?2, ?3) ON CONFLICT ("scope") DO NOTHING`,
		Values: []any{"2026", int64(1), int64(1)},
		Expect: 1,
	}})
	if err != nil || !ok {
		t.Fatalf("tenant B insert: ok=%v err=%v", ok, err)
	}

	// Each tenant reads only its own counter!
	rowsA, err := st.Query(ctxA, `SELECT "last" FROM "invoice_number_counts" WHERE "scope" = ?1`, "2026")
	if err != nil || len(rowsA) != 1 || rowsA[0][0] != int64(10) {
		t.Fatalf("tenant A query: rows=%v err=%v", rowsA, err)
	}
	rowsB, err := st.Query(ctxB, `SELECT "last" FROM "invoice_number_counts" WHERE "scope" = ?1`, "2026")
	if err != nil || len(rowsB) != 1 || rowsB[0][0] != int64(1) {
		t.Fatalf("tenant B query: rows=%v err=%v", rowsB, err)
	}
}
