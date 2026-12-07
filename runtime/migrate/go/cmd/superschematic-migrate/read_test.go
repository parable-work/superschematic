package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
)

// readStatements are a read of the item table in each dialect: the rows
// whose name is not $1, each a JSON array of its ID and name, in ID order,
// and how many there are.
var readStatements = map[migrate.Dialect][2]string{
	migrate.Postgres: {
		`SELECT jsonb_build_array(t.id, t.name)::text FROM item AS t WHERE t.name <> $1 ORDER BY t.id`,
		`SELECT count(*) FROM item AS t WHERE t.name <> $1`,
	},
	migrate.SQLite: {
		`SELECT json_array(t.id, t.name) FROM item AS t WHERE t.name <> ?1 ORDER BY t.id`,
		`SELECT count(*) FROM item AS t WHERE t.name <> ?1`,
	},
}

// writeReadDocument writes a read document of dialect's statements and
// returns its path.
func writeReadDocument(t *testing.T, doc migrate.ReadDocument) string {
	t.Helper()
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "read.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRead reads a table's rows on SQLite and on Postgres: each row's JSON
// as the statement writes it, in its order, with the count, the argument
// bound as text to both statements. A statement that writes fails, and
// the table is as it was: Postgres's transaction is READ ONLY, and the
// SQLite file is opened to read alone.
func TestRead(t *testing.T) {
	for _, backend := range []testdb.Backend{testdb.SQLite, testdb.Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			dbURL := testdb.New(t, backend)
			testdb.Exec(t, dbURL,
				`CREATE TABLE item (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
				`INSERT INTO item (id, name) VALUES (1, 'one'), (2, 'two'), (3, 'three')`,
			)
			dialect := backend.Dialect()
			doc := migrate.ReadDocument{Version: migrate.ReadVersion, Service: "shop-db", Rows: readStatements[dialect][0], Count: readStatements[dialect][1], Args: []string{"two"}}
			if dialect == migrate.SQLite {
				doc.Dialect = migrate.SQLite
			}
			out := invoke(t, nil, "read", "--read", writeReadDocument(t, doc), "--database-url", dbURL).expect(t, exitOK)
			var result migrate.ReadResult
			if err := json.Unmarshal([]byte(out.stdout), &result); err != nil {
				t.Fatal(err)
			}
			if result.Version != migrate.ReadVersion || result.Service != "shop-db" || result.Total == nil || *result.Total != 2 || len(result.Rows) != 2 ||
				string(result.Rows[0]) != `[1,"one"]` || string(result.Rows[1]) != `[3,"three"]` {
				t.Fatalf("read: %s", out.stdout)
			}

			// Without a count, no total.
			doc.Count = ""
			out = invoke(t, nil, "read", "--read", writeReadDocument(t, doc), "--database-url", dbURL).expect(t, exitOK)
			var uncounted migrate.ReadResult
			if err := json.Unmarshal([]byte(out.stdout), &uncounted); err != nil || uncounted.Total != nil || len(uncounted.Rows) != 2 {
				t.Fatalf("read with no count: %s (%v)", out.stdout, err)
			}

			doc.Rows, doc.Args = `INSERT INTO item (id, name) VALUES (9, 'nine') RETURNING '[]'`, nil
			invoke(t, nil, "read", "--read", writeReadDocument(t, doc), "--database-url", dbURL).expect(t, exitFailed, "read of shop-db")
			if got := testdb.Strings(t, dbURL, `SELECT name FROM item ORDER BY id`); len(got) != 3 {
				t.Errorf("a read wrote: the table holds %v", got)
			}
		})
	}
}

// TestReadRefuses refuses a document of another version, one with no
// statement, one whose dialect is not the database's, a row that is no
// JSON, a D1 database, and a missing --read.
func TestReadRefuses(t *testing.T) {
	dbURL := testdb.New(t, testdb.SQLite)
	testdb.Exec(t, dbURL, `CREATE TABLE item (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`, `INSERT INTO item (id, name) VALUES (1, 'one')`)
	good := migrate.ReadDocument{Version: migrate.ReadVersion, Service: "shop-db", Dialect: migrate.SQLite, Rows: `SELECT json_array(id) FROM item`}

	other := good
	other.Version = 2
	invoke(t, nil, "read", "--read", writeReadDocument(t, other), "--database-url", dbURL).expect(t, exitFailed, "read document version 2")

	empty := good
	empty.Rows = " "
	invoke(t, nil, "read", "--read", writeReadDocument(t, empty), "--database-url", dbURL).expect(t, exitFailed, "statement rows is empty")

	postgres := good
	postgres.Dialect = ""
	invoke(t, nil, "read", "--read", writeReadDocument(t, postgres), "--database-url", dbURL).expect(t, exitFailed, "the document's statements are postgres's")

	text := good
	text.Rows = `SELECT name FROM item`
	invoke(t, nil, "read", "--read", writeReadDocument(t, text), "--database-url", dbURL).expect(t, exitFailed, "row 1 is no JSON")

	invoke(t, nil, "read", "--read", writeReadDocument(t, good), "--database-url", testdb.New(t, testdb.D1)).expect(t, exitUsage, "is a D1 database")
	invoke(t, nil, "read", "--database-url", dbURL).expect(t, exitUsage, "read needs --read")

	// A file that is not there is not created.
	missing := filepath.Join(t.TempDir(), "missing.db")
	invoke(t, nil, "read", "--read", writeReadDocument(t, good), "--database-url", missing).expect(t, exitFailed)
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("read created %s: %v", missing, err)
	}
}
