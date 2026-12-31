package sqlgen

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/loader"
)

// loadChecksDDL generates the DDL of fixture-checks-db, whose Grant is held
// to a @check of each kind of field.
func loadChecksDDL(t *testing.T) *DDLOutput {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-checks-db"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(schema, Options{SchemaName: "fixture-checks-db"})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A @check declaration is one CHECK of its table, named after it, whose
// predicate is true or false for every row.
func TestCheckConstraints(t *testing.T) {
	postgres := map[string]string{
		"ck_grant_window":        `NOT (ends_at IS NOT NULL AND starts_at IS NOT NULL) OR ((date_trunc('milliseconds', ends_at) > date_trunc('milliseconds', starts_at)) IS TRUE)`,
		"ck_grant_second_person": `approver_id IS DISTINCT FROM requester_id`,
		"ck_grant_personal":      `NOT (scope = 'personal') OR (member_id IS NOT NULL)`,
		"ck_grant_shared":        `NOT (scope <> 'personal') OR (member_id IS NULL)`,
		"ck_grant_closing":       `num_nonnulls(closed_at, close_reason, closed_by_email) IN (0, 3)`,
		"ck_grant_days":          `NOT (valid_from IS NOT NULL AND valid_till IS NOT NULL) OR ((valid_till >= valid_from) IS TRUE)`,
		"ck_grant_within_budget": `NOT (budget IS NOT NULL AND spent IS NOT NULL) OR ((spent <= budget) IS TRUE)`,
		"ck_grant_seat_count":    `(seats IS NULL OR ((seats IN (13)) IS NOT TRUE AND (seats >= 1) IS TRUE AND (seats <= 500) IS TRUE))`,
		"ck_grant_proof":         `NOT (date_trunc('milliseconds', created_for) >= '2026-01-01T00:00:00.000Z') OR (num_nonnulls(token, extra, tags) = 1)`,
	}
	// A time to the millisecond: SQLite would round what is finer.
	at := func(column string) string {
		return strings.ReplaceAll(`strftime('%Y-%m-%dT%H:%M:%fZ', CASE WHEN substr(AT, 20, 5) GLOB '.[0-9][0-9][0-9][0-9]' THEN substr(AT, 1, 23) || ltrim(substr(AT, 24), '0123456789') ELSE AT END)`, "AT", column)
	}
	sqlite := map[string]string{
		"ck_grant_window":        `NOT (ends_at IS NOT NULL AND starts_at IS NOT NULL) OR ((` + at("ends_at") + ` > ` + at("starts_at") + `) IS TRUE)`,
		"ck_grant_proof":         `NOT ((` + at("created_for") + ` >= '2026-01-01T00:00:00.000Z') IS TRUE) OR ((token IS NOT NULL) + (extra IS NOT NULL) + (tags IS NOT NULL) = 1)`,
		"ck_grant_second_person": `approver_id IS NOT requester_id`,
		"ck_grant_closing":       `(closed_at IS NOT NULL) + (close_reason IS NOT NULL) + (closed_by_email IS NOT NULL) IN (0, 3)`,
		"ck_grant_within_budget": `NOT (budget IS NOT NULL AND spent IS NOT NULL) OR ((spent <= budget) IS TRUE)`,
	}
	out := loadChecksDDL(t)
	grant := slices.IndexFunc(out.Tables, func(table Table) bool { return table.Name == "grant" })
	if grant < 0 {
		t.Fatal("the schema has no table grant")
	}
	seen := map[string]bool{}
	for _, check := range out.Tables[grant].Checks {
		if check.Spec.Row == nil {
			continue
		}
		seen[check.Name] = true
		if check.Expression != postgres[check.Name] {
			t.Errorf("%s on Postgres is\n  %s\nwant\n  %s", check.Name, check.Expression, postgres[check.Name])
		}
		if want, asked := sqlite[check.Name]; asked {
			if got := check.Spec.SQLiteExpression(sqlutil.QuoteIdentifier); got != want {
				t.Errorf("%s on SQLite is\n  %s\nwant\n  %s", check.Name, got, want)
			}
		}
	}
	for name := range postgres {
		if !seen[name] {
			t.Errorf("the table has no %s", name)
		}
	}
	if !regexp.MustCompile(`(?s)CREATE TABLE.*"?grant"?.*CONSTRAINT ck_grant_second_person CHECK \(approver_id IS DISTINCT FROM requester_id\)`).MatchString(createSQL(t, out)) {
		t.Error("create.sql does not declare ck_grant_second_person")
	}
}

// A route knows a check by the name of its CHECK, so both cut a long name
// alike.
func TestRoutesNameTheConstraintsOfChecks(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-checks-db"))
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("aDayInTheCalendar", 4)
	schema.Types["Grant"].Checks[0].Name = long
	out, err := Generate(schema, Options{SchemaName: "fixture-checks-db"})
	if err != nil {
		t.Fatal(err)
	}
	inTheDatabase := map[string]bool{}
	for _, table := range out.Tables {
		for _, check := range table.Checks {
			inTheDatabase[check.Name] = check.Spec.Row != nil
		}
	}
	tables, err := sqlutil.TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, table := range tables {
		for _, check := range table.Checks {
			if !inTheDatabase[check.Constraint] {
				t.Errorf("a route of %s waits for %s, which the database does not have", table.Name, check.Constraint)
			}
			found = found || check.Name == long && len(check.Constraint) == sqlutil.PostgresIdentifierLimit
		}
	}
	if !found {
		t.Error("the routes know no check by a name that was cut")
	}
}
