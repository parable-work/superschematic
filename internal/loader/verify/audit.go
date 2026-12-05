package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// checkAudit verifies @auditChain tables, chained @accessLog tables, decision
// receipt tables, and signingKeyEnv references across DB and API schemas (#925).
func checkAudit(schema *ir.Schema, in Input, r *Result) {
	switch schema.Kind {
	case ir.SchemaKindDB:
		checkDBAudit(schema, r)
	case ir.SchemaKindAPI:
		checkAPIAuditSigningKeys(schema, in, r)
	}
}

func checkDBAudit(schema *ir.Schema, r *Result) {
	var bases map[string]bool
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.AuditChain != nil {
			if bases == nil {
				bases = codegen.BaseTypeNames(schema)
			}
			checkAuditChainTable(schema, td, bases, r)
		}
		if td.AccessLog != nil && td.AccessLog.Chained {
			checkChainedAccessLog(schema, td, r)
		}
		if td.VersionGraph != nil && td.VersionGraph.Receipts != nil {
			checkVersionGraphReceipts(schema, td, r)
		}
		if td.DecisionReceipt != nil && td.DecisionReceipt.SigningKeyEnv != "" {
			checkSigningKeyEnvInSchema(schema, td.Owner, td.Name, td.DecisionReceipt.SigningKeyEnv, r)
		}
	}
}

func checkAuditChainTable(schema *ir.Schema, td *ir.TypeDef, bases map[string]bool, r *Result) {
	fail := func(format string, args ...any) {
		r.errorf(td.Owner, "@auditChain on %s: %s", td.Name, fmt.Sprintf(format, args...))
	}
	switch {
	case td.Role != ir.RoleDBTable || td.Projection != nil:
		fail("%s is not a DB table", td.Name)
		return
	case bases[td.Name]:
		fail("%s is a base class; declare @auditChain on each concrete table", td.Name)
		return
	case td.Queue != nil || td.JsonField || td.GraphMember != nil:
		fail("%s cannot be @auditChain alongside @queue, @jsonField, or @graphMember", td.Name)
		return
	case td.Versioned || td.Optimistic:
		fail("append-only @auditChain tables cannot use @versioned or @optimistic")
	case td.Mergeable:
		fail("append-only @auditChain tables cannot implement Mergeable")
	}

	// Refuse mutable lifecycle fields and user-declared collisions on reserved
	// hash-chain columns (seq, prevHash, entryHash).
	for _, fd := range td.Fields {
		if fd == nil {
			continue
		}
		switch fd.Name {
		case sqlutil.AuditUpdatedAt, sqlutil.AuditDeletedAt:
			fail("field %q is mutable/soft-delete and is refused on append-only @auditChain tables; audit rows are immutable", fd.Name)
		case ir.AuditChainSeqField, ir.AuditChainPrevHashField, ir.AuditChainEntryHashField:
			if fd.Origin != ir.OriginAudit {
				fail("declares reserved hash-chain column %q; @auditChain adds it automatically", fd.Name)
			}
		}
	}

	// Refuse writable/mutable behaviors that mutate rows in place.
	for _, b := range td.Behaviors {
		fail("append-only @auditChain tables cannot compose mutating behavior %q", b.Name)
	}

	cfg := td.AuditChain
	if cfg.RetentionDays < 0 {
		fail("retentionDays must be positive; got %d", cfg.RetentionDays)
	}
	if cfg.ScopeField != "" {
		checkAuditScopeField(td, "@auditChain", cfg.ScopeField, r)
	}
	if cfg.SigningKeyEnv != "" {
		checkSigningKeyEnvInSchema(schema, td.Owner, td.Name, cfg.SigningKeyEnv, r)
	}
}

func checkChainedAccessLog(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	cfg := td.AccessLog
	if cfg.RetentionDays < 0 {
		r.errorf(td.Owner, "@accessLog on %s: retentionDays must be positive; got %d", td.Name, cfg.RetentionDays)
	}
	if cfg.ScopeField != "" {
		checkAuditScopeField(td, "@accessLog", cfg.ScopeField, r)
	}
	if cfg.SigningKeyEnv != "" {
		checkSigningKeyEnvInSchema(schema, td.Owner, td.Name, cfg.SigningKeyEnv, r)
	}
}

