package verify

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// namedSchema is a tracker's tables (#817): an Issue whose status is a
// Workflow bound by named to TeamState, each a named state of a Team whose
// category is an enum of the Workflow's states, frozen by Constants; edit
// changes it before the check.
func namedSchema(named string, edit func(s *ir.Schema)) *ir.Schema {
	s := ir.NewSchema("tracker-db", ir.SchemaKindDB)
	s.Enums["Category"] = &ir.EnumDef{Name: "Category", Values: []ir.EnumValueDef{{Name: "todo"}, {Name: "in_progress"}, {Name: "done"}}}
	s.Types["Team"] = &ir.TypeDef{
		Name: "Team", Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}},
	}
	s.Types["Project"] = &ir.TypeDef{
		Name: "Project", Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}},
	}
	s.Types["TeamState"] = &ir.TypeDef{
		Name: "TeamState", Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{Name: "Constants", Implements: true, Config: json.RawMessage(`{"fields":["category"]}`)}},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "category", TypeRef: ir.TypeRef{Name: "Category"}, Required: true},
			{Name: "position", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
			{Name: "team", TypeRef: ir.TypeRef{Name: "Team"}, Required: true},
		},
	}
	s.Types["Issue"] = &ir.TypeDef{
		Name: "Issue", Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{
			Name:   "Workflow",
			Field:  "status",
			Config: json.RawMessage(`{"states":["todo","in_progress","done"],"transitions":[{"from":"todo","to":"in_progress"},{"from":"in_progress","to":"done"}],"named":` + named + `}`),
		}},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "team", TypeRef: ir.TypeRef{Name: "Team"}, Required: true},
			{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}},
			{Name: "state", TypeRef: ir.TypeRef{Name: "TeamState"}, Relation: &ir.RelationDef{OnDelete: "RESTRICT"}},
		},
	}
	if edit != nil {
		edit(s)
	}
	return s
}

// fieldOf is the field of a table of s by name.
func fieldOf(s *ir.Schema, table, name string) *ir.FieldDef {
	for _, f := range s.Types[table].Fields {
		if f.Name == name {
			return f
		}
	}
	panic(table + " has no field " + name)
}

const namedFull = `{"field":"state","category":"category","within":"team","order":"position"}`

