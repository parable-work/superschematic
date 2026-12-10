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

	// Delta mode options (#927)
	deltaOp := &ir.FieldDef{Name: "listIssues"}
	err = sub.Apply(Node{Field: deltaOp}, []any{map[string]any{
		"mode":            "delta",
		"cursorField":     "updatedAt",
		"maxBackfillRows": float64(250),
		"retentionWindow": "1h",
	}}, Site{})
	if err != nil {
		t.Fatalf("delta subscribable apply: %v", err)
	}
	if deltaOp.Subscribable == nil ||
		!deltaOp.Subscribable.IsDelta() ||
		deltaOp.Subscribable.CursorField != "updatedAt" ||
		deltaOp.Subscribable.EffectiveMaxBackfillRows() != 250 ||
		deltaOp.Subscribable.EffectiveRetentionWindowSeconds() != 3600 {
		t.Fatalf("delta Subscribable = %+v", deltaOp.Subscribable)
	}

	// Delta mode without cursorField is refused.
	badDelta := &ir.FieldDef{Name: "badDelta"}
	if err := sub.Apply(Node{Field: badDelta}, []any{map[string]any{"mode": "delta"}}, Site{}); err == nil {
		t.Fatal("expected error when mode: delta omits cursorField")
	}

	// outputs.api.subscriptions parsing (#927)
	outReg := coreOutputRegistry(t)
	outputs, err := ParseOutputs(map[string]any{
		"types": map[string]any{"typescript": map[string]any{"enabled": true}},
		"api": map[string]any{
			"enabled":  true,
			"language": "TYPESCRIPT",
			"subscriptions": map[string]any{
				"sse":                     true,
				"multiplexWebSocket":      "/api/subscriptions",
				"maxSubsPerConnection":    32,
				"drainJitterMs":           5000,
				"singleflightAuthCacheMs": 200,
			},
		},
	}, outReg)
	if err != nil {
		t.Fatalf("ParseOutputs subscriptions: %v", err)
	}
	if !outputs.SubscriptionsSSEEnabled() ||
		outputs.SubscriptionsMultiplexWebSocket() != "/api/subscriptions" ||
		outputs.SubscriptionsMaxSubsPerConnection() != 32 ||
		outputs.SubscriptionsDrainJitterMs() != 5000 ||
		outputs.SubscriptionsSingleflightAuthCacheMs() != 200 {
		t.Fatalf("unexpected parsed subscriptions config: %+v", outputs.APISubscriptions())
	}

	// Invalid multiplexWebSocket path is refused.
	if _, err := ParseOutputs(map[string]any{
		"types": map[string]any{"typescript": map[string]any{"enabled": true}},
		"api": map[string]any{
			"enabled":  true,
			"language": "TYPESCRIPT",
			"subscriptions": map[string]any{
				"multiplexWebSocket": "no-leading-slash",
			},
		},
	}, outReg); err == nil {
		t.Fatal("expected error for invalid multiplexWebSocket path")
	}
}

// TestSubscriptionQueueLimits: outputs.api.subscriptions sets the
// slow-consumer bounds, maxQueueFrames and maxQueueBytes (#696, #927),
// which default to 0, the runtime's own default, and refuses a bound the
// runtimes would not keep: fewer than one frame or 256 bytes.
func TestSubscriptionQueueLimits(t *testing.T) {
	outReg := coreOutputRegistry(t)
	parse := func(subs map[string]any) (*Outputs, error) {
		return ParseOutputs(map[string]any{
			"types": map[string]any{"typescript": map[string]any{"enabled": true}},
			"api":   map[string]any{"enabled": true, "language": "TYPESCRIPT", "subscriptions": subs},
		}, outReg)
	}
	outputs, err := parse(map[string]any{"maxQueueFrames": 16, "maxQueueBytes": 65536})
	if err != nil {
		t.Fatalf("ParseOutputs: %v", err)
	}
	if got := outputs.SubscriptionsMaxQueueFrames(); got != 16 {
		t.Errorf("SubscriptionsMaxQueueFrames() = %d, want 16", got)
	}
	if got := outputs.SubscriptionsMaxQueueBytes(); got != 65536 {
		t.Errorf("SubscriptionsMaxQueueBytes() = %d, want 65536", got)
	}
	unset, err := parse(map[string]any{"sse": true})
	if err != nil {
		t.Fatalf("ParseOutputs: %v", err)
	}
	if unset.SubscriptionsMaxQueueFrames() != 0 || unset.SubscriptionsMaxQueueBytes() != 0 {
		t.Errorf("unset bounds = %d, %d, want 0, 0", unset.SubscriptionsMaxQueueFrames(), unset.SubscriptionsMaxQueueBytes())
	}
	for _, bad := range []map[string]any{
		{"maxQueueFrames": 0},
		{"maxQueueBytes": 255},
	} {
		if _, err := parse(bad); err == nil {
			t.Errorf("ParseOutputs(%v) = nil error, want a refusal", bad)
		}
	}
}
