package migrateplan

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// bpStep is a step of a script the besidedb module runs on a new database
// (testdata/besidedb): a plan applied, statements in one transaction, or a
// query of one text column.
type bpStep struct {
	Apply json.RawMessage `json:"apply,omitempty"`
	Exec  []string        `json:"exec,omitempty"`
	Query string          `json:"query,omitempty"`

	// want are the rows the query answers, and fails text of the error the
	// step fails with; a step with none must succeed.
	want  []string
	fails string
	// into takes the query's rows, for a test that compares two.
	into *[]string
	name string
}

func bpApply(name string, plan json.RawMessage) bpStep { return bpStep{Apply: plan, name: name} }
func bpExec(statements ...string) bpStep               { return bpStep{Exec: statements, name: statements[0]} }
func bpQuery(query string, want ...string) bpStep {
	return bpStep{Query: query, want: want, name: query}
}
func bpRefused(text string, statements ...string) bpStep {
	return bpStep{Exec: statements, fails: text, name: statements[0]}
}
func bpInto(rows *[]string, query string) bpStep {
	return bpStep{Query: query, into: rows, name: query}
}

var bpBinary = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "besidedb-")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "besidedb")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = filepath.Join("testdata", "besidedb")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-mod=readonly")
	if out, err := build.CombinedOutput(); err != nil {
		return "", &exec.Error{Name: "besidedb: " + string(out), Err: err}
	}
	return bin, nil
})

func TestMain(m *testing.M) {
	code := m.Run()
	if bpBuilt {
		if bin, err := bpBinary(); err == nil {
			_ = os.RemoveAll(filepath.Dir(bin))
		}
	}
	os.Exit(code)
}

// bpBuilt is set once a test has asked for the besidedb binary.
var bpBuilt bool

// bpDialects runs a test on each dialect: SQLite, and the Postgres of
// SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL, without which it skips that one.
func bpDialects(t *testing.T, test func(t *testing.T, dialect sqlmigrate.Dialect)) {
	t.Helper()
	for _, dialect := range []sqlmigrate.Dialect{sqlmigrate.SQLite, sqlmigrate.Postgres} {
		t.Run(string(dialect), func(t *testing.T) { test(t, dialect) })
	}
}

// bpRun runs the steps on one new database of dialect, and holds each to
// what it says.
func bpRun(t *testing.T, dialect sqlmigrate.Dialect, steps ...bpStep) {
	t.Helper()
	server := "sqlite"
	if dialect == sqlmigrate.Postgres {
		if server = os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL"); server == "" {
			t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to run the plans on Postgres")
		}
	}
	bpBuilt = true
	bin, err := bpBinary()
	require.NoError(t, err)
	script := filepath.Join(t.TempDir(), "script.json")
	data, err := json.Marshal(steps)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(script, data, 0o600))
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bin, server, script)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	require.NoError(t, cmd.Run(), stderr.String())
	var results []struct {
		Error string
		Rows  []string
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &results))
	require.Len(t, results, len(steps))
	for i, step := range steps {
		got := results[i]
		switch {
		case step.fails != "":
			if !strings.Contains(got.Error, step.fails) {
				t.Errorf("step %d (%s): error %q, want one with %q", i, step.name, got.Error, step.fails)
			}
		case got.Error != "":
			t.Fatalf("step %d (%s): %s\n%s", i, step.name, got.Error, stderr.String())
		case step.into != nil:
			*step.into = got.Rows
		case step.Query != "":
			require.Equal(t, append([]string{}, step.want...), append([]string{}, got.Rows...), "step %d (%s)", i, step.name)
		}
	}
}

// bpCatalog is a query of every object the database holds, a row each with
// its definition as the database gives it, but the runner's own tables.
func bpCatalog(dialect sqlmigrate.Dialect) string {
	if dialect == sqlmigrate.SQLite {
		return `SELECT type || ' ' || name || ' on ' || tbl_name || ': ' || COALESCE(sql, '') FROM sqlite_schema
			WHERE tbl_name NOT LIKE 'superschematic%' ORDER BY type, name`
	}
	return `SELECT line FROM (
		SELECT 'column ' || c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod) || ' ' || a.attnotnull::text || ' ' || COALESCE(pg_get_expr(d.adbin, d.adrelid), '') AS line
			FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
			WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'v', 'p')
		UNION ALL SELECT 'constraint ' || conrelid::regclass || '.' || conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace = 'public'::regnamespace
		UNION ALL SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
		UNION ALL SELECT 'function ' || pg_get_functiondef(p.oid) FROM pg_proc p WHERE pronamespace = 'public'::regnamespace AND NOT EXISTS (SELECT FROM pg_depend d WHERE d.objid = p.oid AND d.deptype = 'e')
		UNION ALL SELECT 'trigger ' || tgrelid::regclass || ' ' || tgenabled::text || ' ' || pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal
		UNION ALL SELECT 'comment ' || c.relname || ' ' || obj_description(c.oid, 'pg_class') FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND obj_description(c.oid, 'pg_class') IS NOT NULL
	) AS lines WHERE line NOT LIKE '%superschematic%' ORDER BY line`
}
