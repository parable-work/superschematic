package rowrefs

import (
	"context"

	"github.com/parable-work/superschematic/runtime/schema/go/sqldialect"
)

// The dialects a Host's statements run in (D182, #611). A Host runs
// Postgres's unless it is a DialectHost that says otherwise.
const (
	DialectPostgres = sqldialect.PostgresName
	DialectSQLite   = sqldialect.SQLiteName
)

// DialectHost is a Host that names the dialect its statements run in: the
// generated ORM's SQLite database and its transactions answer
// DialectSQLite. References and Attachments then write each statement in
// SQLite's words, as the TypeScript runtime's rowfeatures.ts does (sqlOf):
// a parameter ?n, a cast CAST(... AS TEXT), the database's clock as RFC
// 3339 text to the millisecond, a ref block found through json_each, a
// time bound as that text, and no row or advisory lock, since a
// transaction on SQLite holds the database's one write lock from its BEGIN
// IMMEDIATE.
type DialectHost interface {
	Host
	sqldialect.Host
}

// sqlWords are the words of a statement that differ between Postgres and
// SQLite.
type sqlWords struct{ sqldialect.Dialect }

func wordsOf(h Host) sqlWords {
	return sqlWords{sqldialect.Of(h)}
}

// int is expr as an integer, as a count reads.
func (w sqlWords) int(expr string) string {
	if w.Dialect == sqldialect.SQLite {
		return "CAST(" + expr + " AS INTEGER)"
	}
	return expr + "::int"
}

// bigint is expr as a 64-bit integer, as a message's id reads.
func (w sqlWords) bigint(expr string) string {
	if w.Dialect == sqldialect.SQLite {
		return "CAST(" + expr + " AS INTEGER)"
	}
	return expr + "::bigint"
}

// holds is the condition that column, a list of UUIDs, a JSON array on
// SQLite, holds id, an expression.
func (w sqlWords) holds(column, id string) string {
	if w.Dialect == sqldialect.SQLite {
		return "EXISTS (SELECT 1 FROM json_each(" + column + ") WHERE json_each.value = " + id + ")"
	}
	return "COALESCE(" + id + "::uuid = ANY(" + column + "), FALSE)"
}

// forShare is a share lock of the rows a read reads, none on SQLite.
func (w sqlWords) forShare() string {
	if w.Dialect == sqldialect.SQLite {
		return ""
	}
	return " FOR SHARE"
}

// locks reports whether a statement may take an advisory lock: on SQLite
// the transaction holds the database's write lock already.
func (w sqlWords) locks() bool {
	return w.Dialect == sqldialect.Postgres
}

// sqliteHost is a Host whose statements are written in Postgres's
// parameters and run on SQLite: each $n becomes ?n, and each time it binds
// its text.
type sqliteHost struct {
	Host
}

// inDialect is h with its statements written in its dialect's words: h
// itself on Postgres, and on SQLite a host that numbers each parameter ?n
// and binds a time as its text.
func inDialect(h Host) Host {
	if sqldialect.Of(h) != sqldialect.SQLite {
		return h
	}
	if _, ok := h.(sqliteHost); ok {
		return h
	}
	return sqliteHost{Host: h}
}

func (h sqliteHost) Dialect() string { return DialectSQLite }

// underlying exposes optional capabilities (tenant and queue wakeups) that
// are not part of the Host interface embedded by sqliteHost.
func underlying(h Host) Host {
	if wrapped, ok := h.(sqliteHost); ok {
		return wrapped.Host
	}
	return h
}

func (h sqliteHost) Query(ctx context.Context, sql string, args ...any) ([]Row, error) {
	return h.Host.Query(ctx, sqldialect.SQLite.Bind(sql), sqldialect.SQLiteArgs(args)...)
}

func (h sqliteHost) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	return h.Host.Exec(ctx, sqldialect.SQLite.Bind(sql), sqldialect.SQLiteArgs(args)...)
}

func (h sqliteHost) Transaction(ctx context.Context, fn func(Host) error) error {
	return h.Host.Transaction(ctx, func(inner Host) error { return fn(inDialect(inner)) })
}
