package sqliteconverge

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// TestIndexExpressions writes to SQLITE_INDEX_OUT what this SQLite takes an
// index over: each function it has, with the numbers of arguments from 0 to 6
// that CREATE INDEX takes, and of the words in SQLITE_INDEX_WORDS those that
// name a column of theirs without quotes.
func TestIndexExpressions(t *testing.T) {
	path := os.Getenv("SQLITE_INDEX_OUT")
	if path == "" {
		t.Skip("run by TestSQLiteTakesTheseIndexExpressions of the sqlmigrate package")
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("CREATE TABLE t (a TEXT, b TEXT, c TEXT, d TEXT, e TEXT, f TEXT)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT DISTINCT name FROM pragma_function_list WHERE builtin ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	out := struct {
		Functions map[string][]int
		Columns   []string
	}{Functions: map[string][]int{}}
	columns := []string{"a", "b", "c", "d", "e", "f"}
	for _, name := range names {
		taken := []int{}
		for args := 0; args <= len(columns); args++ {
			if _, err := db.Exec(fmt.Sprintf("CREATE INDEX i ON t (a, (%s(%s)))", name, strings.Join(columns[:args], ", "))); err == nil {
				taken = append(taken, args)
				if _, err := db.Exec("DROP INDEX i"); err != nil {
					t.Fatal(err)
				}
			}
		}
		out.Functions[name] = taken
	}
	for _, word := range strings.Fields(os.Getenv("SQLITE_INDEX_WORDS")) {
		if _, err := db.Exec(fmt.Sprintf(`CREATE TABLE w (id INTEGER, "%s" TEXT)`, word)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(fmt.Sprintf("CREATE INDEX w_i ON w (lower(%s))", word)); err == nil {
			// TRUE and FALSE are values, whatever the columns are named.
			if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE w RENAME COLUMN "%s" TO renamed`, word)); err != nil {
				t.Fatal(err)
			}
			var held string
			if err := db.QueryRow("SELECT sql FROM sqlite_schema WHERE name = 'w_i'").Scan(&held); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(held, "renamed") {
				out.Columns = append(out.Columns, word)
			}
		}
		if _, err := db.Exec("DROP TABLE w"); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
