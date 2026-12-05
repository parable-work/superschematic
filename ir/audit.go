package ir

import "fmt"

// Tamper-evident hash-chained audit logs and signed decision receipts (#925).

// OriginAudit marks a field or index the loader added for @auditChain,
// chained @accessLog, or auto-filled decision receipt tables (#925).
const OriginAudit = "audit"

// AuditChainDef is the @auditChain declaration of a DB table (#925).
//
// In TypeScript: @auditChain({ scopeField?, signingKeyEnv?, retentionDays? })
type AuditChainDef struct {
	// ScopeField names the field of the table that partitions independent hash
	// chains (e.g. "workspaceId" or "tenantId"). Empty means a single global
	// chain (or defaults to "tenantId" on a @tenantScoped table during loader
	// expansion).
	ScopeField string `json:"scopeField,omitempty" yaml:"scopeField,omitempty"`

	// SigningKeyEnv names a Secret<string> field of an @envVars class holding
	// the Ed25519 private key used to sign chain export checkpoints.
	SigningKeyEnv string `json:"signingKeyEnv,omitempty" yaml:"signingKeyEnv,omitempty"`

	// RetentionDays is the minimum retention period in days enforced against
	// premature deletion. Zero means no explicit retention window.
	RetentionDays int `json:"retentionDays,omitempty" yaml:"retentionDays,omitempty"`
}

// DecisionReceiptsConfig configures signed, offline-verifiable decision
// receipts on an Approvals gate or a @versionGraph root (#925).
type DecisionReceiptsConfig struct {
	// Table names the append-only DB table that stores signed decision receipts.
	Table string `json:"table" yaml:"table"`

	// RecordRefusals emits signed receipts when a gated transition or release
	// is refused, written in an independent transaction so rolled-back refusals
	// leave a durable record.
	RecordRefusals bool `json:"recordRefusals,omitempty" yaml:"recordRefusals,omitempty"`

	// SigningKeyEnv names a Secret<string> field of an @envVars class holding
	// the Ed25519 private key used to sign receipts.
	SigningKeyEnv string `json:"signingKeyEnv,omitempty" yaml:"signingKeyEnv,omitempty"`
}

// DecisionReceiptDef marks a DB table as an append-only decision receipt table
// (#925). Set by the loader when a table is targeted by Approvals receipts or
// @versionGraph receipts so SQL immutability triggers and append-only checks
// apply uniformly.
type DecisionReceiptDef struct {
	// SigningKeyEnv names the configured Ed25519 signing key env var, if any.
	SigningKeyEnv string `json:"signingKeyEnv,omitempty" yaml:"signingKeyEnv,omitempty"`
}

// Fields added to @auditChain and chained @accessLog tables (OriginAudit).
const (
	AuditChainSeqField       = "seq"
	AuditChainPrevHashField  = "prevHash"
	AuditChainEntryHashField = "entryHash"
	AuditChainCreatedAtField = "createdAt"
)

// AuditChainFields are the core hash-chain fields added by @auditChain.
var AuditChainFields = []string{
	AuditChainSeqField,
	AuditChainPrevHashField,
	AuditChainEntryHashField,
	AuditChainCreatedAtField,
}

// Fields auto-filled on an empty decision receipt table (OriginAudit).
const (
	DecisionReceiptScopeIDField          = "scopeId"
	DecisionReceiptTargetTypeField       = "targetType"
	DecisionReceiptTargetIDField         = "targetId"
	DecisionReceiptOperationField        = "operation"
	DecisionReceiptOutcomeField          = "outcome"
	DecisionReceiptRuleSnapshotField     = "ruleSnapshot"
	DecisionReceiptEvidenceSnapshotField = "evidenceSnapshot"
	DecisionReceiptActorIDField          = "actorId"
	DecisionReceiptActingForIDField      = "actingForId"
	DecisionReceiptDigestField           = "receiptDigest"
	DecisionReceiptSignatureField        = "signature"
	DecisionReceiptKeyIDField            = "keyId"
	DecisionReceiptCreatedAtField        = "createdAt"
)

// DecisionReceiptOutcomes are the valid outcome values of a decision receipt.
const (
	DecisionOutcomeAccepted = "accepted"
	DecisionOutcomeRefused  = "refused"
)

// IsAuditChained reports whether td is a hash-chained audit table, either
// via @auditChain or via @accessLog({ chained: true }).
func (td *TypeDef) IsAuditChained() bool {
	if td == nil {
		return false
	}
	return td.AuditChain != nil || (td.AccessLog != nil && td.AccessLog.Chained)
}

// EffectiveAuditChain returns the effective AuditChainDef for td when td is
// @auditChain or @accessLog({ chained: true }), or nil otherwise.
func (td *TypeDef) EffectiveAuditChain() *AuditChainDef {
	if td == nil {
		return nil
	}
	if td.AuditChain != nil {
		return td.AuditChain
	}
	if td.AccessLog != nil && td.AccessLog.Chained {
		return &AuditChainDef{
			ScopeField:    td.AccessLog.ScopeField,
			SigningKeyEnv: td.AccessLog.SigningKeyEnv,
			RetentionDays: td.AccessLog.RetentionDays,
		}
	}
	return nil
}

// IsAppendOnlyAudit reports whether td must be protected by database-level
// immutability triggers and append-only repository rules (#925).
func (td *TypeDef) IsAppendOnlyAudit() bool {
	if td == nil {
		return false
	}
	return td.IsAuditChained() || td.DecisionReceipt != nil
}

// AuditChainTables returns every @auditChain or chained @accessLog table in
// name order.
func (s *Schema) AuditChainTables() []*TypeDef {
	var out []*TypeDef
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.IsAuditChained() {
			out = append(out, td)
		}
	}
	return out
}

// DecisionReceiptTables returns every append-only decision receipt table in
// name order.
func (s *Schema) DecisionReceiptTables() []*TypeDef {
	var out []*TypeDef
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.DecisionReceipt != nil {
			out = append(out, td)
		}
	}
	return out
}

// validateAudit checks local IR invariants of @auditChain and @accessLog (#925).
func validateAudit(td *TypeDef) []error {
	var errs []error
	if td.AuditChain != nil {
		if td.AuditChain.RetentionDays < 0 {
			errs = append(errs, fmt.Errorf("%s: @auditChain retentionDays must be positive; got %d", td.Name, td.AuditChain.RetentionDays))
		}
		if td.AccessLog != nil {
			errs = append(errs, fmt.Errorf("%s: cannot declare both @auditChain and @accessLog; use @accessLog({ chained: true }) instead", td.Name))
		}
		if td.AccessGrants != nil {
			errs = append(errs, fmt.Errorf("%s: @auditChain cannot be combined with @accessGrants", td.Name))
		}
	}
	if td.AccessLog != nil {
		if td.AccessLog.RetentionDays < 0 {
			errs = append(errs, fmt.Errorf("%s: @accessLog retentionDays must be positive; got %d", td.Name, td.AccessLog.RetentionDays))
		}
		if !td.AccessLog.Chained && (td.AccessLog.ScopeField != "" || td.AccessLog.SigningKeyEnv != "") {
			errs = append(errs, fmt.Errorf("%s: @accessLog scopeField and signingKeyEnv require chained: true", td.Name))
		}
	}
	return errs
}