// TestWorkflowNamed: the build holds a Workflow's named to the tables
// (#817), one case per check, each the first problem in the check's order.
func TestWorkflowNamed(t *testing.T) {
	reg := registry.New(naming.Default())
	const prefix = "type Issue: field status: behavior Workflow config: "
	for _, tc := range []struct {
		name  string
		named string
		edit  func(s *ir.Schema)
		want  string
	}{
		{"a table of named states", namedFull, nil, ""},
		{"field, category alone", `{"field":"state","category":"category"}`, nil, ""},
		{"a NO ACTION relation", namedFull, func(s *ir.Schema) { fieldOf(s, "Issue", "state").Relation.OnDelete = "NO ACTION" }, ""},
		{"field that is no relation", `{"field":"title","category":"category"}`, nil,
			`named.field names "title", which is not a to-one relation of Issue (its relations: team, project, state)`},
		{"field that is no field", `{"field":"stage","category":"category"}`, nil,
			`named.field names "stage", which is not a to-one relation of Issue (its relations: team, project, state)`},
		{"a required relation", namedFull, func(s *ir.Schema) { fieldOf(s, "Issue", "state").Required = true },
			`named.field names state, a required relation: a transition to a category with no named state clears it, so it is Nullable<Relation<TeamState, ...>> (#817)`},
		{"a relation that cascades", namedFull, func(s *ir.Schema) { fieldOf(s, "Issue", "state").Relation = nil },
			`named.field names state, whose onDelete is CASCADE: a named state a row is in is not deleted, so the relation restricts a delete, Relation<TeamState, { onDelete: "RESTRICT" }> (#817)`},
		{"a relation that sets null", namedFull, func(s *ir.Schema) { fieldOf(s, "Issue", "state").Relation.OnDelete = "SET NULL" },
			`named.field names state, whose onDelete is SET NULL: a named state a row is in is not deleted, so the relation restricts a delete, Relation<TeamState, { onDelete: "RESTRICT" }> (#817)`},
		{"category that is no field", `{"field":"state","category":"kind"}`, nil,
			`named.category names "kind", which is not a field of TeamState (its fields: id, name, category, position, team)`},
		{"category that is a relation", `{"field":"state","category":"team"}`, nil,
			`named.category names "team", which is not a field of TeamState (its fields: id, name, category, position, team)`},
		{"category that is no enum", namedFull, func(s *ir.Schema) { fieldOf(s, "TeamState", "category").TypeRef.Name = "string" },
			`named.category names TeamState.category, a string field: its type is an enum whose values are the Workflow's states (todo, in_progress, done) (#817)`},
		{"a category value that is no state", namedFull, func(s *ir.Schema) {
			s.Enums["Category"].Values = append(s.Enums["Category"].Values, ir.EnumValueDef{Name: "Triage", SerializedAs: "triage"})
		}, `named.category names TeamState.category, whose value "triage" is not one of the Workflow's states (todo, in_progress, done) (#817)`},
		{"category not frozen", namedFull, func(s *ir.Schema) { s.Types["TeamState"].Behaviors = nil },
			`named.category names TeamState.category, which TeamState's Constants does not list in fields: a named state in use moves to another category with no transition; freeze it, implements Constants<{ fields: ["category"] }> (#817)`},
		{"category frozen with another", namedFull, func(s *ir.Schema) {
			s.Types["TeamState"].Behaviors[0].Config = json.RawMessage(`{"fields":["name"]}`)
		}, `named.category names TeamState.category, which TeamState's Constants does not list in fields: a named state in use moves to another category with no transition; freeze it, implements Constants<{ fields: ["category"] }> (#817)`},
		{"within that is no relation of the table", `{"field":"state","category":"category","within":"owner"}`, nil,
			`named.within names "owner", which is not a to-one relation of Issue (its relations: team, project, state)`},
		{"within that is field", `{"field":"state","category":"category","within":"state"}`, nil,
			`named.within names "state", the relation named.field names: a named state's parent is another relation`},
		{"within the named table lacks", `{"field":"state","category":"category","within":"project"}`, nil,
			`named.within names project, a relation of Issue to Project, and TeamState has no to-one relation project to Project: a row takes a named state of its own parent alone (#817)`},
		{"within to another table", namedFull, func(s *ir.Schema) { fieldOf(s, "TeamState", "team").TypeRef.Name = "Project" },
			`named.within names team, a relation of Issue to Team, and TeamState has no to-one relation team to Team: a row takes a named state of its own parent alone (#817)`},
		{"order that is no field", `{"field":"state","category":"category","order":"rank"}`, nil,
			`named.order names "rank", which is not a field of TeamState that holds one value (its fields: id, name, category, position, team)`},
		{"order that is a relation", `{"field":"state","category":"category","order":"team"}`, nil,
			`named.order names "team", which is not a field of TeamState that holds one value (its fields: id, name, category, position, team)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Run(namedSchema(tc.named, tc.edit), Input{Registry: reg})
			var got []string
			for _, e := range errorStrings(r) {
				if strings.Contains(e, "behavior Workflow config: named.") {
					got = append(got, e)
				}
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("errors = %v, want none", got)
				}
				if all := errorStrings(r); len(all) != 0 {
					t.Fatalf("unexpected errors: %v", all)
				}
				return
			}
			if len(got) != 1 || !strings.HasSuffix(got[0], prefix+tc.want) {
				t.Fatalf("errors = %v\nwant one ending %s", errorStrings(r), prefix+tc.want)
			}
		})
	}
}

// TestWorkflowNamedShape: named's shape is the configSchema's, which the
// build reports through the registry: field and category required, no
// other member.
func TestWorkflowNamedShape(t *testing.T) {
	reg := registry.New(naming.Default())
	for _, named := range []string{`{"field":"state"}`, `{"field":"state","category":"category","rank":"x"}`, `{"field":"","category":"category"}`} {
		r := Run(namedSchema(named, nil), Input{Registry: reg})
		if len(errorStrings(r)) == 0 {
			t.Errorf("named %s: no error", named)
		}
	}
}
