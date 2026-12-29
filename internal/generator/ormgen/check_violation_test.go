package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/checktest"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestCheckViolationOnPostgres and TestCheckViolationOnSQLite build, vet and
// test the ORM module of fixture-checks-db: CheckViolation names the @check
// that a row broke when the database refused a create or an update of it,
// and tells no other error for one.
func TestCheckViolationOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	ormDir := generateORMModule(t, "fixture-checks-db")
	test := strings.NewReplacer("DIALECT", "Postgres", "SETUP", strings.Replace(pageTestSetup, "PREFIX", "check_violation_orm", 1), "IMPORTS", `"fmt"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"`).Replace(checkViolationTest)
	if err := os.WriteFile(filepath.Join(ormDir, "check_violation_test.go"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runORMModule(t, ormDir)
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestCheckViolationOnPostgres") {
		t.Fatalf("the generated ORM did not run TestCheckViolationOnPostgres:\n%s", out)
	}
}

func TestCheckViolationOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	test := strings.NewReplacer("DIALECT", "SQLite", "SETUP", `
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "checks.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()`, "IMPORTS", `"database/sql"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"`).Replace(checkViolationTest)
	runSQLiteModuleTest(t, "fixture-checks-db", test, "TestCheckViolationOnSQLite")
}

const checkViolationTest = `package orm

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-checks-db"
	"github.com/jackc/pgx/v5/pgconn"
	IMPORTS
)

func TestCheckViolationOnDIALECT(t *testing.T) {SETUP
	ada, err := db.Member.CreateOne(ctx, &types.Member{Email: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	ben, err := db.Member.CreateOne(ctx, &types.Member{Email: "ben@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	// Before 2026, so the check proof says nothing of it.
	createdFor := types.TemporalDateTime(time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC))
	grant := func(approver *types.Member) *types.Grant {
		return &types.Grant{
			Scope: "workspace", Requester: types.Member{Id: ada.Id}, Approver: &types.Member{Id: approver.Id}, CreatedFor: createdFor,
		}
	}
	broke := func(err error, name string, fields ...string) {
		t.Helper()
		rule, broken := CheckViolation(err)
		if !broken || rule.Type != "Grant" || rule.Name != name || !slices.Equal(rule.Fields, fields) || rule.Message == "" {
			t.Errorf("%v is the check %+v, %v; want %s under %v", err, rule, broken, name, fields)
		}
	}
	_, err = db.Grant.CreateOne(ctx, grant(ada))
	broke(err, "second_person", "approverId")
	broke(errors.Join(errors.New("beside it"), err), "second_person", "approverId")
	held, err := db.Grant.CreateOne(ctx, grant(ben))
	if err != nil {
		t.Fatalf("somebody else approves: %v", err)
	}
	// The write names one field of three, so only the database can judge it.
	reason := "Done."
	_, err = db.Grant.UpdateOne(ctx, *held.Id, &GrantUpdate{CloseReason: &reason})
	broke(err, "closing", "closeReason", "closedAt", "closedByEmail")

	// A delete empties the link of a grant, which then breaks the grants' own.
	own := grant(ben)
	own.Scope, own.Approver, own.Member = "personal", nil, &types.Member{Id: ben.Id}
	if _, err := db.Grant.CreateOne(ctx, own); err != nil {
		t.Fatalf("a personal grant: %v", err)
	}
	broke(db.Member.DeleteOne(ctx, *ben.Id), "personal", "memberId")

	for _, other := range []error{nil, errors.New("plain"), &pgconn.PgError{Code: "23505", ConstraintName: "ck_grant_closing"}, &pgconn.PgError{Code: "23514", ConstraintName: "ck_grant_scope"}} {
		if rule, broken := CheckViolation(other); broken {
			t.Errorf("%v is the check %+v", other, rule)
		}
	}
}
`

// TestCheckViolationThroughTheCore holds the same for a table that composes
// a behavior, whose rows the rules' core writes, on SQLite.
func TestCheckViolationThroughTheCore(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, checktest.Fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatal(err)
	}
	checktest.Forbid(schema)
	ormDir := generateORMModuleOf(t, schema, checktest.Fixture, func(o *Options) {
		o.SQLite = true
		o.Registry = reg
	})
	runSQLiteTestIn(t, ormDir, schema, checktest.Fixture, checkViolationCoreTest, "TestCheckViolationThroughTheCore")
}

const checkViolationCoreTest = `package orm

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	types "example.com/schemas/types/go/fixture-ordered-db"
	_ "modernc.org/sqlite"
)

func TestCheckViolationThroughTheCore(t *testing.T) {
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "checks.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sheet, err := db.Sheet.CreateOne(ctx, &types.Sheet{Name: "One"})
	if err != nil {
		t.Fatal(err)
	}
	broke := func(err error) {
		t.Helper()
		if rule, broken := CheckViolation(err); !broken || rule.Type != "Row" || rule.Name != "allowed_title" {
			t.Errorf("%v is the check %+v, %v; want allowed_title of Row", err, rule, broken)
		}
	}
	_, err = db.Row.CreateOne(ctx, &RowCreate{Sheet: types.Sheet{Id: sheet.Id}, Title: "forbidden"})
	broke(err)
	row, err := db.Row.CreateOne(ctx, &RowCreate{Sheet: types.Sheet{Id: sheet.Id}, Title: "a1"})
	if err != nil {
		t.Fatal(err)
	}
	title := "forbidden"
	_, err = db.Row.UpdateOne(ctx, *row.Id, &RowUpdate{Title: &title})
	broke(err)
}
`
