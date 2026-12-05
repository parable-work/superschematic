package rustrestgen

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// TenantGlobalTable describes one @tenantGlobal table exposed on PublicGlobalDb
// when a @publicRoute opts into allowTenantGlobalDb: true (#923).
type TenantGlobalTable struct {
	Type string
	Fn   string
}

// applyTenancy populates multi-tenancy metadata on output from the API schema
// and its dependent database schemas (#923). Non-tenant schemas leave
// HasTenancy false so all existing generated output stays byte-identical.
func applyTenancy(schema *ir.Schema, authDB *ir.Schema, databases []*ir.Schema, output *APIOutput) {
	if schema != nil && schema.Tenancy != nil {
		output.HasTenancy = true
		output.TenancyMode = schema.Tenancy.Resolve
		if output.TenancyMode == "" {
			output.TenancyMode = ir.TenancyResolveHost
		}
		output.FailClosedOnUnknownHost = schema.Tenancy.FailsClosedOnUnknownHost()
		output.TenancyIssuerClaim = schema.Tenancy.IssuerClaim
	}
	if !output.HasTenancy {
		if authDB != nil && authDB.HasTenancy() {
			output.HasTenancy = true
		} else {
			for _, db := range databases {
				if db != nil && db.HasTenancy() {
					output.HasTenancy = true
					break
				}
			}
		}
		if output.HasTenancy {
			output.TenancyMode = ir.TenancyResolveHost
			output.FailClosedOnUnknownHost = true
		}
	}
	if !output.HasTenancy {
		return
	}

	// Collect @tenantGlobal tables from authDb / dependent DB schemas.
	seen := map[string]bool{}
	collect := func(db *ir.Schema) {
		if db == nil {
			return
		}
		for _, td := range db.Types {
			if !isPublicGlobalTable(td) || seen[td.Name] {
				continue
			}
			seen[td.Name] = true
			output.TenantGlobalTables = append(output.TenantGlobalTables, td.Name)
		}
	}
	if authDB != nil {
		collect(authDB)
	}
	for _, db := range databases {
		collect(db)
	}
	slices.Sort(output.TenantGlobalTables)

	// Record whether any @publicRoute set or operation opted into
	// allowTenantGlobalDb: true.
	if schema != nil {
		for _, set := range schema.OperationSets {
			if set == nil {
				continue
			}
			if set.Public && set.PublicAllowTenantGlobalDB {
				output.PublicGlobalDBAllowed = true
			}
			for _, op := range set.Operations {
				if op != nil && (op.Public || set.Public) && (op.PublicAllowTenantGlobalDB || set.PublicAllowTenantGlobalDB) {
					output.PublicGlobalDBAllowed = true
				}
			}
		}
	}
}

// isPublicGlobalTable reports whether td is a plain @tenantGlobal DB table
// with a repository (never @tenantScoped, never a queue/projection/sub-table).
func isPublicGlobalTable(td *ir.TypeDef) bool {
	if td == nil || td.Role != ir.RoleDBTable || !td.TenantGlobal || td.TenantScoped {
		return false
	}
	if td.Queue != nil || td.Projection != nil || td.JsonField || td.BehaviorTable != nil || td.BehaviorQueue != nil || td.RowTable != nil || td.SearchIndex {
		return false
	}
	return true
}

// operationSetOf returns the ir.OperationSet of schema that owns op, or nil.
func operationSetOf(schema *ir.Schema, op *ir.FieldDef) *ir.OperationSet {
	if schema == nil || op == nil {
		return nil
	}
	for _, set := range schema.OperationSets {
		if set != nil && slices.Contains(set.Operations, op) {
			return set
		}
	}
	return nil
}

// TenancyModeVariant returns the runtime::tenancy::TenancyMode Rust variant
// expression for the configured resolution mode.
func (o *APIOutput) TenancyModeVariant() string {
	switch o.TenancyMode {
	case ir.TenancyResolvePathPrefix:
		return "TenancyMode::PathPrefix"
	case ir.TenancyResolveIssuerClaim:
		return "TenancyMode::IssuerClaim"
	default:
		return "TenancyMode::Host"
	}
}

