package ir

import (
	"strings"
	"testing"
)

// TestValidateEnumPart checks what a part of an enum refuses by its own
// declaration, on a field and on an argument.
func TestValidateEnumPart(t *testing.T) {
	kind := TypeRef{Name: "Kind"}
	for _, tc := range []struct {
		name string
		ref  TypeRef
		in   []string
		want string
	}{
		{"a part", kind, []string{"album", "photo"}, ""},
		{"no part", kind, nil, ""},
		{"empty", kind, []string{}, "is empty"},
		{"twice", kind, []string{"photo", "photo"}, `names "photo" twice`},
		{"a list", TypeRef{Name: "Kind", IsArray: true}, []string{"photo"}, "not the elements of a list or a map"},
		{"a map", TypeRef{Name: "Kind", IsMap: true}, []string{"photo"}, "not the elements of a list or a map"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := &Schema{
				Name: "parts", Kind: SchemaKindAPI,
				Enums: map[string]*EnumDef{"Kind": {Name: "Kind", Values: []EnumValueDef{{Name: "Album", SerializedAs: "album"}, {Name: "Photo", SerializedAs: "photo"}}}},
				Types: map[string]*TypeDef{"Note": {Name: "Note", Fields: []*FieldDef{{Name: "owner", TypeRef: tc.ref, ValueRules: ValueRules{ValidateIn: tc.in}}}}},
				OperationSets: []*OperationSet{{Name: "Notes", Operations: []*FieldDef{{
					Name: "list", TypeRef: TypeRef{Name: "Note"},
					Arguments: []*ArgumentDef{{Name: "owner", TypeRef: tc.ref, ValueRules: ValueRules{ValidateIn: tc.in}}},
				}}}},
			}
			var got []string
			for _, err := range schema.Validate() {
				if strings.Contains(err.Error(), "Validate's in") {
					got = append(got, err.Error())
				}
			}
			want := 0
			if tc.want != "" {
				want = 2
			}
			if len(got) != want {
				t.Fatalf("got %d refusals, want %d: %q", len(got), want, got)
			}
			for _, message := range got {
				if !strings.Contains(message, tc.want) {
					t.Errorf("got %q, want it to say %q", message, tc.want)
				}
			}
		})
	}
}

// TestInRule checks what the rules of a part say of themselves.
func TestInRule(t *testing.T) {
	rules := ValueRules{ValidateIn: []string{"album", "photo"}}
	if !rules.Any() || !rules.HasValue() || rules.HasText() || strings.Join(rules.Names(), " ") != "in" {
		t.Errorf("a part is one value's rule, named in: %+v, %v", rules, rules.Names())
	}
	if got := rules.InMessage(); got != "must be one of: album, photo" {
		t.Errorf("InMessage() = %q", got)
	}
}
