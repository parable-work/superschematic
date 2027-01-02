package verify

import (
	"regexp"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// filterName is the form of a path's name (#811): a member of the SDKs'
// typed filter and of each runtime's, so an identifier.
var filterName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// filterPaths is what checkFilter reads a filter's paths against: the API's
// database as the table operations model it, read once for the schema, or
// the reason it has none.
type filterPaths struct {
	read    bool
	db      *tableDatabase
	problem string
}

// database is the API's database, read on the first path.
func (p *filterPaths) database(schema *ir.Schema, in Input) (*tableDatabase, string) {
	if p.read {
		return p.db, p.problem
	}
	p.read = true
	name, _, ok := schema.Database()
	switch {
	case !ok:
		p.problem = "and " + schema.Name + " connects to no database whose tables a path steps through: set its authDb, or give it one DB dependency"
	case in.Database == nil:
		p.problem = "and the loader could not read " + name + ", the API's database, whose tables a path steps through"
	default:
		db := &tableDatabase{name: name, schema: in.Database}
		if err := db.model(); err != nil {
			p.problem = "and reading the tables of " + name + ", the API's database: " + err.Error()
		} else {
			p.db = db
		}
	}
	return p.db, p.problem
}

// filterPathField holds one of a filter's paths (#811) to the item's table
// and answers the kind, the operators and the type of one value of the
// field it ends at, or the reason it takes none, worded to follow "names
// <name>, ". The item is a @source view of a table of the API's database,
// since the path is that table's. The path is a row rule's (D156): each
// step a to-one or a one-to-many relation of the table the step before
// reached, then a field of the last, by its name or a to-one relation's
// key (<field>Id), which holds one value a filter compares, as
// FilterFieldKind classifies a field of the item. The field takes isNull
// when a row may reach no value through the path: through a one-to-many
// relation or a to-one one that may find no row, or a field that may be
// null.
func filterPathField(schema *ir.Schema, in Input, paths *filterPaths, item *ir.TypeDef, field *ir.FilterField) (kind string, operators []string, ref ir.TypeRef, problem string) {
	if !filterName.MatchString(field.Name) {
		return "", nil, ref, "which is no name a filter's member can have; a path's name is an identifier"
	}
	if item.Source == nil {
		return "", nil, ref, "the path " + field.Path + ", and " + item.Name + " is no @source view: only a list of a table's view takes a path, which steps through the table's relations"
	}
	db, why := paths.database(schema, in)
	if db == nil {
		return "", nil, ref, "the path " + field.Path + ", " + why
	}
	service, table := ir.SplitSourceTarget(item.Source.Target)
	if service != db.name {
		return "", nil, ref, "the path " + field.Path + ", and " + item.Name + " is a view of " + item.Source.Target + ", not of a table of " + db.name + ", the API's database"
	}
	start := db.tables[table]
	if start == nil {
		return "", nil, ref, "the path " + field.Path + ", and " + item.Name + " is a view of " + table + ", which is no table of " + db.name + " with relations a path steps through"
	}
	steps, last := field.PathSteps()
	if len(steps) == 0 {
		return "", nil, ref, "the path " + field.Path + ", which steps through no relation; name the item's own field among FilterBy's fields"
	}
	end, problem := stepRelations(db, start, db.schema.Types[table], steps, true)
	if problem != "" {
		return "", nil, ref, "the path " + field.Path + ", " + problem
	}
	view := &tableView{source: end.source, model: end.model}
	c := view.column(last)
	at := end.model.Type
	switch {
	case c == nil || c.Def == nil || end.source == nil:
		return "", nil, ref, "the path " + field.Path + ", which ends at " + last + ", no field of " + at + "; a path ends at a field a filter compares, or a to-one relation's key (<field>Id)"
	case c.Secret || c.Internal:
		return "", nil, ref, "the path " + field.Path + ", which ends at " + at + "." + last + ", which no read shows"
	case c.Encrypted:
		return "", nil, ref, "the path " + field.Path + ", which ends at " + at + "." + last + ", which is Encrypted: its column holds ciphertext, which no filter compares"
	case c.Field == sqlutil.AuditDeletedAt || c.Field == sqlutil.AuditDeletedBy:
		return "", nil, ref, "the path " + field.Path + ", which ends at " + at + "." + last + ", which says a row is deleted, and a path reaches no deleted row to compare it on"
	case c.Filter == sqlutil.FilterNone:
		return "", nil, ref, "the path " + field.Path + ", which ends at " + at + "." + last + ", which the repository of " + at + " keeps no filter on"
	}
	declaring, declared := end.source, c.Def
	if c.Relation != "" {
		// A to-one relation's key filters as the target's key does.
		target := db.tables[c.Relation]
		key := (*sqlutil.ColumnModel)(nil)
		if target != nil {
			key = target.KeyColumn()
		}
		if key == nil || key.Def == nil || db.schema.Types[c.Relation] == nil {
			return "", nil, ref, "the path " + field.Path + ", which ends at " + at + "." + last + ", the key of a relation to " + c.Relation + ", which has no key a filter compares"
		}
		declaring, declared = db.schema.Types[c.Relation], key.Def
	}
	kind, problem = FilterFieldKind(schema, db.schema, in, declaring, declared)
	if problem != "" {
		return "", nil, ref, "the path " + field.Path + ", which ends at " + at + "." + last + ", " + problem
	}
	name := declared.TypeRef.Name
	if kind == ir.FilterKindEnum && schema.Enums[name] == nil && in.ExternalEnums[name] == nil && !importedType(schema, name) {
		return "", nil, ref, "the path " + field.Path + ", which ends at " + at + "." + last + ", which holds " + name + ", an enum " + schema.Name + " does not import; import it from " + db.name
	}
	if def := db.schema.Scalars[name]; def != nil && schema.Scalars[name] == nil {
		// The API's types read a value of the field as its own: the
		// scalar is the database's.
		copied := *def
		if schema.Scalars == nil {
			schema.Scalars = map[string]*ir.ScalarDef{}
		}
		schema.Scalars[name] = &copied
	}
	nullable := end.optional || !c.Required
	return kind, ir.FilterOperators(kind, nullable), ir.TypeRef{Name: name}, ""
}
