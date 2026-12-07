package verify

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/mcptasks"
	ir "github.com/parable-work/superschematic/ir"
)

func TestCheckMCPTasksDBAndAPI(t *testing.T) {
	db := &ir.Schema{
		Name: "app-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"McpTask":     {Name: "McpTask", Role: ir.RoleDBTable, MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartTasks}},
			"McpTaskWork": {Name: "McpTaskWork", Role: ir.RoleDBTable, Queue: &ir.QueueDef{}, MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartWork}},
		},
		Scalars: map[string]*ir.ScalarDef{},
	}
	mcptasks.Expand(db)
	r := &Result{}
	checkMCPTasks(db, Input{}, r)
	if len(r.Errors) != 0 {
		t.Fatalf("expected valid @mcpTasks DB schema, got errors: %v", r.Errors)
	}

	badDB := &ir.Schema{
		Name: "bad-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"McpTask": {Name: "McpTask", Role: ir.RoleDBTable, MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartTasks}},
		},
		Scalars: map[string]*ir.ScalarDef{},
	}
	mcptasks.Expand(badDB)
	rBad := &Result{}
	checkMCPTasks(badDB, Input{}, rBad)
	if len(rBad.Errors) == 0 || !strings.Contains(rBad.Errors[0].Msg, `@mcpTasks("work")`) {
		t.Fatalf("expected missing work part error, got: %v", rBad.Errors)
	}

	api := &ir.Schema{
		Name:         "app-api",
		Kind:         ir.SchemaKindAPI,
		Dependencies: []ir.ServiceRef{{Name: "app-db", Kind: ir.SchemaKindDB}},
		OperationSets: []*ir.OperationSet{
			{
				Name: "Reports",
				Operations: []*ir.FieldDef{
					{
						Name: "generateReport",
						MCP: &ir.OperationMCP{
							Handle: "generate_report",
							Task:   &ir.MCPTaskConfig{Mode: ir.MCPTaskModeRequired},
						},
					},
				},
			},
		},
	}
	rOK := &Result{}
	checkMCPTasks(api, Input{Database: db}, rOK)
	if len(rOK.Errors) != 0 {
		t.Fatalf("expected backed API to pass, got: %v", rOK.Errors)
	}

	rMissing := &Result{}
	checkMCPTasks(api, Input{Database: &ir.Schema{Name: "app-db", Kind: ir.SchemaKindDB}}, rMissing)
	if len(rMissing.Errors) == 0 || !strings.Contains(rMissing.Errors[0].Msg, "@mcpTasks") {
		t.Fatalf("expected unbacked API error, got: %v", rMissing.Errors)
	}
}

func TestCheckMCPEventsDBAndAPI(t *testing.T) {
	db := &ir.Schema{
		Name: "tickets-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Ticket": {
				Name:   "Ticket",
				Role:   ir.RoleDBTable,
				Events: []*ir.EventDef{{Kind: "ticket.assigned"}},
			},
			"McpEventLog":          {Name: "McpEventLog", Role: ir.RoleDBTable, MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartLog}},
			"McpEventSubscription": {Name: "McpEventSubscription", Role: ir.RoleDBTable, MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartSubscriptions}},
			"McpEventDelivery":     {Name: "McpEventDelivery", Role: ir.RoleDBTable, Queue: &ir.QueueDef{}, MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartDeliveries}},
		},
		Scalars: map[string]*ir.ScalarDef{},
	}
	mcpevents.Expand(db)

	rNoEnc := &Result{}
	checkMCPEvents(db, Input{SQLEncryption: false}, rNoEnc)
	if len(rNoEnc.Errors) == 0 || !strings.Contains(rNoEnc.Errors[0].Msg, "outputs.sql.encryption") {
		t.Fatalf("expected encryption required error, got: %v", rNoEnc.Errors)
	}

	rEnc := &Result{}
	checkMCPEvents(db, Input{SQLEncryption: true}, rEnc)
	if len(rEnc.Errors) != 0 {
		t.Fatalf("expected valid webhook DB, got: %v", rEnc.Errors)
	}

	api := &ir.Schema{
		Name:         "tickets-api",
		Kind:         ir.SchemaKindAPI,
		Dependencies: []ir.ServiceRef{{Name: "tickets-db", Kind: ir.SchemaKindDB}},
		Types: map[string]*ir.TypeDef{
			"TicketView": {Name: "TicketView", Role: ir.RoleAPIView, Source: &ir.SourceRef{Target: "tickets-db.Ticket"}},
		},
		OperationSets: []*ir.OperationSet{
			{
				Name:      "TicketEvents",
				MCPEvents: &ir.MCPEventsSetConfig{Table: "Ticket"},
				Operations: []*ir.FieldDef{
					{
						Name:    "ticketAssigned",
						TypeRef: ir.TypeRef{Name: "TicketView"},
						MCPEvent: &ir.MCPEventConfig{
							Name:  "ticket.assigned",
							Event: "ticket.assigned",
							Modes: []string{ir.MCPEventModePoll, ir.MCPEventModePush, ir.MCPEventModeWebhook},
						},
					},
				},
			},
		},
	}
	rAPI := &Result{}
	checkMCPEvents(api, Input{Database: db}, rAPI)
	if len(rAPI.Errors) != 0 {
		t.Fatalf("expected valid MCP events API, got: %v", rAPI.Errors)
	}

	// Default modes without webhooks only need @mcpEvents("log").
	dbLogOnly := &ir.Schema{
		Name: "tickets-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Ticket":      {Name: "Ticket", Role: ir.RoleDBTable, Events: []*ir.EventDef{{Kind: "ticket.assigned"}}},
			"McpEventLog": {Name: "McpEventLog", Role: ir.RoleDBTable, MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartLog}},
		},
		Scalars: map[string]*ir.ScalarDef{},
	}
	mcpevents.Expand(dbLogOnly)
	rWebhookUnbacked := &Result{}
	checkMCPEvents(api, Input{Database: dbLogOnly}, rWebhookUnbacked)
	if len(rWebhookUnbacked.Errors) == 0 || !strings.Contains(rWebhookUnbacked.Errors[0].Msg, "opt-in webhook") {
		t.Fatalf("expected unbacked webhook error, got: %v", rWebhookUnbacked.Errors)
	}
}
