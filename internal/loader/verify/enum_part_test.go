package verify

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// enumPartSchema is a table whose owner is of the enum Kind, as change
// leaves the field.
func enumPartSchema(change func(schema *ir.Schema, owner *ir.FieldDef)) *ir.Schema {
	owner := &ir.FieldDef{Name: "owner", TypeRef: ir.TypeRef{Name: "Kind"}, Required: true}
	schema := &ir.Schema{
		Name: "parts-db", Kind: ir.SchemaKindDB,
		Enums: map[string]*ir.EnumDef{"Kind": {Name: "Kind", Values: []ir.EnumValueDef{
			{Name: "Album", SerializedAs: "album"}, {Name: "Photo", SerializedAs: "photo"}, {Name: "Print", SerializedAs: "print"},
		}}},
		Types: map[string]*ir.TypeDef{"Note": {Name: "Note", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{owner}}},
	}
	change(schema, owner)
	return schema
}

func TestEnumRules(t *testing.T) {
	length, photo, print := 4, "photo", "print"
	for _, tc := range []struct {
		name   string
		change func(schema *ir.Schema, owner *ir.FieldDef)
		want   string
	}{
		{"a part", func(_ *ir.Schema, owner *ir.FieldDef) {
			owner.ValidateIn, owner.Default = []string{"album", "photo"}, &photo
		}, ""},
		{"no member", func(_ *ir.Schema, owner *ir.FieldDef) {
			owner.ValidateIn = []string{"photo", "Print"}
		}, `Note.owner: Validate's in names "Print", which is no member of Kind; a member is one of "album", "photo", "print"`},
		{"a default outside it", func(_ *ir.Schema, owner *ir.FieldDef) {
			owner.ValidateIn, owner.Default = []string{"album", "photo"}, &print
		}, `its default is "print", which its in leaves out; the default is one of "album", "photo"`},
		{"a text", func(_ *ir.Schema, owner *ir.FieldDef) {
			owner.TypeRef.Name, owner.ValidateIn = "string", []string{"photo"}
		}, "a fixed set of words is an enum"},
		{"a part of an enum in JSON", func(_ *ir.Schema, owner *ir.FieldDef) {
			owner.ValidateIn, owner.JsonField = []string{"album", "photo"}, true
		}, "Note.owner: Validate's in names members of an enum, and the value is JSON (JsonField), which no check of the column holds to them; drop JsonField"},
		{"another schema's enum in a data form", func(schema *ir.Schema, owner *ir.FieldDef) {
			schema.Imports = []ir.Import{{Types: []string{"Theirs"}}}
			owner.TypeRef.Name, owner.ValidateIn = "Theirs", []string{"photo"}
		}, "is read from a TypeScript schema alone"},
		{"a pattern", func(_ *ir.Schema, owner *ir.FieldDef) {
			owner.ValidatePattern = "^(album|photo)$"
		}, "Validate's pattern does not bound an enum; name the members the value may hold: Validate<Kind, { in: [...] }>"},
		{"a length", func(_ *ir.Schema, owner *ir.FieldDef) {
			owner.ValidateMaxLength = &length
		}, "Validate's maxLength does not bound an enum"},
		{"the length of a list", func(_ *ir.Schema, owner *ir.FieldDef) {
			owner.TypeRef.IsArray, owner.ValidateListMax = true, &length
		}, ""},
		{"a state outside it", func(schema *ir.Schema, owner *ir.FieldDef) {
			owner.ValidateIn = []string{"album", "photo"}
			schema.Types["Note"].StateMachines = []*ir.StateMachine{{Field: "owner", Transitions: []*ir.StateTransition{{From: "album", To: []string{"print"}}}, Terminal: []string{"print"}}}
		}, `a transition names "print", which the in of owner leaves out; a state is one of "album", "photo"`},
		{"a machine of the part alone", func(schema *ir.Schema, owner *ir.FieldDef) {
			owner.ValidateIn, owner.Default = []string{"album", "photo"}, &photo
			schema.Types["Note"].StateMachines = []*ir.StateMachine{{Field: "owner", Transitions: []*ir.StateTransition{{From: "photo", To: []string{"album"}}}, Terminal: []string{"album"}}}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema, r := enumPartSchema(tc.change), &Result{}
			checkEnumRules(schema, Input{}, r)
			checkStateMachines(schema, Input{}, r)
			err := r.Err()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("got %v, want it to say %s", err, tc.want)
			}
		})
	}
}

// TestEnumRulesOfAnArgument checks an operation's argument, whose enum a
// TypeScript schema reads from another schema.
func TestEnumRulesOfAnArgument(t *testing.T) {
	theirs := &ir.EnumDef{Name: "Theirs", Values: []ir.EnumValueDef{{Name: "A", SerializedAs: "a"}, {Name: "B", SerializedAs: "b"}}}
	schema := &ir.Schema{Name: "parts-api", Kind: ir.SchemaKindAPI, OperationSets: []*ir.OperationSet{{Name: "Notes", Operations: []*ir.FieldDef{{
		Name: "list", Arguments: []*ir.ArgumentDef{{Name: "kind", TypeRef: ir.TypeRef{Name: "Theirs"}, ValueRules: ir.ValueRules{ValidateIn: []string{"a", "c"}}}},
	}}}}}
	r := &Result{}
	checkEnumRules(schema, Input{ExternalEnums: map[string]*ir.EnumDef{"Theirs": theirs}}, r)
	if err := r.Err(); err == nil || !strings.Contains(err.Error(), `Notes.list argument kind: Validate's in names "c", which is no member of Theirs`) {
		t.Fatalf("got %v", err)
	}
}
