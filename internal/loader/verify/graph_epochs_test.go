package verify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/loader/versiongraph"
	ir "github.com/parable-work/superschematic/ir"
)

// descriptorKind is a descriptor's kind as the epoch step rules read one.
func descriptorKind(k graphdesc.Kind) graphKind {
	kind := graphKind{roles: map[string]bool{}, columns: map[string]bool{}}
	for _, column := range []string{k.Key, k.ID, k.Ref, k.Root, k.Tombstone, k.Version, k.Author} {
		if column != "" {
			kind.roles[column] = true
		}
	}
	for column := range k.Columns {
		kind.columns[column] = true
	}
	maps.Copy(kind.columns, kind.roles)
	return kind
}

// coreEpochFaults are the upgrade vectors the version-graph core refuses
// for the epoch steps they carry. Any other it refuses is at fault in its
// tree or in the epochs it reads from and to.
var coreEpochFaults = map[string]bool{
	"upgrade_rejects_a_kind_without_transforms":   true,
	"upgrade_rejects_a_null_fill":                 true,
	"upgrade_rejects_a_rename_to_itself":          true,
	"upgrade_rejects_a_repeated_epoch":            true,
	"upgrade_rejects_a_role_column":               true,
	"upgrade_rejects_a_step_above_to":             true,
	"upgrade_rejects_a_step_without_kinds":        true,
	"upgrade_rejects_a_value_mapped_twice":        true,
	"upgrade_rejects_an_object_of_two_transforms": true,
	"upgrade_rejects_an_unknown_argument":         true,
	"upgrade_rejects_an_unknown_kind":             true,
	"upgrade_rejects_an_unknown_transform":        true,
	"upgrade_rejects_epoch_zero":                  true,
	"upgrade_rejects_steps_out_of_order":          true,
	"upgrade_rejects_the_author_column":           true,
}

// coreOtherFaults are the upgrade vectors the core refuses for anything
// but their epoch steps, which the schema's check accepts.
var coreOtherFaults = map[string]bool{
	"upgrade_rejects_a_duplicate_entity_key":                 true,
	"upgrade_rejects_a_negative_epoch":                       true,
	"upgrade_rejects_a_row_the_steps_leave_without_an_order": true,
	"upgrade_rejects_an_unknown_kind_in_the_tree":            true,
	"upgrade_rejects_reading_back":                           true,
}

// TestGraphEpochsHoldToTheCore runs the epoch steps of every upgrade
// vector of the version-graph core (runtime/versiongraph/testdata/vectors)
// through the schema's check, as a data form reads them: it refuses those
// the core refuses for their steps, and no other. A new vector the core
// refuses must be put in one of the two lists.
func TestGraphEpochsHoldToTheCore(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "runtime", "versiongraph", "testdata", "vectors", "upgrade_*.json"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		seen[name] = true
		t.Run(name, func(t *testing.T) {
			text, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var vector struct {
				Input struct {
					Descriptor graphdesc.Descriptor `json:"descriptor"`
					Epochs     json.RawMessage      `json:"epochs"`
					To         int64                `json:"to"`
				} `json:"input"`
				Expect map[string]json.RawMessage `json:"expect"`
			}
			if err := json.Unmarshal(text, &vector); err != nil {
				t.Fatal(err)
			}
			if _, refused := vector.Expect["error"]; refused != (coreEpochFaults[name] || coreOtherFaults[name]) {
				t.Fatalf("the core's refusal is %t, and the lists of this test say otherwise", refused)
			}
			kinds := map[string]graphKind{}
			for _, k := range vector.Input.Descriptor.Kinds {
				kinds[k.Kind] = descriptorKind(k)
			}
			var faults []string
			var steps []ir.GraphEpochStep
			decoder := json.NewDecoder(bytes.NewReader(vector.Input.Epochs))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&steps); err != nil {
				faults = append(faults, err.Error())
			} else {
				checkGraphEpochs(steps, max(vector.Input.To, maxStep(steps, name)), kinds, func(format string, args ...any) {
					faults = append(faults, fmt.Sprintf(format, args...))
				})
			}
			if refused := len(faults) > 0; refused != coreEpochFaults[name] {
				t.Errorf("refused is %t, want %t: %s", refused, coreEpochFaults[name], strings.Join(faults, "; "))
			}
		})
	}
	for _, list := range []map[string]bool{coreEpochFaults, coreOtherFaults} {
		for name := range list {
			if !seen[name] {
				t.Errorf("%s is no vector", name)
			}
		}
	}
}

