package imports

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestExpandExternalQualifiedRuns(t *testing.T) {
	runs := func(name string) *ir.TypeDef {
		return &ir.TypeDef{Name: name, Imports: &ir.ImportsDef{Part: ir.ImportsPartRuns}}
	}
	lines := &ir.TypeDef{Imports: &ir.ImportsDef{Part: ir.ImportsPartLines}}
	ExpandExternal(map[string]*ir.TypeDef{
		"a.Runs":   runs("Other"),
		"b.Lines":  lines,
		"b.First":  runs("Chosen"),
		"b.Second": runs("Duplicate"),
	})
	if !slices.ContainsFunc(lines.Fields, func(fd *ir.FieldDef) bool {
		return fd.Name == "run" && fd.Relation != nil && fd.Relation.Type == "Chosen" && fd.Origin == ir.OriginImports
	}) {
		t.Fatal("line should use the first runs table within its own service")
	}
}
