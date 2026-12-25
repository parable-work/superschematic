package sqlmigrate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// plBuildScripts runs scripts one after another on a new database create
// makes, and returns what the last statement of each answers, a row a line
// with its values between bars, or a line that starts with ERROR. On SQLite
// it runs the sqlite3 command; on Postgres sqlgen's pgcheck module, on the
// server of SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL. Without either it
// skips the test.
func plBuildScripts(t *testing.T, dialect Dialect, create string, scripts []string) []string {
	t.Helper()
	dir := t.TempDir()
	if dialect == SQLite {
		bin, err := exec.LookPath("sqlite3")
		if err != nil {
			t.Skip("sqlite3 CLI not installed")
		}
		run := func(sql string) (string, error) {
			cmd := exec.Command(bin, "-bail", filepath.Join(dir, "test.db"))
			// The CLI macOS ships trusts no schema, and the search
			// triggers' MATCH needs one that is, as every host's is.
			cmd.Stdin = strings.NewReader("PRAGMA foreign_keys = ON;\nPRAGMA trusted_schema = ON;\n" + sql + "\n")
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		if out, err := run(create); err != nil {
			t.Fatalf("create.sql: %v\n%s", err, out)
		}
		var answers []string
		for _, script := range scripts {
			out, err := run(script)
			if err != nil {
				out = "ERROR " + out
			}
			answers = append(answers, strings.TrimSpace(out))
		}
		return answers
	}
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to run the script against Postgres")
	}
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("create.sql", create)
	for i, script := range scripts {
		write(fmt.Sprintf("%d.sql", i+1), script)
	}
	module := t.TempDir()
	if err := os.CopyFS(module, os.DirFS(filepath.Join("..", "generator", "sqlgen", "testdata", "pgcheck"))); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestScriptOnPostgres$", "./...")
	cmd.Dir = module
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "PGCHECK_DATABASE_URL="+dsn, "PGCHECK_SQL_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestScriptOnPostgres") {
		t.Fatalf("pgcheck: %v\n%s", err, out)
	}
	var answers []string
	for i := range scripts {
		out, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d.out", i+1)))
		if err != nil {
			t.Fatal(err)
		}
		answers = append(answers, strings.TrimSpace(string(out)))
	}
	return answers
}
