package sqlitefile

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
)

// TestAURLNamesItsFile: a database field's sqlite:<path> names the file,
// with or without the slashes of a URL, and anything else is refused.
func TestAURLNamesItsFile(t *testing.T) {
	for url, want := range map[string]string{
		"sqlite:/data/databases/notes_db.sqlite":   "/data/databases/notes_db.sqlite",
		"sqlite:///data/databases/notes_db.sqlite": "/data/databases/notes_db.sqlite",
		"sqlite:databases/notes_db.sqlite":         "databases/notes_db.sqlite",
	} {
		got, err := Path(url)
		if err != nil || got != want {
			t.Errorf("Path(%q) = %q, %v; want %q", url, got, err, want)
		}
	}
	for _, url := range []string{"postgres://localhost/notes", "sqlite:", ""} {
		if _, err := Path(url); err == nil {
			t.Errorf("Path(%q) names a file", url)
		}
	}
}

// TestOpenRefusesAMissingFileAndOpensOneInWAL: a migration creates the
// file, so Open refuses one that is not there, and opens one that is with
// write-ahead logging, foreign keys and the busy timeout on each
// connection.
func TestOpenRefusesAMissingFileAndOpensOneInWAL(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "notes_db.sqlite")
	if _, err := Open(stackconfig.Database{URL: "sqlite:" + file}); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("Open of a missing file = %v, want it refused", err)
	}
	if _, err := Open(stackconfig.Database{CloudSQL: &stackconfig.CloudSQL{Instance: "p:r:i"}}); err == nil {
		t.Fatal("Open of a Cloud SQL instance opened it")
	}
	// The file a migration would have made.
	create, err := sql.Open(Driver, DSN(file))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := create.Exec("CREATE TABLE note (id TEXT PRIMARY KEY, parent TEXT REFERENCES note (id))"); err != nil {
		t.Fatal(err)
	}
	_ = create.Close()

	db, err := Open(stackconfig.Database{URL: "sqlite:" + file})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for pragma, want := range map[string]string{"journal_mode": "wal", "foreign_keys": "1", "busy_timeout": "5000"} {
		var got string
		if err := db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("PRAGMA %s = %s, want %s", pragma, got, want)
		}
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO note (id, parent) VALUES ('a', 'missing')"); err == nil {
		t.Error("a row whose foreign key names no row was written")
	}
}

// TestUnicodeLikeOnSQLite verifies that LIKE on modernc.org/sqlite connections
// folds Unicode characters (not just ASCII), honours ESCAPE, handles NULLs,
// and rejects invalid multi-character ESCAPE expressions.
func TestUnicodeLikeOnSQLite(t *testing.T) {
	db, err := sql.Open(Driver, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cases := []struct {
		name    string
		text    string
		pattern string
		escape  string
		want    bool
	}{
		{"ascii", "Hello World", "%world%", "", true},
		{"latin_accent", "CAF\u00c9 LATTE", "%caf\u00e9%", "", true},
		{"latin_umlaut", "\u00dcBER", "\u00fcber", "", true},
		{"greek", "\u0391\u0398\u0397\u039d\u0391", "%\u03b1\u03b8\u03b7\u03bd\u03b1%", "", true},
		{"cyrillic", "\u041c\u041e\u0421\u041a\u0412\u0410", "%\u043c\u043e\u0441\u043a\u0432\u0430%", "", true},
		{"single_char_wildcard", "caf\u00e9", "caf_", "", true},
		{"escape_percent_and_underscore", "50%_off\\deal", `%50\%\_off\\%`, `\`, true},
		{"escape_rejects_wildcard_match", "5000off\\deal", `%50\%\_off\\%`, `\`, false},
		{"mismatch", "CAF\u00c9", "%tea%", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got int
			var qErr error
			if tc.escape == "" {
				qErr = db.QueryRow("SELECT ?1 LIKE ?2", tc.text, tc.pattern).Scan(&got)
			} else {
				qErr = db.QueryRow("SELECT ?1 LIKE ?2 ESCAPE ?3", tc.text, tc.pattern, tc.escape).Scan(&got)
			}
			if qErr != nil {
				t.Fatalf("query failed: %v", qErr)
			}
			if (got != 0) != tc.want {
				t.Errorf("(%q LIKE %q ESCAPE %q) = %v, want %v", tc.text, tc.pattern, tc.escape, got != 0, tc.want)
			}
		})
	}

	var nullRes sql.NullInt64
	if err := db.QueryRow("SELECT NULL LIKE '%a%'").Scan(&nullRes); err != nil || nullRes.Valid {
		t.Errorf("NULL LIKE = (%v, %v), want SQL NULL", nullRes, err)
	}
	if err := db.QueryRow("SELECT 'abc' LIKE '%a%' ESCAPE 'ab'").Scan(&nullRes); err == nil {
		t.Error("multi-character ESCAPE should fail")
	}
}
