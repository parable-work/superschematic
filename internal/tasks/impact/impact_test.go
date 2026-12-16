package impact

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/ir"
)

func field(name, ref string) *ir.FieldDef {
	return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: ref}, Required: true}
}

func api() *ir.Schema {
	s := ir.NewSchema("shop", ir.SchemaKindAPI)
	s.Types["Item"] = &ir.TypeDef{Name: "Item", Fields: []*ir.FieldDef{
		field("value", "string"), field("child", "Item"),
	}}
	s.Unions["Result"] = &ir.UnionDef{Name: "Result", Types: []string{"Item", "Empty"}}
	s.Types["Empty"] = &ir.TypeDef{Name: "Empty"}
	s.Types["Page"] = &ir.TypeDef{Name: "Page", Fields: []*ir.FieldDef{
		{Name: "items", TypeRef: ir.TypeRef{Name: "Result", IsMap: true, IsArray: true}},
	}}
	put := field("put", "Item")
	put.Arguments = []*ir.ArgumentDef{{Name: "input", TypeRef: ir.TypeRef{Name: "Item"}}}
	s.OperationSets = []*ir.OperationSet{
		{Name: "Writes", Operations: []*ir.FieldDef{put}},
		{Name: "Reads", Operations: []*ir.FieldDef{field("list", "Page"), field("other", "boolean")}},
	}
	return s
}

func TestTraceBothSidesThroughUnionsAndCycles(t *testing.T) {
	base, head := api(), api()
	head.Types["Item"].Fields[0].Required = false
	report, err := Compare(base, head)
	require.NoError(t, err)
	require.Empty(t, report.Unknowns)
	require.Equal(t, []Operation{
		{"Reads", "list", []Change{{"field_optional", "response", "Item", "value"}}},
		{"Writes", "put", []Change{{"field_optional", "request", "Item", "value"}, {"field_optional", "response", "Item", "value"}}},
	}, report.Operations)
	reverse, err := Compare(head, base)
	require.NoError(t, err)
	require.Equal(t, "field_required", reverse.Operations[0].Changes[0].Kind)
}

func TestRemovedPathAndOperation(t *testing.T) {
	base, head := api(), api()
	delete(head.Types, "Item")
	head.Unions["Result"].Types = []string{"Empty"}
	head.OperationSets = head.OperationSets[1:]
	report, err := Compare(base, head)
	require.NoError(t, err)
	require.Empty(t, report.Unknowns)
	require.Equal(t, []Operation{
		{"Reads", "list", []Change{{"type_changed", "response", "Result", ""}, {"type_removed", "response", "Item", ""}}},
		{"Writes", "put", []Change{
			{Kind: "operation_removed"}, {"type_removed", "request", "Item", ""}, {"type_removed", "response", "Item", ""},
		}},
	}, report.Operations)
}

func TestNonLocalChangesAreVisible(t *testing.T) {
	base, head := api(), api()
	for _, s := range []*ir.Schema{base, head} {
		s.Imports = []ir.Import{{Package: "external", Types: []string{"Remote"}}}
		s.Types["Item"].Fields = append(s.Types["Item"].Fields, field("other", "Remote"), field("dangling", "Unknown"))
	}
	head.Types["Unused"] = &ir.TypeDef{Name: "Unused"}
	head.AuthDB = "accounts"
	report, err := Compare(base, head)
	require.NoError(t, err)
	require.Empty(t, report.Operations)
	require.Equal(t, []string{
		`changed type "Unused" outside operation signatures`,
		`external package "external"`,
		"service metadata changed",
		`unresolved type "Unknown"`,
	}, report.Unknowns)
}

func TestSetPolicyReachesOnlyThatSet(t *testing.T) {
	base, head := api(), api()
	head.OperationSets[1].Auth = true
	report, err := Compare(base, head)
	require.NoError(t, err)
	require.Equal(t, []Operation{
		{"Reads", "list", []Change{{Kind: "set_metadata_changed"}}},
		{"Reads", "other", []Change{{Kind: "set_metadata_changed"}}},
	}, report.Operations)
}

func TestPolicyAndRouteChangesAreIndependent(t *testing.T) {
	base, head := api(), api()
	put := head.OperationSets[0].Operations[0]
	put.RequireOwnership = true
	put.RestPath = "new-path"
	report, err := Compare(base, head)
	require.NoError(t, err)
	require.Equal(t, []Operation{
		{"Writes", "put", []Change{{Kind: "operation_metadata_changed"}, {Kind: "policy_changed"}}},
	}, report.Operations)
}

func TestRefuseAmbiguousIdentities(t *testing.T) {
	for _, change := range []func(*ir.Schema){
		func(s *ir.Schema) { s.Kind = ir.SchemaKindDB },
		func(s *ir.Schema) { s.Name = "other" },
		func(s *ir.Schema) { s.Types["Item"].Fields = append(s.Types["Item"].Fields, field("value", "string")) },
		func(s *ir.Schema) { s.OperationSets = append(s.OperationSets, s.OperationSets[0]) },
		func(s *ir.Schema) {
			s.OperationSets[0].Operations = append(s.OperationSets[0].Operations, field("put", "boolean"))
		},
		func(s *ir.Schema) { s.OperationSets[0].Operations[0] = nil },
	} {
		head := api()
		change(head)
		_, err := Compare(api(), head)
		require.Error(t, err)
	}
}

func TestFirstInvalidTypeIsStable(t *testing.T) {
	head := api()
	head.Types["Zulu"] = nil
	head.Types["Alpha"] = nil
	_, err := Compare(api(), head)
	require.EqualError(t, err, `head: invalid or missing type "Alpha"`)
}
