package uimodel

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestFieldNamedPrefersExactName(t *testing.T) {
	alias := &ir.FieldDef{Name: "title", JSONTag: "name"}
	td := &ir.TypeDef{Fields: []*ir.FieldDef{nil, alias}}
	if FieldNamed(td, "name") != alias {
		t.Fatal("expected JSON key fallback")
	}
	exact := &ir.FieldDef{Name: "name"}
	td.Fields = append(td.Fields, exact)
	if FieldNamed(td, "name") != exact {
		t.Fatal("a later exact name must take precedence over the JSON key")
	}
}
