package sqlmigrate

import (
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestVectorArrayConversionsAndPlan(t *testing.T) {
	if c := pgConvert("vector(3)[]", "vector(3)[]"); c.kind != convertSame {
		t.Errorf("pgConvert(vector(3)[], vector(3)[]) = %+v, want convertSame", c)
	}
	if c := pgConvert("vector(3)[]", "vector(3)"); c.kind != convertImpossible {
		t.Errorf("pgConvert(vector(3)[], vector(3)) = %+v, want convertImpossible", c)
	}
	if c := pgConvert("vector(3)", "vector(3)[]"); c.kind != convertImpossible {
		t.Errorf("pgConvert(vector(3), vector(3)[]) = %+v, want convertImpossible", c)
	}
	retype := pgConvert("vector(3)[]", "vector(4)[]")
	if retype.kind != convertMayFail || !retype.lossy || !strings.Contains(retype.loss, "vector(4)[]") {
		t.Errorf("pgConvert(vector(3)[], vector(4)[]) = %+v, want convertMayFail+lossy mentioning vector(4)[]", retype)
	}

	addEmbeddings := func(dims int) func(*ir.Schema) {
		return func(s *ir.Schema) {
			s.Scalars[ir.VectorScalarName] = &ir.ScalarDef{Name: ir.VectorScalarName, LanguagePrimitive: ir.LanguageString}
			d := dims
			addField(s, "Product", &ir.FieldDef{
				Name:       "embeddings",
				TypeRef:    ir.TypeRef{Name: ir.VectorScalarName, IsArray: true},
				ValueRules: ir.ValueRules{ValidateDimensions: &d},
			})
		}
	}

	addPlan := (planCase{after: addEmbeddings(3)}).plan(t)
	var addStmts []string
	for _, step := range addPlan.Steps {
		addStmts = append(addStmts, step.Statements...)
	}
	if !slices.Contains(addStmts, "CREATE EXTENSION IF NOT EXISTS vector") {
		t.Errorf("add vector(3)[] plan missing vector extension: %v", addStmts)
	}
	if !slices.Contains(addStmts, "ALTER TABLE product ADD COLUMN embeddings vector(3)[]") {
		t.Errorf("add vector(3)[] plan missing ADD COLUMN: %v", addStmts)
	}

	retypePlan := (planCase{before: addEmbeddings(3), after: addEmbeddings(4)}).plan(t)
	sawAlter, sawLoss := false, false
	for _, step := range retypePlan.Steps {
		for _, stmt := range step.Statements {
			if strings.Contains(stmt, "ALTER COLUMN embeddings TYPE vector(4)[] USING embeddings::vector(4)[]") {
				sawAlter = true
			}
		}
		for _, h := range step.Hazards {
			if h.Class == HazardDestructive && strings.Contains(h.Reason, "vector(4)[]") {
				sawLoss = true
			}
		}
	}
	if !sawAlter {
		t.Errorf("retype plan missing ALTER COLUMN vector(4)[]: %+v", retypePlan.Steps)
	}
	if !sawLoss {
		t.Errorf("retype plan missing destructive hazard naming vector(4)[]: %+v", retypePlan.Steps)
	}
}
