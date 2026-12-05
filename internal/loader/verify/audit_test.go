package verify

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/access"
	"github.com/parable-work/superschematic/internal/loader/audit"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	ir "github.com/parable-work/superschematic/ir"
)

func TestAuditChainExpansionAndVerification(t *testing.T) {
	schema := &ir.Schema{
		Name: "gov-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Workspace": {
				Name:   "Workspace",
				Role:   ir.RoleDBTable,
				Tenant: &ir.TenantDef{},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
				},
			},
			"GovernanceAudit": {
				Name:         "GovernanceAudit",
				Role:         ir.RoleDBTable,
				TenantScoped: true,
				AuditChain:   &ir.AuditChainDef{RetentionDays: 2555, SigningKeyEnv: "AUDIT_SIGNING_KEY"},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "action", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
			"AccessEntry": {
				Name:      "AccessEntry",
				Role:      ir.RoleDBTable,
				AccessLog: &ir.AccessLogDef{Chained: true, RetentionDays: 365},
			},
			"GovConfig": {
				Name:    "GovConfig",
				Role:    ir.RoleEmbeddedStruct,
				EnvVars: true,
				Fields: []*ir.FieldDef{
					{Name: "AUDIT_SIGNING_KEY", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true},
				},
			},
		},
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID":     {Name: "Identity.UUID"},
			"Temporal.DateTime": {Name: "Temporal.DateTime"},
			"Generic.Int64":     {Name: "Generic.Int64"},
		},
	}

	access.Expand(schema)
	tenancy.Expand(schema)
	audit.Expand(schema)

	ga := schema.Types["GovernanceAudit"]
	if ga.AuditChain.ScopeField != ir.TenantIDField {
		t.Fatalf("expected @tenantScoped @auditChain to default scopeField to %q, got %q", ir.TenantIDField, ga.AuditChain.ScopeField)
	}
	ae := schema.Types["AccessEntry"]
	if ae.AccessLog.ScopeField != ir.TenantIDField {
		t.Fatalf("expected tenant-scoped chained @accessLog to default scopeField to %q, got %q", ir.TenantIDField, ae.AccessLog.ScopeField)
	}
	for _, wantField := range ir.AuditChainFields {
		if fieldNamed(ga, wantField) == nil {
			t.Fatalf("GovernanceAudit missing expanded field %q", wantField)
		}
		if fieldNamed(ae, wantField) == nil {
			t.Fatalf("AccessEntry missing expanded field %q", wantField)
		}
	}

	res := Run(schema, Input{})
	if err := res.Err(); err != nil {
		t.Fatalf("expected clean verification, got: %v", err)
	}
}

func TestAuditChainRefusesMutableFieldsAndBadSigningKey(t *testing.T) {
	schema := &ir.Schema{
		Name: "bad-audit-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"BadAudit": {
				Name:       "BadAudit",
				Role:       ir.RoleDBTable,
				AuditChain: &ir.AuditChainDef{ScopeField: "workspaceId", SigningKeyEnv: "PLAIN_KEY"},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "workspaceId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
					{Name: "updatedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}},
					{Name: "deletedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}},
				},
			},
			"Cfg": {
				Name:    "Cfg",
				Role:    ir.RoleEmbeddedStruct,
				EnvVars: true,
				Fields: []*ir.FieldDef{
					{Name: "PLAIN_KEY", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: false},
				},
			},
		},
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID":     {Name: "Identity.UUID"},
			"Temporal.DateTime": {Name: "Temporal.DateTime"},
			"Generic.Int64":     {Name: "Generic.Int64"},
		},
	}

	audit.Expand(schema)
	res := Run(schema, Input{})
	if res.Err() == nil {
		t.Fatal("expected verification errors for mutable fields and non-Secret signingKeyEnv")
	}
	msg := res.Err().Error()
	for _, want := range []string{"updatedAt", "deletedAt", "Secret<string>"} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected error mentioning %q, got: %s", want, msg)
		}
	}
}

