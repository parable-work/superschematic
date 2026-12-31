package tsreader

import (
	"slices"
	"strings"
	"testing"
)

// kinds is an enum whose members serialize to other words than their names.
const kinds = `export enum Kind {
  Album = "album",
  Photo = "photo",
  Print = "print"
}
`

// TestValidateInNamesMembers: Validate's in is a tuple of an enum's members,
// which reads as their serialized values in the order written, on a field, a
// nullable one, one with a default and beside a rule of the type inside.
func TestValidateInNamesMembers(t *testing.T) {
	dir := decoratorTestService(t, "General", map[string]string{"src/note.schema.ts": `import { Default, Nullable, Validate } from "@superschematic/schema";

` + kinds + `
export abstract class Note {
  owner: Validate<Kind, { in: [Kind.Photo, Kind.Album] }>;
  other: Nullable<Validate<Kind, { in: [Kind.Print] }>>;
  first: Default<Validate<Kind, { in: [Kind.Album, Kind.Photo] }>, Kind.Album>;
  any: Kind;
}
`})
	schema, _, err := LoadService(dir)
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	fields := schema.Types["Note"].Fields
	for i, want := range [][]string{{"photo", "album"}, {"print"}, {"album", "photo"}, nil} {
		if got := fields[i]; got.TypeRef.Name != "Kind" || !slices.Equal(got.ValidateIn, want) || got.HasIn() != (want != nil) {
			t.Errorf("%s = %+v of %s, want in %q of Kind", got.Name, got.ValueRules, got.TypeRef.Name, want)
		}
	}
	if fields[1].Required || fields[2].Default == nil || *fields[2].Default != "album" {
		t.Errorf("a part changes what stands around it: %+v, %+v", fields[1], fields[2])
	}
}

// TestValidateInTakesMembersAlone: anything but a tuple of members, written in
// place, fails the load. TypeScript itself refuses what is no list of an
// enum's members, before the schema is read.
func TestValidateInTakesMembersAlone(t *testing.T) {
	for name, tc := range map[string]struct{ field, want string }{
		"a list of any length": {"Validate<Kind, { in: Kind[] }>", "is a list of the enum's members, written in place"},
		"one member":           {"Validate<Kind, { in: Kind.Photo }>", "does not satisfy the constraint 'ValidateConfig<Kind>'"},
		"the whole enum":       {"Validate<Kind, { in: [Kind] }>", "is a list of the enum's members, written in place"},
		"numbers":              {"Validate<number, { in: [1, 24] }>", "does not satisfy the constraint 'ValidateConfig<number>'"},
		"no member":            {"Validate<Kind, { in: [] }>", "Validate's in is empty"},
		"a member twice":       {"Validate<Kind, { in: [Kind.Photo, Kind.Photo] }>", `names "photo" twice`},
		"a list's elements":    {"Validate<Kind[], { in: [Kind.Photo] }>", "does not satisfy the constraint 'ValidateConfig<Kind[]>'"},
		"an element of a list": {"Validate<Kind, { in: [Kind.Photo] }>[]", "not the elements of a list or a map"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := decoratorTestService(t, "General", map[string]string{"src/note.schema.ts": `import { Validate } from "@superschematic/schema";

` + kinds + `
export abstract class Note {
  owner: ` + tc.field + `;
}
`})
			if _, _, err := LoadService(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want it to say %q", err, tc.want)
			}
		})
	}
}
