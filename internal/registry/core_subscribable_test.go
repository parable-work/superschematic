package registry

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestSubscribableAndNotifyChangesDecorators(t *testing.T) {
	reg := New(naming.Naming{})

	nc, ok := reg.Decorator("notifyChanges", TargetType)
	if !ok {
		t.Fatal("notifyChanges decorator not registered")
	}
	if !nc.AllowsKind(string(ir.SchemaKindDB)) || nc.AllowsKind(string(ir.SchemaKindAPI)) {
		t.Fatalf("notifyChanges kinds = %v", nc.Kinds)
	}
	td := &ir.TypeDef{Name: "Order", Role: ir.RoleDBTable}
	if err := nc.Apply(Node{Type: td}, []any{map[string]any{"by": []any{"userId", "teamId"}}}, Site{}); err != nil {
		t.Fatalf("notifyChanges apply: %v", err)
	}
	if td.NotifyChanges == nil || len(td.NotifyChanges.By) != 2 || td.NotifyChanges.By[0] != "userId" {
		t.Fatalf("NotifyChanges = %+v", td.NotifyChanges)
	}

	sub, ok := reg.Decorator("subscribable", TargetOperation)
	if !ok {
		t.Fatal("subscribable decorator not registered")
	}
	if !sub.AllowsKind(string(ir.SchemaKindAPI)) || sub.AllowsKind(string(ir.SchemaKindDB)) {
		t.Fatalf("subscribable kinds = %v", sub.Kinds)
	}
	op := &ir.FieldDef{Name: "listOrders"}
	err := sub.Apply(Node{Field: op}, []any{map[string]any{
		"watches":             []any{map[string]any{"class": "Order"}},
		"maxStreamsPerCaller": float64(4),
		"minIntervalMs":       float64(0),
		"maxLifetimeSeconds":  float64(600),
	}}, Site{})
	if err != nil {
		t.Fatalf("subscribable apply: %v", err)
	}
	if op.Subscribable == nil ||
		len(op.Subscribable.Watches) != 1 || op.Subscribable.Watches[0] != "Order" ||
		op.Subscribable.EffectiveMaxStreamsPerCaller() != 4 ||
		op.Subscribable.EffectiveMinIntervalMs() != 0 ||
		op.Subscribable.EffectiveMaxLifetimeSeconds() != 600 {
		t.Fatalf("Subscribable = %+v", op.Subscribable)
	}
}
