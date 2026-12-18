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
// every statement; a @tenantGlobal table names none.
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

// TestTypeScriptRuntimeMCPTaskTenant: the @mcpTasks tasks table names its
// tenant column when tenancy scopes it (#1269), so the TypeScript task
// store names the tenant in every statement on it, and none when it is
// @tenantGlobal or the database has no tenancy. The work queue's scoping
// is its queue definition's, which the store reads from the queue.
func TestTypeScriptRuntimeMCPTaskTenant(t *testing.T) {
	for _, c := range []struct {
		name           string
		scoped, global bool
		want           string
	}{
		{"scoped by tenancy", true, false, ir.TenantIDColumn},
		{"@tenantGlobal", true, true, ""},
		{"no tenancy", false, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := &ir.Schema{Name: "app-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{
				"AgentTask":     {Name: "AgentTask", Role: ir.RoleDBTable, MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartTasks}, TenantScoped: c.scoped, TenantGlobal: c.global},
				"AgentTaskWork": {Name: "AgentTaskWork", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartWork}, TenantScoped: c.scoped},
			}}
			deps := tsrestgen.DepsInfo{}
			typeScriptRuntime(&deps, db)
			if deps.MCPTasks == nil {
				t.Fatal("typeScriptRuntime found no @mcpTasks tables")
			}
			if got := deps.MCPTasks.Tasks.Tenant; got != c.want {
				t.Errorf("the tasks table's tenant column = %q, want %q", got, c.want)
			}
			lit := (&tsrestgen.APIOutput{Deps: deps}).MCPTaskTableLiteral()
			if has := strings.Contains(lit, `table: 'agent_task', tenant: 'tenant_id', columns: {`); has != (c.want != "") {
				t.Errorf("MCPTaskTableLiteral() = %s, tenant column named: %v, want %v", lit, has, c.want != "")
			}
		})
	}
}
