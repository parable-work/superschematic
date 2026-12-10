package generator

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTypeScriptRuntimeMCPEventTenant: on a database whose tenancy scopes
// the @mcpEvents log and subscriptions (#1166), the names the TypeScript
// event store reads name their tenant column, so it names the tenant in
// every statement; a @tenantGlobal table, and the task table, name none.
func TestTypeScriptRuntimeMCPEventTenant(t *testing.T) {
	part := func(name, p string, scoped, global bool) *ir.TypeDef {
		return &ir.TypeDef{Name: name, Role: ir.RoleDBTable, MCPEvents: &ir.MCPEventsDef{Part: p}, TenantScoped: scoped, TenantGlobal: global}
	}
	db := &ir.Schema{Name: "app-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{
		"EventLog":          part("EventLog", ir.MCPEventsPartLog, true, false),
		"EventSubscription": part("EventSubscription", ir.MCPEventsPartSubscriptions, true, true),
	}}
	deps := tsrestgen.DepsInfo{}
	typeScriptRuntime(&deps, db)
	if deps.MCPEvents == nil || deps.MCPEvents.Subscriptions == nil {
		t.Fatalf("typeScriptRuntime found no @mcpEvents tables: %+v", deps.MCPEvents)
	}
	if got := deps.MCPEvents.Log.Tenant; got != ir.TenantIDColumn {
		t.Errorf("the scoped log's tenant column = %q, want %q", got, ir.TenantIDColumn)
	}
	if got := deps.MCPEvents.Subscriptions.Tenant; got != "" {
		t.Errorf("the @tenantGlobal subscriptions name tenant column %q, want none", got)
	}
	out := &tsrestgen.APIOutput{Deps: deps}
	if lit := out.MCPEventLogLiteral(); !strings.Contains(lit, `table: 'event_log', tenant: 'tenant_id', columns: {`) {
		t.Errorf("MCPEventLogLiteral() = %s, want the tenant column", lit)
	}
	if lit := out.MCPEventSubscriptionsLiteral(); strings.Contains(lit, "tenant:") {
		t.Errorf("MCPEventSubscriptionsLiteral() = %s, want no tenant column", lit)
	}
}
