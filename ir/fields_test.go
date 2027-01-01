package ir

import "testing"

func TestTypeDefField(t *testing.T) {
	alias := &FieldDef{Name: "title", JSONTag: "name"}
	first := &FieldDef{Name: "name"}
	td := &TypeDef{Fields: []*FieldDef{nil, alias, first, {Name: "name"}}}
	if td.Field("name") != first || td.Field("Name") != nil || td.Field("missing") != nil {
		t.Fatal("Field must return the first exact name match")
	}
	if td.Field("") != nil || (*TypeDef)(nil).Field("name") != nil {
		t.Fatal("unavailable names must not resolve")
	}
	if typeField(td, "name") != alias {
		t.Fatal("references must still accept the earlier JSON key")
	}
}

func TestTypeDefKeys(t *testing.T) {
	id := &FieldDef{Name: "id"}
	first := &FieldDef{Name: "code", Key: true}
	second := &FieldDef{Name: "region", Key: true}
	for _, tt := range []struct {
		name                         string
		td                           *TypeDef
		one, first, keyOrID, related *FieldDef
	}{
		{"nil", nil, nil, nil, nil, nil},
		{"empty", &TypeDef{}, nil, nil, nil, nil},
		{"alias only", &TypeDef{Fields: []*FieldDef{nil, {Name: "ID", JSONTag: "id"}}}, nil, nil, nil, nil},
		{"conventional id", &TypeDef{Fields: []*FieldDef{nil, id, {Name: "id"}}}, nil, nil, id, id},
		{"explicit key", &TypeDef{Fields: []*FieldDef{nil, first}}, first, first, first, first},
		{"earlier id", &TypeDef{Fields: []*FieldDef{id, first}}, first, first, first, id},
		{"multiple keys", &TypeDef{Fields: []*FieldDef{first, nil, second, id}}, nil, first, first, id},
		{"reverse order", &TypeDef{Fields: []*FieldDef{second, first}}, nil, second, second, second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.td.OneKey() != tt.one {
				t.Error("OneKey must require exactly one explicit key")
			}
			if tt.td.FirstKey() != tt.first {
				t.Error("FirstKey must follow declaration order without an id fallback")
			}
			if tt.td.KeyOrID() != tt.keyOrID {
				t.Error("KeyOrID must prefer an explicit key over id")
			}
			if RelatedKeyField(tt.td) != tt.related {
				t.Error("RelatedKeyField must still prefer id")
			}
		})
	}
}