// maxStep is the last step's epoch for the vector that reads back, whose
// "to" is below its steps, and 0 for any other.
func maxStep(steps []ir.GraphEpochStep, name string) int64 {
	if name != "upgrade_rejects_reading_back" || len(steps) == 0 {
		return 0
	}
	return steps[len(steps)-1].Epoch
}

// TestGraphKindOfIsTheDescriptors: the columns the epoch step rules read
// off a member as declared are those its descriptor has once the loader has
// expanded the graph.
func TestGraphKindOfIsTheDescriptors(t *testing.T) {
	schema := recipeGraph()
	// What the descriptor's value classes read, which hydration gives them.
	schema.Scalars["Generic.Int64"].TypeMappings["json_schema"] = "integer"
	schema.Scalars["Generic.JSON"].TypeMappings["json_schema"] = "object"
	step := schema.Types["Step"]
	step.Fields = append(step.Fields,
		&ir.FieldDef{Name: "updatedBy", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, SQLName: "editor"},
		&ir.FieldDef{Name: "createdAt", TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
		&ir.FieldDef{Name: "cookbook", TypeRef: ir.TypeRef{Name: "Cookbook"}, Relation: &ir.RelationDef{Type: "Cookbook"}},
		&ir.FieldDef{Name: "text", TypeRef: ir.TypeRef{Name: "string"}, SQLName: "instruction"},
	)
	schema.Types["Cookbook"] = &ir.TypeDef{Name: "Cookbook", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}}}
	got := map[string]graphKind{}
	for _, name := range []string{"Step", "Ingredient"} {
		got[strings.ToLower(name)] = graphKindOf(schema, schema.Types["Recipe"], schema.Types[name])
	}
	versiongraph.Expand(schema)
	graphs, err := graphdesc.Graphs(schema)
	if err != nil || len(graphs) != 1 {
		t.Fatalf("graphs: %v, %v", graphs, err)
	}
	for _, k := range graphs[0].Descriptor.Kinds {
		if want := descriptorKind(k); !reflect.DeepEqual(got[k.Kind], want) {
			t.Errorf("%s:\n got %+v\nwant %+v", k.Kind, got[k.Kind], want)
		}
	}
}

