package verify

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestIndexOptionsOnATable: a table's index takes the options only a
// table's index has (D83).
func TestIndexOptionsOnATable(t *testing.T) {
	schema := indexSchema()
	post := schema.Types["Post"]
	post.Indexes = []ir.IndexDef{{Keys: []ir.IndexKey{{Fields: []string{"displayTitle"}, Expression: "lower(display_title)"}}}}
	r := &Result{}
	checkIndexOptions(schema, r)
	if err := r.Err(); err != nil {
		t.Fatalf("a table's expression index: %v", err)
	}
}

// TestRawSQLPlacement: @rawSql lives on a table; on a queue's message or a
// base class it is refused (D83).
func TestRawSQLPlacement(t *testing.T) {
	piece := []ir.RawSQLDef{{ID: "v", Up: "CREATE OR REPLACE VIEW v AS SELECT 1"}}
	for _, tc := range []struct {
		name string
		edit func(td *ir.TypeDef)
		want string
	}{
		{"a table", func(*ir.TypeDef) {}, ""},
		{"a queue's message", func(td *ir.TypeDef) { td.Queue = &ir.QueueDef{} }, "Comment: @rawSql is on a @queue message, which gets no table"},
	} {
		schema := indexSchema()
		comment := schema.Types["Comment"]
		comment.RawSQL = piece
		tc.edit(comment)
		r := &Result{}
		checkRawSQL(schema, r)
		err := r.Err()
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestRelationSetDefaultVerification: a required relation with onDelete "SET
// DEFAULT" must produce a valid SQL DEFAULT for its FK column type, and
// fails when sql.column_defaults is off or the literal does not match.
func TestRelationSetDefaultVerification(t *testing.T) {
	str := func(s string) *string { return &s }
	makeSchema := func(keyType string, def *string, required bool) *ir.Schema {
		s := ir.NewSchema("rel-db", ir.SchemaKindDB)
		s.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
		s.Types["Category"] = &ir.TypeDef{
			Name: "Category", Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: keyType}, Required: true, Key: true}},
		}
		s.Types["Item"] = &ir.TypeDef{
			Name: "Item", Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "category", TypeRef: ir.TypeRef{Name: "Category"}, Required: required, Default: def, Relation: &ir.RelationDef{Type: "Category", OnDelete: "SET DEFAULT"}},
			},
		}
		return s
	}

	off := naming.Default()
	off.SQL.ColumnDefaults = naming.SQLOff

	for _, tc := range []struct {
		name   string
		schema *ir.Schema
		input  Input
		want   string
	}{
		{"valid uuid default", makeSchema("Identity.UUID", str("00000000-0000-4000-8000-000000000001"), true), Input{}, ""},
		{"valid text default", makeSchema("string", str("general"), true), Input{}, ""},
		{"nullable without default", makeSchema("Identity.UUID", nil, false), Input{}, ""},
		{"invalid uuid default", makeSchema("Identity.UUID", str("not-a-uuid"), true), Input{}, `Item.category relation onDelete "SET DEFAULT" default "not-a-uuid" cannot be written as a SQL DEFAULT for foreign key type UUID`},
		{"column defaults off", makeSchema("Identity.UUID", str("00000000-0000-4000-8000-000000000001"), true), Input{Naming: off}, `Item.category relation onDelete "SET DEFAULT" on a required relation needs a column DEFAULT, but sql.column_defaults is off`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Result{}
			checkRelationSetDefault(tc.schema, tc.input, r)
			err := r.Err()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}
