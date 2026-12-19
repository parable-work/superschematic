package orm

// fixture-ordered-db's tables on Postgres (#1316), in a schema of the
// test's own: ordered_cases_test.go's cases over the generated
// repositories.

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestOrderedTablesOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the Ordered tables against Postgres")
	}
	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer base.Close()
	schema := fmt.Sprintf("ormgen_ordered_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect schema pool: %v", err)
	}
	if _, err := pool.Exec(ctx, string(createSQL)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	// A lane compares as a language does where the database can: a before
	// B, which the table's order must not follow. The column's own
	// collation is then not the bytewise one the page compares it under.
	var icu bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_collation WHERE collname = 'en-US-x-icu')`).Scan(&icu); err != nil {
		pool.Close()
		t.Fatalf("read the collations: %v", err)
	}
	if icu {
		if _, err := pool.Exec(ctx, `ALTER TABLE task ALTER COLUMN lane TYPE TEXT COLLATE "en-US-x-icu"`); err != nil {
			pool.Close()
			t.Fatalf("collate the lane: %v", err)
		}
	} else {
		t.Log("the database has no en-US-x-icu collation: a lane keeps the database's own")
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatalf("connect generated orm: %v", err)
	}
	defer db.Close()

	runOrderedCases(t, ctx, orderedTables{
		sheets: db.GetSheetRepository(),
		rows:   db.GetRowRepository(),
		views:  db.GetViewRepository(),
		tasks:  db.GetTaskRepository(),
		// A read that includes a few rows of each sheet takes them in the
		// order set too.
		includes: true,
		exec: func(ctx context.Context, query string, args ...any) error {
			_, err := pool.Exec(ctx, query, args...)
			return err
		},
	})
}
