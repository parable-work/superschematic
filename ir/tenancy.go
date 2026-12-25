package ir

import (
	"fmt"
	"slices"
)

// First-class row-level multi-tenancy (#923): the tenant table (@tenant), its
// membership table (@tenantMembers), tenant-scoped tables (@tenantScoped), and
// explicitly global tables (@tenantGlobal), together with service-level tenancy
// configuration ([TenancyConfig]).

// OriginTenancy marks fields, indexes, or types added by the loader for
// row-level multi-tenancy (#923).
const OriginTenancy = "tenancy"

// TenantIDColumn is the SQL column name added to tenant-scoped tables.
const TenantIDColumn = "tenant_id"

// TenantIDField is the camelCase field name corresponding to TenantIDColumn.
const TenantIDField = "tenantId"

// API tenant resolution modes for [TenancyConfig.Resolve].
const (
	// TenancyResolveHost resolves the active tenant from the request Host header.
	TenancyResolveHost = "host"
	// TenancyResolvePathPrefix resolves the active tenant from a URL path prefix.
	TenancyResolvePathPrefix = "path-prefix"
	// TenancyResolveIssuerClaim resolves the active tenant from an identity token claim.
	TenancyResolveIssuerClaim = "issuer-claim"
)

// TenancyResolveModes lists the valid values for [TenancyConfig.Resolve], in order.
var TenancyResolveModes = []string{
	TenancyResolveHost,
	TenancyResolvePathPrefix,
	TenancyResolveIssuerClaim,
}

// TenantDef is the @tenant declaration of a DB table (#923): its rows are
// tenants. A schema declares at most one @tenant table.
type TenantDef struct {
	// HostField names the field on the @tenant table holding the tenant's host
	// or hostname for host-based tenant resolution. Empty when unused.
	HostField string `json:"hostField,omitempty" yaml:"hostField,omitempty"`
}

// TenantMembersDef is the @tenantMembers declaration of a DB class (#923): the
// membership table mapping users to tenants, whose fields the loader fills
// ([TenantMemberFields]). A schema declares at most one.
//
// In TypeScript: @tenantMembers({ guests? })
type TenantMembersDef struct {
	// Guests adds the field TenantMemberGuestField, a required boolean that
	// is false unless a write sets it: the runtime marks the caller of such
	// a membership a guest, who sees what names them and what is public,
	// and nothing that is shared with everyone (#1360).
	Guests bool `json:"guests,omitempty" yaml:"guests,omitempty"`
}

// The fields of a @tenantMembers table, which the loader adds.
const (
	// TenantMemberTenantField is the tenant, a required relation to the @tenant table.
	TenantMemberTenantField = "tenant"
	// TenantMemberUserField is the user belonging to the tenant.
	TenantMemberUserField = "user"
	// TenantMemberCreatedAtField is when the membership was created.
	TenantMemberCreatedAtField = "createdAt"
	// TenantMemberRevokedAtField is when the membership was revoked (nullable).
	TenantMemberRevokedAtField = "revokedAt"
	// TenantMemberGuestField says the member is a guest (#1360), on a table
	// whose declaration has Guests.
	TenantMemberGuestField = "guest"
)

// TenantMemberFields lists the fields of a @tenantMembers table beside its key,
// in order; one with Guests has TenantMemberGuestField after them.
var TenantMemberFields = []string{
	TenantMemberTenantField,
	TenantMemberUserField,
	TenantMemberCreatedAtField,
	TenantMemberRevokedAtField,
}

// TenancyConfig is the service-level tenancy configuration from schema.config
// (#923). A DB service uses Table and DefaultScoped; an API service uses
// Resolve, FailClosedOnUnknownHost, and IssuerClaim.
type TenancyConfig struct {
	// Table names the DB schema's @tenant table (DB config only).
	Table string `json:"table,omitempty" yaml:"table,omitempty"`

	// DefaultScoped makes DB tables tenant-scoped unless marked @tenantGlobal,
	// @tenant, or @tenantMembers (DB config only).
	DefaultScoped bool `json:"defaultScoped,omitempty" yaml:"defaultScoped,omitempty"`

	// Resolve selects how an API resolves the active tenant: "host",
	// "path-prefix", or "issuer-claim" (API config only).
	Resolve string `json:"resolve,omitempty" yaml:"resolve,omitempty"`

	// FailClosedOnUnknownHost controls whether requests for an unknown host
	// fail closed; nil defaults to true (API config only).
	FailClosedOnUnknownHost *bool `json:"failClosedOnUnknownHost,omitempty" yaml:"failClosedOnUnknownHost,omitempty"`

	// IssuerClaim names the token claim identifying the tenant when Resolve is
	// "issuer-claim" (API config only).
	IssuerClaim string `json:"issuerClaim,omitempty" yaml:"issuerClaim,omitempty"`
}