// TestGraphEpochDeclarations runs each rule of @versionGraph epochs once
// where it holds and once where it breaks, over recipeGraph at schema
// epoch 3.
func TestGraphEpochDeclarations(t *testing.T) {
	rename := func(from, to string) ir.GraphEpochTransform {
		return ir.GraphEpochTransform{Rename: &ir.GraphEpochRename{From: from, To: to}}
	}
	drop := func(column string) ir.GraphEpochTransform {
		return ir.GraphEpochTransform{Drop: &ir.GraphEpochDrop{Column: column}}
	}
	fill := func(column string, value any) ir.GraphEpochTransform {
		return ir.GraphEpochTransform{Fill: &ir.GraphEpochFill{Column: column, Value: value}}
	}
	replace := func(column string, values ...[]any) ir.GraphEpochTransform {
		return ir.GraphEpochTransform{Map: &ir.GraphEpochMap{Column: column, Values: values}}
	}
	step := func(epoch int64, kind string, transforms ...ir.GraphEpochTransform) ir.GraphEpochStep {
		return ir.GraphEpochStep{Epoch: epoch, Kinds: map[string][]ir.GraphEpochTransform{kind: transforms}}
	}
	for _, c := range []struct {
		name  string
		steps []ir.GraphEpochStep
		want  string
	}{
		{name: "no steps"},
		{name: "every transform, on columns the schema no longer has too", steps: []ir.GraphEpochStep{
			step(1, "step", rename("place", "rank"), drop("draft"), fill("timings", map[string]any{"rest": 2.0})),
			step(3, "step", rename("rank", "position"), replace("position", []any{nil, 1.0}, []any{"1", 2.0})),
		}},
		{name: "the parent key and the order column", steps: []ir.GraphEpochStep{{Epoch: 2, Kinds: map[string][]ir.GraphEpochTransform{
			"step": {rename("rank", "position")}, "ingredient": {rename("step", "step_key")},
		}}}},
		{name: "a column a later step takes away", steps: []ir.GraphEpochStep{
			step(1, "step", fill("draft", true), rename("note", "remark")), step(2, "step", drop("draft"), drop("remark")),
		}},

		{name: "epoch 0", steps: []ir.GraphEpochStep{step(0, "step", drop("draft"))}, want: "Recipe: @versionGraph epochs[0].epoch must be an integer from 1 to 9007199254740991, and is 0"},
		{name: "a step above schemaEpoch", steps: []ir.GraphEpochStep{step(4, "step", drop("draft"))}, want: "Recipe: @versionGraph epochs[0].epoch 4 is above schemaEpoch 3"},
		{name: "a repeated epoch", steps: []ir.GraphEpochStep{step(2, "step", drop("draft")), step(2, "step", drop("note"))}, want: "Recipe: @versionGraph epochs[1].epoch 2 follows epoch 2; the steps are listed in rising epoch order, each epoch once"},
		{name: "a falling epoch", steps: []ir.GraphEpochStep{step(2, "step", drop("draft")), step(1, "step", drop("note"))}, want: "Recipe: @versionGraph epochs[1].epoch 1 follows epoch 2"},
		{name: "no kind", steps: []ir.GraphEpochStep{{Epoch: 1}}, want: "Recipe: @versionGraph epochs[0].kinds names no kind"},
		{name: "a kind of no member", steps: []ir.GraphEpochStep{step(1, "Step", drop("draft"))}, want: `Recipe: @versionGraph epochs[0].kinds.Step: the graph has no kind "Step"; its kinds are ingredient, step`},
		{name: "no transform", steps: []ir.GraphEpochStep{step(1, "step")}, want: "Recipe: @versionGraph epochs[0].kinds.step lists no transform"},
		{name: "a transform with no member", steps: []ir.GraphEpochStep{step(1, "step", ir.GraphEpochTransform{})}, want: "Recipe: @versionGraph epochs[0].kinds.step[0] must be an object of one member: rename, drop, fill or map"},
		{name: "a transform with two members", steps: []ir.GraphEpochStep{step(1, "step", drop("draft"), ir.GraphEpochTransform{Drop: &ir.GraphEpochDrop{Column: "a"}, Fill: &ir.GraphEpochFill{Column: "b", Value: 1.0}})}, want: "Recipe: @versionGraph epochs[0].kinds.step[1] must be an object of one member"},
		{name: "an empty column", steps: []ir.GraphEpochStep{step(1, "step", rename("", "position"))}, want: "Recipe: @versionGraph epochs[0].kinds.step[0].rename.from must name a column"},
		{name: "a rename to itself", steps: []ir.GraphEpochStep{step(1, "step", rename("position", "position"))}, want: `Recipe: @versionGraph epochs[0].kinds.step[0].rename renames "position" to itself`},
		{name: "a null fill", steps: []ir.GraphEpochStep{step(1, "step", fill("position", nil))}, want: "Recipe: @versionGraph epochs[0].kinds.step[0].fill.value must not be null"},
		{name: "a map of nothing", steps: []ir.GraphEpochStep{step(1, "step", replace("position"))}, want: "Recipe: @versionGraph epochs[0].kinds.step[0].map.values must be a non-empty list of [old, new] pairs"},
		{name: "a pair of one", steps: []ir.GraphEpochStep{step(1, "step", replace("position", []any{1.0}))}, want: "Recipe: @versionGraph epochs[0].kinds.step[0].map.values[0] must be an [old, new] pair"},
		{name: "a value mapped twice", steps: []ir.GraphEpochStep{step(1, "step", replace("position", []any{1.0, 2.0}, []any{"1", 2.0}, []any{1.0, 3.0}))}, want: "Recipe: @versionGraph epochs[0].kinds.step[0].map.values[2] maps 1, which an earlier pair maps"},

		{name: "the entity key", steps: []ir.GraphEpochStep{step(1, "step", drop("entity_key"))}, want: `Recipe: @versionGraph epochs[0].kinds.step[0].drop.column: "entity_key" is a role column of step`},
		{name: "the row's id", steps: []ir.GraphEpochStep{step(1, "step", rename("id", "place"))}, want: `"id" is a role column of step`},
		{name: "the ref", steps: []ir.GraphEpochStep{step(1, "step", drop("ref_id"))}, want: `"ref_id" is a role column of step`},
		{name: "the root", steps: []ir.GraphEpochStep{step(1, "step", rename("cookbook_id", "recipe_id"))}, want: `"recipe_id" is a role column of step`},
		{name: "the tombstone", steps: []ir.GraphEpochStep{step(1, "step", fill("deleted_on_ref", false))}, want: `"deleted_on_ref" is a role column of step`},
		{name: "the version", steps: []ir.GraphEpochStep{step(1, "step", replace("_version", []any{1.0, 2.0}))}, want: `"_version" is a role column of step`},
		{name: "the author", steps: []ir.GraphEpochStep{step(1, "ingredient", drop("updated_by"))}, want: `"updated_by" is a role column of ingredient`},

		{name: "a rename to a column the member does not have", steps: []ir.GraphEpochStep{step(1, "step", rename("place", "positon"))}, want: `Recipe: @versionGraph epochs[0].kinds.step[0].rename.to writes column "positon", which no later transform renames or drops, and which step does not have; its columns are position, timings`},
		{name: "a fill of a column the member does not have", steps: []ir.GraphEpochStep{step(1, "step", drop("draft")), step(2, "step", fill("timing", 1.0))}, want: `Recipe: @versionGraph epochs[1].kinds.step[0].fill.column writes column "timing"`},
		{name: "a number past 2^53 - 1", steps: []ir.GraphEpochStep{step(1, "step", fill("position", float64(maxEpoch+1)))}, want: "Recipe: @versionGraph epochs[0].kinds.step[0].fill.value is past 2^53 - 1"},
		{name: "a number past -2^53 + 1 in a value", steps: []ir.GraphEpochStep{step(1, "step", replace("timings", []any{"a", map[string]any{"rest": []any{1.0, -float64(maxEpoch + 1)}}}))}, want: "Recipe: @versionGraph epochs[0].kinds.step[0].map.values[0][1].rest[1] is past 2^53 - 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			schema := recipeGraph()
			schema.Types["Ingredient"].Fields = append(schema.Types["Ingredient"].Fields, &ir.FieldDef{Name: "updatedBy", TypeRef: ir.TypeRef{Name: "Identity.UUID"}})
			schema.Types["Recipe"].VersionGraph.SchemaEpoch = 3
			schema.Types["Recipe"].VersionGraph.Epochs = c.steps
			r := Run(schema, Input{})
			if c.want == "" {
				if len(r.Errors) > 0 {
					t.Fatalf("want a clean verification, got %v", errorStrings(r))
				}
				return
			}
			if !hasError(r, c.want) {
				t.Fatalf("want an error containing %q, got %v", c.want, errorStrings(r))
			}
		})
	}
}
