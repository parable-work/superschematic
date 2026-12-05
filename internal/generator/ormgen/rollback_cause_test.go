package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
)

// TestRollbackErrorsKeepTheContextCause: every transaction the ORM runs,
// on Postgres and on SQLite, words a failed rollback through
// rollbackErrorWithContextCause, and run in the generated module, that
// error wraps the rollback's error and joins context.Canceled or
// context.DeadlineExceeded when the transaction's function failed with one,
// so errors.Is finds why the transaction stopped.
func TestRollbackErrorsKeepTheContextCause(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-db", ModulePath: "example.com/schemas/orm/fixture-db", TypesModule: "example.com/schemas/types/go/fixture-db", SQLite: true})
	if err != nil {
		t.Fatal(err)
	}
	if !output.HasSQLiteRepositories() {
		t.Fatal("fixture-db has no SQLite repositories")
	}
	dir := t.TempDir()
	if err := WriteORM(output, dir); err != nil {
		t.Fatal(err)
	}
	for file, sites := range map[string]int{"database.go": 1, "sqlite.go": 1, "transaction.go": 1, "upsert.go": 1} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if got := strings.Count(text, "rollbackErrorWithContextCause(rbErr, err)"); got < sites {
			t.Errorf("%s words %d failed rollbacks through rollbackErrorWithContextCause, want at least %d", file, got, sites)
		}
		if strings.Count(text, `"failed to rollback transaction: %w (original error: %v)"`) != strings.Count(text, "func rollbackErrorWithContextCause(") {
			t.Errorf("%s words a failed rollback outside rollbackErrorWithContextCause", file)
		}
	}
	if testing.Short() {
		return
	}
	ormDir := generateORMModule(t, "fixture-db")
	if err := os.WriteFile(filepath.Join(ormDir, "rollback_cause_test.go"), []byte(rollbackCauseORMTest), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := runORMModule(t, ormDir); !strings.Contains(out, "--- PASS: TestRollbackErrorKeepsTheContextCause ") {
		t.Errorf("the generated ORM module did not pass TestRollbackErrorKeepsTheContextCause:\n%s", out)
	}
}

// rollbackCauseORMTest runs in the generated module.
const rollbackCauseORMTest = `package orm

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestRollbackErrorKeepsTheContextCause(t *testing.T) {
	rollback := errors.New("conn closed")
	for _, tc := range []struct {
		callback error
		cause    error
	}{
		{fmt.Errorf("write: %w", context.DeadlineExceeded), context.DeadlineExceeded},
		{fmt.Errorf("write: %w", context.Canceled), context.Canceled},
	} {
		err := rollbackErrorWithContextCause(rollback, tc.callback)
		if !errors.Is(err, tc.cause) || !errors.Is(err, rollback) {
			t.Errorf("rollbackErrorWithContextCause(%v) = %v: want it to wrap %v and the rollback's error", tc.callback, err, tc.cause)
		}
	}
	err := rollbackErrorWithContextCause(rollback, errors.New("constraint"))
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a failure that is no context error is reported as one: %v", err)
	}
	if want := "failed to rollback transaction: conn closed (original error: constraint)"; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
}
`