func TestAuditChainRefusesUpdateAndDeleteTableOperations(t *testing.T) {
	db := &ir.Schema{
		Name: "audit-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"GovernanceAudit": {
				Name:       "GovernanceAudit",
				Role:       ir.RoleDBTable,
				AuditChain: &ir.AuditChainDef{ScopeField: "workspaceId"},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "workspaceId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
					{Name: "action", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
		},
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID":     {Name: "Identity.UUID"},
			"Temporal.DateTime": {Name: "Temporal.DateTime"},
			"Generic.Int64":     {Name: "Generic.Int64"},
		},
	}
	audit.Expand(db)

	api := &ir.Schema{
		Name:   "audit-api",
		Kind:   ir.SchemaKindAPI,
		AuthDB: "audit-db",
		Types: map[string]*ir.TypeDef{
			"AuditView": {
				Name:   "AuditView",
				Role:   ir.RoleAPIView,
				Source: &ir.SourceRef{Target: "audit-db.GovernanceAudit"},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
					{Name: "action", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
			"AuditPatch": {
				Name:   "AuditPatch",
				Role:   ir.RoleAPIInput,
				Source: &ir.SourceRef{Target: "audit-db.GovernanceAudit"},
				Fields: []*ir.FieldDef{
					{Name: "action", TypeRef: ir.TypeRef{Name: "string"}},
				},
			},
		},
		OperationSets: []*ir.OperationSet{
			{
				Name: "AuditOps",
				Operations: []*ir.FieldDef{
					{
						Name:           "updateAudit",
						HTTPMethod:     "PATCH",
						RestPath:       "audits/{id}",
						Required:       true,
						TypeRef:        ir.TypeRef{Name: "AuditView"},
						TableOperation: &ir.TableOperation{},
						Arguments: []*ir.ArgumentDef{
							{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
							{Name: "input", TypeRef: ir.TypeRef{Name: "AuditPatch"}, Required: true},
						},
					},
					{
						Name:           "deleteAudit",
						HTTPMethod:     "DELETE",
						RestPath:       "audits/{id}",
						Required:       true,
						TypeRef:        ir.TypeRef{Name: "AuditView"},
						TableOperation: &ir.TableOperation{},
						Arguments: []*ir.ArgumentDef{
							{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
						},
					},
				},
			},
		},
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID": {Name: "Identity.UUID"},
		},
	}

	res := CheckTableOperations(api, Input{
		Database:     db,
		Dependencies: map[string]ir.SchemaKind{"audit-db": ir.SchemaKindDB},
		ExternalTypes: map[string]*ir.TypeDef{
			"audit-db.GovernanceAudit": db.Types["GovernanceAudit"],
		},
	})
	if res.Err() == nil {
		t.Fatal("expected @tableOperation update and delete on @auditChain table to be refused")
	}
	msg := res.Err().Error()
	if !strings.Contains(msg, "update") || !strings.Contains(msg, "delete") || !strings.Contains(msg, "append-only audit table") {
		t.Fatalf("expected append-only refusal for update and delete, got: %s", msg)
	}
}

func TestApprovalsFloorFromAndReceiptsValidation(t *testing.T) {
	wfConfig := json.RawMessage(`{"states":["draft","landed"],"initial":"draft","transitions":[{"from":"draft","to":"landed"}]}`)
	approvalsConfig := json.RawMessage(`{
		"gates":{
			"landed":{
				"floorFrom":{"schema":"OrgPolicyRule","link":"release"},
				"requirementsFrom":{"schema":"ProjectPolicyRule","link":"release"},
				"resetOn":["commitHash"],
				"pinOn":["commitHash"],
				"receipts":{"table":"DecisionReceipt","recordRefusals":true,"signingKeyEnv":"RECEIPT_SIGNING_KEY"}
			}
		}
	}`)
	revisionsConfig := json.RawMessage(`{}`)

	schema := &ir.Schema{
		Name: "release-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Release": {
				Name: "Release",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "commitHash", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "createdBy", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				},
				Behaviors: []ir.BehaviorRef{
					{Name: "Workflow", Field: "status", Config: wfConfig},
					{Name: "Approvals", Implements: true, Config: approvalsConfig},
				},
			},
			"OrgPolicyRule": {
				Name: "OrgPolicyRule",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "release", TypeRef: ir.TypeRef{Name: "Release"}, Required: true, Relation: &ir.RelationDef{Type: "Release"}},
					{Name: "permission", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "count", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
				},
				Behaviors: []ir.BehaviorRef{
					{Name: "Revisions", Implements: true, Config: revisionsConfig},
				},
			},
			"ProjectPolicyRule": {
				Name: "ProjectPolicyRule",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "release", TypeRef: ir.TypeRef{Name: "Release"}, Required: true, Relation: &ir.RelationDef{Type: "Release"}},
					{Name: "permission", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "count", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
				},
				Behaviors: []ir.BehaviorRef{
					{Name: "Revisions", Implements: true, Config: revisionsConfig},
				},
			},
			"DecisionReceipt": {
				Name: "DecisionReceipt",
				Role: ir.RoleDBTable,
			},
			"Cfg": {
				Name:    "Cfg",
				Role:    ir.RoleEmbeddedStruct,
				EnvVars: true,
				Fields: []*ir.FieldDef{
					{Name: "RECEIPT_SIGNING_KEY", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true},
				},
			},
		},
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID":     {Name: "Identity.UUID"},
			"Temporal.DateTime": {Name: "Temporal.DateTime"},
			"Generic.Int64":     {Name: "Generic.Int64"},
			"Generic.JSON":      {Name: "Generic.JSON"},
		},
	}

	audit.Expand(schema)
	dr := schema.Types["DecisionReceipt"]
	if dr.DecisionReceipt == nil {
		t.Fatal("expected DecisionReceipt to be marked as DecisionReceiptDef")
	}
	if fieldNamed(dr, ir.DecisionReceiptDigestField) == nil || fieldNamed(dr, ir.DecisionReceiptSignatureField) == nil {
		t.Fatal("expected DecisionReceipt table fields to be auto-filled by audit.Expand")
	}
	res := Run(schema, Input{})
	if err := res.Err(); err != nil {
		t.Fatalf("expected valid Approvals floorFrom + receipts schema, got: %v", err)
	}
}