// FailsClosedOnUnknownHost reports whether unknown hosts fail closed. It
// defaults to true when FailClosedOnUnknownHost is nil.
func (c *TenancyConfig) FailsClosedOnUnknownHost() bool {
	if c == nil || c.FailClosedOnUnknownHost == nil {
		return true
	}
	return *c.FailClosedOnUnknownHost
}

// TenantTable returns the schema's @tenant table, or nil.
func (s *Schema) TenantTable() *TypeDef {
	if s == nil {
		return nil
	}
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.Tenant != nil {
			return td
		}
	}
	return nil
}

// TenantMembersTable returns the schema's @tenantMembers table, or nil.
func (s *Schema) TenantMembersTable() *TypeDef {
	if s == nil {
		return nil
	}
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.TenantMembers != nil {
			return td
		}
	}
	return nil
}

// HasTenancy reports whether the schema declares a @tenant table or carries a
// Tenancy configuration.
func (s *Schema) HasTenancy() bool {
	if s == nil {
		return false
	}
	return s.TenantTable() != nil || s.Tenancy != nil
}

// IsTenantScoped reports whether td is marked @tenantScoped.
func (s *Schema) IsTenantScoped(td *TypeDef) bool {
	return td != nil && td.TenantScoped
}

// validateSchemaTenancy checks the schema-level TenancyConfig fields that can
// be decided on the schema alone.
func (s *Schema) validateSchemaTenancy() []error {
	if s == nil || s.Tenancy == nil || s.Tenancy.Resolve == "" {
		return nil
	}
	if !slices.Contains(TenancyResolveModes, s.Tenancy.Resolve) {
		return []error{fmt.Errorf("schema %s: tenancy.resolve %q is invalid (want %s, %s, or %s)",
			s.Name, s.Tenancy.Resolve, TenancyResolveHost, TenancyResolvePathPrefix, TenancyResolveIssuerClaim)}
	}
	return nil
}

// validateTenancy checks what td's tenancy declarations decide on their own:
// mutual exclusions among @tenant, @tenantMembers, @tenantScoped, @tenantGlobal,
// access/team tables, and @tenant's hostField presence on td.
func validateTenancy(td *TypeDef) []error {
	if td == nil {
		return nil
	}
	var errs []error
	if td.Tenant != nil {
		if td.TenantMembers != nil {
			errs = append(errs, fmt.Errorf("%s: @tenant marks the table of tenants and @tenantMembers their membership; a class is one of them", td.Name))
		}
		if td.TenantScoped {
			errs = append(errs, fmt.Errorf("%s: @tenant cannot be combined with @tenantScoped", td.Name))
		}
		if td.TenantGlobal {
			errs = append(errs, fmt.Errorf("%s: @tenant cannot be combined with @tenantGlobal", td.Name))
		}
		if td.Tenant.HostField != "" {
			found := false
			for _, f := range td.Fields {
				if f != nil && f.Name == td.Tenant.HostField {
					found = true
					break
				}
			}
			if !found {
				errs = append(errs, fmt.Errorf("%s: @tenant hostField %q does not name a field on %s", td.Name, td.Tenant.HostField, td.Name))
			}
		}
	}
	if td.TenantScoped && td.TenantGlobal {
		errs = append(errs, fmt.Errorf("%s: @tenantScoped and @tenantGlobal contradict each other; choose one", td.Name))
	}
	if td.TenantMembers != nil {
		if td.TenantScoped {
			errs = append(errs, fmt.Errorf("%s: @tenantMembers cannot be combined with @tenantScoped", td.Name))
		}
		if td.TenantGlobal {
			errs = append(errs, fmt.Errorf("%s: @tenantMembers cannot be combined with @tenantGlobal", td.Name))
		}
		if td.Audience != nil {
			errs = append(errs, fmt.Errorf("%s: @tenantMembers is the membership the runtime reads, and takes no @audience", td.Name))
		}
	}
	if (td.Tenant != nil || td.TenantMembers != nil) &&
		(td.AccessGrants != nil || td.AccessLog != nil || td.Team != nil || td.TeamMembers != nil) {
		errs = append(errs, fmt.Errorf("%s: @tenant and @tenantMembers mark tables of their own, and cannot be combined with @accessGrants, @accessLog, @team, or @teamMembers", td.Name))
	}
	return errs
}
