package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// A read document is one read of a database's rows (`superschematic-migrate
// read`, runtime/migrate/README.md, "Reads"): what the console of a stack
// shows of a table's rows or a queue's messages (#700). The compiler writes
// its statements, as it writes a queue document's, so the runner writes no
// SQL of its own, and the runner runs them in a transaction that cannot
// write: Postgres's READ ONLY, or a SQLite file opened read-only. A read
// document of SQLite's statements names its dialect; one that names none
// is Postgres's.

// ReadVersion is the version of the read document and of the result the
// read command prints.
const ReadVersion = 1

// ReadDocument is a read document.
type ReadDocument struct {
	// Version is ReadVersion.
	Version int `json:"version"`

	// Service is the DB service whose database the statements read.
	Service string `json:"service"`

	// Dialect is the dialect of the statements: empty or Postgres for
	// Postgres's, SQLite for SQLite's.
	Dialect Dialect `json:"dialect,omitempty"`

	// Rows returns the rows read, each one column: the text of a JSON
	// value, which the result holds as it is.
	Rows string `json:"rows"`

	// Count, when set, returns one row of one column: how many rows there
	// are in all, of which Rows returns a page.
	Count string `json:"count,omitempty"`

	// Args are the statements' parameters, each bound as text: $1 or ?1
	// first. Rows and Count take the same ones.
	Args []string `json:"args,omitempty"`
}

// DialectOf is the dialect of the document's statements: Postgres unless
// it names SQLite.
func (r *ReadDocument) DialectOf() Dialect {
	if r.Dialect == "" {
		return Postgres
	}
	return r.Dialect
}

// ReadReadDocument decodes and checks a read document: its version, its
// service, its dialect and its statements.
func ReadReadDocument(doc []byte) (*ReadDocument, error) {
	var r ReadDocument
	decoder := json.NewDecoder(bytes.NewReader(doc))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return nil, fmt.Errorf("read document: %w", err)
	}
	switch {
	case r.Version != ReadVersion:
		return nil, fmt.Errorf("read document version %d; this runner reads version %d", r.Version, ReadVersion)
	case r.Service == "":
		return nil, fmt.Errorf("read document: it names no service")
	case strings.TrimSpace(r.Rows) == "":
		return nil, fmt.Errorf("read document: statement rows is empty")
	}
	switch r.Dialect {
	case "", Postgres, SQLite:
	default:
		return nil, fmt.Errorf("read document: dialect %q is not postgres or sqlite", r.Dialect)
	}
	return &r, nil
}

// ReadResult is what a read document read: the rows, each a JSON value,
// and, when the document counts them, how many there are in all.
type ReadResult struct {
	Version int               `json:"version"`
	Service string            `json:"service"`
	Rows    []json.RawMessage `json:"rows"`
	Total   *int64            `json:"total,omitempty"`
}

// readStatementTimeout bounds each statement of a read on Postgres, so a
// read over a large table without an index gives up rather than hold a
// connection.
const readStatementTimeout = "30s"

// RunRead runs a read document on a database of its statements' dialect, in
// one read-only transaction. A row that is no JSON fails the read.
func RunRead(ctx context.Context, driver Driver, doc *ReadDocument) (*ReadResult, error) {
	if driver.Dialect() != doc.DialectOf() {
		return nil, fmt.Errorf("read of %s: the document's statements are %s's, and the database is %s", doc.Service, doc.DialectOf(), driver.Dialect())
	}
	args := make([]any, len(doc.Args))
	for i, arg := range doc.Args {
		args[i] = arg
	}
	result := &ReadResult{Version: ReadVersion, Service: doc.Service, Rows: []json.RawMessage{}}
	err := driver.Transact(ctx, TxOptions{ReadOnly: true}, func(ctx context.Context, conn Conn) error {
		if doc.DialectOf() == Postgres {
			if err := conn.Exec(ctx, "SET LOCAL statement_timeout = '"+readStatementTimeout+"'"); err != nil {
				return err
			}
		}
		if err := conn.Query(ctx, doc.Rows, args, func(scan func(dest ...any) error) error {
			var row string
			if err := scan(&row); err != nil {
				return err
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, []byte(row)); err != nil {
				return fmt.Errorf("row %d is no JSON: %w", len(result.Rows)+1, err)
			}
			result.Rows = append(result.Rows, compact.Bytes())
			return nil
		}); err != nil {
			return err
		}
		if doc.Count == "" {
			return nil
		}
		return conn.Query(ctx, doc.Count, args, func(scan func(dest ...any) error) error {
			var n int64
			if err := scan(&n); err != nil {
				return err
			}
			result.Total = &n
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("read of %s: %w", doc.Service, err)
	}
	return result, nil
}
