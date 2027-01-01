package opsexpand

import (
	"errors"
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestBuilderFirstUse(t *testing.T) {
	plan := &Plan{}
	b := NewBuilder(plan, ir.OriginBehavior)
	b.Use, b.Operation = "schedule", "start"
	state := b.AddEnum("State", "State.", "open")
	b.AddType("Result", "Result.", ir.RoleEmbeddedStruct,
		b.Field("key", "Id", true, "Key."),
		b.FieldOf("state", state, false, "State."),
	)
	b.Use, b.Operation = "schedule", "stop"
	b.AddEnum("State", "State.", "closed")
	b.UseScalar("Id")
	want := []Added{
		{Kind: "enum", Name: "State", Use: "schedule", Operation: "start"},
		{Kind: "type", Name: "Result", Use: "schedule", Operation: "start"},
	}
	if !slices.Equal(plan.Added, want) || !slices.Equal(plan.Scalars, []string{"Id"}) {
		t.Fatalf("first use lost: %+v", plan)
	}
	if len(plan.Enums) != 1 || plan.Enums[0].Values[0].SerializedAs != "open" || plan.Enums[0].Origin != b.Origin {
		t.Fatalf("enum changed on reuse: %+v", plan.Enums)
	}
	td := plan.Types[0]
	if td.Origin != b.Origin || td.Fields[0].Origin != b.Origin || td.Fields[1].Origin != b.Origin || td.Fields[1].TypeRef.Name != "State" {
		t.Fatalf("bad field definitions: %+v", td.Fields)
	}
}

func TestGraphNameConflict(t *testing.T) {
	b := NewBuilder(&Plan{}, ir.OriginGraphOperations)
	var conflicts []string
	b.Conflict = func(name, first, second string) {
		conflicts = append(conflicts, name, first, second)
	}
	b.AddType("Kind", "First.", ir.RoleEmbeddedStruct)
	b.AddType("Kind", "First.", ir.RoleEmbeddedStruct)
	b.AddEnum("Kind", "Second.", "one")
	if !slices.Equal(conflicts, []string{"Kind", "First", "Second"}) || len(b.Plan.Added) != 1 || b.Plan.Added[0].For != "First" {
		t.Fatalf("conflicts = %v, added = %v", conflicts, b.Plan.Added)
	}
}

func TestNumberScalar(t *testing.T) {
	b := NewBuilder(&Plan{}, ir.OriginRowFeatures)
	b.UseScalar("number")
	if len(b.Plan.Scalars) != 0 {
		t.Fatal("number should be primitive by default")
	}
	b.NumberScalar = true
	for _, name := range []string{"string", "number", "boolean", "number"} {
		b.UseScalar(name)
	}
	if !slices.Equal(b.Plan.Scalars, []string{"number"}) {
		t.Fatalf("webhook scalars = %v", b.Plan.Scalars)
	}
}

func TestMerge(t *testing.T) {
	local := &ir.ScalarDef{Name: "Local"}
	api := &ir.Schema{Name: "Api", Scalars: map[string]*ir.ScalarDef{"Local": local}}
	declared := &ir.ScalarDef{Name: "Id", TypeMappings: map[string]string{"go": "string"}}
	db := &ir.Schema{Scalars: map[string]*ir.ScalarDef{"Id": declared}}
	plan := &Plan{
		Types:   []*ir.TypeDef{{Name: "Result"}},
		Enums:   []*ir.EnumDef{{Name: "State"}},
		Scalars: []string{"Local", "Id", "Other", "Id"},
	}
	if got := Merge(api, db, plan); !slices.Equal(got, []string{"Id", "Other"}) {
		t.Fatalf("new names = %v", got)
	}
	if api.Types["Result"].Owner != api.Name || api.Enums["State"].Owner != api.Name || api.Scalars["Local"] != local || api.Scalars["Other"].Name != "Other" {
		t.Fatal("merge changed ownership, overwrote a scalar or missed its placeholder")
	}
	api.Scalars["Id"].TypeMappings["go"] = "custom"
	if declared.TypeMappings["go"] != "string" || len(Merge(api, db, plan)) != 0 {
		t.Fatal("API hydration changed the database or a second merge added scalars")
	}
}

func TestExpandDefersScalars(t *testing.T) {
	api := &ir.Schema{OperationSets: []*ir.OperationSet{{Name: "Other"}, {Name: "One"}, {Name: "Two"}}}
	db := &ir.Schema{}
	match := func(set *ir.OperationSet) bool { return set.Name != "Other" }
	refusal := errors.New("second plan refused")
	planSet := func(set *ir.OperationSet) (*Plan, error) {
		if set.Name == "Two" && refusal != nil {
			return nil, refusal
		}
		return &Plan{
			Operations: []*ir.FieldDef{{Name: set.Name}},
			Types:      []*ir.TypeDef{{Name: set.Name}},
			Scalars:    []string{set.Name, "Shared"},
		}, nil
	}
	names, err := Expand(api, db, match, planSet)
	if err != refusal || names != nil || api.Scalars != nil || api.Types["One"] == nil || api.OperationSets[0].Operations != nil {
		t.Fatalf("unexpected partial expansion: names = %v, err = %v", names, err)
	}
	refusal = nil
	names, err = Expand(api, db, match, planSet)
	if err != nil || !slices.Equal(names, []string{"One", "Shared", "Two"}) || api.OperationSets[2].Operations[0].Name != "Two" {
		t.Fatalf("names = %v, err = %v", names, err)
	}
}

func TestDeclaredIgnoresSameOriginOnly(t *testing.T) {
	api := &ir.Schema{
		Imports: []ir.Import{{Types: []string{"Imported"}}},
		Types:   map[string]*ir.TypeDef{"Batch": {Origin: ir.OriginBatch}},
		Enums:   map[string]*ir.EnumDef{"Enum": {Origin: ir.OriginImporter}},
	}
	names := ImportedNames(api)
	if !Declared(api, ir.OriginBatch, names, "Imported") || Declared(api, ir.OriginBatch, names, "Batch") || !Declared(api, ir.OriginBatch, names, "Enum") {
		t.Fatal("re-expansion should ignore just its own generated names")
	}
}
