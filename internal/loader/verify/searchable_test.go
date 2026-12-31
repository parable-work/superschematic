package verify

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestSearchableNamesNoSecret: a hit shows the title and the text its words
// matched, and a scope narrows a search, so @searchable names no Secret<T>
// field in any of them, its reason that of an Encrypted<T> field for one. A
// table may hold a secret its search leaves out.
func TestSearchableNamesNoSecret(t *testing.T) {
	check := func(def ir.SearchableDef) []string {
		text := func(name string) *ir.FieldDef {
			return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "string"}}
		}
		secret, sealed := text("pin"), text("sealed")
		secret.Secret, sealed.Secret, sealed.EncryptedAtRest = true, true, true
		def.Queue = "Indexing"
		schema := &ir.Schema{Name: "doors-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{
			"Door": {Name: "Door", Role: ir.RoleDBTable, Searchable: &def, Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
				text("name"), text("note"), secret, sealed,
			}},
			"Indexing":             {Name: "Indexing", Queue: &ir.QueueDef{}, Fields: []*ir.FieldDef{{Name: "sourceTable", Origin: ir.OriginSearch}}},
			ir.SearchIndexTypeName: {Name: ir.SearchIndexTypeName, Role: ir.RoleDBTable, SearchIndex: true},
		}}
		r := &Result{}
		checkSearchables(schema, Input{}, r)
		var problems []string
		for _, err := range r.Errors {
			problems = append(problems, err.Error())
		}
		return problems
	}
	for name, c := range map[string]struct {
		def  ir.SearchableDef
		want string
	}{
		"a title":        {ir.SearchableDef{Title: "pin"}, "title names pin, which is Secret<T>"},
		"a body":         {ir.SearchableDef{Title: "name", Body: []string{"note", "pin"}}, "body names pin, which is Secret<T>"},
		"a scope":        {ir.SearchableDef{Title: "name", Scope: "pin"}, "scope names pin, which is Secret<T>"},
		"a sealed body":  {ir.SearchableDef{Title: "name", Body: []string{"sealed"}}, "body names sealed, which is Encrypted<T>"},
		"a sealed scope": {ir.SearchableDef{Title: "name", Scope: "sealed"}, "scope names sealed, which is Encrypted<T>"},
	} {
		if got := check(c.def); len(got) != 1 || !strings.Contains(got[0], "@searchable on Door: "+c.want) {
			t.Errorf("%s: %q, want one problem holding %q", name, got, c.want)
		}
	}
	if got := check(ir.SearchableDef{Title: "name", Body: []string{"note"}, Scope: "note"}); len(got) != 0 {
		t.Errorf("a table whose search leaves its secrets out: %q", got)
	}
}
