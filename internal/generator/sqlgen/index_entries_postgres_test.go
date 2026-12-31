package sqlgen

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/loader"
)

func indexTestDatabase(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to hold the build's indexes to Postgres")
	}
	return dsn
}

// TestIndexEntryBytesArePostgres: the build works out the longest entry of an
// index, which it refuses over 2,704 bytes, as Postgres writes it:
// testdata/pgcheck's TestIndexEntriesOnPostgres fills each of these indexes.
func TestIndexEntryBytesArePostgres(t *testing.T) {
	dsn := indexTestDatabase(t)
	type column struct {
		Type     string
		Longest  int
		Nullable bool
	}
	type entry struct {
		Name    string
		Columns []column
		Keys    int
		Bytes   int
	}
	text := func(longest int) column { return column{Type: "TEXT", Longest: longest} }
	of := func(typ string) column { return column{Type: typ} }
	optional := func(c column) column { c.Nullable = true; return c }
	entries := []entry{
		{Name: "a UUID", Keys: 1, Columns: []column{of("UUID")}},
		{Name: "a UUID that may be absent", Keys: 1, Columns: []column{optional(of("UUID"))}},
		{Name: "a short text", Keys: 1, Columns: []column{text(31)}},
		{Name: "a text a byte over the short form", Keys: 1, Columns: []column{text(32)}},
		{Name: "a text and a time at its place", Keys: 1, Columns: []column{text(5), of("TIMESTAMPTZ")}},
		{Name: "a boolean before a time, and one after", Keys: 2, Columns: []column{of("BOOLEAN"), of("TIMESTAMPTZ"), optional(of("BOOLEAN"))}},
		{Name: "numbers of every width", Keys: 3, Columns: []column{of("INTEGER"), of("BIGINT"), of("DATE"), of("DOUBLE PRECISION"), of("INTERVAL")}},
		{Name: "a decimal", Keys: 1, Columns: []column{of("NUMERIC(20,8)"), of("UUID")}},
		{Name: "an address", Keys: 1, Columns: []column{of("INET"), of("INTEGER")}},
		{Name: "two texts beside a UUID", Keys: 1, Columns: []column{of("UUID"), text(200), optional(text(60))}},
		{Name: "the longest entry there is", Keys: 1, Columns: []column{text(473), text(200)}},
		{Name: "a character more", Keys: 1, Columns: []column{text(473), text(201)}},
		{Name: "an absent boolean makes it too long", Keys: 1, Columns: []column{text(670), optional(of("BOOLEAN"))}},
	}
	for i := range entries {
		var values []sqlutil.IndexValue
		for _, c := range entries[i].Columns {
			var longest *int
			if c.Longest > 0 {
				longest = &c.Longest
			}
			values = append(values, sqlutil.IndexValueOf(c.Type, nil, longest, c.Nullable))
		}
		bytes, known := sqlutil.IndexEntryBytes(values)
		if !known {
			t.Fatalf("%s: a length is not known", entries[i].Name)
		}
		entries[i].Bytes = bytes
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	runPGCheck(t, "TestIndexEntriesOnPostgres", "PGCHECK_DATABASE_URL="+dsn, "PGCHECK_INDEX_ENTRIES="+string(data))
}

// TestExpressionWordsArePostgres: the build refuses a column in an expression
// exactly when Postgres reads its bare name as something else.
func TestExpressionWordsArePostgres(t *testing.T) {
	dsn := indexTestDatabase(t)
	out := filepath.Join(t.TempDir(), "words.json")
	runPGCheck(t, "TestExpressionWordsOnPostgres", "PGCHECK_DATABASE_URL="+dsn, "PGCHECK_WORDS_OUT="+out)
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var words map[string]bool
	if err := json.Unmarshal(data, &words); err != nil {
		t.Fatal(err)
	}
	if len(words) < 400 {
		t.Fatalf("Postgres names %d keywords", len(words))
	}
	for word, reserved := range words {
		if sqlutil.PlainInExpression(word) == reserved {
			t.Errorf("Postgres reads %s without quotes as a column: %t, and the build says otherwise", word, !reserved)
		}
	}
}

// TestIndexKeysReadOnPostgres applies the DDL of the fixtures whose indexes say
// more than a column, and asks for the plans of the reads they serve:
// testdata/pgcheck's TestIndexKeysOnPostgres holds the checks.
func TestIndexKeysReadOnPostgres(t *testing.T) {
	dsn := indexTestDatabase(t)
	sqlDir := t.TempDir()
	for name, fixture := range map[string]string{"keys.sql": "fixture-index-keys-db", "include.sql": "fixture-index-include-db"} {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture))
		if err != nil {
			t.Fatal(err)
		}
		output, err := Generate(schema, Options{SchemaName: fixture})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := WriteDDL(output, dir); err != nil {
			t.Fatal(err)
		}
		create, err := os.ReadFile(filepath.Join(dir, "create.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sqlDir, name), create, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runPGCheck(t, "TestIndexKeysOnPostgres", "PGCHECK_DATABASE_URL="+dsn, "PGCHECK_SQL_DIR="+sqlDir)
}
