package verify

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/erasureops"
	"github.com/parable-work/superschematic/internal/loader/moderationops"
	"github.com/parable-work/superschematic/internal/loader/opsexpand"
	"github.com/parable-work/superschematic/internal/loader/rowfeatureops"
	ir "github.com/parable-work/superschematic/ir"
)

func moderationAndErasureAPI(names ...string) (*ir.Schema, Input) {
	api, db := ir.NewSchema("api", ir.SchemaKindAPI), ir.NewSchema("db", ir.SchemaKindDB)
	api.AuthDB = db.Name
	api.Imports = []ir.Import{{Package: db.Name, Types: names}}
	for _, part := range ir.ModerationParts {
		db.Types[part] = &ir.TypeDef{Name: part, Moderation: &ir.ModerationDef{Part: part}}
	}
	for _, part := range ir.ErasureParts {
		db.Types[part] = &ir.TypeDef{Name: part, Erasure: &ir.ErasureDef{Part: part}}
	}
	for _, name := range names {
		db.Types[name] = &ir.TypeDef{
			Name: name, ErasureRoot: &ir.ErasureRootDef{},
			Fields:    []*ir.FieldDef{{Name: "id", Key: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
			Behaviors: []ir.BehaviorRef{{Name: ir.ModerationBehaviorName, Implements: true, Config: []byte(`{"reasons":["spam"]}`)}},
		}
		api.OperationSets = append(api.OperationSets,
			&ir.OperationSet{Name: name + "Reports", ModerationOperations: &ir.ModerationOperationsConfig{Table: name}},
			&ir.OperationSet{Name: name + "Erasure", ErasureOperations: &ir.ErasureOperationsConfig{Root: name}},
		)
	}
	return api, Input{Database: db}
}

func TestModerationAndErasureNames(t *testing.T) {
	api, in := moderationAndErasureAPI("Post")
	api.Types["PostModerationReportInput"] = &ir.TypeDef{}
	api.Enums[ir.ErasureStatusType] = &ir.EnumDef{}
	api.Inputs["PostModerationReason"] = &ir.TypeDef{}
	api.Unions[ir.ErasureInventoryType] = &ir.UnionDef{}
	api.Scalars["ModerationReportStatus"] = &ir.ScalarDef{}
	api.Imports = append(api.Imports, ir.Import{Package: "other", Types: []string{"ModerationAction", ir.ErasureSubmitInputType}})
	api.OperationSets = append(api.OperationSets,
		&ir.OperationSet{Name: "PostReportsMutations", Operations: []*ir.FieldDef{
			{Name: "reportPost", MCP: &ir.OperationMCP{Handle: "post_submit_erasure"}},
		}},
		&ir.OperationSet{Name: "PostErasureQueries", Operations: []*ir.FieldDef{
			{Name: "submitErasure", MCP: &ir.OperationMCP{Handle: "moderation_report_post"}},
		}},
	)
	for _, tc := range []struct {
		result *Result
		want   []string
	}{
		{CheckModerationOperations(api, in), []string{
			"adds the type PostModerationReportInput,", "adds the enum PostModerationReason,",
			"adds the enum ModerationReportStatus,", "adds the enum ModerationAction,",
			"adds the operation reportPost to the namespace post-reports", `adds the MCP tool "moderation_report_post"`,
		}},
		{CheckErasureOperations(api, in), []string{
			"adds the type ErasureStatus,", "adds the type ErasureInventory,", "adds the type ErasureSubmitInput,",
			"adds the operation submitErasure to the namespace post-erasure", `adds the MCP tool "post_submit_erasure"`,
		}},
	} {
		for _, want := range tc.want {
			if !hasError(tc.result, want) {
				t.Errorf("missing %q in %v", want, tc.result.Err())
			}
		}
	}
}

func TestAddedRoutesOverlap(t *testing.T) {
	api, in := moderationAndErasureAPI("Post")
	in.Database.Types["Post"].Audience = &ir.AudienceDef{Levels: []string{"read"}, Links: "Links"}
	in.Database.Types["Links"] = &ir.TypeDef{Name: "Links", ShareLinks: &ir.ShareLinksDef{}}
	in.Database.Types["Subscriptions"] = &ir.TypeDef{Name: "Subscriptions", MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartSubscriptions, Endpoints: true}}
	api.Imports[0].Types = append(api.Imports[0].Types, "Subscriptions")
	api.OperationSets = append(api.OperationSets,
		&ir.OperationSet{Name: "Links", Auth: true, ShareLinkOperations: &ir.ShareLinkOperationsConfig{Type: "Post"}},
		&ir.OperationSet{Name: "Webhooks", WebhookEndpointOperations: &ir.WebhookEndpointOperationsConfig{Table: "Subscriptions"}},
		&ir.OperationSet{Name: "Events", MCPEvents: &ir.MCPEventsSetConfig{}, Operations: []*ir.FieldDef{
			{Name: "opened", MCPEvent: &ir.MCPEventConfig{Name: "post.opened", Modes: []string{ir.MCPEventModeWebhook}}},
		}},
	)
	for _, tc := range []struct {
		check  func(*ir.Schema, Input) *Result
		path   string
		method string
	}{
		{CheckModerationOperations, "post/latest/report", "POST"},
		{CheckErasureOperations, "erasure/post/latest", ""},
		{CheckShareOperations, "post/latest/links", ""},
		{CheckWebhookEndpointOperations, "webhook-endpoints/latest", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			other := routed("latest", tc.method, tc.path)
			api.OperationSets = append(api.OperationSets, &ir.OperationSet{Name: "OtherQueries", Operations: []*ir.FieldDef{other}})
			defer func() { api.OperationSets = api.OperationSets[:len(api.OperationSets)-1] }()
			if r := tc.check(api, in); !hasError(r, "which OtherQueries.latest's") {
				t.Errorf("overlap missed: %v", r.Err())
			}
			other.HTTPMethod = "PUT"
			if err := tc.check(api, in).Err(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestModerationAndErasureAcceptSharedTypes(t *testing.T) {
	api, in := moderationAndErasureAPI("Post", "Comment")
	if _, err := moderationops.Expand(api, in.Database, in.registry()); err != nil {
		t.Fatal(err)
	}
	if _, err := erasureops.Expand(api, in.Database, in.registry()); err != nil {
		t.Fatal(err)
	}
	if err := CheckModerationOperations(api, in).Err(); err != nil {
		t.Fatal(err)
	}
	if err := CheckErasureOperations(api, in).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestModerationAndErasureHandleLength(t *testing.T) {
	api, in := moderationAndErasureAPI(strings.Repeat("X", ir.MCPHandleMaxLength))
	for _, check := range []func(*ir.Schema, Input) *Result{CheckModerationOperations, CheckErasureOperations} {
		if r := check(api, in); !hasError(r, "is longer than") {
			t.Errorf("long handle accepted: %v", r.Err())
		}
	}
	for _, set := range api.OperationSets {
		set.ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersRequire}
	}
	if err := CheckModerationOperations(api, in).Err(); err != nil {
		t.Fatal(err)
	}
	if err := CheckErasureOperations(api, in).Err(); err != nil {
		t.Fatal(err)
	}
}

// A behavior table route must see later row operations in the plan. An
// input of the same name and a route with no explicit method are outside
// this check. Run the same checks after the plan has filled the set.
func TestBehaviorAddedOperations(t *testing.T) {
	api := ir.NewSchema("api", ir.SchemaKindAPI)
	set := &ir.OperationSet{Name: "OrdersOperations", BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Order"}}
	other := &ir.OperationSet{Name: "OrdersMutations", Operations: []*ir.FieldDef{
		{Name: "expire", MCP: &ir.OperationMCP{Handle: "orders_expire"}, RestPath: "order/lease/expire"},
	}}
	api.OperationSets = []*ir.OperationSet{set, other}
	api.Inputs["Params"] = &ir.TypeDef{}
	api.Imports = []ir.Import{{Types: []string{"Outcome"}}}
	plan := operationPlan{set: set, decorator: "@behaviorOperations(Order)", Plan: &opsexpand.Plan{
		Added: []opsexpand.Added{
			{Kind: "type", Name: "Params", Use: "lease", Operation: "expire"},
			{Kind: "enum", Name: "Outcome", Use: "lease", Operation: "expire"},
		},
		Operations: []*ir.FieldDef{
			{Name: "expire", HTTPMethod: "POST", RestPath: "order/lease/expire", MCP: &ir.OperationMCP{Handle: "orders_expire"}, BehaviorOperation: &ir.BehaviorOperation{Use: "lease", Operation: "expire", Table: true}},
			{Name: "expireRow", HTTPMethod: "POST", RestPath: "order/{id}/expire", BehaviorOperation: &ir.BehaviorOperation{Use: "lease", Operation: "expireRow"}},
		},
	}}
	want := []string{
		"OrdersOperations: @behaviorOperations(Order) adds the enum Outcome, for Order's lease expire, and api already declares or imports one of that name; rename it",
		"OrdersOperations: @behaviorOperations(Order) adds the operation expire, for Order's lease expire, to the namespace orders, where OrdersMutations.expire takes that name; rename that operation, or name the set for another namespace",
		"OrdersOperations: @behaviorOperations(Order) adds the MCP tool \"orders_expire\", for Order's lease expire, and OrdersMutations.expire's @mcp takes that handle; rename that handle (D11)",
		"OrdersOperations: the operation expire it adds is routed at POST /api/order/lease/expire, which OrdersOperations.expireRow's POST /api/order/{id}/expire also matches: rename one, or serve the table's operations from code of the project's own (D104)",
	}
	for _, expanded := range []bool{false, true} {
		if expanded {
			set.Operations = plan.Operations
		}
		r := &Result{}
		checkOrderedOperations(api, []operationPlan{plan}, ir.OriginBehavior, (*ir.OperationSet).IsBehaviorOperations, r)
		if len(r.Errors) != len(want) {
			t.Fatalf("expanded=%t: %v", expanded, r.Err())
		}
		for i, diagnostic := range r.Errors {
			if diagnostic.Msg != want[i] {
				t.Errorf("expanded=%t: got %q, want %q", expanded, diagnostic.Msg, want[i])
			}
		}
	}
}

func TestAddedNamesAcrossSets(t *testing.T) {
	api := ir.NewSchema("api", ir.SchemaKindAPI)
	api.Enums[rowfeatureops.ShareLevelEnum] = &ir.EnumDef{Name: rowfeatureops.ShareLevelEnum, Origin: ir.OriginShareLinkOperations}
	api.Inputs["Attachment"] = &ir.TypeDef{}
	var plans []operationPlan
	for _, table := range []string{"Task", "Note"} {
		set := &ir.OperationSet{Name: table + "Operations", RowFeatureOperations: &ir.RowFeatureOperationsConfig{Type: table}}
		plans = append(plans, operationPlan{set: set, decorator: "@rowFeatureOperations(" + table + ")", Plan: &opsexpand.Plan{
			Added: []opsexpand.Added{{Kind: "enum", Name: rowfeatureops.ShareLevelEnum}, {Kind: "type", Name: "Attachment"}},
		}})
	}
	r := &Result{}
	checkOrderedOperations(api, plans, ir.OriginRowFeatures, (*ir.OperationSet).IsRowFeatureOperations, r)
	if len(r.Errors) != 1 || !hasError(r, "TaskOperations: @rowFeatureOperations(Task) adds the type Attachment,") {
		t.Fatalf("shared definitions: %v", r.Err())
	}

	plans = nil
	for _, root := range []string{"Recipe", "Page"} {
		set := &ir.OperationSet{Name: root + "Operations", GraphOperations: &ir.GraphOperationsConfig{Type: root}}
		plans = append(plans, operationPlan{set: set, decorator: "@graphOperations(" + root + ")", Plan: &opsexpand.Plan{
			Added: []opsexpand.Added{{Kind: "type", Name: "Change", For: "commit result"}},
		}})
	}
	r = &Result{}
	checkOrderedOperations(api, plans, ir.OriginGraphOperations, (*ir.OperationSet).IsGraphOperations, r)
	if len(r.Errors) != 1 || !hasError(r, "PageOperations: @graphOperations(Page) adds the type Change (commit result),") {
		t.Fatalf("exclusive definitions: %v", r.Err())
	}
}
