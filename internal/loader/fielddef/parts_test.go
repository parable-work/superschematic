package fielddef

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestFillMergeDeclared(t *testing.T) {
	const origin = ir.OriginAgents
	declared := &ir.FieldDef{Name: "status"}
	td := &ir.TypeDef{
		Fields:  []*ir.FieldDef{nil, declared},
		Indexes: []ir.IndexDef{{Name: "existing", Unique: true}},
	}
	key, other := Key(), Required("other", "string", "")
	fields := []*ir.FieldDef{key, Required("status", "string", ""), other}
	indexes := []ir.IndexDef{{Name: "existing"}, {Name: "new"}}
	for range 2 {
		if !Fill(td, origin, fields, indexes, MergeDeclared) {
			t.Fatal("a recognized part should request scalars even if already filled")
		}
		if !slices.Equal(td.Fields, []*ir.FieldDef{key, nil, declared, other}) ||
			key.Origin != origin || other.Origin != origin || declared.Origin != "" {
			t.Fatal("merge lost the declared field, generated key order or field origins")
		}
		if len(td.Indexes) != 2 || !td.Indexes[0].Unique || td.Indexes[0].Origin != "" ||
			td.Indexes[1].Name != "new" || td.Indexes[1].Origin != origin {
			t.Fatalf("unexpected merged indexes: %+v", td.Indexes)
		}
	}
	custom := &ir.FieldDef{Name: "code", Key: true}
	td = &ir.TypeDef{Fields: []*ir.FieldDef{custom}}
	Fill(td, origin, []*ir.FieldDef{Key()}, nil, MergeDeclared)
	if !slices.Equal(td.Fields, []*ir.FieldDef{custom}) {
		t.Fatal("part replaced a declared key")
	}
}

func TestFillOnlyIfEmpty(t *testing.T) {
	const origin = ir.OriginModeration
	td := &ir.TypeDef{Indexes: []ir.IndexDef{{Name: "declared"}}}
	key := Key()
	if !Fill(td, origin, []*ir.FieldDef{key}, []ir.IndexDef{{Name: "declared"}}, OnlyIfEmpty) ||
		len(td.Fields) != 1 || td.Fields[0] != key || key.Origin != origin {
		t.Fatal("part did not populate an empty class")
	}
	// Duplicate names remain visible to verification in this mode.
	if len(td.Indexes) != 2 || td.Indexes[0].Origin != "" || td.Indexes[1].Origin != origin {
		t.Fatalf("unexpected appended indexes: %+v", td.Indexes)
	}
	if Fill(td, origin, []*ir.FieldDef{Required("other", "string", "")}, nil, OnlyIfEmpty) ||
		len(td.Fields) != 1 || td.Fields[0] != key {
		t.Fatal("part modified a populated class")
	}
}

func TestEnsureScalars(t *testing.T) {
	schema := new(ir.Schema)
	if EnsureScalars(schema, nil) != nil || schema.Scalars != nil {
		t.Fatal("no requested scalars should leave the map nil")
	}
	EnsureScalars(schema, []string{"A"})
	hydrated := schema.Scalars["A"]
	schema.Scalars["B"] = nil
	names := []string{"B", "A", "B"}
	if got := EnsureScalars(schema, names); !slices.Equal(got, []string{"B", "A", "B"}) ||
		hydrated == nil || schema.Scalars["A"] != hydrated || schema.Scalars["B"] == nil || schema.Scalars["B"].Name != "B" {
		t.Fatalf("scalar registration replaced a definition or changed hydration order: %v, %+v", got, schema.Scalars)
	}
}
