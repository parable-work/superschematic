package apigen

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// TenantGlobalTable describes a @tenantGlobal DB table exposed on PublicDeps.GlobalDB
// for @publicRoute operations that opt into allowTenantGlobalDb (#923).
type TenantGlobalTable struct {
	TypeName string
}

func (o *APIOutput) populateTenancy(schema *ir.Schema, opts Options) {
	var dbName string
	var dbSchema *ir.Schema
	if opts.UpstreamIR != nil {
		dbName = opts.UpstreamSchema
		dbSchema = opts.UpstreamIR
	}
	if dbSchema == nil {
		if name, _, ok := schema.Database(); ok {
			dbName = name
			dbSchema = opts.Dependencies[name]
		}
	}
	if dbSchema == nil && o.Deps.Database != "" {
		dbName = o.Deps.Database
		dbSchema = opts.Dependencies[o.Deps.Database]
	}

	dbTenancy := dbSchema != nil && dbSchema.HasTenancy()
	apiTenancy := schema.Tenancy != nil
	if !dbTenancy && !apiTenancy {
		return
	}

	o.HasTenancy = true
	o.DBHasTenancy = dbTenancy
	o.FailClosedOnUnknownHost = true
	o.TenancyMode = ir.TenancyResolveHost

	if schema.Tenancy != nil {
		if schema.Tenancy.Resolve != "" {
			o.TenancyMode = schema.Tenancy.Resolve
		}
		if schema.Tenancy.FailClosedOnUnknownHost != nil {
			o.FailClosedOnUnknownHost = *schema.Tenancy.FailClosedOnUnknownHost
		}
		o.TenancyIssuerClaim = schema.Tenancy.IssuerClaim
	}
	if o.TenancyMode == ir.TenancyResolveIssuerClaim && o.TenancyIssuerClaim == "" {
		o.TenancyIssuerClaim = "tenant_id"
	}

	if dbSchema != nil {
		if td := dbSchema.TenantTable(); td != nil {
			o.TenantTable = td.Name
			o.TenantTableSQL = sqlutil.TableName(td)
			if td.Tenant != nil && td.Tenant.HostField != "" {
				o.TenantHostField = td.Tenant.HostField
				o.TenantHostColumn = codegen.ToSnakeCase(td.Tenant.HostField)
				for _, fd := range td.Fields {
					if fd.Name == td.Tenant.HostField {
						o.TenantHostColumn = sqlutil.ColumnName(fd)
						break
					}
				}
			}
			for _, fd := range td.Fields {
				if fd.Key {
					o.TenantKeyField = fd.Name
					o.TenantKeyColumn = sqlutil.ColumnName(fd)
					if fd.TypeRef.Name == "Identity.UUID" {
						o.TenantKeyIsUUID = true
					} else if sc := dbSchema.Scalars[fd.TypeRef.Name]; sc != nil && strings.EqualFold(sc.TypeMappings["sql"], "UUID") {
						o.TenantKeyIsUUID = true
					}
					break
				}
			}
			if o.TenantKeyField == "" {
				o.TenantKeyField = "id"
				o.TenantKeyColumn = "id"
				o.TenantKeyIsUUID = true
			}
		}

		// Collect strictly @tenantGlobal tables for PublicDeps.GlobalDB.
		// Never include any @tenantScoped table.
		for _, td := range dbSchema.Types {
			if td == nil || td.Role != ir.RoleDBTable || td.TenantScoped || !td.TenantGlobal {
				continue
			}
			o.TenantGlobalTables = append(o.TenantGlobalTables, TenantGlobalTable{
				TypeName: td.Name,
			})
		}
		slices.SortFunc(o.TenantGlobalTables, func(a, b TenantGlobalTable) int {
			return strings.Compare(a.TypeName, b.TypeName)
		})

		if dbTenancy && dbName != "" && o.Deps.Database == "" {
			o.Deps = DepsInfo{
				Database:  dbName,
				ORMModule: opts.Naming.GoORMModule(dbName),
				Rules:     DeclaresTableBehaviors(dbSchema),
			}
		}
	}
}

