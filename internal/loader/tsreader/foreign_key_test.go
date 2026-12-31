package tsreader

import (
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// linkedNote is a table with one field, and the table it links to.
func linkedNote(field string) map[string]string {
	return map[string]string{"src/note.schema.ts": `import { Contact, Identity } from "superscalar";
import { Default, Nullable } from "@superschematic/schema";
import { AutoGenerate, ForeignKey, HasMany, JsonField, Relation, key, unique } from "@superschematic/db";

export abstract class Team {
  @key
  id: AutoGenerate<Identity.UUID>;
  region: string;
  @unique
  address: Contact.Email;
}

export abstract class Note {
  @key
  id: AutoGenerate<Identity.UUID>;
  area: string;
  field: ` + field + `;
}
`}
}

// TestForeignKeyForms: ForeignKey leaves the field the ID that it is and says
// what holds it, and within reads the same on a Relation.
func TestForeignKeyForms(t *testing.T) {
	const home = "00000000-0000-4000-8000-000000000001"
	for field, want := range map[string]ir.FieldDef{
		`ForeignKey<Identity.UserID, Team, { onDelete: "NO ACTION" }>`: {
			TypeRef: ir.TypeRef{Name: "Identity.UserID"}, Required: true, Relation: &ir.RelationDef{Type: "Team", OnDelete: "NO ACTION"}},
		`Nullable<ForeignKey<Identity.UUID, Team, { onDelete: "SET NULL"; within: { area: "region" } }>>`: {
			TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Relation: &ir.RelationDef{Type: "Team", OnDelete: "SET NULL", Within: map[string]string{"area": "region"}}},
		`ForeignKey<Contact.Email, Team, { onDelete: "RESTRICT"; value: "address" }>`: {
			TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Relation: &ir.RelationDef{Type: "Team", OnDelete: "RESTRICT", Value: "address"}},
		`Default<ForeignKey<Identity.UUID, Team, { onDelete: "SET DEFAULT" }>, "` + home + `">`: {
			TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Relation: &ir.RelationDef{Type: "Team", OnDelete: "SET DEFAULT"}},
		`Relation<Team, { within: { area: "region" } }>`: {
			TypeRef: ir.TypeRef{Name: "Team"}, Required: true, Relation: &ir.RelationDef{Type: "Team", Within: map[string]string{"area": "region"}}},
		`Nullable<Relation<Team, { onDelete: "SET NULL"; within: { area: "region" } }>>`: {
			TypeRef: ir.TypeRef{Name: "Team"}, Relation: &ir.RelationDef{Type: "Team", OnDelete: "SET NULL", Within: map[string]string{"area": "region"}}},
	} {
		t.Run(field, func(t *testing.T) {
			schema, _, err := LoadService(decoratorTestService(t, "DB", linkedNote(field)))
			if err != nil {
				t.Fatalf("LoadService: %v", err)
			}
			got := schema.Types["Note"].Fields[2]
			if got.TypeRef != want.TypeRef || got.Required != want.Required || !reflect.DeepEqual(got.Relation, want.Relation) {
				t.Errorf("%s of %+v, required %v, want %s of %+v, required %v", got.TypeRef.Name, got.Relation, got.Required, want.TypeRef.Name, want.Relation, want.Required)
			}
			if got.IsForeignKey() != strings.Contains(field, "ForeignKey") || got.IsRelation() == got.IsForeignKey() {
				t.Errorf("%s is a foreign key %v and a relation %v", field, got.IsForeignKey(), got.IsRelation())
			}
			if (got.Default != nil) != strings.HasPrefix(field, "Default") {
				t.Errorf("%s has the default %v", field, got.Default)
			}
		})
	}
}

// TestForeignKeyFormsRefused: TypeScript refuses a target's field that does
// not exist and a link without onDelete, and the reader what no type can say.
func TestForeignKeyFormsRefused(t *testing.T) {
	const usage = `ForeignKey<T, Target, { onDelete }> needs the ID's type, the table it names a row of, and what a delete of that row does`
	for name, tc := range map[string]struct{ field, want string }{
		"nothing about a delete":       {`ForeignKey<Identity.UUID, Team>`, "requires 3 type argument(s)"},
		"no word about a delete":       {`ForeignKey<Identity.UUID, Team, { within: { area: "region" } }>`, "Property 'onDelete' is missing"},
		"another word about a delete":  {`ForeignKey<Identity.UUID, Team, { onDelete: "KEEP" }>`, `Type '{ onDelete: "KEEP"; }' does not satisfy the constraint 'ForeignKeyOptions<Team>'`},
		"a value of no field":          {`ForeignKey<Contact.Email, Team, { onDelete: "CASCADE"; value: "email" }>`, `Type '{ onDelete: "CASCADE"; value: "email"; }' does not satisfy the constraint 'ForeignKeyOptions<Team>'`},
		"a pair with no field":         {`ForeignKey<Identity.UUID, Team, { onDelete: "CASCADE"; within: { area: "area" } }>`, `within: { area: "area"; }; }' does not satisfy the constraint 'ForeignKeyOptions<Team>'`},
		"a relation's pair with none":  {`Relation<Team, { within: { area: "area" } }>`, `within: { area: "area"; }; }' does not satisfy the constraint 'RelationOptions<Team>'`},
		"a field of the target's type": {`ForeignKey<Identity.UUID, Team, { onDelete: "CASCADE"; within: { area: string } }>`, `within: { area: string; }; }' does not satisfy the constraint 'ForeignKeyOptions<Team>'`},
		"another word":                 {`ForeignKey<Identity.UUID, Team, { onDelete: "CASCADE"; onUpdate: "CASCADE" }>`, `unsupported ForeignKey config key "onUpdate"`},
		"a pair that is no name":       {`ForeignKey<Identity.UUID, Team, { onDelete: "CASCADE"; within: { area: any } }>`, "ForeignKey within pairs a field of this class with a field of the target, by its name: { area: \"area\" }"},
		"a relation's other word":      {`Relation<Team, { onDelete: "CASCADE"; value: "address" }>`, `unsupported Relation config key "value"`},
		"a value on a relation":        {`Relation<Team, { value: "address" }>`, "has no properties in common with type 'RelationOptions<Team>'"},
		"the row itself":               {`ForeignKey<Team, Team, { onDelete: "CASCADE" }>`, "ForeignKey holds a plain ID, and Team is none; a field that is the related row itself is a Relation<T>"},
		"a map of IDs":                 {`ForeignKey<Record<string, Identity.UUID>, Team, { onDelete: "CASCADE" }>`, "ForeignKey holds a plain ID"},
		"no table":                     {`ForeignKey<Identity.UUID, Identity.UUID, { onDelete: "CASCADE" }>`, usage},
		"a list of a table":            {`ForeignKey<Identity.UUID, Team[], { onDelete: "CASCADE" }>`, usage},
		"twice a key":                  {`ForeignKey<ForeignKey<Identity.UUID, Team, { onDelete: "CASCADE" }>, Team, { onDelete: "CASCADE" }>`, "a field is a Relation or a ForeignKey once"},
		"the key of a relation":        {`ForeignKey<Relation<Team>, Team, { onDelete: "CASCADE" }>`, "a field is a Relation or a ForeignKey once"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := LoadService(decoratorTestService(t, "DB", linkedNote(tc.field))); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want it to say %q", err, tc.want)
			}
		})
	}
}

// TestForeignKeyOfAnArgument: an operation's argument is no column.
func TestForeignKeyOfAnArgument(t *testing.T) {
	dir := decoratorTestService(t, "API", map[string]string{"src/notes.schema.ts": `import { Identity } from "superscalar";
import { ForeignKey } from "@superschematic/db";
import { Authenticated, HttpMethod, rest } from "@superschematic/api";

export abstract class TeamView {
  id: Identity.UUID;
}

export class Teams extends Authenticated {
  @rest(HttpMethod.GET, "teams/{id}")
  getTeam(id: ForeignKey<Identity.UUID, TeamView, { onDelete: "CASCADE" }>): TeamView {
    throw new Error("schema declaration only");
  }
}
`})
	const want = "ForeignKey marks a column of a DB table; an argument that names a row is a RefersTo<T, Target>"
	if _, _, err := LoadService(dir); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want it to say %q", err, want)
	}
}
