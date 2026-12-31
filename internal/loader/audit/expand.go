// Package audit expands @auditChain tables, chained @accessLog tables, and
// auto-filled decision receipt tables before verification (#925).
//
// It runs in the loader after tenancy.Expand and before verify.Run so that:
//   - TenantScoped tables with @auditChain or chained @accessLog automatically
//     default their scopeField to "tenantId" when unset (#923 interop).
//   - Chain columns (seq, prevHash, entryHash, createdAt) and the unique
//     (scopeField, seq) or (seq) index join the table with ir.OriginAudit.
//   - Empty decision receipt classes referenced by Approvals gates.*.receipts
//     or @versionGraph({ receipts }) are auto-filled with the standard receipt
//     columns and marked DecisionReceipt so SQL immutability triggers apply.
package audit

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/loader/fielddef"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
	int64Scalar    = "Generic.Int64"
	jsonScalar     = "Generic.JSON"

	// ChainSeqIndexName is the purpose name of the unique sequence index.
	ChainSeqIndexName = "audit_chain_seq"
)

// Expand expands @auditChain tables, chained @accessLog tables, and decision
// receipt tables referenced by Approvals or @versionGraph. It returns the
// scalar names referenced by added fields so the loader can hydrate them.
func Expand(schema *ir.Schema) []string {
	if schema == nil || schema.Kind != ir.SchemaKindDB {
		return nil
	}
	var used bool
	var usedJSON bool

	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.IsAuditChained() {
			if expandAuditChain(td) {
				used = true
			}
		}
		if td.DecisionReceipt != nil && len(td.Fields) == 0 {
			fillDecisionReceipt(td)
			used = true
			usedJSON = true
		}
	}

	// Discover decision receipt tables referenced by Approvals gates and
	// @versionGraph roots, mark them DecisionReceipt, and auto-fill empty ones.
	receiptTargets := collectReceiptTargets(schema)
	for _, targetName := range slices.Sorted(maps.Keys(receiptTargets)) {
		cfg := receiptTargets[targetName]
		td := schema.Types[targetName]
		if td == nil || td.Role != ir.RoleDBTable {
			continue
		}
		if td.DecisionReceipt == nil {
			td.DecisionReceipt = &ir.DecisionReceiptDef{
				SigningKeyEnv: cfg.SigningKeyEnv,
			}
		}
		if len(td.Fields) == 0 {
			fillDecisionReceipt(td)
			used = true
			usedJSON = true
		}
	}

	if !used {
		return nil
	}
	scalars := []string{uuidScalar, dateTimeScalar, int64Scalar}
	if usedJSON {
		scalars = append(scalars, jsonScalar)
	}
	if schema.Scalars == nil {
		schema.Scalars = map[string]*ir.ScalarDef{}
	}
	for _, s := range scalars {
		if schema.Scalars[s] == nil {
			schema.Scalars[s] = &ir.ScalarDef{Name: s}
		}
	}
	return scalars
}

// ExpandExternal applies audit chain and decision receipt expansion to
// external DB dependency types flattened into an API schema for @source views.
func ExpandExternal(types map[string]*ir.TypeDef, databases ...*ir.Schema) {
	for _, db := range databases {
		if db == nil {
			continue
		}
		Expand(db)
	}
	for _, key := range slices.Sorted(maps.Keys(types)) {
		td := types[key]
		if td == nil {
			continue
		}
		if td.IsAuditChained() {
			expandAuditChain(td)
		}
		if td.DecisionReceipt != nil && len(td.Fields) == 0 {
			fillDecisionReceipt(td)
		}
	}
}

func expandAuditChain(td *ir.TypeDef) bool {
	// Tenancy interop (#923): default scopeField to "tenantId" when the table
	// is @tenantScoped and no explicit scopeField was declared.
	if td.TenantScoped {
		if td.AuditChain != nil && td.AuditChain.ScopeField == "" {
			td.AuditChain.ScopeField = ir.TenantIDField
		}
		if td.AccessLog != nil && td.AccessLog.Chained && td.AccessLog.ScopeField == "" {
			td.AccessLog.ScopeField = ir.TenantIDField
		}
	}
	cfg := td.EffectiveAuditChain()
	if cfg == nil {
		return false
	}

	added := false
	chainFields := []*ir.FieldDef{
		{
			Name:     ir.AuditChainSeqField,
			Comment:  "Monotonic per-scope sequence number in the audit hash chain (#925).",
			TypeRef:  ir.TypeRef{Name: int64Scalar},
			Required: true,
		},
		{
			Name:     ir.AuditChainPrevHashField,
			Comment:  "SHA-256 hex digest of the preceding entry in this scope, or 64 zero hex chars for seq 1 (#925).",
			TypeRef:  ir.TypeRef{Name: "string"},
			Required: true,
		},
		{
			Name:     ir.AuditChainEntryHashField,
			Comment:  "Deterministic TLV SHA-256 hex digest folding scope, seq, prevHash, createdAt micros, and canonical payload (#925).",
			TypeRef:  ir.TypeRef{Name: "string"},
			Required: true,
		},
		{
			Name:     ir.AuditChainCreatedAtField,
			Comment:  "UTC microsecond timestamp when the audit entry was appended (#925).",
			TypeRef:  ir.TypeRef{Name: dateTimeScalar},
			Required: true,
		},
	}
	for _, fd := range chainFields {
		if hasField(td, fd.Name) {
			continue
		}
		fd.Origin = ir.OriginAudit
		td.Fields = append(td.Fields, fd)
		added = true
	}

	// Add unique index on (scopeField, seq) or (seq) if not already present.
	// Note: for @tenantScoped tables where scopeField == "tenantId", sqlgen
	// automatically prepends tenant_id to every unique index, so indexing
	// ["seq"] produces UNIQUE ("tenant_id", "seq") without duplicating tenant_id.
	if !hasIndex(td, ChainSeqIndexName) {
		var keys []string
		if cfg.ScopeField != "" && (!td.TenantScoped || cfg.ScopeField != ir.TenantIDField) {
			keys = []string{cfg.ScopeField, ir.AuditChainSeqField}
		} else {
			keys = []string{ir.AuditChainSeqField}
		}
		td.Indexes = append(td.Indexes, ir.IndexDef{
			Keys:   ir.IndexKeys(keys...),
			Name:   ChainSeqIndexName,
			Unique: true,
			Origin: ir.OriginAudit,
		})
	}
	return added
}

