package apigen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// computedViewFixtures are the fixtures of a view whose members hold
// values the behaviors of its table compute at a read (#812):
// fixture-steps-view-api's BatchView's progress is
// @computed("rollups.values") and its StepView's blocked
// @computed("dependencies.blocked"), over fixture-steps-db, each view the
// result of @tableOperations; its BatchActions serves Batch's behavior
// operations, its rollups' view among them (#1008).
var computedViewFixtures = behaviorFixtures{"fixture-steps-view-api", "fixture-steps-db"}

// TestWriteAPIGoldenComputedView generates the Go API module of
// fixture-steps-view-api and holds tables.go to its golden copy (#1008):
// the Go server serves every table operation whose view holds a @computed
// member, none left to the implementation; a view's fill from the row
// leaves the member, which a compute function reads through its use's view
// in the operation's transaction, once per use; and a delete reads it
// before the row goes. Regenerate with:
// go test ./internal/generator/apigen -run TestWriteAPIGoldenComputedView -update
func TestWriteAPIGoldenComputedView(t *testing.T) {
	api, db := loadFixturePair(t, computedViewFixtures)
	output := generatePairAPI(t, computedViewFixtures, api, db)
	unserved, err := apigen.UnservedTableOperations(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(unserved) > 0 {
		t.Errorf("the Go server leaves %+v to the implementation, want every table operation served", unserved)
	}
	paths := naming.LocalPaths{
		ScalarGo:        "/repo/third_party/superscalar/go",
		SchemaIR:        "/repo/ir",
		SchemaRuntimeGo: "/repo/runtime/schema/go",
		HTTPRuntimeGo:   "/repo/runtime/http/go",
		RulesGo:         "/repo/runtime/rules/go",
	}
	if err := apigen.SetReplacePaths(output, paths, "/repo/schemas/dist/api/"+computedViewFixtures.api); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	checkGoldenFiles(t, outDir, filepath.Join("testdata", "golden", computedViewFixtures.api), []string{"tables.go", "interfaces.go"})

	data, err := os.ReadFile(filepath.Join(outDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	tables := string(data)
	for _, want := range []string{
		"func computeBatchView(ctx context.Context, tx orm.TxInterface, row *fixturestepsdb.Batch, view *types.BatchView) error {",
		"readRollups, err := tx.GetBatchRepository().Rollups().View(ctx, *row.Id)",
		`if err = tableComputed(readRollups, "values", &view.Progress); err != nil {`,
		"func computeStepView(ctx context.Context, tx orm.TxInterface, row *fixturestepsdb.Step, view *types.StepView) error {",
		`if err = tableComputed(readDependencies, "blocked", &view.Blocked); err != nil {`,
		"func tableComputed(read map[string]json.RawMessage, field string, member any) error {",
		// The operation runs as the caller the behaviors' core reads as.
		"ctx = orm.WithBehaviorCaller(callerContext(ctx), behaviorCaller(ctx))",
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}
	// The fill from the row sets no computed member.
	fill := tables[strings.Index(tables, "func asBatchView("):]
	fill = fill[:strings.Index(fill, "\n}\n")]
	if strings.Contains(fill, "Progress") {
		t.Errorf("asBatchView sets progress, which no column holds:\n%s", fill)
	}
	// A delete reads the view, its computed member among it, before the
	// row goes; a read computes after it finds the row.
	deleted := tables[strings.Index(tables, "func tableBatchesDeleteBatch("):]
	deleted = deleted[:strings.Index(deleted, "\n}\n")]
	compute, remove := strings.Index(deleted, "computeBatchView(ctx, tx, row, &view)"), strings.Index(deleted, "repo.DeleteOne(")
	if compute < 0 || remove < 0 || compute > remove {
		t.Errorf("deleteBatch does not read the view's computed member before it deletes the row:\n%s", deleted)
	}
	// Each row of a page is computed.
	listed := tables[strings.Index(tables, "func tableBatchesListBatches("):]
	listed = listed[:strings.Index(listed, "\n}\n")]
	if !strings.Contains(listed, "computeBatchView(ctx, tx, row, &result.Items[i])") {
		t.Errorf("listBatches does not compute each row's members:\n%s", listed)
	}
}

// TestAComputedMemberOfANestedViewIsAnError: a view an include nests holds
// no @computed member, which the loader refuses (#812); IR that holds one
// is an error that names it, and no handler that would answer it empty.
func TestAComputedMemberOfANestedViewIsAnError(t *testing.T) {
	api, db := loadFixturePair(t, computedViewFixtures)
	// BatchView nests its steps, each a StepView, whose blocked is
	// computed.
	view := api.Types["BatchView"]
	view.Fields = append(view.Fields, &ir.FieldDef{Name: "steps", TypeRef: ir.TypeRef{Name: "StepView", IsArray: true}, Required: true})
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			if op.TableOperation != nil && op.TypeRef.Name == "BatchView" {
				op.TableOperation.Include = []ir.TableOperationInclude{{Field: "steps", Type: "Step", View: "StepView", Many: true}}
			}
		}
	}
	output := generatePairAPI(t, computedViewFixtures, api, db)
	_, err := apigen.UnservedTableOperations(output)
	if err == nil || !strings.Contains(err.Error(), `its nested result StepView holds blocked, @computed("dependencies.blocked"), which a nested include does not read through the behaviors' core`) {
		t.Fatalf("a nested view with a computed member: %v, want an error that names it", err)
	}
}

// TestAComputedMemberOfNoUseIsAnError: a @computed member names a use of
// its view's table, which the loader holds it to (#812); IR that names
// none is an error that names it.
func TestAComputedMemberOfNoUseIsAnError(t *testing.T) {
	api, db := loadFixturePair(t, computedViewFixtures)
	for _, field := range api.Types["StepView"].Fields {
		if field.Name == "blocked" {
			field.Computed = "rollups.values"
		}
	}
	output := generatePairAPI(t, computedViewFixtures, api, db)
	_, err := apigen.UnservedTableOperations(output)
	if err == nil || !strings.Contains(err.Error(), `its result StepView holds blocked, @computed("rollups.values"), and Step has no behavior use rollups with such a field`) {
		t.Fatalf("a computed member of no use: %v, want an error that names it", err)
	}
}