// TenancyIssuerClaimValue returns the configured issuer claim name, defaulting
// to "tenant_id".
func (o *APIOutput) TenancyIssuerClaimValue() string {
	if o.TenancyIssuerClaim != "" {
		return o.TenancyIssuerClaim
	}
	return "tenant_id"
}

// IsPublicNamespace reports whether ns is an implemented namespace whose
// non-router-served routes are all @publicRoute on a multi-tenant API (#923).
// Such namespaces receive PublicDeps (which omits db) instead of Deps.
func (o *APIOutput) IsPublicNamespace(ns string) bool {
	if !o.HasTenancy {
		return false
	}
	found := false
	for _, ep := range o.Endpoints {
		if ep.Namespace != ns || ep.RouterServed() {
			continue
		}
		found = true
		if !ep.PublicRoute {
			return false
		}
	}
	return found
}

// PublicNamespaces returns the namespaces that receive PublicDeps instead of Deps.
func (o *APIOutput) PublicNamespaces() []string {
	if !o.HasTenancy {
		return nil
	}
	var out []string
	for _, ns := range o.Namespaces {
		if o.IsPublicNamespace(ns) {
			out = append(out, ns)
		}
	}
	return out
}

// HasPublicNamespaces reports whether any implemented namespace receives PublicDeps.
func (o *APIOutput) HasPublicNamespaces() bool {
	return len(o.PublicNamespaces()) > 0
}

// HasNonPublicNamespaces reports whether any implemented namespace receives full Deps.
func (o *APIOutput) HasNonPublicNamespaces() bool {
	for _, ns := range o.Namespaces {
		if !o.IsPublicNamespace(ns) {
			return true
		}
	}
	return false
}

// PublicGlobalTables returns the @tenantGlobal tables on the API's primary
// database that PublicGlobalDb exposes, sorted by type name.
func (o *APIOutput) PublicGlobalTables() []TenantGlobalTable {
	if !o.HasTenancy || o.Deps == nil || o.Deps.Database == "" {
		return nil
	}
	var names []string
	if db := o.databases[o.Deps.Database]; db != nil {
		for _, td := range db.Types {
			if isPublicGlobalTable(td) {
				names = append(names, td.Name)
			}
		}
		slices.Sort(names)
	} else {
		names = slices.Clone(o.TenantGlobalTables)
	}
	out := make([]TenantGlobalTable, 0, len(names))
	for _, name := range names {
		out = append(out, TenantGlobalTable{
			Type: name,
			Fn:   codegen.ToSnakeCase(name),
		})
	}
	return out
}

// HasPublicGlobalDB reports whether PublicDeps should expose a restricted
// global_db handle limited strictly to @tenantGlobal tables (#923).
func (o *APIOutput) HasPublicGlobalDB() bool {
	return o.HasTenancy &&
		o.PublicGlobalDBAllowed &&
		o.Deps != nil &&
		o.Deps.Database != "" &&
		o.Deps.DatabaseTypesCrate != "" &&
		len(o.PublicGlobalTables()) > 0
}

// HasPublicDeps reports whether deps.rs emits PublicDeps (#923).
func (o *APIOutput) HasPublicDeps() bool {
	return o.HasTenancy && o.Deps != nil
}

// HasTenantBucketHelpers reports whether deps.rs emits SharedBucket and
// tenant-scoped bucket helpers (#923).
func (o *APIOutput) HasTenantBucketHelpers() bool {
	return o.HasTenancy && o.Deps != nil && len(o.Deps.Buckets) > 0
}

// HasTenantMemoryStoreHelpers reports whether deps.rs emits tenant-scoped
// memory store helpers (#923).
func (o *APIOutput) HasTenantMemoryStoreHelpers() bool {
	return o.HasTenancy && o.Deps != nil && len(o.Deps.MemoryStores) > 0
}

// joinSortedUnique returns items sorted and deduplicated.
func joinSortedUnique(items []string) []string {
	if len(items) <= 1 {
		return items
	}
	out := slices.Clone(items)
	slices.Sort(out)
	return slices.Compact(out)
}

// formatRuntimeModuleUse formats `mod::Item` or `mod::{A, B}` for DepsUses.
func formatRuntimeModuleUse(mod string, items []string) string {
	items = joinSortedUnique(items)
	if len(items) == 1 {
		return mod + "::" + items[0]
	}
	return mod + "::{" + strings.Join(items, ", ") + "}"
}
