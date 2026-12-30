package registry

import (
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestWebhookEndpointsPartOptions: @mcpEvents on the subscriptions takes
// { endpoints }, true or false, and no other part or option does (#821).
func TestWebhookEndpointsPartOptions(t *testing.T) {
	spec, ok := New(naming.Naming{}).Decorator("mcpEvents", TargetType)
	if !ok {
		t.Fatal("@mcpEvents is not registered")
	}
	for _, tc := range []struct {
		name string
		args []any
		want *ir.MCPEventsDef
		err  string
	}{
		{"none", []any{"subscriptions"}, &ir.MCPEventsDef{Part: "subscriptions"}, ""},
		{"true", []any{"subscriptions", map[string]any{"endpoints": true}}, &ir.MCPEventsDef{Part: "subscriptions", Endpoints: true}, ""},
		{"false", []any{"subscriptions", map[string]any{"endpoints": false}}, &ir.MCPEventsDef{Part: "subscriptions"}, ""},
		{"no boolean", []any{"subscriptions", map[string]any{"endpoints": "yes"}}, nil, "@mcpEvents on Table: endpoints is true or false"},
		{"another option", []any{"subscriptions", map[string]any{"rest": true}}, nil, "@mcpEvents on Table takes endpoints, not rest"},
		{"no object", []any{"subscriptions", true}, nil, "@mcpEvents on Table takes its options as an object, { endpoints? }"},
		{"the log", []any{"log", map[string]any{"endpoints": true}}, nil, `@mcpEvents on Table: endpoints is an option of the "subscriptions" part, whose table keeps the endpoints; move it from "log"`},
		{"the deliveries", []any{"deliveries", map[string]any{"endpoints": true}}, nil, `move it from "deliveries"`},
		{"too many", []any{"subscriptions", map[string]any{}, 1.0}, nil, "takes a part and"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			td := &ir.TypeDef{Name: "Table"}
			err := spec.Apply(Node{Type: td}, tc.args, Site{})
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(td.MCPEvents, tc.want) {
				t.Errorf("got %+v, %v; want %+v", td.MCPEvents, err, tc.want)
			}
		})
	}
}

// TestWebhookEndpointsDecorator: @webhookEndpointOperations takes the class
// that keeps the endpoints and the permission of who manages them, once, and
// beside no other set the loader fills, whichever is read first.
func TestWebhookEndpointsDecorator(t *testing.T) {
	reg := New(naming.Naming{})
	spec, ok := reg.Decorator("webhookEndpointOperations", TargetOperationSet)
	if !ok {
		t.Fatal("@webhookEndpointOperations is not registered")
	}
	table := map[string]any{"class": "McpEventSubscription"}
	for _, tc := range []struct {
		name string
		args []any
		want *ir.WebhookEndpointOperationsConfig
		err  string
	}{
		{"a table", []any{table}, &ir.WebhookEndpointOperationsConfig{Table: "McpEventSubscription"}, ""},
		{"a manager", []any{table, map[string]any{"managePermission": "webhooks.manage"}}, &ir.WebhookEndpointOperationsConfig{Table: "McpEventSubscription", ManagePermission: "webhooks.manage"}, ""},
		{"no table", nil, nil, "@webhookEndpointOperations takes the webhook subscriptions class"},
		{"no class", []any{"McpEventSubscription"}, nil, "@webhookEndpointOperations takes the webhook subscriptions as a class"},
		{"no object", []any{table, "webhooks.manage"}, nil, "takes its options as an object, { managePermission? }"},
		{"another option", []any{table, map[string]any{"permission": "x"}}, nil, "takes managePermission, not permission"},
		{"no string", []any{table, map[string]any{"managePermission": true}}, nil, "managePermission names the permission"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := &ir.OperationSet{Name: "Webhooks"}
			err := spec.Apply(Node{OperationSet: set}, tc.args, Site{})
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(set.WebhookEndpointOperations, tc.want) {
				t.Errorf("got %+v, %v; want %+v", set.WebhookEndpointOperations, err, tc.want)
			}
		})
	}

	other := map[string]any{"class": "Page"}
	for name, args := range map[string][]any{
		"behaviorOperations":     {other},
		"graphOperations":        {other},
		"rowFeatureOperations":   {other},
		"triageOperations":       {other},
		"accessGrantsOperations": {map[string]any{}},
		"shareLinkOperations":    {other},
		"invitationOperations":   {other},
		"erasureOperations":      {other},
		"moderationOperations":   {other},
		"importer":               {"Contact", map[string]any{"key": "handle", "fields": []any{"handle"}}},
		"userSessions":           nil,
		"userAdministration":     nil,
	} {
		t.Run("beside @"+name, func(t *testing.T) {
			second, ok := reg.Decorator(name, TargetOperationSet)
			if !ok {
				t.Fatalf("@%s is not registered", name)
			}
			set := &ir.OperationSet{Name: "Webhooks"}
			if err := second.Apply(Node{OperationSet: set}, args, Site{}); err != nil {
				t.Fatalf("@%s alone: %v", name, err)
			}
			want := "@webhookEndpointOperations contradicts @" + name + " on the same class"
			if err := spec.Apply(Node{OperationSet: set}, []any{table}, Site{}); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("after @%s: got %v, want %q", name, err, want)
			}
			set = &ir.OperationSet{Name: "Webhooks"}
			if err := spec.Apply(Node{OperationSet: set}, []any{table}, Site{}); err != nil {
				t.Fatal(err)
			}
			want = "contradicts @webhookEndpointOperations on the same class"
			if err := second.Apply(Node{OperationSet: set}, args, Site{}); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("before @%s: got %v, want %q", name, err, want)
			}
		})
	}
}
