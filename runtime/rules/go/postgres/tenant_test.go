package postgres

import (
	"context"
	"errors"
	"testing"
)

func TestRewriteTenantSQL(t *testing.T) {
	tables := map[string]bool{
		"invoice":               true,
		"invoice_number_counts": true,
		"user_role_grant":       true,
	}
	errMissing := errors.New("tenant required")
	active := func(context.Context) (string, bool, bool, error) {
		return "00000000-0000-0000-0000-000000000001", true, false, nil
	}
	missing := func(context.Context) (string, bool, bool, error) {
		return "", false, false, errMissing
	}
	bypass := func(context.Context) (string, bool, bool, error) {
		return "", false, true, nil
	}
	ph := func(n int) string { return "$" + string(rune('0'+n)) + "::uuid" }

	t.Run("insert shared table stamps tenant_id and ON CONFLICT", func(t *testing.T) {
		sql, args, err := rewriteTenantSQL(
			context.Background(),
			`INSERT INTO "invoice_number_counts" ("scope", "_version", "last") VALUES ($1, $2, $3) ON CONFLICT ("scope") DO NOTHING`,
			[]any{"2026", int64(1), int64(1)},
			tables,
			active,
			ph,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := `INSERT INTO "invoice_number_counts" ("tenant_id", "scope", "_version", "last") VALUES ($4::uuid, $1, $2, $3) ON CONFLICT ("tenant_id", "scope") DO NOTHING`
		if sql != want {
			t.Fatalf("got:\n  %s\nwant:\n  %s", sql, want)
		}
		if len(args) != 4 || args[3] != "00000000-0000-0000-0000-000000000001" {
			t.Fatalf("unexpected args: %v", args)
		}
	})

	t.Run("update and delete scope WHERE", func(t *testing.T) {
		sql, args, err := rewriteTenantSQL(
			context.Background(),
			`UPDATE "invoice_number_counts" SET "last" = $3 WHERE "scope" = $1 AND "_version" = $2`,
			[]any{"2026", int64(1), int64(2)},
			tables,
			active,
			ph,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := `UPDATE "invoice_number_counts" SET "last" = $3 WHERE "tenant_id" = $4::uuid AND "scope" = $1 AND "_version" = $2`
		if sql != want {
			t.Fatalf("got:\n  %s\nwant:\n  %s", sql, want)
		}
		if len(args) != 4 {
			t.Fatalf("unexpected args: %v", args)
		}

		dsql, _, err := rewriteTenantSQL(
			context.Background(),
			`DELETE FROM "invoice" WHERE "id" = $1`,
			[]any{"row1"},
			tables,
			active,
			ph,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dsql != `DELETE FROM "invoice" WHERE "tenant_id" = $2::uuid AND "id" = $1` {
			t.Fatalf("unexpected delete sql: %s", dsql)
		}
	})

	t.Run("select and check expressions and permission join", func(t *testing.T) {
		sql, _, err := rewriteTenantSQL(
			context.Background(),
			`EXISTS (SELECT 1 FROM "invoice" WHERE "id" = $1)`,
			[]any{"id1"},
			tables,
			active,
			ph,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if sql != `EXISTS (SELECT 1 FROM "invoice" WHERE "tenant_id" = $2::uuid AND "id" = $1)` {
			t.Fatalf("unexpected check sql: %s", sql)
		}

		psql, _, err := rewriteTenantSQL(
			context.Background(),
			`SELECT u."id", r."permissions" FROM "user" AS u LEFT JOIN "user_role_grant" AS g ON g."user_id" = u."id" LEFT JOIN "user_role" AS r ON r."id" = g."role_id" WHERE u."id" IN ($1)`,
			[]any{"u1"},
			tables,
			active,
			ph,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantP := `SELECT u."id", r."permissions" FROM "user" AS u LEFT JOIN "user_role_grant" AS g ON g."tenant_id" = $2::uuid AND g."user_id" = u."id" LEFT JOIN "user_role" AS r ON r."id" = g."role_id" WHERE u."id" IN ($1)`
		if psql != wantP {
			t.Fatalf("got:\n  %s\nwant:\n  %s", psql, wantP)
		}
	})

	t.Run("missing tenant fails closed and bypass allows reads but not inserts", func(t *testing.T) {
		if _, _, err := rewriteTenantSQL(context.Background(), `SELECT 1 FROM "invoice"`, nil, tables, missing, ph); !errors.Is(err, errMissing) {
			t.Fatalf("expected errMissing, got %v", err)
		}
		if sql, _, err := rewriteTenantSQL(context.Background(), `SELECT 1 FROM "invoice"`, nil, tables, bypass, ph); err != nil || sql != `SELECT 1 FROM "invoice"` {
			t.Fatalf("expected bypass read passthrough, got %q err=%v", sql, err)
		}
		if _, _, err := rewriteTenantSQL(context.Background(), `INSERT INTO "invoice" ("id") VALUES ($1)`, []any{"id1"}, tables, bypass, ph); err == nil {
			t.Fatalf("expected insert without tenant to fail even under bypass")
		}
	})

	t.Run("OR precedence in WHERE and subqueries inside DELETE are scoped", func(t *testing.T) {
		sql, args, err := rewriteTenantSQL(
			context.Background(),
			`SELECT "id" FROM "invoice" WHERE "id" = $1 OR "id" = $2 ORDER BY "id"`,
			[]any{"a", "b"},
			tables,
			active,
			ph,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := `SELECT "id" FROM "invoice" WHERE "tenant_id" = $3::uuid AND ("id" = $1 OR "id" = $2) ORDER BY "id"`
		if sql != want {
			t.Fatalf("got:\n  %s\nwant:\n  %s", sql, want)
		}
		if len(args) != 3 {
			t.Fatalf("unexpected args: %v", args)
		}

		dsql, dargs, err := rewriteTenantSQL(
			context.Background(),
			`DELETE FROM "invoice_number_counts" WHERE "scope" = $1 AND NOT EXISTS (SELECT 1 FROM "invoice" WHERE "id" = $2)`,
			[]any{"2026", "inv1"},
			tables,
			active,
			ph,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantD := `DELETE FROM "invoice_number_counts" WHERE "tenant_id" = $3::uuid AND "scope" = $1 AND NOT EXISTS (SELECT 1 FROM "invoice" WHERE "tenant_id" = $4::uuid AND "id" = $2)`
		if dsql != wantD {
			t.Fatalf("got:\n  %s\nwant:\n  %s", dsql, wantD)
		}
		if len(dargs) != 4 {
			t.Fatalf("unexpected delete args: %v", dargs)
		}
	})
}
