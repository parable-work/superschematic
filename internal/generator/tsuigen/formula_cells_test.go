package tsuigen

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

const (
	// formulaCellsService is the fixture whose views show the state of a
	// table's formula fields (#1319), and formulaCellsDatabase its
	// database, whose Line implements Formulas.
	formulaCellsService  = "fixture-formula-cells-api"
	formulaCellsDatabase = "fixture-formula-cells-db"
)

func formulaCellsFixture(t *testing.T) fixture {
	t.Helper()
	return fixture{service: formulaCellsService, database: formulaCellsDatabase}.load(t)
}

// formulaCellsRecordFields are the field literals of the record model
// named name, by field.
func formulaCellsRecordFields(t *testing.T, f fixture, name string) map[string]string {
	t.Helper()
	for _, r := range f.pkg.Records {
		if r.Const != name {
			continue
		}
		out := map[string]string{}
		for _, literal := range r.Fields {
			field, _, _ := strings.Cut(strings.TrimPrefix(literal, "{ name: '"), "'")
			out[field] = literal
		}
		return out
	}
	t.Fatalf("the package has no record %s", name)
	return nil
}

// TestFormulaCellsARecordLinksAFormulaFieldToItsState: the record of a
// view of a table with Formulas marks each member the view computes from
// the formulas with the state it holds, and each formula field names the
// members that hold its own (#1319), the ones the record has. A field no
// formula computes, and the record of a view with none of the members, are
// what they were. models.ts is pinned beside fixture-ui-api's; regenerate
// it with: go test ./internal/generator/tsuigen -run TestFormulaCells -update
func TestFormulaCellsARecordLinksAFormulaFieldToItsState(t *testing.T) {
	f := formulaCellsFixture(t)
	line := formulaCellsRecordFields(t, f, "LineViewRecord")
	for field, want := range map[string]string{
		"quantity":   "{ name: 'quantity', label: 'Quantity', optional: false, shape: { kind: 'number' } }",
		"subtotal":   "{ name: 'subtotal', label: 'Subtotal', optional: true, shape: { kind: 'number' }, formula: { errors: 'errors', overridden: 'overridden', stale: 'stale' } }",
		"total":      "{ name: 'total', label: 'Total', optional: true, shape: { kind: 'number' }, formula: { errors: 'errors', overridden: 'overridden', stale: 'stale' } }",
		"errors":     "{ name: 'errors', label: 'Errors', optional: false, shape: { kind: 'object', record: () => LineErrorsRecord }, formulaState: 'errors' }",
		"overridden": "{ name: 'overridden', label: 'Overridden', optional: false, shape: { kind: 'json' }, formulaState: 'overridden' }",
		"stale":      "{ name: 'stale', label: 'Stale', optional: false, shape: { kind: 'list', elem: { kind: 'text' } }, formulaState: 'stale' }",
	} {
		if line[field] != want {
			t.Errorf("LineView.%s is\n%s\nwant\n%s", field, line[field], want)
		}
	}
	failures := formulaCellsRecordFields(t, f, "LineFailuresRecord")
	for field, want := range map[string]string{
		"total":    "{ name: 'total', label: 'Total', optional: true, shape: { kind: 'number' }, formula: { errors: 'failures' } }",
		"failures": "{ name: 'failures', label: 'Failures', optional: false, shape: { kind: 'json' }, formulaState: 'errors' }",
	} {
		if failures[field] != want {
			t.Errorf("LineFailures.%s is\n%s\nwant\n%s", field, failures[field], want)
		}
	}
	for record, fields := range map[string]map[string]string{
		"LinePlainRecord":  formulaCellsRecordFields(t, f, "LinePlainRecord"),
		"LineErrorsRecord": formulaCellsRecordFields(t, f, "LineErrorsRecord"),
	} {
		for field, literal := range fields {
			if strings.Contains(literal, "formula") {
				t.Errorf("%s.%s shows no state of its formulas, and is %s", record, field, literal)
			}
		}
	}

	dir := t.TempDir()
	if err := f.pkg.Write(dir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, ModelsFile))
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "golden", formulaCellsService, ModelsFile)
	if goldentest.Updating() {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if want, err := os.ReadFile(golden); err != nil || !bytes.Equal(got, want) {
		t.Errorf("%s differs from its golden (%v): run with -update to accept", ModelsFile, err)
	}
}

// TestFormulaCellsPackageTypeChecksAndReadsACellsState writes the
// fixture's types packages, its SDK and its form and record models into
// one Bun workspace, as a build does, runs tsc --noEmit on the models'
// package, and runs test_formula_cells.ts in it with bun: formulaCell
// reads a formula field's error, its override and whether it is stale
// from a row of the SDK's type, through the members the record model
// names (#1319).
func TestFormulaCellsPackageTypeChecksAndReadsACellsState(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the TypeScript check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	uiDir, run := formulaCellsFixture(t).workspace(t, bunPath, false)
	run(uiDir, "x", "tsc", "--noEmit", "--pretty", "false", "-p", ".")
	test, err := os.ReadFile("test_formula_cells.ts")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "formula-cells.test.ts"), test, 0o644); err != nil {
		t.Fatal(err)
	}
	run(uiDir, "test", "./formula-cells.test.ts")
}
