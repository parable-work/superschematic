package sqlite

import (
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/tenantsql"
)

// TenantResolver extracts the active tenant from ctx for a tenant-scoped rules
// store. It returns (tenantID, true, false, nil) when a tenant is active,
// ("", false, true, nil) when system bypass is active without a tenant, or a
// non-nil error (such as ErrNoTenantInContext) when tenant context is missing.
type TenantResolver = tenantsql.TenantResolver

// NewTenantStore is NewStore scoped for row-level multi-tenancy (#923): any
// statement touching a table in tenantTables stamps or filters by "tenant_id"
// using the tenant resolved from ctx, and fails closed when tenant context is
// missing. Non-tenant tables pass through unchanged.
func NewTenantStore(tx Querier, tenantTables map[string]bool, resolve TenantResolver) rules.Store {
	if len(tenantTables) == 0 || resolve == nil {
		return NewStore(tx)
	}
	return &tenantsql.Store{
		Store: NewStore(tx), Tables: tenantTables, Resolve: resolve,
		Options: tenantsql.Options{
			Placeholder: "?%d",
			EndKeywords: []string{" ORDER BY ", " LIMIT "},
		},
	}
}
