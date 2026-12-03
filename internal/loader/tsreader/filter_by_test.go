package tsreader

import (
	"strings"
	"testing"
)

// filterByService is an API whose Catalog lists Item with the filter
// argument given.
func filterByService(t *testing.T, filter string) string {
	t.Helper()
	return decoratorTestService(t, "API", map[string]string{"src/a.schema.ts": `import { Identity } from "superscalar";
import { FilterBy, HttpMethod, rest } from "@superschematic/api";
export abstract class Item {
  id: Identity.UUID;
  name: string;
}
export class Catalog {
  @rest(HttpMethod.GET, "items")
  listItems(filter: ` + filter + `): Item[] {
    throw new Error("schema declaration only");
  }
}
`})
}

// TestFilterByOptionsLoad: FilterBy's fourth argument (#816), { or: true },
// says the filter takes groups, with or without paths before it; false or
// no options leave it off.
func TestFilterByOptionsLoad(t *testing.T) {
	for _, tc := range []struct {
		filter string
		or     bool
	}{
		{`FilterBy<Item, ["id", "name"]>`, false},
		{`FilterBy<Item, ["id", "name"], {}, { or: true }>`, true},
		{`FilterBy<Item, ["id", "name"], {}, { or: false }>`, false},
		{`FilterBy<Item, ["id"], {}, {}>`, false},
		{`FilterBy<Item, ["id", "name"], {}, ({ or: true })>`, true},
	} {
		t.Run(tc.filter, func(t *testing.T) {
			schema, _, err := LoadService(filterByService(t, tc.filter))
			if err != nil {
				t.Fatalf("LoadService: %v", err)
			}
			filter := schema.OperationSets[0].Operations[0].Filter
			if filter == nil || filter.Or != tc.or || len(filter.Fields) == 0 {
				t.Fatalf("filter = %+v, want or %t", filter, tc.or)
			}
		})
	}
}

// TestFilterByOptionsRefusals: FilterBy's options (#816) that its type's
// constraint refuses, which the compiler reports, and the ones the reader
// refuses that the constraint lets by.
func TestFilterByOptionsRefusals(t *testing.T) {
	options := `FilterBy's fourth argument is an object type of its options: { or: true } lets a request send groups of filters of which one must hold`
	for _, tc := range []struct {
		name, filter, want string
	}{
		{"another option", `FilterBy<Item, ["id"], {}, { and: true }>`, `has no properties in common with type '{ readonly or?: boolean | undefined; }'`},
		{"or that is no boolean", `FilterBy<Item, ["id"], {}, { or: "yes" }>`, `does not satisfy the constraint '{ readonly or?: boolean | undefined; }'`},
		{"options that are no object type", `FilterBy<Item, ["id"], {}, true>`, `has no properties in common with type '{ readonly or?: boolean | undefined; }'`},
		{"a fifth argument", `FilterBy<Item, ["id"], {}, { or: true }, {}>`, `Generic type 'FilterBy' requires between 2 and 4 type arguments`},
		{"or optional", `FilterBy<Item, ["id"], {}, { or?: true }>`, options},
		{"or of either boolean", `FilterBy<Item, ["id"], {}, { or: boolean }>`, options},
		{"another option beside or", `FilterBy<Item, ["id"], {}, { or: true; and: true }>`, options},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := LoadService(filterByService(t, tc.filter))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadService = %v, want %q", err, tc.want)
			}
		})
	}
}
