package verify

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestPartyTitleNamesNoSecret: a party is named by its title in triage and
// on its timeline, so @party names no Secret<T> or Encrypted<T> field. A
// party's table may hold a secret its title leaves out.
func TestPartyTitleNamesNoSecret(t *testing.T) {
	check := func(title string) []string {
		schema := &ir.Schema{Name: "jobs-db", Kind: ir.SchemaKindDB,
			Scalars: map[string]*ir.ScalarDef{"Identity.UUID": {Name: "Identity.UUID", TypeMappings: map[string]string{"sql": "UUID"}}},
			Types: map[string]*ir.TypeDef{
				"Contact": {Name: "Contact", Role: ir.RoleDBTable, Party: &ir.PartyDef{Title: title}, Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "pin", TypeRef: ir.TypeRef{Name: "string"}, Secret: true},
					{Name: "sealed", TypeRef: ir.TypeRef{Name: "string"}, Secret: true, EncryptedAtRest: true},
				}},
			}}
		r := &Result{}
		checkParty(schema, schema.Types["Contact"], r)
		return messages(r.Errors)
	}
	for title, want := range map[string]string{
		"pin":     "@party on Contact: title pin is Secret<T>",
		"sealed":  "@party on Contact: title sealed is Encrypted<T>",
		"heading": "@party on Contact: title heading is no field of Contact",
	} {
		if got := check(title); len(got) != 1 || !strings.Contains(got[0], want) {
			t.Errorf("%s: %q, want one problem holding %q", title, got, want)
		}
	}
	for _, title := range []string{"", "name"} {
		if got := check(title); len(got) != 0 {
			t.Errorf("a party titled by %q: %q", title, got)
		}
	}
}
