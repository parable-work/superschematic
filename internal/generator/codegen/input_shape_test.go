package codegen

import (
	"reflect"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestBuildInputShapeRecursiveAndCyclic(t *testing.T) {
	schema := ir.NewSchema("webhooks", ir.SchemaKindAPI)

	kindA, kindB := "a", "b"
	schema.Enums["StepKind"] = &ir.EnumDef{
		Name: "StepKind",
		Values: []ir.EnumValueDef{
			{Name: "Open", SerializedAs: "open"},
			{Name: "Strict", SerializedAs: "strict"},
		},
	}
	schema.Types["OpenDetail"] = &ir.TypeDef{
		Name: "OpenDetail",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["StrictDetail"] = &ir.TypeDef{
		Name:       "StrictDetail",
		Role:       ir.RoleEmbeddedStruct,
		StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["DenyDetail"] = &ir.TypeDef{
		Name:              "DenyDetail",
		Role:              ir.RoleEmbeddedStruct,
		DenyUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "token", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["UnionA"] = &ir.TypeDef{
		Name: "UnionA",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &kindA},
			{Name: "detail", TypeRef: ir.TypeRef{Name: "OpenDetail"}, Required: true},
		},
	}
	schema.Types["UnionB"] = &ir.TypeDef{
		Name:       "UnionB",
		Role:       ir.RoleEmbeddedStruct,
		StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &kindB},
			{Name: "count", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
		},
	}
	schema.Unions["EventUnion"] = &ir.UnionDef{
		Name:  "EventUnion",
		Types: []string{"UnionA", "UnionB"},
	}
	schema.Types["UntaggedLeft"] = &ir.TypeDef{
		Name: "UntaggedLeft",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "email", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["UntaggedRight"] = &ir.TypeDef{
		Name: "UntaggedRight",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "score", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
		},
	}
	schema.Unions["UntaggedUnion"] = &ir.UnionDef{
		Name:  "UntaggedUnion",
		Types: []string{"UntaggedLeft", "UntaggedRight"},
	}
	schema.Unions["StepPayload"] = &ir.UnionDef{
		Name:  "StepPayload",
		Types: []string{"OpenDetail", "StrictDetail"},
		By:    "step_kind",
		Arms: map[string]string{
			"open":   "OpenDetail",
			"strict": "StrictDetail",
		},
	}
	schema.Types["CycleA"] = &ir.TypeDef{
		Name: "CycleA",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "b", TypeRef: ir.TypeRef{Name: "CycleB"}},
		},
	}
	schema.Types["CycleB"] = &ir.TypeDef{
		Name: "CycleB",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "a", TypeRef: ir.TypeRef{Name: "CycleA"}},
		},
	}
	schema.Types["TreeNode"] = &ir.TypeDef{
		Name: "TreeNode",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "next", TypeRef: ir.TypeRef{Name: "TreeNode"}},
			{Name: "children", TypeRef: ir.TypeRef{Name: "TreeNode", IsArray: true}},
		},
	}
	schema.Types["WebhookRoot"] = &ir.TypeDef{
		Name: "WebhookRoot",
		Role: ir.RoleAPIInput,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "open", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
			{Name: "strict", TypeRef: ir.TypeRef{Name: "StrictDetail"}},
			{Name: "deny", TypeRef: ir.TypeRef{Name: "DenyDetail"}},
			{Name: "grid", TypeRef: ir.TypeRef{Name: "OpenDetail", IsArray: true, IsArrayOfArrays: true}},
			{Name: "mapped", TypeRef: ir.TypeRef{Name: "OpenDetail", IsMap: true, IsArray: true}},
			{Name: "disc", TypeRef: ir.TypeRef{Name: "EventUnion"}},
			{Name: "untagged", TypeRef: ir.TypeRef{Name: "UntaggedUnion"}},
			{Name: "step_kind", TypeRef: ir.TypeRef{Name: "StepKind"}},
			{Name: "step_payload", TypeRef: ir.TypeRef{Name: "StepPayload"}},
			{Name: "tree", TypeRef: ir.TypeRef{Name: "TreeNode"}},
			{Name: "cycle", TypeRef: ir.TypeRef{Name: "CycleA"}},
		},
	}

	shape := BuildInputShape("WebhookRoot", schema, nil)
	if shape == nil {
		t.Fatal("BuildInputShape returned nil")
	}
	if shape.Root != "WebhookRoot" {
		t.Fatalf("Root = %q, want WebhookRoot", shape.Root)
	}

	byName := map[string]InputObjectShape{}
	for _, obj := range shape.Types {
		byName[obj.Name] = obj
	}
	for _, want := range []string{"CycleA", "CycleB", "DenyDetail", "OpenDetail", "StrictDetail", "TreeNode", "UnionA", "UnionB", "UntaggedLeft", "UntaggedRight", "WebhookRoot"} {
		if _, ok := byName[want]; !ok {
			t.Errorf("missing reachable type %s", want)
		}
	}
	if !byName["StrictDetail"].Closed || !byName["StrictDetail"].StrictJSON {
		t.Errorf("StrictDetail closed flags = %+v", byName["StrictDetail"])
	}
	if !byName["DenyDetail"].Closed || byName["DenyDetail"].StrictJSON {
		t.Errorf("DenyDetail closed flags = %+v", byName["DenyDetail"])
	}
	if byName["OpenDetail"].Closed {
		t.Errorf("OpenDetail unexpectedly marked Closed")
	}
	if !byName["UntaggedLeft"].UnionMember || !reflect.DeepEqual(byName["UntaggedLeft"].Required, []string{"email"}) {
		t.Errorf("UntaggedLeft union meta = %+v", byName["UntaggedLeft"])
	}

	unions := map[string]InputUnionShape{}
	for _, u := range shape.Unions {
		unions[u.Name] = u
	}
	if unions["EventUnion"].Discriminator != "kind" {
		t.Errorf("EventUnion discriminator = %q, want kind", unions["EventUnion"].Discriminator)
	}
	if unions["UntaggedUnion"].Discriminator != "" {
		t.Errorf("UntaggedUnion discriminator = %q, want empty", unions["UntaggedUnion"].Discriminator)
	}
}
