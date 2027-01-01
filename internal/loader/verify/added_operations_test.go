package verify

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/erasureops"
	"github.com/parable-work/superschematic/internal/loader/moderationops"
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
