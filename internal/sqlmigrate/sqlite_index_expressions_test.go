package sqlmigrate

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// sqliteWords are SQLite's keywords, and TRUE and FALSE.
const sqliteWords = `abort action add after all alter always analyze and as asc attach autoincrement before begin between by
	cascade case cast check collate column commit conflict constraint create cross current current_date current_time
	current_timestamp database default deferrable deferred delete desc detach distinct do drop each else end escape except
	exclude exclusive exists explain fail false filter first following for foreign from full generated glob group groups having if
	ignore immediate in index indexed initially inner insert instead intersect into is isnull join key last left like limit match
	materialized natural no not nothing notnull null nulls of offset on or order others outer over partition plan pragma
	preceding primary query raise range recursive references regexp reindex release rename replace restrict returning right
	rollback row rows savepoint select set table temp temporary then ties to transaction trigger true unbounded union unique
	update using vacuum values view virtual when where window with within without`

// TestSQLiteTakesTheseIndexExpressions holds the build to the SQLite that the
// migration runner uses: it takes an index over a call exactly when that
// SQLite does, but for the functions of refused, each with its reason, and
// over a column by its bare name exactly when SQLite reads it as the column.
func TestSQLiteTakesTheseIndexExpressions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the SQLite module in -short mode")
	}
	const times = "date time datetime julianday strftime unixepoch timediff"
	const mathematical = `acos acosh asin asinh atan atan2 atanh ceil ceiling cos cosh degrees exp floor ln log log10 log2 mod pi pow
		power radians sin sinh sqrt tan tanh trunc`
	refused := func(name string, args int) string {
		switch {
		case name == "iif" && args != 3:
			return "newer than the databases, as the name if"
		case slices.Contains(strings.Fields(times), name):
			return "a value may be the text now, the time of the call"
		case slices.Contains(strings.Fields(mathematical), name), name == "soundex":
			return "some builds of SQLite have none of these"
		case name == "if", name == "unistr", name == "unistr_quote":
			return "newer than the databases"
		case name == "like":
			return "a pragma changes its answer"
		case name == "likelihood", name == "likely", name == "unlikely":
			return "a hint for the planner"
		case strings.HasPrefix(name, "jsonb"), name == "json_pretty", name == "json_group_array", name == "json_error_position", name == "json_array_insert":
			return "the inner form of JSON, a text to read, or newer than the databases"
		case strings.HasPrefix(name, "sqlite_"), name == "subtype", name == "load_extension", name == "fts3_tokenizer", name == "fts5", name == "snippet", name == "highlight":
			return "of SQLite's own workings"
		}
		return ""
	}
	module := t.TempDir()
	if err := os.CopyFS(module, os.DirFS(filepath.Join("testdata", "sqliteconverge"))); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(module, "index_expressions.json")
	cmd := exec.Command("go", "test", "-count=1", "-run", "^TestIndexExpressions$", "./...")
	cmd.Dir = module
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "SQLITE_INDEX_OUT="+out, "SQLITE_INDEX_WORDS="+strings.Join(strings.Fields(sqliteWords), " "))
	if log, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the SQLite module: %v\n%s", err, log)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var sqlite struct {
		Functions map[string][]int
		Columns   []string
	}
	if err := json.Unmarshal(data, &sqlite); err != nil {
		t.Fatal(err)
	}
	if len(sqlite.Functions) < 60 {
		t.Fatalf("SQLite names %d functions", len(sqlite.Functions))
	}
	takes := func(text string) string {
		expression, err := sqlutil.ParseIndexExpression(text)
		if err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		return expression.SQLiteRefusal()
	}
	columns := []string{"a", "b", "c", "d", "e", "f"}
	for name, taken := range sqlite.Functions {
		if strings.HasPrefix(name, "->") {
			continue // The operators, which the grammar has.
		}
		for args := 0; args <= len(columns); args++ {
			why := takes(name + "(" + strings.Join(columns[:args], ", ") + ")")
			switch {
			case strings.Contains(why, " arguments,") && !slices.Contains(taken, args+1):
				// More arguments than the function has.
			case strings.Contains(why, " arguments,") && takes(name+"("+strings.Join(columns, ", ")+")") == "":
				// Too few for the function to answer anything but null.
			case slices.Contains(taken, args) && why != "" && refused(name, args) == "":
				t.Errorf("SQLite takes an index over %s with %d arguments, and the build says it %s", name, args, why)
			case why == "" && refused(name, args) != "":
				t.Errorf("the build takes an index over %s with %d arguments: %s", name, args, refused(name, args))
			case !slices.Contains(taken, args) && why == "":
				t.Errorf("the build takes an index over %s with %d arguments, and SQLite does not", name, args)
			}
		}
	}
	for _, word := range strings.Fields(sqliteWords) {
		if held := slices.Contains(sqlite.Columns, word); held != (takes("lower("+word+")") == "") && word != "true" && word != "false" {
			t.Errorf("SQLite reads a column by the bare name %s: %t, and the build says otherwise", word, held)
		}
	}
}
