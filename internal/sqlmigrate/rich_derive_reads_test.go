package sqlmigrate

import (
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/ir/richtext"
	"github.com/parable-work/superschematic/loader"
)

// What a database reads out of a RichText column (#1348), run on both
// databases: the scripts these tests write are run by TestRichDeriveScripts
// of testdata/pgconverge and testdata/sqliteconverge.

// richDeriveStep is one step of such a script; see its type there.
type richDeriveStep struct {
	Name  string   `json:"name"`
	File  string   `json:"file,omitempty"`
	Plan  string   `json:"plan,omitempty"`
	SQL   string   `json:"sql,omitempty"`
	Want  []string `json:"want"`
	Fails string   `json:"fails,omitempty"`
}

// richDeriveCase is one derive.json case.
type richDeriveCase struct {
	Name string            `json:"name"`
	Spec json.RawMessage   `json:"spec"`
	Doc  richtext.Document `json:"doc"`
	Text string            `json:"text"`
	Refs []richtext.Ref    `json:"refs"`
}

func richDeriveCases(t *testing.T) []richDeriveCase {
	t.Helper()
	b, err := os.ReadFile("../../runtime/schema/testdata/richtext/derive.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []richDeriveCase
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 20 {
		t.Fatalf("derive.json has %d cases", len(cases))
	}
	return cases
}

// runRichDeriveScripts runs the scripts under dir on dialect's database.
func runRichDeriveScripts(t *testing.T, dialect Dialect, dir string) {
	t.Helper()
	module, env := "sqliteconverge", []string{"CGO_ENABLED=0", "SQLITECONVERGE_RICH_DERIVE=" + dir}
	if dialect == Postgres {
		dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
		if dsn == "" {
			t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to run it on Postgres")
		}
		module, env = "pgconverge", []string{"PGCONVERGE_DATABASE_URL=" + dsn, "PGCONVERGE_RICH_DERIVE=" + dir}
	}
	copied := t.TempDir()
	if err := os.CopyFS(copied, os.DirFS(filepath.Join("testdata", module))); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestRichDeriveScripts$", "./...")
	cmd.Dir = copied
	cmd.Env = append(append(os.Environ(), "GOFLAGS=-mod=readonly"), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", module, err, out)
	}
	if !strings.Contains(string(out), "--- PASS: TestRichDeriveScripts ") {
		t.Fatalf("%s did not run its scripts:\n%s", module, out)
	}
}

// richDeriveInvalid are values no repository writes and other SQL may: a
// read gives some text or none of each, and never an error. SQLite's column
// holds the last ones too, which are no JSON.
var richDeriveInvalid = []string{
	`null`, `7`, `"text"`, `[]`, `{}`, `[{"type":"paragraph","content":[{"type":"text","text":"in a list"}]}]`,
	`{"type":"paragraph"}`, `{"type":"paragraph","content":7}`, `{"type":"paragraph","content":{"type":"text","text":"x"}}`,
	`{"type":"paragraph","content":[7,"a",null,[],{"type":7},{"type":"text"},{"type":"text","text":7},{"type":"text","text":{"a":1}}]}`,
	`{"type":["paragraph"],"content":[]}`, `{"type":"image","attrs":[]}`, `{"type":"image","attrs":"a"}`, `{"type":"image"}`,
	`{"type":"file","attrs":{"name":{"type":"paragraph"}}}`, `{"type":"mention","attrs":7}`, `{"type":"rowLink","attrs":{"table":7,"key":[]}}`,
	`{"type":"mention","attrs":{"table":"Page","key":"\\u00e9\\ud83d\\ude00"}}`,
	``, `{`, `not JSON`,
}

// TestRichDeriveText holds the SQL of a document's plain text, which a
// @searchable table's index holds, to every case of derive.json, and to
// values that are no document, on both databases.
func TestRichDeriveText(t *testing.T) {
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			text, create := sqlutil.PostgresRichTextText("page.body"), "CREATE TABLE page (n INTEGER, value TEXT, id TEXT, type TEXT, body JSONB)"
			invalid := richDeriveInvalid[:len(richDeriveInvalid)-3]
			if dialect == SQLite {
				text, create = sqlutil.SQLiteRichTextText(`"page"."body"`), "CREATE TABLE page (n INTEGER, value TEXT, id TEXT, type TEXT, body TEXT)"
				invalid = richDeriveInvalid
			}
			steps := []richDeriveStep{{Name: "the table", SQL: create}}
			for i, c := range richDeriveCases(t) {
				doc := "NULL"
				if len(c.Doc) > 0 {
					doc = sqlutil.QuoteLiteral(string(c.Doc))
				}
				steps = append(steps,
					richDeriveStep{Name: c.Name, SQL: fmt.Sprintf("INSERT INTO page (n, body) VALUES (%d, %s)", i, doc)},
					richDeriveStep{Name: c.Name, SQL: fmt.Sprintf("SELECT coalesce(%s, '') FROM page WHERE n = %d", text, i), Want: []string{c.Text}})
			}
			for i, value := range invalid {
				steps = append(steps,
					richDeriveStep{Name: value, SQL: fmt.Sprintf("INSERT INTO page (n, body) VALUES (%d, %s)", 1000+i, sqlutil.QuoteLiteral(value))},
					richDeriveStep{Name: value, SQL: fmt.Sprintf("SELECT count(*) FROM (SELECT %s AS t FROM page WHERE n = %d) AS x WHERE t IS NULL OR t <> ''", text, 1000+i), Want: []string{"1"}})
			}
			dir := t.TempDir()
			writeJSON(t, filepath.Join(dir, "text", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// TestRichDeriveUUIDText holds the SQL that reads a UUID from a document's
// text to the two forms a UUID has on the wire, hyphenated in any case and
// base62 (D79), and to texts that are neither.
func TestRichDeriveUUIDText(t *testing.T) {
	const digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	base62 := func(n *big.Int) string {
		out, n := "", new(big.Int).Set(n)
		for n.Sign() > 0 {
			var digit big.Int
			n.DivMod(n, big.NewInt(62), &digit)
			out = string(digits[digit.Int64()]) + out
		}
		return out
	}
	hyphenated := func(n *big.Int) string {
		hex := fmt.Sprintf("%032x", n)
		return strings.Join([]string{hex[:8], hex[8:12], hex[12:16], hex[16:20], hex[20:]}, "-")
	}
	most := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	numbers := []*big.Int{big.NewInt(1), big.NewInt(61), big.NewInt(62), new(big.Int).Lsh(big.NewInt(1), 32), new(big.Int).Lsh(big.NewInt(1), 64), new(big.Int).Lsh(big.NewInt(1), 96), most}
	random := rand.New(rand.NewPCG(1348, 0))
	for range 60 {
		n := new(big.Int).SetUint64(random.Uint64())
		numbers = append(numbers, n.Or(n.Lsh(n, 64), new(big.Int).SetUint64(random.Uint64())))
	}
	want := map[string]string{
		"": "NULL", "0": hyphenated(new(big.Int)), "000000000000000000001": hyphenated(big.NewInt(1)),
		base62(new(big.Int).Add(most, big.NewInt(1))): "NULL", strings.Repeat("z", 22): "NULL", strings.Repeat("0", 23): "NULL",
		"no-uuid": "NULL", "é": "NULL", "12345678-1234-1234-1234-12345678901g": "NULL", "12345678123412341234123456789012": "NULL",
		hyphenated(most) + "\n": "NULL",
	}
	for _, n := range numbers {
		want[base62(n)], want[hyphenated(n)], want[strings.ToUpper(hyphenated(n))] = hyphenated(n), hyphenated(n), hyphenated(n)
	}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			read := sqlutil.PostgresUUIDFromText("given.k")
			if dialect == SQLite {
				read = sqlutil.SQLiteUUIDFromText("given.k")
			}
			var steps []richDeriveStep
			for text, uuid := range want {
				steps = append(steps, richDeriveStep{Name: text, SQL: "SELECT " + read + " FROM (SELECT " + sqlutil.QuoteLiteral(text) + " AS k) AS given", Want: []string{uuid}})
			}
			dir := t.TempDir()
			writeJSON(t, filepath.Join(dir, "uuid", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

const richDeriveFixture = "fixture-rich-derive-db"

// richDeriveModel is the fixture's model on dialect, after edit.
func richDeriveModel(t *testing.T, dialect Dialect, edit func(*ir.Schema)) *Model {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(sqlgenFixtures, richDeriveFixture))
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(schema)
	}
	model, err := BuildModel(schema, sqlgen.Options{SchemaName: richDeriveFixture}, dialect)
	if err != nil {
		t.Fatal(err)
	}
	return model
}