func checkAuditScopeField(td *ir.TypeDef, decorator, scopeField string, r *Result) {
	// On a @tenantScoped table, "tenantId" is the implicit tenant_id column
	// emitted by sqlgen even when not listed explicitly in td.Fields.
	if td.TenantScoped && scopeField == ir.TenantIDField {
		return
	}
	fd := fieldNamed(td, scopeField)
	if fd == nil && strings.HasSuffix(scopeField, "Id") {
		if rel := fieldNamed(td, strings.TrimSuffix(scopeField, "Id")); rel != nil && rel.Relation != nil {
			fd = rel
		}
	}
	if fd == nil {
		r.errorf(td.Owner, "%s on %s: scopeField %q is not a field of %s", decorator, td.Name, scopeField, td.Name)
		return
	}
	if fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField {
		r.errorf(td.Owner, "%s on %s: scopeField %q must be a scalar or to-one relation, not a list, map, or JSON field", decorator, td.Name, scopeField)
	}
}

func checkVersionGraphReceipts(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	rc := td.VersionGraph.Receipts
	target := schema.Types[rc.Table]
	if target == nil || target.Role != ir.RoleDBTable || target.JsonField || target.Projection != nil {
		r.errorf(td.Owner, "%s: @versionGraph receipts.table names %q, which is not a DB table of %s", td.Name, rc.Table, schema.Name)
	}
	if rc.SigningKeyEnv != "" {
		checkSigningKeyEnvInSchema(schema, td.Owner, td.Name, rc.SigningKeyEnv, r)
	}
}

// checkSigningKeyEnvInSchema verifies that envName is declared as a
// Secret<string> field on an @envVars class when schema declares @envVars.
func checkSigningKeyEnvInSchema(schema *ir.Schema, file, ownerName, envName string, r *Result) {
	envTypes := envVarsTypesOf(schema)
	if len(envTypes) == 0 {
		// DB schemas frequently keep @envVars on the API service that mounts
		// them; checkAPIAuditSigningKeys checks the API's @envVars against
		// in.Database.
		return
	}
	checkSigningKeyEnvAgainstTypes(envTypes, file, ownerName, envName, r)
}

func checkAPIAuditSigningKeys(apiSchema *ir.Schema, in Input, r *Result) {
	db := in.Database
	if db == nil {
		return
	}
	envTypes := envVarsTypesOf(apiSchema)
	// Collect every configured signingKeyEnv in the API's database.
	type keyRef struct {
		owner string
		env   string
	}
	var refs []keyRef
	for _, name := range sortedTypeNames(db.Types) {
		td := db.Types[name]
		if td == nil {
			continue
		}
		if cfg := td.EffectiveAuditChain(); cfg != nil && cfg.SigningKeyEnv != "" {
			refs = append(refs, keyRef{owner: td.Name, env: cfg.SigningKeyEnv})
		}
		if td.VersionGraph != nil && td.VersionGraph.Receipts != nil && td.VersionGraph.Receipts.SigningKeyEnv != "" {
			refs = append(refs, keyRef{owner: td.Name, env: td.VersionGraph.Receipts.SigningKeyEnv})
		}
		for _, b := range td.Behaviors {
			if b.Name != approvalsBehavior || len(b.Config) == 0 {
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
				if rc != nil && rc.SigningKeyEnv != "" {
					refs = append(refs, keyRef{owner: td.Name + "." + state, env: rc.SigningKeyEnv})
				}
			}
		}
	}
	if len(refs) == 0 {
		return
	}
	if len(envTypes) == 0 {
		for _, ref := range refs {
			r.errorf("", "%s configures signingKeyEnv %q, which must be declared as a Secret<string> field in an @envVars class on %s", ref.owner, ref.env, apiSchema.Name)
		}
		return
	}
	for _, ref := range refs {
		checkSigningKeyEnvAgainstTypes(envTypes, "", ref.owner, ref.env, r)
	}
}

func envVarsTypesOf(schema *ir.Schema) []*ir.TypeDef {
	var out []*ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		if td := schema.Types[name]; td != nil && td.EnvVars {
			out = append(out, td)
		}
	}
	return out
}

func checkSigningKeyEnvAgainstTypes(envTypes []*ir.TypeDef, file, ownerName, envName string, r *Result) {
	for _, et := range envTypes {
		for _, fd := range et.Fields {
			if fd == nil || fd.Name != envName {
				continue
			}
			if !fd.Secret || fd.TypeRef.Name != "string" || fd.TypeRef.IsArray || fd.TypeRef.IsMap {
				r.errorf(file, "%s: signingKeyEnv %q in @envVars class %s must be Secret<string>", ownerName, envName, et.Name)
			}
			return
		}
	}
	r.errorf(file, "%s: signingKeyEnv %q is not declared as a Secret<string> field in @envVars", ownerName, envName)
}
