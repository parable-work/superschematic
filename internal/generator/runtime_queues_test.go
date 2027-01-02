package generator

import (
	"maps"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/mcptasks"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
)

func TestRuntimePartsLanguageMasks(t *testing.T) {
	db := &ir.Schema{Types: map[string]*ir.TypeDef{
		"Dispatch":      {Name: "Dispatch", Notifier: &ir.NotifierDef{Part: ir.NotifierDispatch}},
		"Requests":      {Name: "Requests", Agents: &ir.AgentsDef{Part: ir.AgentRequests}},
		"Conversations": {Conversations: &ir.ConversationsDef{Part: ir.ConversationsPart}},
		"Runs":          {Name: "Runs", RunRequests: &ir.RunRequestsDef{}},
		"Grants":        {AccessGrants: &ir.AccessGrantsDef{}},
	}}
	var ts tsrestgen.DepsInfo
	typeScriptRuntime(&ts, db)
	goWiring := apigen.WiringOf(db, false)
	if ts.Inbound == nil || ts.Inbound.Runs != "Runs" || goWiring.Inbound || rustrestgen.RuntimeQueues(db)["Runs"] {
		t.Fatal("only TypeScript can wire inbound without messages or channel identities")
	}
	if !ts.Routes.Grants || !goWiring.Grants {
		t.Fatal("Go and TypeScript grants should not require a user role table")
	}
	db.Types["Messages"] = &ir.TypeDef{Conversations: &ir.ConversationsDef{Part: ir.MessagesPart}}
	db.Types["Channels"] = &ir.TypeDef{ChannelIdentities: &ir.ChannelIdentitiesDef{}}
	if apigen.WiringOf(db, false).RuntimeOf("Runs") != apigen.RuntimeRunRequests || !rustrestgen.RuntimeQueues(db)["Runs"] {
		t.Fatal("full inbound declarations should wire the runs queue")
	}
	delete(db.Types, "Runs")
	ts = tsrestgen.DepsInfo{}
	typeScriptRuntime(&ts, db)
	if !apigen.WiringOf(db, false).Inbound || ts.Inbound != nil {
		t.Fatal("only Go keeps inbound without the runs queue")
	}
}

func TestRuntimeQueuesPreflight(t *testing.T) {
	primary := &ir.Schema{Types: map[string]*ir.TypeDef{
		"Agents":   {Name: "Agents", Agents: &ir.AgentsDef{Part: ir.AgentRequests}},
		"Runs":     {Name: "Runs", RunRequests: &ir.RunRequestsDef{}},
		"Import":   {Name: "Import", Imports: &ir.ImportsDef{Part: ir.ImportsPartWork}},
		"Document": {Mentions: &ir.MentionsDef{Queue: "Mention"}, Searchable: &ir.SearchableDef{Queue: "Index"}},
	}}
	secondary := &ir.Schema{Types: map[string]*ir.TypeDef{
		"Policy": {Audience: &ir.AudienceDef{Queue: "Audience"}},
	}}
	var r run
	r.Options.LoadDependency = func(name string) (*ir.Schema, error) {
		switch name {
		case "primary":
			return primary, nil
		case "secondary":
			return secondary, nil
		}
		return nil, nil
	}
	services := []stack.Service{{
		Name: "api", AuthDB: &ir.ServiceRef{Name: "primary"},
		Dependencies: []ir.ServiceRef{{Kind: ir.SchemaKindDB, Name: "secondary"}},
		Workers:      []ir.Worker{{Queue: "Dispatch"}, {Queue: "Agents"}, {Queue: "Runs"}, {Queue: "Import"}, {Queue: "Mention"}, {Queue: "Audience"}, {Queue: "Index"}},
	}}
	check := func(language string, want ...string) {
		t.Helper()
		got := slices.Sorted(maps.Keys(r.runtimeQueues(services, "api", language)))
		if !slices.Equal(got, want) {
			t.Fatalf("%s preflight: got %v, want %v", language, got, want)
		}
	}
	// Without a notifier, Go leaves agents to the app. Only TypeScript
	// collects mentions in preflight. Its import handler is installed later.
	check(APILanguageGo, "Import", "Index")
	check(APILanguageRust, "Agents", "Audience", "Import", "Index")
	check(APILanguageTypeScript, "Agents", "Audience", "Index", "Mention", "Runs")
	primary.Types["Dispatch"] = &ir.TypeDef{Name: "Dispatch", Notifier: &ir.NotifierDef{Part: ir.NotifierDispatch}}
	check(APILanguageGo, "Agents", "Dispatch", "Import", "Index", "Mention")
	check(APILanguageRust, "Agents", "Audience", "Dispatch", "Import", "Index", "Mention")
	check(APILanguageTypeScript, "Agents", "Audience", "Dispatch", "Index", "Mention", "Runs")
}

