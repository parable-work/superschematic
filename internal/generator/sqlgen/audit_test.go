package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/access"
	"github.com/parable-work/superschematic/internal/loader/audit"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	ir "github.com/parable-work/superschematic/ir"
)

func auditTestSchema() *ir.Schema {
	schema := &ir.Schema{
		Name: "audit-test-db",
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
					{Name: "payload", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, Required: true, JsonField: true},
				},
			},
			"AccessEntry": {
				Name:      "AccessEntry",
				Role:      ir.RoleDBTable,
				AccessLog: &ir.AccessLogDef{Chained: true, RetentionDays: 365},
			},
			"DecisionReceipt": {
				Name:            "DecisionReceipt",
				Role:            ir.RoleDBTable,
				DecisionReceipt: &ir.DecisionReceiptDef{SigningKeyEnv: "RECEIPT_SIGNING_KEY"},
			},
		},
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID":     {Name: "Identity.UUID", TypeMappings: map[string]string{"sql": "UUID"}},
			"Temporal.DateTime": {Name: "Temporal.DateTime", TypeMappings: map[string]string{"sql": "TIMESTAMPTZ"}},
			"Generic.Int64":     {Name: "Generic.Int64", TypeMappings: map[string]string{"sql": "BIGINT"}},
			"Generic.JSON":      {Name: "Generic.JSON", TypeMappings: map[string]string{"sql": "JSONB"}},
		},
	}
	access.Expand(schema)
	tenancy.Expand(schema)
	audit.Expand(schema)
	return schema
}

func TestAuditChainDDLAndImmutabilityTriggers(t *testing.T) {
	schema := auditTestSchema()
	out, err := Generate(schema, Options{SchemaName: "audit-test-db"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteDDL(out, dir); err != nil {
		t.Fatal(err)
	}
	createBytes, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	createSQL := string(createBytes)

	for _, want := range []string{
		"seq BIGINT NOT NULL",
		"prev_hash CHAR(64) NOT NULL",
		"entry_hash CHAR(64) NOT NULL",
		"created_at TIMESTAMPTZ DEFAULT statement_timestamp() NOT NULL",
		"uq_governance_audit_audit_chain_seq",
		"uq_access_entry_audit_chain_seq",
		"trg_governance_audit_audit_chain_immutable",
		"trg_access_entry_audit_chain_immutable",
		"trg_decision_receipt_audit_chain_immutable",
		"audit_chain_immutable: cannot update append-only audit row",
		"app.audit_prune_checkpoint",
		"make_interval(days => 2555)",
		"receipt_digest CHAR(64) NOT NULL",
	} {
		if !strings.Contains(createSQL, want) {
			t.Errorf("create.sql missing %q:\n%s", want, createSQL)
		}
	}

	// Verify SQLite immutability triggers render for every append-only audit table.
	if len(out.AuditImmutabilities) != 3 {
		t.Fatalf("AuditImmutabilities = %d, want 3 (AccessEntry, DecisionReceipt, GovernanceAudit)", len(out.AuditImmutabilities))
	}
	for _, imm := range out.AuditImmutabilities {
		trgs := imm.SQLiteTriggers(sqliteQuote)
		if len(trgs) != 2 {
			t.Fatalf("%s: expected 2 SQLite triggers, got %d", imm.Table, len(trgs))
		}
		if !strings.Contains(trgs[0].Definition, "BEFORE UPDATE") || !strings.Contains(trgs[0].Definition, "audit_chain_immutable") {
			t.Errorf("unexpected SQLite update trigger: %s", trgs[0].Definition)
		}
		if !strings.Contains(trgs[1].Definition, "BEFORE DELETE") || !strings.Contains(trgs[1].Definition, "audit_chain_immutable") {
			t.Errorf("unexpected SQLite delete trigger: %s", trgs[1].Definition)
		}
	}
}
