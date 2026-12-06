package loader

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// stepsViewAPIFixture is an API over fixture-steps-db whose views hold
// values the tables' behaviors compute at a read (#812): BatchView's
// progress, @computed("rollups.values"), and StepView's blocked,
// @computed("dependencies.blocked"), each served by @tableOperations.
const stepsViewAPIFixture = "../internal/loader/tsreader/testdata/services/fixture-steps-view-api"

// TestComputedViewFieldsLoad: the fixture loads with no error and no
// warning; each @computed field records the use and field it names, and
// the table operations whose results hold one are filled as any other's.
func TestComputedViewFieldsLoad(t *testing.T) {
	var warnings []string
	warn := WithWarnings(func(d *verify.Diagnostic) { warnings = append(warnings, d.Msg) })
	api, err := LoadService(filepath.FromSlash(stepsViewAPIFixture), warn)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) > 0 {
		t.Errorf("warnings = %q, want none", warnings)
	}
	for view, want := range map[string]map[string]string{
		"BatchView": {"progress": "rollups.values"},
		"StepView":  {"blocked": "dependencies.blocked"},
	} {
		got := map[string]string{}
		for _, f := range api.Types[view].Fields {
			if f.Computed != "" {
				got[f.Name] = f.Computed
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s's computed fields = %v, want %v", view, got, want)
		}
		if virtual := api.Types[view].Source.Virtual; len(virtual) > 0 {
			t.Errorf("%s's virtual fields = %v, want none", view, virtual)
		}
	}
	for name, kind := range map[string]string{"listBatches": "list", "getBatch": "read", "createBatch": "create", "deleteBatch": "delete", "createStep": "create", "getStep": "read"} {
		if op := trackerOperation(t, api, name); op.TableOperation == nil || op.TableOperation.Kind != kind {
			t.Errorf("%s's table operation = %+v, want a %s", name, op.TableOperation, kind)
		}
	}
}

// TestComputedViewFieldsAreHeldToTheirOperations: a list whose page may hold
// more than 100 rows with a @computed field draws a warning, since it reads
// each row through the behaviors' core; a body may hold none, since no
// column holds it (#812).
func TestComputedViewFieldsAreHeldToTheirOperations(t *testing.T) {
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	loaded, err := LoadService(filepath.FromSlash(stepsViewAPIFixture))
	if err != nil {
		t.Fatal(err)
	}
	db, err := LoadService(filepath.Join(services, "fixture-steps-db"))
	if err != nil {
		t.Fatal(err)
	}
	check := func(edit func(schema *ir.Schema)) (errs, warnings []string) {
		t.Helper()
		schema := copyOf(t, loaded)
		edit(schema)
		res := verify.CheckTableOperations(schema, verify.Input{Database: db})
		for _, d := range res.Errors {
			errs = append(errs, d.Error())
		}
		for _, d := range res.Warnings {
			warnings = append(warnings, d.Error())
		}
		return errs, warnings
	}

	if errs, warnings := check(func(*ir.Schema) {}); len(errs) > 0 || len(warnings) > 0 {
		t.Fatalf("as loaded: errors %q, warnings %q", errs, warnings)
	}
	errs, warnings := check(func(schema *ir.Schema) {
		trackerOperation(t, schema, "listBatches").Page = &ir.OperationPage{MaxLimit: 500}
	})
	want := []string{"Batches.listBatches: its result BatchView has the @computed field progress, which the list reads through the behaviors' core once for each row, and a page may hold 500 rows; a maxLimit of 100 or less keeps a page's reads bounded (#812)"}
	if len(errs) > 0 || !reflect.DeepEqual(warnings, want) {
		t.Errorf("a maxLimit of 500: errors %q, warnings %q, want %q", errs, warnings, want)
	}
	if _, warnings := check(func(schema *ir.Schema) {
		trackerOperation(t, schema, "listBatches").Page = &ir.OperationPage{MaxLimit: 100}
	}); len(warnings) > 0 {
		t.Errorf("a maxLimit of 100: warnings %q, want none", warnings)
	}

	errs, _ = check(func(schema *ir.Schema) {
		schema.Types["CreateBatchInput"].Fields = append(schema.Types["CreateBatchInput"].Fields,
			&ir.FieldDef{Name: "progress", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, Computed: "rollups.values"})
	})
	if want := []string{"Batches.createBatch: its body CreateBatchInput has the @computed field progress, which a behavior of Batch computes at a read and no column holds, so a create has nowhere to write it"}; !reflect.DeepEqual(errs, want) {
		t.Errorf("a body with a computed field: %q, want %q", errs, want)
	}
}