func TestRuntimeMCPMembers(t *testing.T) {
	db := &ir.Schema{Types: map[string]*ir.TypeDef{
		"Task": {Name: "Task", MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartTasks}, TenantScoped: true,
			Fields: []*ir.FieldDef{{Name: "custom"}, {Name: "callerSubject", SQLName: "creator"}}},
		"Work":       {Name: "Work", MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartWork}},
		"Log":        {Name: "Log", MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartLog}},
		"Deliveries": {Name: "Deliveries", MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartDeliveries}, Queue: &ir.QueueDef{}},
	}}
	var ts tsrestgen.DepsInfo
	typeScriptRuntime(&ts, db)
	rust := rustrestgen.RuntimeQueues(db)
	if ts.MCPTasks != nil || ts.MCPEvents.Deliveries != "Deliveries" || !rust["Work"] || rust["Deliveries"] {
		t.Fatal("TypeScript requires a task queue, Rust requires subscriptions for deliveries")
	}
	db.Types["Work"].Queue = &ir.QueueDef{}
	subs := &ir.TypeDef{Name: "Subs", MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartSubscriptions}, TenantScoped: true, TenantGlobal: true}
	db.Types[subs.Name] = subs
	check := func(table tsrestgen.MCPTable, fields []*ir.FieldDef) {
		t.Helper()
		if len(table.Columns) != len(fields) {
			t.Fatalf("%s column count %d, want %d", table.Type, len(table.Columns), len(fields))
		}
		for i, field := range fields {
			want := sqlutil.ColumnNameOf(field.Name)
			if table.Type == "Task" && field.Name == "callerSubject" {
				want = "creator"
			}
			if got := table.Columns[i]; got.Member != field.Name || got.Column != want {
				t.Fatalf("%s column %d: got %+v, want %s/%s", table.Type, i, got, field.Name, want)
			}
		}
	}
	for _, endpoints := range []bool{false, true} {
		subs.MCPEvents.Endpoints = endpoints
		typeScriptRuntime(&ts, db)
		taskFields, _ := mcptasks.PartFields(ir.MCPTasksPartTasks)
		logFields, _ := mcpevents.PartFields(db.Types["Log"].MCPEvents)
		subFields, _ := mcpevents.PartFields(subs.MCPEvents)
		check(ts.MCPTasks.Tasks, taskFields)
		check(ts.MCPEvents.Log, logFields)
		check(*ts.MCPEvents.Subscriptions, subFields)
		if ts.MCPTasks.Tasks.Tenant != ir.TenantIDColumn || ts.MCPEvents.Subscriptions.Tenant != "" {
			t.Fatal("MCP stores lost task or global subscription scoping")
		}
	}
}

func TestWorkerDatabaseResolutionOrder(t *testing.T) {
	services := []stack.Service{{Name: "elsewhere", AuthDB: &ir.ServiceRef{Name: "other"}}, {
		Name: "api", AuthDB: &ir.ServiceRef{Name: "primary"},
		Dependencies: []ir.ServiceRef{
			{Kind: ir.SchemaKindAPI, Name: "peer"},
			{Kind: ir.SchemaKindDB},
			{Kind: ir.SchemaKindDB, Name: "first"},
			{Kind: ir.SchemaKindDB, Name: "second"},
		},
	}}
	worker := &ir.ResolvedDeployable{Worker: &ir.ResolvedWorker{API: "api", Database: "explicit"}}
	check := func(want string) {
		t.Helper()
		if got := workerDatabase(worker, services); got != want {
			t.Fatalf("workerDatabase = %q, want %q", got, want)
		}
	}
	check("explicit")
	worker.Worker.Database = ""
	check("primary")
	services[1].AuthDB.Name = ""
	check("first")
	services[1].Dependencies = nil
	check("")
}
