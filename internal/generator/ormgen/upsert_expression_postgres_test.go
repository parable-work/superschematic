package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGeneratedExpressionKeyUpsertOnPostgres generates the ORM module for
// fixture-ddl-db, then builds, vets and tests it. Its generated test,
// against the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL (it skips
// without the database), upserts a Category by label, a unique index over
// lower(label) (D83): an input of another case of a held label conflicts
// with it, and an upsert whose update sets nothing returns the held row
// with its own label, which the key's keep leaves as it is.
func TestGeneratedExpressionKeyUpsertOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	ormDir := generateORMModule(t, "fixture-ddl-db")
	if err := os.WriteFile(filepath.Join(ormDir, "upsert_expression_test.go"), []byte(upsertExpressionORMTest), 0o644); err != nil {
		t.Fatalf("write upsert test: %v", err)
	}
	out := runORMModule(t, ormDir)
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestExpressionKeyUpsertOnPostgres") {
		t.Fatalf("the generated ORM did not run TestExpressionKeyUpsertOnPostgres:\n%s", out)
	}
}

var upsertExpressionORMTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-ddl-db"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestExpressionKeyUpsertOnPostgres(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "upsert_expression_orm", 1) + `
	groceries, err := db.Category.CreateOne(ctx, &types.Category{Label: "Groceries", Kind: "personal"})
	if err != nil {
		t.Fatalf("create category: %v", err)
	}
	kept, err := db.Category.UpsertOneResult(ctx, &types.Category{Label: "GROCERIES", Kind: "business"}, CategoryUniqueByLabel, nil, nil)
	if err != nil || kept.Status != UpsertUnchanged || *kept.Row.Id != *groceries.Id || kept.Row.Label != "Groceries" || kept.Row.Kind != "personal" {
		t.Fatalf("an upsert of GROCERIES that updates nothing = %+v, %v; want Groceries as it was", kept.Row, err)
	}
	stored, err := db.Category.GetOne(ctx, *groceries.Id, nil)
	if err != nil || stored.Label != "Groceries" {
		t.Fatalf("the category after the upsert = %+v, %v; want its label Groceries", stored, err)
	}

	// OnlyIfChanged on an expression key leaves matching values unchanged and updates differing ones.
	personal, business := types.CategoryKind("personal"), types.CategoryKind("business")
	same, err := db.Category.UpsertOneResult(ctx, &types.Category{Label: "GROCERIES", Kind: personal}, CategoryUniqueByLabel, &CategoryUpdate{Kind: &personal}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil || same.Status != UpsertUnchanged || *same.Row.Id != *groceries.Id || same.Row.Label != "Groceries" {
		t.Fatalf("OnlyIfChanged matching expression key = %+v, %v; want unchanged Groceries", same, err)
	}
	changed, err := db.Category.UpsertOneResult(ctx, &types.Category{Label: "groceries", Kind: business}, CategoryUniqueByLabel, &CategoryUpdate{Kind: &business}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil || changed.Status != UpsertUpdated || *changed.Row.Id != *groceries.Id || changed.Row.Kind != business || changed.Row.Label != "Groceries" {
		t.Fatalf("OnlyIfChanged differing expression key = %+v, %v; want updated Groceries/business", changed, err)
	}

	// UpsertMany on an expression key matches returned and unchanged rows by ordinality.
	batch1, err := db.Category.UpsertMany(ctx, []*types.Category{
		{Label: "GROCERIES", Kind: business},
		{Label: "Utilities", Kind: personal},
	}, CategoryUniqueByLabel, CategoryFields{Kind: true}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil {
		t.Fatalf("UpsertMany expression key batch1: %v", err)
	}
	if len(batch1) != 2 || batch1[0].Status != UpsertUnchanged || *batch1[0].Row.Id != *groceries.Id || batch1[1].Status != UpsertInserted || batch1[1].Row.Label != "Utilities" {
		t.Fatalf("batch1 = %+v", batch1)
	}
	batch2, err := db.Category.UpsertMany(ctx, []*types.Category{
		{Label: "utilities", Kind: personal},
		{Label: "groceries", Kind: personal},
		{Label: "Travel", Kind: business},
	}, CategoryUniqueByLabel, CategoryFields{Kind: true}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil {
		t.Fatalf("UpsertMany expression key batch2: %v", err)
	}
	if len(batch2) != 3 ||
		batch2[0].Status != UpsertUnchanged || *batch2[0].Row.Id != *batch1[1].Row.Id ||
		batch2[1].Status != UpsertUpdated || *batch2[1].Row.Id != *groceries.Id || batch2[1].Row.Kind != personal ||
		batch2[2].Status != UpsertInserted || batch2[2].Row.Label != "Travel" {
		t.Fatalf("batch2 = %+v", batch2)
	}
	// Empty update leaves every held expression-key row unchanged.
	emptyUp, err := db.Category.UpsertMany(ctx, []*types.Category{
		{Label: "TRAVEL", Kind: personal},
		{Label: "UTILITIES", Kind: business},
	}, CategoryUniqueByLabel, CategoryFields{}, nil)
	if err != nil {
		t.Fatalf("UpsertMany expression key empty update: %v", err)
	}
	if len(emptyUp) != 2 || emptyUp[0].Status != UpsertUnchanged || emptyUp[0].Row.Kind != business || emptyUp[1].Status != UpsertUnchanged || emptyUp[1].Row.Kind != personal {
		t.Fatalf("emptyUp = %+v", emptyUp)
	}
}
`

// TestGeneratedExpressionKeyUpsertOnSQLite exercises QueryRows and
// expression-key UpsertOneResult (OnlyIfChanged) / UpsertMany on SQLite.
func TestGeneratedExpressionKeyUpsertOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	runSQLiteModuleTest(t, "fixture-ddl-db", upsertExpressionSQLiteTest, "TestExpressionKeyUpsertOnSQLite")
}

const upsertExpressionSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	types "example.com/schemas/types/go/fixture-ddl-db"
	"github.com/jackc/pgx/v5/pgconn"
	_ "modernc.org/sqlite"
)

func TestExpressionKeyUpsertOnSQLite(t *testing.T) {
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "expr.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	personal, business := types.CategoryKind("personal"), types.CategoryKind("business")
	groceries, err := db.Category.CreateOne(ctx, &types.Category{Label: "Groceries", Kind: personal})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// QueryRows decodes raw SQL rows into []*types.Category on SQLite.
	queried, err := db.Category.QueryRows(ctx, "SELECT "+CategorySQL.Columns+" FROM category WHERE lower(label) = ?1", "groceries")
	if err != nil || len(queried) != 1 || *queried[0].Id != *groceries.Id || queried[0].Label != "Groceries" {
		t.Fatalf("SQLite QueryRows = %+v, %v", queried, err)
	}

	same, err := db.Category.UpsertOneResult(ctx, &types.Category{Label: "GROCERIES", Kind: personal}, CategoryUniqueByLabel, &CategoryUpdate{Kind: &personal}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil || same.Status != UpsertUnchanged || *same.Row.Id != *groceries.Id {
		t.Fatalf("SQLite OnlyIfChanged same = %+v, %v", same, err)
	}
	changed, err := db.Category.UpsertOneResult(ctx, &types.Category{Label: "groceries", Kind: business}, CategoryUniqueByLabel, &CategoryUpdate{Kind: &business}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil || changed.Status != UpsertUpdated || *changed.Row.Id != *groceries.Id || changed.Row.Kind != business {
		t.Fatalf("SQLite OnlyIfChanged changed = %+v, %v", changed, err)
	}

	batch, err := db.Category.UpsertMany(ctx, []*types.Category{
		{Label: "GROCERIES", Kind: business},
		{Label: "Utilities", Kind: personal},
	}, CategoryUniqueByLabel, CategoryFields{Kind: true}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil {
		t.Fatalf("SQLite UpsertMany batch1: %v", err)
	}
	if len(batch) != 2 || batch[0].Status != UpsertUnchanged || *batch[0].Row.Id != *groceries.Id || batch[1].Status != UpsertInserted || batch[1].Row.Label != "Utilities" {
		t.Fatalf("batch1 = %+v", batch)
	}

	batch2, err := db.Category.UpsertMany(ctx, []*types.Category{
		{Label: "UTILITIES", Kind: personal},
		{Label: "groceries", Kind: personal},
		{Label: "Travel", Kind: business},
	}, CategoryUniqueByLabel, CategoryFields{Kind: true}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil {
		t.Fatalf("SQLite UpsertMany batch2: %v", err)
	}
	if len(batch2) != 3 ||
		batch2[0].Status != UpsertUnchanged || *batch2[0].Row.Id != *batch[1].Row.Id ||
		batch2[1].Status != UpsertUpdated || *batch2[1].Row.Id != *groceries.Id || batch2[1].Row.Kind != personal ||
		batch2[2].Status != UpsertInserted || batch2[2].Row.Label != "Travel" {
		t.Fatalf("batch2 = %+v", batch2)
	}

	// Colliding expression keys in one SQLite batch are refused with SQLSTATE 21000.
	_, err = db.Category.UpsertMany(ctx, []*types.Category{
		{Label: "Dup", Kind: personal},
		{Label: "DUP", Kind: business},
	}, CategoryUniqueByLabel, CategoryFields{Kind: true}, nil)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "21000" {
		t.Fatalf("colliding expression keys err = %v, want SQLSTATE 21000", err)
	}
}
`