// TenancyORMModule returns the Go ORM module path for tenancy helpers, or empty
// when no ORM is linked.
func (o *APIOutput) TenancyORMModule() string {
	if o.IsPublic && o.ORMModule != "" {
		return o.ORMModule
	}
	return o.Deps.ORMModule
}

// ErrorsImportsORM reports whether errors.go imports the ORM package to map
// orm.ErrNoTenantInContext.
func (o *APIOutput) ErrorsImportsORM() bool {
	return o.HasTenancy && o.DBHasTenancy && o.TenancyORMModule() != ""
}

// TenancyModeConst returns the tenancy.Mode constant name for o.TenancyMode.
func (o *APIOutput) TenancyModeConst() string {
	switch o.TenancyMode {
	case ir.TenancyResolvePathPrefix:
		return "ModePathPrefix"
	case ir.TenancyResolveIssuerClaim:
		return "ModeIssuerClaim"
	default:
		return "ModeHost"
	}
}

// TenantHostGoField returns the PascalCase Go field name for TenantHostField.
func (o *APIOutput) TenantHostGoField() string {
	if o.TenantHostField == "" {
		return ""
	}
	return codegen.ToPascalCase(o.TenantHostField)
}

// TenantKeyGoField returns the PascalCase Go field name for TenantKeyField.
func (o *APIOutput) TenantKeyGoField() string {
	if o.TenantKeyField == "" {
		return "Id"
	}
	return codegen.ToPascalCase(o.TenantKeyField)
}

// DefaultTenantLookupFromDB reports whether routes.go can build a default
// tenancy.Middleware directly from Config.DB when Config.TenantMiddleware is nil.
func (o *APIOutput) DefaultTenantLookupFromDB() bool {
	if !o.HasTenancy || !o.DBHasTenancy || o.TenancyORMModule() == "" || o.TenantTable == "" {
		return false
	}
	switch o.TenancyMode {
	case "", ir.TenancyResolveHost:
		return o.TenantHostField != ""
	case ir.TenancyResolvePathPrefix:
		return !o.TenantKeyIsUUID
	default:
		return false
	}
}

// IsPublicNamespace reports whether every endpoint in namespace ns (among the
// implemented endpoints) is declared @publicRoute (#923).
func (o *APIOutput) IsPublicNamespace(ns string) bool {
	if !o.HasTenancy {
		return false
	}
	found := false
	for _, ep := range o.Endpoints {
		if ep.Namespace != ns {
			continue
		}
		found = true
		if !ep.PublicRoute {
			return false
		}
	}
	return found
}

// HasPublicNamespaces reports whether any implemented namespace consists
// exclusively of @publicRoute endpoints in a tenant-enabled API.
func (o *APIOutput) HasPublicNamespaces() bool {
	if !o.HasTenancy {
		return false
	}
	for _, ns := range o.Namespaces {
		if o.IsPublicNamespace(ns) {
			return true
		}
	}
	return false
}

// HasPublicAllowTenantGlobalDB reports whether any @publicRoute endpoint opts
// into allowTenantGlobalDb in a tenant-enabled API (#923).
func (o *APIOutput) HasPublicAllowTenantGlobalDB() bool {
	if !o.HasTenancy {
		return false
	}
	for _, ep := range o.Endpoints {
		if ep.PublicRoute && ep.PublicAllowTenantGlobalDB {
			return true
		}
	}
	for _, ep := range o.TableEndpoints {
		if ep.PublicRoute && ep.PublicAllowTenantGlobalDB {
			return true
		}
	}
	return false
}

// DepsNeedsContext reports whether deps.go needs the standard library context
// import.
func (o *APIOutput) DepsNeedsContext() bool {
	return o.HasBackgroundWork() || o.HasDerivers() || (o.HasTenancy && (len(o.Deps.Buckets) > 0 || len(o.Deps.MemoryStores) > 0))
}

// HasTenantBehaviorWorkers reports whether any behavior worker in o consumes a
// tenant-scoped behavior queue (#923).
func (o *APIOutput) HasTenantBehaviorWorkers() bool {
	for _, w := range o.BehaviorWorkers() {
		if w.Behavior != nil && (w.Behavior.DeadlineTenantScoped || w.Behavior.ChangeTenantScoped || w.Behavior.EventTenantScoped) {
			return true
		}
	}
	return false
}
