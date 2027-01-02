package tenantsql

import (
	"context"
	"errors"
	"slices"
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
	ph := Options{Placeholder: "$%d::uuid", EndKeywords: []string{" ORDER BY ", " LIMIT ", " FOR UPDATE"}}

	t.Run("insert shared table stamps tenant_id and ON CONFLICT", func(t *testing.T) {
		sql, args, err := Rewrite(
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
		sql, args, err := Rewrite(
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

		dsql, _, err := Rewrite(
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
		sql, _, err := Rewrite(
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

		psql, _, err := Rewrite(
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
		if _, _, err := Rewrite(context.Background(), `SELECT 1 FROM "invoice"`, nil, tables, missing, ph); !errors.Is(err, errMissing) {
			t.Fatalf("expected errMissing, got %v", err)
		}
		if sql, _, err := Rewrite(context.Background(), `SELECT 1 FROM "invoice"`, nil, tables, bypass, ph); err != nil || sql != `SELECT 1 FROM "invoice"` {
			t.Fatalf("expected bypass read passthrough, got %q err=%v", sql, err)
		}
		if _, _, err := Rewrite(context.Background(), `INSERT INTO "invoice" ("id") VALUES ($1)`, []any{"id1"}, tables, bypass, ph); err == nil {
			t.Fatalf("expected insert without tenant to fail even under bypass")
		}
	})

	t.Run("OR precedence in WHERE and subqueries inside DELETE are scoped", func(t *testing.T) {
		sql, args, err := Rewrite(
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

		dsql, dargs, err := Rewrite(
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

func TestNestedClausesAndQuoteOffsets(t *testing.T) {
	tables := map[string]bool{"bill": true, "item": true, "user": true}
	for _, dialect := range []struct {
		name string
		opts Options
		want string
	}{
		{"postgres", Options{"$%d::uuid", []string{" ORDER BY ", " LIMIT ", " FOR UPDATE"}},
			`select b.* from "bill" as b left join "user" as u on u."tenant_id" = $1::uuid AND u.id = b.owner where b."tenant_id" = $2::uuid AND (exists (select 1 from item WHERE "tenant_id" = $3::uuid limit 1) or b.x is null) order by b.id`},
		{"sqlite", Options{"?%d", []string{" ORDER BY ", " LIMIT "}},
			`select b.* from "bill" as b left join "user" as u on u."tenant_id" = ?1 AND u.id = b.owner where b."tenant_id" = ?2 AND (exists (select 1 from item WHERE "tenant_id" = ?3 limit 1) or b.x is null) order by b.id`},
	} {
		t.Run(dialect.name, func(t *testing.T) {
			calls := 0
			resolve := func(context.Context) (string, bool, bool, error) { calls++; return "tenant", true, false, nil }
			const q = `select b.* from "bill" as b left join "user" as u on u.id = b.owner where exists (select 1 from item limit 1) or b.x is null order by b.id`
			got, args, err := Rewrite(t.Context(), q, nil, tables, resolve, dialect.opts)
			if err != nil || got != dialect.want || !slices.Equal(args, []any{"tenant", "tenant", "tenant"}) || calls != 1 {
				t.Fatalf("got %s with %v, %v (%d tenant resolutions)", got, args, err, calls)
			}
		})
	}

	opts := Options{Placeholder: "?%d", EndKeywords: []string{" ORDER BY ", " LIMIT "}}
	calls := 0
	resolve := func(context.Context) (string, bool, bool, error) { calls++; return "t", true, false, nil }
	const unscoped = `SELECT '` + "\u0131" + ` '' FROM "item"' AS "FROM bill" FROM "outside"`
	sql, _, err := Rewrite(t.Context(), unscoped, nil, tables, resolve, opts)
	if err != nil || sql != unscoped || calls != 0 {
		t.Fatalf("unscoped: %q, %v, calls=%d", sql, err, calls)
	}
	const quoted = `SELECT '` + "\u0131" + ` '' OR ' FROM "item" WHERE id = ?1 LIMIT 1`
	args := []any{"orig", "untouched"}
	sql, bound, err := Rewrite(t.Context(), quoted, args[:1], tables, resolve, opts)
	if err != nil || sql != `SELECT '`+"\u0131"+` '' OR ' FROM "item" WHERE "tenant_id" = ?2 AND id = ?1 LIMIT 1` || !slices.Equal(bound, []any{"orig", "t"}) || args[1] != "untouched" {
		t.Fatalf("quoted: %q, %v, %v, input %v", sql, bound, err, args)
	}
}
