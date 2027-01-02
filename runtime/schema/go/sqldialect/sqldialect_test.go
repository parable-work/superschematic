package sqldialect

import (
	"testing"
	"time"
)

// TestPostgresBind: placeholders are numbered in order, and a ?
// inside a quoted name, one with a doubled quote, or a literal is left
// alone.
func TestPostgresBind(t *testing.T) {
	for query, want := range map[string]string{
		`SELECT "a?b", 'c?d' FROM "t""?" WHERE x = ? AND y = ?`: `SELECT "a?b", 'c?d' FROM "t""?" WHERE x = $1 AND y = $2`,
		`UPDATE "t" SET "v" = 'it''s ?' WHERE "k" = ?`:          `UPDATE "t" SET "v" = 'it''s ?' WHERE "k" = $1`,
		`SELECT 1`: `SELECT 1`,
		`?, ?, ?`:  `$1, $2, $3`,
	} {
		if got := Postgres.Bind(query); got != want {
			t.Errorf("Postgres.Bind(%s) = %s, want %s", query, got, want)
		}
	}
}

// TestQuoteIdent: a name is quoted with each double quote doubled, and a
// quoted name keeps a ? from Postgres.Bind.
func TestQuoteIdent(t *testing.T) {
	for name, want := range map[string]string{"user": `"user"`, `my "user"`: `"my ""user"""`, "a?b c": `"a?b c"`} {
		if got := QuoteIdent(name); got != want {
			t.Errorf("QuoteIdent(%q) = %s, want %s", name, got, want)
		}
	}
	query := "SELECT " + QuoteIdent(`col"?`) + " FROM " + QuoteIdent("t?") + " WHERE x = ?"
	if got, want := Postgres.Bind(query), `SELECT "col""?" FROM "t?" WHERE x = $1`; got != want {
		t.Errorf("Postgres.Bind = %s, want %s", got, want)
	}
}

func TestSQLiteBind(t *testing.T) {
	for query, want := range map[string]string{
		`SELECT "$1", 'cost $2', "$3""$4", 'it''s $5' WHERE a = $12 OR b = $1 OR c = $12`: `SELECT "$1", 'cost $2', "$3""$4", 'it''s $5' WHERE a = ?12 OR b = ?1 OR c = ?12`,
		`SELECT ?, '$1', ?10, $name, $`: `SELECT ?, '$1', ?10, $name, $`,
	} {
		if got := SQLite.Bind(query); got != want {
			t.Errorf("SQLite.Bind(%q) = %q, want %q", query, got, want)
		}
	}
}

func TestDialectExpressions(t *testing.T) {
	if Postgres != 0 || SQLite != 1 || Of(nil) != Postgres {
		t.Error("unexpected driver defaults")
	}
	at := time.Date(2026, 1, 15, 2, 3, 4, 123456789, time.FixedZone("offset", 3600))
	const stamp = "2026-01-15T01:03:04.123Z"
	if Postgres.TimeArg(at) != at || SQLite.TimeArg(at) != stamp {
		t.Error("unexpected timestamp conversion")
	}
	args := []any{at, &at, (*time.Time)(nil), nil, 2}
	if out := SQLiteArgs(args); out[0] != stamp || out[1] != stamp || out[2] != nil || out[3] != nil || out[4] != 2 || args[0] != at {
		t.Errorf("SQLiteArgs = %#v, original args = %#v", out, args)
	}
	if Postgres.Now() != "now()" || SQLite.Now() != "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')" {
		t.Error("unexpected clock expression")
	}
	if Postgres.AsText("key") != "key::text" || SQLite.AsText("key") != "CAST(key AS TEXT)" {
		t.Error("unexpected key expression")
	}
	for input, want := range map[string]string{"": `"tenant_id"`, `my"tenant`: `"my""tenant"`, `"my""tenant"`: `"my""tenant"`} {
		if got := TenantColumn(input); got != want {
			t.Errorf("TenantColumn(%q) = %q, want %q", input, got, want)
		}
	}
}
