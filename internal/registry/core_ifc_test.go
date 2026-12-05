package registry

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestIFCDecoratorsApply(t *testing.T) {
	reg := New(naming.Naming{})
	schema := ir.NewSchema("hr-db", ir.SchemaKindDB)

	polSpec, ok := reg.Decorator("classificationPolicy", TargetType)
	if !ok {
		t.Fatal("classificationPolicy decorator not registered")
	}
	polTD := &ir.TypeDef{Name: "PersonnelPolicy", Role: ir.RoleDBTable}
	err := polSpec.Apply(Node{Schema: schema, Type: polTD}, []any{map[string]any{
		"name":   "personnel",
		"levels": []any{"none", "internal", "confidential"},
	}}, Site{})
	if err != nil {
		t.Fatalf("classificationPolicy Apply failed: %v", err)
	}
	if len(schema.ClassificationPolicies) != 1 || schema.ClassificationPolicies[0].Name != "personnel" {
		t.Fatalf("ClassificationPolicies = %+v", schema.ClassificationPolicies)
	}

	clsSpec, ok := reg.Decorator("classification", TargetType)
	if !ok {
		t.Fatal("classification decorator not registered")
	}
	noteTD := &ir.TypeDef{Name: "CandidateNote", Role: ir.RoleDBTable}
	err = clsSpec.Apply(Node{Schema: schema, Type: noteTD}, []any{map[string]any{
		"policy":             map[string]any{"class": "PersonnelPolicy"},
		"field":              "sensitivity",
		"monotonic":          true,
		"overridePermission": "personnel.declassify",
	}}, Site{})
	if err != nil {
		t.Fatalf("classification Apply failed: %v", err)
	}
	if noteTD.Classification == nil || noteTD.Classification.Policy != "PersonnelPolicy" || noteTD.Classification.Field != "sensitivity" || !noteTD.Classification.Monotonic {
		t.Fatalf("Classification = %+v", noteTD.Classification)
	}

	// Reject invalid combinations
	bad := &ir.TypeDef{Name: "Bad", Role: ir.RoleDBTable}
	if err := clsSpec.Apply(Node{Schema: schema, Type: bad}, []any{map[string]any{
		"policy": "personnel",
		"field":  "a",
		"level":  "internal",
	}}, Site{}); err == nil || !strings.Contains(err.Error(), "exactly one of field or level") {
		t.Fatalf("expected error for both field and level, got %v", err)
	}
}
