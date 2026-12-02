package tsreader

import (
	"strings"
	"testing"
)

// TestListElementRulesReachTheField: a list whose element declares its own
// Validate<> rules inside the list's Validate<> keeps both sets. The
// generators check a value rule on each element of a list field and a list
// rule on the list, so the nested form reads as the flat one does. A
// Nullable<> around it, and rules nested on a value that is no list, read
// the same way.
func TestListElementRulesReachTheField(t *testing.T) {
	dir := decoratorTestService(t, "General", map[string]string{"src/record.schema.ts": `import { Nullable, Validate } from "@superschematic/schema";

export abstract class Entry {
  parts: Validate<Validate<string, { minLength: 1; maxLength: 256; pattern: "^[a-z]+$" }>[], { listMin: 1; listMax: 6 }>;
  codes: Nullable<Validate<Validate<number, { min: 401; max: 403 }>[], { listMax: 2 }>>;
  flat: Validate<string[], { minLength: 1; maxLength: 256; listMin: 1; listMax: 6 }>;
  name: Validate<Validate<string, { minLength: 2 }>, { maxLength: 40 }>;
  plain: Validate<string, { maxLength: 8 }>[];
}
`})
	schema, _, err := LoadService(dir)
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	entry := schema.Types["Entry"]
	if entry == nil || len(entry.Fields) != 5 {
		t.Fatalf("Entry = %+v, want five fields", entry)
	}
	parts, codes, flat, name, plain := entry.Fields[0], entry.Fields[1], entry.Fields[2], entry.Fields[3], entry.Fields[4]
	if !parts.TypeRef.IsArray || parts.ValidateMinLength == nil || *parts.ValidateMinLength != 1 ||
		parts.ValidateMaxLength == nil || *parts.ValidateMaxLength != 256 || parts.ValidatePattern != "^[a-z]+$" ||
		parts.ValidateListMin == nil || *parts.ValidateListMin != 1 || parts.ValidateListMax == nil || *parts.ValidateListMax != 6 {
		t.Errorf("parts = %+v, want the element's minLength 1, maxLength 256 and pattern, and the list's listMin 1 and listMax 6", parts.ValueRules)
	}
	if !parts.Required {
		t.Error("parts is not required")
	}
	if !codes.TypeRef.IsArray || codes.Required || codes.ValidateMin == nil || *codes.ValidateMin != 401 ||
		codes.ValidateMax == nil || *codes.ValidateMax != 403 || codes.ValidateListMax == nil || *codes.ValidateListMax != 2 {
		t.Errorf("codes = %+v, want an optional list with the element's min 401 and max 403 and the list's listMax 2", codes.ValueRules)
	}
	// The nested form carries the rules the flat form does.
	if *flat.ValidateMinLength != *parts.ValidateMinLength || *flat.ValidateMaxLength != *parts.ValidateMaxLength ||
		*flat.ValidateListMin != *parts.ValidateListMin || *flat.ValidateListMax != *parts.ValidateListMax {
		t.Errorf("flat = %+v and parts = %+v differ in a rule both declare", flat.ValueRules, parts.ValueRules)
	}
	if name.TypeRef.IsArray || name.ValidateMinLength == nil || *name.ValidateMinLength != 2 || name.ValidateMaxLength == nil || *name.ValidateMaxLength != 40 {
		t.Errorf("name = %+v, want minLength 2 and maxLength 40", name.ValueRules)
	}
	if !plain.TypeRef.IsArray || plain.ValidateMaxLength == nil || *plain.ValidateMaxLength != 8 || plain.ValidateListMax != nil {
		t.Errorf("plain = %+v, want the element's maxLength 8 and no list rule", plain.ValueRules)
	}
}

// TestValidateKeySetTwiceIsRefused: a rule that a Validate<> wrapper and
// the type inside it both set fails the load, naming the key: one of the
// two bounds would not hold.
func TestValidateKeySetTwiceIsRefused(t *testing.T) {
	for name, field := range map[string]string{
		"a list and its element": `Validate<Validate<string, { maxLength: 256 }>[], { maxLength: 10 }>`,
		"a value":                `Validate<Validate<string, { maxLength: 256 }>, { maxLength: 10 }>`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := decoratorTestService(t, "General", map[string]string{"src/record.schema.ts": `import { Validate } from "@superschematic/schema";

export abstract class Entry {
  parts: ` + field + `;
}
`})
			if _, _, err := LoadService(dir); err == nil || !strings.Contains(err.Error(), `Validate config key "maxLength" is set twice`) {
				t.Fatalf("LoadService accepted maxLength set twice: %v", err)
			}
		})
	}
}

// TestNestedListBoundsOfAnArrayOfArraysStayRefused: list bounds written on
// the inner lists of an array of arrays are refused when a Validate<>
// around the outer list adds rules of its own, as they are without one.
func TestNestedListBoundsOfAnArrayOfArraysStayRefused(t *testing.T) {
	dir := decoratorTestService(t, "General", map[string]string{"src/record.schema.ts": `import { Validate } from "@superschematic/schema";

export abstract class Entry {
  grid: Validate<Validate<string[], { listMax: 3 }>[], { maxLength: 10 }>;
}
`})
	if _, _, err := LoadService(dir); err == nil || !strings.Contains(err.Error(), "list bounds of an array of arrays apply to the outer list") {
		t.Fatalf("LoadService accepted list bounds on the inner lists: %v", err)
	}
}