func fillDecisionReceipt(td *ir.TypeDef) {
	td.Fields = []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.DecisionReceiptScopeIDField, "string", "Scope identifier (tenant, workspace, or global) for this decision receipt (#925)."),
		fielddef.Required(ir.DecisionReceiptTargetTypeField, "string", "Schema type name of the governed target row (#925)."),
		fielddef.Required(ir.DecisionReceiptTargetIDField, "string", "Primary key of the governed target row (#925)."),
		fielddef.Required(ir.DecisionReceiptOperationField, "string", "Gated transition or release operation name (#925)."),
		fielddef.Required(ir.DecisionReceiptOutcomeField, "string", "Decision outcome: accepted or refused (#925)."),
		{
			Name:      ir.DecisionReceiptRuleSnapshotField,
			Comment:   "Canonical JSON snapshot of floor and scope rules in force at decision time (#925).",
			TypeRef:   ir.TypeRef{Name: jsonScalar},
			Required:  true,
			JsonField: true,
		},
		{
			Name:      ir.DecisionReceiptEvidenceSnapshotField,
			Comment:   "Canonical JSON snapshot of sign-offs, pinned values, and refusal diagnostics (#925).",
			TypeRef:   ir.TypeRef{Name: jsonScalar},
			Required:  true,
			JsonField: true,
		},
		fielddef.Required(ir.DecisionReceiptActorIDField, "string", "Subject of the caller who attempted the transition or release (#925)."),
		fielddef.Optional(ir.DecisionReceiptActingForIDField, "string", "Subject the caller acted for, if delegated (#925)."),
		fielddef.Required(ir.DecisionReceiptDigestField, "string", "Canonical SHA-256 hex digest of the receipt body (#925)."),
		fielddef.Optional(ir.DecisionReceiptSignatureField, "string", "Unpadded base64url Ed25519 signature over receiptDigest (#925)."),
		fielddef.Optional(ir.DecisionReceiptKeyIDField, "string", "RFC 7638 thumbprint keyId of the signing Ed25519 key (#925)."),
		fielddef.Required(ir.DecisionReceiptCreatedAtField, dateTimeScalar, "UTC microsecond timestamp when the receipt was issued (#925)."),
	}
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginAudit
	}
	td.Indexes = append(td.Indexes,
		ir.IndexDef{
			Keys:   ir.IndexKeys(ir.DecisionReceiptScopeIDField, ir.DecisionReceiptCreatedAtField),
			Name:   "scope_created",
			Origin: ir.OriginAudit,
		},
		ir.IndexDef{
			Keys:   ir.IndexKeys(ir.DecisionReceiptTargetTypeField, ir.DecisionReceiptTargetIDField, ir.DecisionReceiptCreatedAtField),
			Name:   "target_created",
			Origin: ir.OriginAudit,
		},
	)
}

func collectReceiptTargets(schema *ir.Schema) map[string]ir.DecisionReceiptsConfig {
	out := map[string]ir.DecisionReceiptsConfig{}
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.VersionGraph != nil && td.VersionGraph.Receipts != nil && td.VersionGraph.Receipts.Table != "" {
			if _, exists := out[td.VersionGraph.Receipts.Table]; !exists {
				out[td.VersionGraph.Receipts.Table] = *td.VersionGraph.Receipts
			}
		}
		for _, b := range td.Behaviors {
			if b.Name != "Approvals" || len(b.Config) == 0 {
				continue
			}
			var cfg struct {
				Gates map[string]struct {
					Receipts *ir.DecisionReceiptsConfig `json:"receipts"`
				} `json:"gates"`
			}
			if json.Unmarshal(b.Config, &cfg) != nil {
				continue
			}
			for _, state := range slices.Sorted(maps.Keys(cfg.Gates)) {
				rc := cfg.Gates[state].Receipts
				if rc != nil && rc.Table != "" {
					if _, exists := out[rc.Table]; !exists {
						out[rc.Table] = *rc
					}
				}
			}
		}
	}
	return out
}

func hasField(td *ir.TypeDef, name string) bool {
	for _, fd := range td.Fields {
		if fd != nil && fd.Name == name {
			return true
		}
	}
	return false
}

func hasIndex(td *ir.TypeDef, name string) bool {
	for _, idx := range td.Indexes {
		if idx.Name == name {
			return true
		}
	}
	return false
}
