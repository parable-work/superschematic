package tsgen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/checktest"
)

// checksORMCheck is the file tsc checks fixture-checks-db's repositories
// against: the error of a refused check is one the package exports, with
// the check's name and fields.
const checksORMCheck = `import { CheckViolationError } from '@superschematic/http-runtime/postgres';

export const under = (error: CheckViolationError): readonly string[] => error.fields;
`

const checksORMSQLiteCheck = `import { CheckViolationError } from '@superschematic/http-runtime/d1';

export const under = (error: CheckViolationError): readonly string[] => error.fields;
`

// checksORMRun is the test of fixture-checks-db's repositories on either
// dialect.
var checksORMRun = featureRun{
	fixture:     "fixture-checks-db",
	test:        "check_violation.test.ts",
	check:       map[string]string{"check_violation.check.ts": checksORMCheck},
	sqliteCheck: map[string]string{"check_violation.check.ts": checksORMSQLiteCheck},
	cases: []string{
		"a create that breaks a check names it",
		"an update of one field of three is judged by the database",
		"a raw statement and a transaction name it too",
		"a delete that empties the link of another row names the check of that row",
		"any other refusal stays the error it is",
	},
}

// checksRulesRun is the test of a table whose rows the rules' core writes,
// beside a plain one.
var checksRulesRun = featureRun{
	fixture: checktest.Fixture,
	test:    "check_violation_rules.test.ts",
	change:  checktest.Forbid,
	cases: []string{
		"a plain table's create names the check",
		"a create and an update through the core name it",
	},
}

// TestCheckViolationThroughTheCore and TestCheckViolationThroughTheCoreOnSQLite
// run it on both dialects.
func TestCheckViolationThroughTheCore(t *testing.T) {
	runFeature(t, checksRulesRun, false)
}

func TestCheckViolationThroughTheCoreOnSQLite(t *testing.T) {
	runFeature(t, checksRulesRun, true)
}

// TestCheckViolationEndToEnd generates fixture-checks-db's TypeScript
// package and runs testdata/orm/check_violation.test.ts in it with bun over
// the generated create.sql at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL: a
// repository names the @check that a refused row breaks. It skips without
// the database.
func TestCheckViolationEndToEnd(t *testing.T) {
	runFeature(t, checksORMRun, false)
}

// TestCheckViolationEndToEndOnSQLite runs it on a SQLite file.
func TestCheckViolationEndToEndOnSQLite(t *testing.T) {
	runFeature(t, checksORMRun, true)
}
