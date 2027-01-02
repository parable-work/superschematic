// Package sqldialect holds the SQL text and argument conversions shared
// by the schema and HTTP runtimes. It has no dependency on a driver.
package sqldialect

import (
	"strconv"
	"strings"
	"time"
)

// Dialect selects the SQL emitted by a store. The zero value is Postgres.
type Dialect int

const (
	Postgres Dialect = iota
	SQLite

	// PostgresName and SQLiteName are the values returned by generated hosts.
	PostgresName = "postgres"
	SQLiteName   = "sqlite"
)

// Host is the optional dialect capability on a database or transaction.
type Host interface{ Dialect() string }

// Of defaults to Postgres for hosts that do not opt in to SQLite.
func Of(host any) Dialect {
	h, ok := host.(Host)
	return FromSQLite(ok && h.Dialect() == SQLiteName)
}

// FromSQLite converts a store's SQLite flag to a dialect.
func FromSQLite(sqlite bool) Dialect {
	if sqlite {
		return SQLite
	}
	return Postgres
}

// QuoteIdent quotes one raw identifier for both Postgres and SQLite.
func QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// TenantColumn accepts a trusted schema descriptor's raw or already quoted
// tenant column. An empty descriptor denotes the default column.
func TenantColumn(name string) string {
	if name == "" {
		return `"tenant_id"`
	}
	if len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"' {
		return name
	}
	return QuoteIdent(name)
}

// Placeholder numbers a parameter by its one-based position. Repeating the
// same number references the same argument in either dialect.
func (d Dialect) Placeholder(n int) string {
	if d == SQLite {
		return "?" + strconv.Itoa(n)
	}
	return "$" + strconv.Itoa(n)
}

// Bind adapts the runtime's two statement conventions. HTTP stores write
// anonymous ? parameters, numbered $1, $2, ... for Postgres. Schema stores
// write $n, which become ?n on SQLite, preserving repeats and order.
// Single-quoted strings and double-quoted identifiers, including doubled
// quotes, are copied verbatim. This is for generated statements, not a
// parser for arbitrary SQL (comments, dollar quoting, or ? operators).
func (d Dialect) Bind(query string) string {
	var b strings.Builder
	var quote byte
	start, n := 0, 0
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case d == Postgres && c == '?':
			b.WriteString(query[start:i])
			n++
			b.WriteString(d.Placeholder(n))
			start = i + 1
		case d == SQLite && c == '$' && i+1 < len(query) && query[i+1] >= '0' && query[i+1] <= '9':
			b.WriteString(query[start:i])
			b.WriteByte('?')
			start = i + 1
		}
	}
	if start == 0 {
		return query
	}
	b.WriteString(query[start:])
	return b.String()
}

const (
	// SQLiteTimeLayout is a fixed-width UTC timestamp sortable as text.
	SQLiteTimeLayout = "2006-01-02T15:04:05.000Z"
	// SQLiteNow matches the timestamp defaults in the generated schema.
	SQLiteNow = "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"
)

// TimeText writes an instant in UTC to the millisecond.
func TimeText(t time.Time) string { return t.UTC().Format(SQLiteTimeLayout) }

// TimeArg binds a time as text on SQLite and a native timestamp on Postgres.
func (d Dialect) TimeArg(t time.Time) any {
	if d == SQLite {
		return TimeText(t)
	}
	return t
}

// SQLiteArgs copies a schema statement's arguments with its times as text.
// It leaves other values, including byte slices, for the driver to handle.
func SQLiteArgs(args []any) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		switch v := arg.(type) {
		case time.Time:
			out[i] = TimeText(v)
		case *time.Time:
			if v != nil {
				out[i] = TimeText(*v)
			}
		default:
			out[i] = arg
		}
	}
	return out
}

// Now is the database clock in the column's timestamp representation.
func (d Dialect) Now() string {
	if d == SQLite {
		return SQLiteNow
	}
	return "now()"
}

// InList compares a column to an array bound as one parameter. On SQLite
// the argument must be the list's JSON text.
func (d Dialect) InList(column, placeholder string) string {
	if d == SQLite {
		return column + " IN (SELECT value FROM json_each(" + placeholder + "))"
	}
	return column + " = ANY(" + placeholder + ")"
}

// AsText converts an expression to text in the database.
func (d Dialect) AsText(expr string) string {
	if d == SQLite {
		return "CAST(" + expr + " AS TEXT)"
	}
	return expr + "::text"
}
