package apigen

import (
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// DeclaresAccess reports what per-record access (D156, D180) schema, an
// API's database (nil for none), declares, as its Go ORM serves it: any,
// an @audience, @accessGrants or @accessLog table, whose ORM binds a
// request's caller whole (orm.WithPrincipal); held, an @audience table or
// grants, whose reads keep to the caller; and log, an @accessLog table,
// which each route of an API over it records its calls in.
func DeclaresAccess(schema *ir.Schema) (any, held, log bool) {
	if schema == nil {
		return false, false, false
	}
	held = schema.AccessGrantsTable() != nil || len(schema.AudienceTables()) > 0
	log = schema.AccessLogTable() != nil
	return held || log, held, log
}

// databaseAudiences are the @audience tables of the database the API's
// Deps hold.
func (o *APIOutput) databaseAudiences() []*ir.TypeDef {
	if o.tables == nil || o.Deps.Database == "" {
		return nil
	}
	db := o.tables.dependencies[o.Deps.Database]
	if db == nil {
		return nil
	}
	return db.AudienceTables()
}

// AudienceLevels reports whether an @audience of the API's database lists
// levels (#1324): a write of a row its caller sees may then answer which
// one it lacks (levelRefusal).
func (o *APIOutput) AudienceLevels() bool {
	return slices.ContainsFunc(o.databaseAudiences(), func(td *ir.TypeDef) bool { return len(td.Audience.Levels) > 0 })
}

// AudienceParents reports whether a table of the API's database inherits
// its rows' audience from another row, which a write that names it needs
// its caller to be able to write.
func (o *APIOutput) AudienceParents() bool {
	return slices.ContainsFunc(o.databaseAudiences(), func(td *ir.TypeDef) bool { return td.Audience.InheritFrom != "" })
}

// AudienceMembers reports whether a table of the API's database keeps the
// members' id in its rows' audiences (#1360), which no write may name.
func (o *APIOutput) AudienceMembers() bool {
	return slices.ContainsFunc(o.databaseAudiences(), func(td *ir.TypeDef) bool { return td.Audience.Members() })
}

// SharesByPermission reports whether an @audience of the API's database
// names the permission that lets a caller share a row it does not own
// (#1324), which the ORM asks of the request's caller (callerContext).
func (o *APIOutput) SharesByPermission() bool {
	return slices.ContainsFunc(o.databaseAudiences(), func(td *ir.TypeDef) bool { return td.Audience.SharePermission != "" })
}
