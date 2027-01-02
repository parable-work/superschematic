package verify

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// checkTableOperations holds each @tableOperation (D106) to its table and
// fills what the decorator leaves unsaid, in every form. The operation is
// an ordinary declaration: its route, guards, arguments and result are
// what it writes. What this pass decides is whether a handler the build
// writes can serve it:
//
//   - the API has a database (ir.Schema.Database), and the method's views,
//     its result and its body, are the API's own @source views of one
//     table of it; a read and a list may read a projection with a key in
//     the table's place (D90);
//   - the HTTP method and shape name one of the kinds
//     (ir.TableOperationKinds), and the message says what was found when
//     they name none; a PUT without member is refused; a PUT or DELETE with
//     member adds to or removes from a native UUID-like ID-list column (#814);
//   - the route's path parameters are the table's key and the keys of its
//     to-one relations, which hold the row to its parents; every other
//     argument is the body, a list's SortBy or its SearchQuery;
//   - nothing is served that a view does not list: a view with a @virtual
//     field has no implementation to fill it; a @computed field (#812) is
//     read through the behaviors' core as the caller, once per row, and a
//     list whose page may hold more than 100 rows draws a warning;
//   - a create's body sets only columns a caller may set and every column
//     the table requires; an update's members are all optional;
//   - a restore (#1360), a POST whose path holds the key and ends in
//     /restore, is of a table that keeps its deleted rows, and its body,
//     when it takes one, is an update's; so is the table of a list of the
//     deleted rows (deleted: true);
//   - a list is @paginated, sorts by columns the repositories sort by, and
//     searches a table with search fields;
//   - no guard asks an implementation to run: @requireOwnership and
//     @manualRouteRegistration fail the load;
//   - a row rule (D108) names members of the row that hold a subject, on a
//     route that requires a caller, and a create's body carries none of
//     the members the rule sets to the caller.
//
// It writes TableOperation's Kind, Database, Type, Projection, Key,
// Parents and Input, and keeps the row rule the decorator wrote, By and
// OverridePermission. A data form that wrote one of the first otherwise
// is refused, since what an operation does is its declaration's to say.
func checkTableOperations(schema *ir.Schema, in Input, r *Result) {
	type marked struct {
		set *ir.OperationSet
		op  *ir.FieldDef
	}
	var ops []marked
	policy := in.registry().ToolInvocationPolicy()
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		hasTableOp := false
		for _, op := range set.Operations {
			if op != nil && op.TableOperation != nil {
				ops = append(ops, marked{set, op})
				hasTableOp = true
			}
		}
		if set.MCP != nil {
			checkOperationSetMCP(set, hasTableOp, policy, r)
		}
	}
	if len(ops) == 0 {
		return
	}
	first := ops[0].set.Name + "." + ops[0].op.Name
	if kind, _ := in.registry().Kind(string(schema.Kind)); schema.Kind != ir.SchemaKindAPI || kind.SourceProjectionRole == "" {
		r.errorOn(first, "", "%s: @tableOperation serves a table of an API's database, and %s is a %s schema", first, schema.Name, schema.Kind)
		return
	}
	dbName, _, ok := schema.Database()
	if !ok {
		deps := 0
		for _, dep := range schema.Dependencies {
			if dep.Kind == ir.SchemaKindDB {
				deps++
			}
		}
		if deps > 1 {
			r.errorOn(first, "", "%s: @tableOperation reads and writes a table of the API's database, and %s names %d DB dependencies and no authDb: set its authDb to the one that declares the table", first, schema.Name, deps)
		} else {
			r.errorOn(first, "", "%s: @tableOperation reads and writes a table of the API's database, and %s connects to none: set its authDb, or give it one DB dependency, the DB service that declares the table", first, schema.Name)
		}
		return
	}
	if in.Database == nil {
		r.errorOn(first, "", "%s: @tableOperation reads and writes a table of %s, the API's database, which the loader could not read", first, dbName)
		return
	}
	db := &tableDatabase{name: dbName, schema: in.Database}
	if err := db.model(); err != nil {
		r.errorOn(first, "", "%s: reading the tables of %s, the API's database: %v", first, dbName, err)
		return
	}
	checkTableCreateBehaviors(schema, in, r)
	reg := in.registry()
	for _, m := range ops {
		checkTableOperation(schema, db, in, reg, m.set, m.op, r)
	}
	// Each operation the loader filled documents itself (D111).
	documentTableOperations(schema, in.registry().ToolInvocationPolicy())
	// The one-row operations of an importer's worker (#820), which no route
	// serves.
	for _, set := range schema.Importers() {
		for _, op := range set.Importer.Rows.Tables() {
			checkTableOperation(schema, db, in, reg, set, op, r)
		}
	}
}

// CheckTableOperations is the @tableOperation part of Run on its own, for
// a caller that needs only its findings.
func CheckTableOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkTableOperations(schema, in, r)
	return r
}

// tableDatabase is the API's database as the table operations read it:
// its tables and its keyed projections, modelled as the ORMs model them.
type tableDatabase struct {
	name   string
	schema *ir.Schema
	tables map[string]*sqlutil.TableModel
	views  map[string]*sqlutil.TableModel
}

func (d *tableDatabase) model() error {
	tables, err := sqlutil.TablesOf(d.schema, nil)
	if err != nil {
		return err
	}
	views, err := sqlutil.ViewsOf(d.schema, nil)
	if err != nil {
		return err
	}
	d.tables = make(map[string]*sqlutil.TableModel, len(tables))
	for i := range tables {
		d.tables[tables[i].Type] = &tables[i]
	}
	d.views = make(map[string]*sqlutil.TableModel, len(views))
	for i := range views {
		d.views[views[i].Type] = &views[i]
	}
	return nil
}

// pathParameter matches one {name} of a route's path.
var pathParameter = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// tableView is a view an operation names, held to its table: the view,
// the table or projection it is @source of, and that one's model.
type tableView struct {
	view       *ir.TypeDef
	source     *ir.TypeDef
	model      *sqlutil.TableModel
	projection bool
}

// column finds the column a view's field reads or sets: the column of the
// field's own name, or a to-one relation's, for its key (assigneeId).
func (v *tableView) column(field string) *sqlutil.ColumnModel {
	for i := range v.model.Columns {
		c := &v.model.Columns[i]
		if (c.Relation == "" && c.Field == field) || (c.Relation != "" && c.Field+"Id" == field) {
			return c
		}
	}
	return nil
}

// subjectColumn finds the column field names on v: an own field, a to-one
// relation's key member (<field>Id), and when allowRelationField is true,
// a to-one relation's field name itself (#808).
func (v *tableView) subjectColumn(field string, allowRelationField bool) *sqlutil.ColumnModel {
	if c := v.column(field); c != nil {
		return c
	}
	if allowRelationField {
		for i := range v.model.Columns {
			c := &v.model.Columns[i]
			if c.Relation != "" && c.Field == field {
				return c
			}
		}
	}
	return nil
}

// viewOf holds a type an operation names to a table of the database: one
// of the API's own types, @source of a table, or of a projection with a
// key. what says which view it is, for the message: "result" or "body".
func viewOf(schema *ir.Schema, db *tableDatabase, owner, what, typeName string, r *Result) (*tableView, bool) {
	td := schema.Types[typeName]
	if td == nil {
		td = schema.Inputs[typeName]
	}
	if td == nil {
		r.errorOn(owner, "", "%s: its %s is %s, which is no type of %s; @tableOperation serves @source views of a table of %s", owner, what, typeName, schema.Name, db.name)
		return nil, false
	}
	if td.Source == nil {
		r.errorOn(owner, "", "%s: its %s %s is a plain type; @tableOperation reads and writes @source views of a table of %s, and writes no handler for anything else", owner, what, td.Name, db.name)
		return nil, false
	}
	service, name := splitTarget(td.Source.Target)
	if service != db.name {
		from := service
		if from == "" {
			from = schema.Name
		}
		r.errorOn(owner, "", "%s: its %s %s is @source(%s), a type of %s, not of %s, the API's database (its authDb, or its one DB dependency)", owner, what, td.Name, name, from, db.name)
		return nil, false
	}
	source := db.schema.Types[name]
	if source == nil {
		r.errorOn(owner, "", "%s: its %s %s is @source(%s), which %s does not declare", owner, what, td.Name, name, db.name)
		return nil, false
	}
	view := &tableView{view: td, source: source}
	switch {
	case source.Projection != nil:
		view.projection = true
		view.model = db.views[name]
		if view.model == nil {
			r.errorOn(owner, "", "%s: its %s %s is @source(%s), a projection with no key: it reads neither its source's key nor one column it collapses by, so it has no repository to read it through", owner, what, td.Name, name)
			return nil, false
		}
	default:
		view.model = db.tables[name]
		if view.model == nil {
			r.errorOn(owner, "", "%s: its %s %s is @source(%s), which is no table of %s with a repository", owner, what, td.Name, name, db.name)
			return nil, false
		}
	}
	return view, true
}

// checkTableOperation is checkTableOperations for one operation.
func checkTableOperation(schema *ir.Schema, db *tableDatabase, in Input, reg *registry.Registry, set *ir.OperationSet, op *ir.FieldDef, r *Result) {
	variantUnion := func(name string) *ir.UnionDef {
		if u := schema.Unions[name]; u.IsVariant() {
			return u
		}
		if db != nil && db.schema != nil {
			if u := db.schema.Unions[name]; u.IsVariant() {
				return u
			}
		}
		if u := in.ExternalUnions[name]; u.IsVariant() {
			return u
		}
		for _, depName := range sortedTypeNames(in.DependencySchemas) {
			if dep := in.DependencySchemas[depName]; dep != nil {
				if u := dep.Unions[name]; u.IsVariant() {
					return u
				}
			}
		}
		return nil
	}
	owner := set.Name + "." + op.Name
	failed := len(r.Errors)

	switch {
	case op.RequireOwnership:
		r.errorOn(owner, "", "%s: @requireOwnership asks the implementation to check what the caller owns, and a @tableOperation has none: name the row's members that hold who it is for in @tableOperation({ by: [...] }) (D108), or write the operation by hand", owner)
	case op.ManualRouteRegistration:
		r.errorOn(owner, "", "%s: @manualRouteRegistration hands the route to a handler of yours, and @tableOperation to one the build writes: an operation takes one of them", owner)
	case op.Webhook:
		r.errorOn(owner, "", "%s: @webhook marks an operation a third party calls with its own payload; a @tableOperation's body is a view of its table", owner)
	}
	if op.TypeRef.IsMap || op.TypeRef.IsArrayOfArrays || op.FileDownload != nil {
		r.errorOn(owner, "", "%s: a @tableOperation answers one @source view of its table, or a list of them", owner)
		return
	}
	result, ok := viewOf(schema, db, owner, "result", op.TypeRef.Name, r)
	if !ok {
		return
	}

	// The arguments: the path's, the body, and a list's sort and search.
	inPath := map[string]bool{}
	for _, match := range pathParameter.FindAllStringSubmatch(op.RestPath, -1) {
		inPath[match[1]] = true
	}
	var path, body, query []*ir.ArgumentDef
	var sortArg, search *ir.ArgumentDef
	for _, arg := range op.Arguments {
		switch {
		case arg == nil:
		case arg.Sort != nil:
			sortArg = arg
		case arg.Search:
			search = arg
		case arg.IsQuery:
			query = append(query, arg)
		case inPath[arg.Name]:
			path = append(path, arg)
		default:
			body = append(body, arg)
		}
	}

	key := result.model.KeyField
	var keyArg *ir.ArgumentDef
	for _, arg := range path {
		if arg.Name == key {
			keyArg = arg
		}
	}
	method := strings.ToUpper(op.HTTPMethod)
	list := op.TypeRef.IsArray
	member := op.TableOperation.Member
	if member == "" {
		if op.TableOperation.Of != "" {
			r.errorOn(owner, "", "%s: its @tableOperation names of %q without member; of applies only to a member-list PUT or DELETE", owner, op.TableOperation.Of)
		}
		if op.TableOperation.Max != 0 {
			r.errorOn(owner, "", "%s: its @tableOperation names max %d without member; max applies only to a member-list PUT", owner, op.TableOperation.Max)
		}
	}
	kind := ""
	switch method {
	case "GET":
		if member != "" {
			r.errorOn(owner, "", "%s: @tableOperation({ member: %q }) adds or removes a member of an ID list on PUT or DELETE, not GET", owner, member)
			break
		}
		switch {
		case !list && keyArg != nil:
			kind = ir.TableOperationRead
		case list && keyArg == nil:
			kind = ir.TableOperationList
		case list:
			r.errorOn(owner, "", "%s: a GET whose result is a list of views lists the rows of %s, and its path holds {%s}, one row's key; a GET that reads one row answers one %s", owner, result.source.Name, key, result.view.Name)
		default:
			r.errorOn(owner, "", "%s: a GET whose result is one view reads a row of %s, and its path holds no {%s}, the table's key; a GET that lists rows answers %s[]", owner, result.source.Name, key, result.view.Name)
		}
	case "POST":
		if member != "" {
			r.errorOn(owner, "", "%s: @tableOperation({ member: %q }) adds or removes a member of an ID list on PUT or DELETE, not POST", owner, member)
			break
		}
		switch {
		case list:
			r.errorOn(owner, "", "%s: a POST creates a row of %s and answers its view, not a list", owner, result.source.Name)
		case keyArg != nil && inPath[ir.TableOperationInto] && result.source.Mergeable:
			// A merge (D147): the row of the key folded into the row of
			// {into}.
			kind = ir.TableOperationMerge
		case keyArg != nil && lastSegment(op.RestPath) == ir.TableOperationRestoreSegment:
			// A restore (#1360): the soft-deleted row of the key, live again.
			kind = ir.TableOperationRestore
		case keyArg != nil:
			r.errorOn(owner, "", "%s: a POST creates a row of %s, and its path holds {%s}, a row's key; an update of that row is a PATCH, and a restore of it a POST whose path ends in /%s", owner, result.source.Name, key, ir.TableOperationRestoreSegment)
		default:
			kind = ir.TableOperationCreate
		}
	case "PATCH":
		if member != "" {
			r.errorOn(owner, "", "%s: @tableOperation({ member: %q }) adds or removes a member of an ID list on PUT or DELETE, not PATCH", owner, member)
			break
		}
		switch {
		case list:
			r.errorOn(owner, "", "%s: a PATCH updates a row of %s and answers its view, not a list", owner, result.source.Name)
		case keyArg == nil:
			r.errorOn(owner, "", "%s: a PATCH updates a row of %s, and its path holds no {%s}, the table's key", owner, result.source.Name, key)
		default:
			kind = ir.TableOperationUpdate
		}
	case "PUT":
		if member == "" {
			switch {
			case list:
				r.errorOn(owner, "", "%s: a PUT upserts a row of %s and answers its view, not a list", owner, result.source.Name)
			case keyArg == nil:
				r.errorOn(owner, "", "%s: a PUT upserts a row of %s, and its path holds no {%s}, the table's key", owner, result.source.Name, key)
			default:
				kind = ir.TableOperationUpsert
			}
			break
		}
		switch {
		case list:
			r.errorOn(owner, "", "%s: a PUT with member %q adds to %s.%s and answers its view, not a list", owner, member, result.source.Name, member)
		case keyArg == nil:
			r.errorOn(owner, "", "%s: a PUT with member %q adds to %s.%s, and its path holds no {%s}, the table's key", owner, member, result.source.Name, member, key)
		default:
			kind = ir.TableOperationAdd
		}
	case "DELETE":
		if member != "" {
			switch {
			case list:
				r.errorOn(owner, "", "%s: a DELETE with member %q removes from %s.%s and answers its view, not a list", owner, member, result.source.Name, member)
			case keyArg == nil:
				r.errorOn(owner, "", "%s: a DELETE with member %q removes from %s.%s, and its path holds no {%s}, the table's key", owner, member, result.source.Name, member, key)
			default:
				kind = ir.TableOperationRemove
			}
			break
		}
		switch {
		case list:
			r.errorOn(owner, "", "%s: a DELETE deletes a row of %s and answers its view as it was, not a list", owner, result.source.Name)
		case keyArg == nil:
			r.errorOn(owner, "", "%s: a DELETE deletes a row of %s, and its path holds no {%s}, the table's key", owner, result.source.Name, key)
		default:
			kind = ir.TableOperationDelete
		}
	default:
		r.errorOn(owner, "", "%s: a @tableOperation is a GET, a POST, a PATCH, a PUT or a DELETE, and this is a %s", owner, method)
	}
	if kind == "" {
		return
	}
	writes := kind != ir.TableOperationRead && kind != ir.TableOperationList
	if !op.Required {
		holds := "live"
		if kind == ir.TableOperationRestore {
			holds = "deleted"
		}
		r.errorOn(owner, "", "%s: its result is Nullable; a %s answers the row's view, and 404 when the key holds no %s row", owner, kind, holds)
	}
	if result.projection && writes {
		r.errorOn(owner, "", "%s: its result %s is @source(%s), a projection, which is read-only; a %s writes a table", owner, result.view.Name, result.source.Name, kind)
		return
	}
	if result.source.ReleasedOf != "" && writes {
		// A graph's Release owns a released table's rows (D139).
		r.errorOn(owner, "", "%s: its result %s is @source(%s), the released rows of %s, which the graph's release writes; a @tableOperation reads and lists them, and a %s would be overwritten", owner, result.view.Name, result.source.Name, result.source.ReleasedOf, kind)
		return
	}
	if result.source.Origin == ir.OriginVersionGraph && writes {
		// The graph's engine owns the rows of the tables it generates: a
		// ref's version fences every write through it, and a commit and
		// its patches are written once (#1031).
		r.errorOn(owner, "", "%s: its result %s is @source(%s), a table a version graph generates, which the graph's operations write; a @tableOperation reads and lists its rows, and a %s would write past the graph", owner, result.view.Name, result.source.Name, kind)
		return
	}
	if result.source.IsAppendOnlyAudit() && (kind == ir.TableOperationUpdate || kind == ir.TableOperationUpsert || kind == ir.TableOperationDelete || kind == ir.TableOperationAdd || kind == ir.TableOperationRemove || kind == ir.TableOperationMerge || kind == ir.TableOperationRestore) {
		r.errorOn(owner, "", "%s: its result %s is @source(%s), an append-only audit table (#925); @tableOperation %s is refused because audit chain rows cannot be updated or deleted", owner, result.view.Name, result.source.Name, kind)
		return
	}

	if kind == ir.TableOperationRestore && !result.model.SoftDelete {
		r.errorOn(owner, "", "%s: a restore brings back a row a delete kept, and %s has no deletedAt: a delete removes its rows, and none is left to restore", owner, result.source.Name)
		return
	}
	if (kind == ir.TableOperationDelete || kind == ir.TableOperationRestore) && len(op.TableOperation.By) > 0 && result.model.SoftDelete && implementsTree(result.source) {
		// The rule is asked of the row the route names; Tree's delete and
		// restore write the rows below it too (#1360).
		r.errorOn(owner, "", "%s: by names who may %s the row of its key, and Tree's %s of a %s takes the rows below it, which the rule is not asked of; hold the rows with @audience, whose reach every row a tree's delete takes is held to, or leave by out", owner, kind, kind, result.source.Name)
		return
	}
	if op.TableOperation.Deleted {
		checkDeletedList(owner, kind, result, r)
	}

	isMemberOp := kind == ir.TableOperationAdd || kind == ir.TableOperationRemove
	var memberCol *sqlutil.ColumnModel
	if isMemberOp {
		if op.TableOperation.Of != "" && op.TableOperation.Of != ir.TableOperationOfCaller {
			r.errorOn(owner, "", "%s: its @tableOperation names of %q; of must be %q", owner, op.TableOperation.Of, ir.TableOperationOfCaller)
		}
		if op.TableOperation.Max < 0 {
			r.errorOn(owner, "", "%s: its @tableOperation names max %d; max must be a positive whole number", owner, op.TableOperation.Max)
		} else if kind == ir.TableOperationRemove && op.TableOperation.Max > 0 {
			r.errorOn(owner, "", "%s: max applies only to an add (PUT) @tableOperation, not a remove (DELETE)", owner)
		}
		memberCol = checkMemberColumn(owner, result, member, r)
	}

	// A membership's tenant (#1123): an operation over the @tenantMembers
	// table takes it from the request, as the tenancy step resolved it, and
	// neither its path nor its body may name one.
	tenantMember := tenantMemberOf(result)
	tenantSets := map[string]bool{}
	if tenantMember != "" {
		tenantSets[tenantMember] = true
		if !schema.HasTenancy() {
			r.errorOn(owner, "", "%s: its result %s is @source(%s), the memberships of a tenant, and %s resolves no tenant: an operation over the members table keeps to the request's tenant; give the API tenancy: { resolve: ... } in its config", owner, result.view.Name, result.source.Name, schema.Name)
		}
	}

	// The path: the key, optional {member} for add/remove (#814), and the keys of the table's to-one relations.
	var parents []ir.TableOperationParent
	parentOf := map[string]bool{}
	var memberArg *ir.ArgumentDef
	for _, arg := range path {
		if arg == keyArg || (kind == ir.TableOperationMerge && arg.Name == ir.TableOperationInto) {
			if column := result.column(key); column != nil && column.Def != nil && column.Def.TypeRef.Name != arg.TypeRef.Name {
				r.errorOn(owner, "", "%s: path parameter %s holds %s, and %s's key %s holds %s", owner, arg.Name, typeLabel(arg.TypeRef), result.source.Name, key, column.Def.TypeRef.Name)
			}
			continue
		}
		if isMemberOp && arg.Name == ir.TableOperationMemberParam {
			memberArg = arg
			continue
		}
		column := result.column(arg.Name)
		if column == nil || column.Relation == "" {
			r.errorOn(owner, "", "%s: path parameter %s names neither %s's key, %s, nor the key of one of its relations (%s); a path's parameter holds the row to its parent, and nothing says what %s compares", owner, arg.Name, result.source.Name, key, relationKeys(result.model), arg.Name)
			continue
		}
		if tenantSets[arg.Name] {
			r.errorOn(owner, "", "%s: path parameter %s names the tenant of a membership of %s, which is the request's tenant: a request may not name another; take %s out of the path", owner, arg.Name, result.source.Name, arg.Name)
			continue
		}
		if !ir.RelationKeyFits(db.schema.Types[column.Relation], &ir.FieldDef{Name: arg.Name, TypeRef: arg.TypeRef}) {
			r.errorOn(owner, "", "%s: path parameter %s holds %s, which is not the type of %s's key, the row %s.%s relates to", owner, arg.Name, typeLabel(arg.TypeRef), column.Relation, result.source.Name, column.Field)
			continue
		}
		parents = append(parents, ir.TableOperationParent{Param: arg.Name, Relation: column.Field})
		parentOf[arg.Name] = true
	}
	if isMemberOp {
		switch op.TableOperation.Of {
		case ir.TableOperationOfCaller:
			if inPath[ir.TableOperationMemberParam] || memberArg != nil {
				r.errorOn(owner, "", "%s: of %q operates on the caller's subject, so its path must not hold {%s}", owner, ir.TableOperationOfCaller, ir.TableOperationMemberParam)
			}
			if !op.HasUserClause() {
				r.errorOn(owner, "", "%s: of %q operates on the caller's subject, and the route admits a request with none; guard it with @auth or @requirePermission, or put it in an Authenticated set", owner, ir.TableOperationOfCaller)
			}
		case "":
			if memberArg == nil {
				if inPath[ir.TableOperationMemberParam] {
					r.errorOn(owner, "", "%s: its path holds {%s}, and the operation takes no argument %s", owner, ir.TableOperationMemberParam, ir.TableOperationMemberParam)
				} else {
					r.errorOn(owner, "", "%s: a %s on %s.%s without of: %q requires path parameter {%s}", owner, kind, result.source.Name, member, ir.TableOperationOfCaller, ir.TableOperationMemberParam)
				}
			} else if memberCol != nil && memberCol.Def != nil {
				if !memberArg.Required || memberArg.TypeRef.IsArray || memberArg.TypeRef.IsArrayOfArrays || memberArg.TypeRef.IsMap || memberArg.TypeRef.Name != memberCol.Def.TypeRef.Name {
					got := typeLabel(memberArg.TypeRef)
					if !memberArg.Required {
						got = "Nullable<" + got + ">"
					}
					r.errorOn(owner, "", "%s: path parameter %s holds %s, and %s.%s holds elements of %s", owner, memberArg.Name, got, result.source.Name, memberCol.Field, memberCol.Def.TypeRef.Name)
				}
			}
		}
	}
	if kind == ir.TableOperationCreate && keyArg == nil && inPath[key] {
		r.errorOn(owner, "", "%s: its path holds {%s}, and the operation takes no argument %s", owner, key, key)
	}

	// The other arguments.
	for _, arg := range query {
		if kind == ir.TableOperationList {
			r.errorOn(owner, "", "%s: argument %s is a QueryParam, and nothing says what a generated list compares it with; filter by a field with FilterBy, or write the list by hand", owner, arg.Name)
		} else {
			r.errorOn(owner, "", "%s: argument %s is a QueryParam, which a generated %s reads nothing from", owner, arg.Name, kind)
		}
	}
	if kind != ir.TableOperationList {
		if sortArg != nil {
			r.errorOn(owner, "", "%s: argument %s is a SortBy, which orders a list; a %s has none", owner, sortArg.Name, kind)
		}
		if search != nil {
			r.errorOn(owner, "", "%s: argument %s is a SearchQuery, which searches a list; a %s has none", owner, search.Name, kind)
		}
		if op.Filter != nil {
			r.errorOn(owner, "", "%s: argument %s is a FilterBy, which filters a list; a %s has none", owner, op.Filter.Argument, kind)
		}
	}

	includes := checkResultView(owner, schema, db, result, variantUnion, map[string]bool{result.view.Name: true}, r)
	if kind == ir.TableOperationMerge && (len(op.TableOperation.By) > 0 || len(parents) > 0) {
		// A merge reaches both rows, which no row rule or parent holds to
		// one caller or one parent (D147).
		r.errorOn(owner, "", "%s: a merge folds a row of %s into another, both by their keys alone; it takes no row rule (by) and no parent in its path: write it by hand to hold either", owner, result.source.Name)
	}
	callerSets := checkRowRule(owner, kind, op, db, result, key, parentOf, r)

	var input *tableView
	inputName := ""
	var starts []string
	var behaviors []string
	switch {
	case kind == ir.TableOperationCreate, kind == ir.TableOperationUpdate, kind == ir.TableOperationUpsert,
		kind == ir.TableOperationRestore && len(body) > 0:
		if len(body) != 1 {
			names := make([]string, len(body))
			for i, arg := range body {
				names[i] = arg.Name
			}
			found := "none"
			if len(names) > 0 {
				found = strings.Join(names, ", ")
			}
			r.errorOn(owner, "", "%s: a %s takes one body argument, a @source view of %s, beside its path's parameters, and this takes %s", owner, kind, result.source.Name, found)
			break
		}
		arg := body[0]
		if arg.TypeRef.IsArray || arg.TypeRef.IsMap || !arg.Required {
			r.errorOn(owner, "", "%s: body argument %s holds %s; a %s takes one required view of %s", owner, arg.Name, typeLabel(arg.TypeRef), kind, result.source.Name)
			break
		}
		view, ok := viewOf(schema, db, owner, "body", arg.TypeRef.Name, r)
		if !ok {
			break
		}
		if view.source != result.source {
			r.errorOn(owner, "", "%s: its body %s is @source(%s) and its result %s is @source(%s); a @tableOperation reads and writes one table", owner, view.view.Name, view.source.Name, result.view.Name, result.source.Name)
			break
		}
		input, inputName = view, arg.Name
		var hasBehaviors bool
		starts, hasBehaviors = checkBodyView(owner, kind, input, variantUnion, parentOf, callerSets, tenantSets, r)
		if kind == ir.TableOperationCreate && hasBehaviors {
			behaviors = behaviorops.CreateBehaviorMembers(input.source, reg)
		}
	default:
		for _, arg := range body {
			if method == "GET" {
				r.errorOn(owner, "", "%s: argument %s is neither in the path nor a SortBy, a SearchQuery or a FilterBy; a generated %s reads nothing else", owner, arg.Name, kind)
			} else {
				r.errorOn(owner, "", "%s: argument %s is a body argument, and a %s takes none", owner, arg.Name, kind)
			}
		}
	}

	if kind == ir.TableOperationList {
		checkListOperation(owner, op, result, sortArg, search, r)
	}

	filled := &ir.TableOperation{
		Kind: kind, Database: db.name, Type: result.source.Name, Projection: result.projection,
		Parents: parents, Tenant: tenantMember, Fixed: op.TableOperation.Fixed, Own: op.TableOperation.Own, Input: inputName,
		By: op.TableOperation.By, OverridePermission: op.TableOperation.OverridePermission,
		Starts: starts, Behaviors: behaviors,
		Member: op.TableOperation.Member, Of: op.TableOperation.Of, Max: op.TableOperation.Max,
		Batch: op.TableOperation.Batch, Export: op.TableOperation.Export, Deleted: op.TableOperation.Deleted,
		Include: includes,
	}
	if keyArg != nil {
		filled.Key = key
	}
	if (kind == ir.TableOperationRead || kind == ir.TableOperationList) && result.source != nil {
		if modCfg, ok := result.source.ModerationConfig(); ok {
			filled.Tombstone = &ir.ModerationTombstone{
				Field:               modCfg.TombstoneField,
				ModeratorPermission: modCfg.ModeratorPermission,
			}
		}
	}
	if written := op.TableOperation; len(r.Errors) == failed && !tableOperationUnsaid(written) && !tableOperationsEqual(written, filled) {
		r.errorOn(owner, "", "%s: its tableOperation says %s, and its declaration makes it %s; leave the members out, the loader fills them", owner, describeTableOperation(written), describeTableOperation(filled))
	}
	if len(r.Errors) == failed {
		op.TableOperation = filled
	}
}

// lastSegment is the last segment of a route's path: restore, of
// folders/{id}/restore.
func lastSegment(path string) string {
	path = strings.TrimRight(path, "/")
	return path[strings.LastIndex(path, "/")+1:]
}

// checkDeletedList holds @tableOperation({ deleted: true }) (#1360) to a
// list of a table whose deletes keep the row. A projection shows its
// table's live rows, and a released table keeps no deleted ones: the
// repositories of neither have a list of them.
func checkDeletedList(owner, kind string, result *tableView, r *Result) {
	switch {
	case kind != ir.TableOperationList:
		r.errorOn(owner, "", "%s: deleted lists the soft-deleted rows of a table, and this is a %s; leave deleted out", owner, kind)
	case result.projection:
		r.errorOn(owner, "", "%s: deleted lists the soft-deleted rows of a table, and its result %s is @source(%s), a projection, which shows the live rows of the table it projects; list the table", owner, result.view.Name, result.source.Name)
	case result.source.ReleasedOf != "" || !result.model.SoftDelete:
		r.errorOn(owner, "", "%s: deleted lists the rows a delete kept, and %s has no deletedAt: a delete removes its rows; leave deleted out", owner, result.source.Name)
	}
}

// implementsTree reports whether the table's rows are a Tree.
func implementsTree(td *ir.TypeDef) bool {
	return slices.ContainsFunc(td.ImplementsBehaviors(), func(use ir.BehaviorRef) bool { return use.Name == treeBehavior })
}

// checkMemberColumn holds a member-list add/remove @tableOperation's member
// target to a writeable native UUID-like ID-list column on the table (#814).
func checkMemberColumn(owner string, result *tableView, member string, r *Result) *sqlutil.ColumnModel {
	col := result.column(member)
	if col == nil {
		r.errorOn(owner, "", "%s: member %q is no column of %s", owner, member, result.source.Name)
		return nil
	}
	if col.Relation != "" {
		r.errorOn(owner, "", "%s: member %q names a relation of %s, not an ID-list column", owner, member, result.source.Name)
		return nil
	}
	_, anchors := result.source.FieldBehavior(col.Field)
	switch {
	case col.Field == ir.EffectiveAudienceField:
		r.errorOn(owner, "", "%s: member %q is trigger-maintained and cannot be mutated directly; target %q instead", owner, member, ir.AudienceNamedField)
		return nil
	case resolvedLevel(result.source, col.Field) != "":
		r.errorOn(owner, "", "%s: member %q is trigger-maintained and cannot be mutated directly; target %q instead", owner, member, ir.NamedField(resolvedLevel(result.source, col.Field)))
		return nil
	case col.Key:
		r.errorOn(owner, "", "%s: member %q is the key of %s and cannot be mutated as a member list", owner, member, result.source.Name)
		return nil
	case col.Audit != "":
		r.errorOn(owner, "", "%s: member %q is an audit field of %s and cannot be mutated as a member list", owner, member, result.source.Name)
		return nil
	case col.Internal || col.Name == sqlutil.VersionColumn:
		r.errorOn(owner, "", "%s: member %q is internal metadata of %s and cannot be mutated as a member list", owner, member, result.source.Name)
		return nil
	case col.Encrypted:
		r.errorOn(owner, "", "%s: member %q is encrypted and cannot be mutated as a member list", owner, member)
		return nil
	case col.Secret:
		r.errorOn(owner, "", "%s: member %q is @secret and cannot be mutated as a member list", owner, member)
		return nil
	case anchors || (col.Def != nil && col.Def.Owned()):
		r.errorOn(owner, "", "%s: member %q is owned by a behavior of %s and cannot be mutated directly", owner, member, result.source.Name)
		return nil
	case !col.IsIDList():
		r.errorOn(owner, "", "%s: member %q of %s is not a native UUID-like ID-list column (such as Identity.UUID[])", owner, member, result.source.Name)
		return nil
	}
	return col
}

// resolvedLevel is the level of td's @audience whose resolved column field
// is (#1324), or "" for any other field.
func resolvedLevel(td *ir.TypeDef, field string) string {
	if td.Audience == nil {
		return ""
	}
	for _, level := range td.Audience.Levels {
		if ir.EffectiveField(level) == field {
			return level
		}
	}
	return ""
}

// relationKeys lists the keys of a table's to-one relations, for a
// message: teamId, assigneeId; "it has none" for a table without one.
func relationKeys(model *sqlutil.TableModel) string {
	var keys []string
	for _, c := range model.Columns {
		if c.Relation != "" {
			keys = append(keys, c.Field+"Id")
		}
	}
	if len(keys) == 0 {
		return "it has none"
	}
	return strings.Join(keys, ", ")
}

// checkResultView holds a result's view to what a handler can fill: every
// field reads a column, is @computed (#812), or names a to-one or one-to-many
// relation of the table whose field type is a @source view of the target table
// (D90, #679), checked recursively with cycle protection; any variant field is
// accompanied by its discriminator sibling (D149).
func checkResultView(owner string, schema *ir.Schema, db *tableDatabase, result *tableView, variantUnion func(string) *ir.UnionDef, visited map[string]bool, r *Result) []ir.TableOperationInclude {
	hasField := make(map[string]bool, len(result.view.Fields))
	for _, f := range result.view.Fields {
		hasField[f.Name] = true
	}
	var includes []ir.TableOperationInclude
	for _, f := range result.view.Fields {
		switch {
		case f.Computed != "" && result.projection:
			r.errorOn(owner, "", "%s: its result %s has the @computed field %s, and %s is a projection, whose repository runs no behavior; read the table it projects", owner, result.view.Name, f.Name, result.source.Name)
		case f.Computed != "" && len(visited) > 1:
			r.errorOn(owner, "", "%s: its nested result %s has the @computed field %s, which a nested include does not evaluate through the behaviors' core; leave the field out of the nested view, or write the operation by hand", owner, result.view.Name, f.Name)
		case f.Computed != "":
			// A value a behavior of the table computes at a read (#812),
			// which the handler fills from the use's view as the caller;
			// checkSourceProjections holds it to the table's uses.
		case f.Virtual:
			r.errorOn(owner, "", "%s: its result %s has the @virtual field %s, which no column of %s holds and no implementation of a @tableOperation fills; leave the field out of the view, or write the operation by hand", owner, result.view.Name, f.Name, result.source.Name)
		case result.column(f.Name) == nil:
			inc, handled := checkNestedResultField(owner, schema, db, result, f, variantUnion, visited, r)
			if !handled {
				r.errorOn(owner, "", "%s: its result %s has the field %s, which the repository of %s reads no column for", owner, result.view.Name, f.Name, result.source.Name)
			} else if inc != nil {
				includes = append(includes, *inc)
			}
		default:
			if u := variantUnion(f.TypeRef.Name); u.IsVariant() && !hasField[u.By] {
				r.errorOn(owner, "", "%s: its result %s selects the variant field %s (%s) without its discriminator sibling %s; add %s to the view (D149)", owner, result.view.Name, f.Name, u.Name, u.By, u.By)
			}
		}
	}
	return includes
}

// checkNestedResultField checks whether f on result.view names a to-one or
// one-to-many relation of result.source whose type is a @source view of the
// relation's target table (D90, #679). It returns (include, true) when f names
// a declared relation of the table (with include == nil when an error was
// reported), and (nil, false) when f names no relation of result.model.
func checkNestedResultField(owner string, schema *ir.Schema, db *tableDatabase, result *tableView, f *ir.FieldDef, variantUnion func(string) *ir.UnionDef, visited map[string]bool, r *Result) (*ir.TableOperationInclude, bool) {
	if result.projection {
		return nil, false
	}
	targetType := ""
	many := false
	for _, rel := range result.model.ToOne {
		if rel.Field == f.Name {
			targetType = rel.Target
			break
		}
	}
	if targetType == "" {
		for _, rel := range result.model.ToMany {
			if rel.Name == f.Name {
				targetType = rel.Source
				many = true
				break
			}
		}
	}
	if targetType == "" {
		return nil, false
	}
	if f.TypeRef.IsMap || f.TypeRef.IsArrayOfArrays {
		r.errorOn(owner, "", "%s: its result %s has relation field %s holding %s; a nested view holds one @source(%s) view or a list of them (D90)", owner, result.view.Name, f.Name, typeLabel(f.TypeRef), targetType)
		return nil, true
	}
	if many && !f.TypeRef.IsArray {
		r.errorOn(owner, "", "%s: its result %s has one-to-many relation field %s holding %s; a one-to-many nested view holds %s[] (D90)", owner, result.view.Name, f.Name, typeLabel(f.TypeRef), f.TypeRef.Name)
		return nil, true
	}
	if !many && f.TypeRef.IsArray {
		r.errorOn(owner, "", "%s: its result %s has to-one relation field %s holding %s; a to-one nested view holds one view, not a list (D90)", owner, result.view.Name, f.Name, typeLabel(f.TypeRef))
		return nil, true
	}
	nested, ok := viewOf(schema, db, owner, "nested view "+result.view.Name+"."+f.Name, f.TypeRef.Name, r)
	if !ok {
		return nil, true
	}
	if nested.projection {
		r.errorOn(owner, "", "%s: its result %s.%s holds %s, which is @source(%s), a projection; a nested view reads the related table %s (D90)", owner, result.view.Name, f.Name, nested.view.Name, nested.source.Name, targetType)
		return nil, true
	}
	if nested.source.Name != targetType {
		r.errorOn(owner, "", "%s: its result %s.%s holds %s (@source(%s)), and relation %s.%s points at %s (D90)", owner, result.view.Name, f.Name, nested.view.Name, nested.source.Name, result.source.Name, f.Name, targetType)
		return nil, true
	}
	if visited[nested.view.Name] {
		r.errorOn(owner, "", "%s: its result %s nests %s through %s, which cycles back through %s; break the cycle or write the operation by hand (D90)", owner, result.view.Name, nested.view.Name, f.Name, nested.view.Name)
		return nil, true
	}
	nextVisited := make(map[string]bool, len(visited)+1)
	for k, v := range visited {
		nextVisited[k] = v
	}
	nextVisited[nested.view.Name] = true
	sub := checkResultView(owner, schema, db, nested, variantUnion, nextVisited, r)
	return &ir.TableOperationInclude{
		Field:   f.Name,
		Type:    targetType,
		View:    nested.view.Name,
		Many:    many,
		Include: sub,
	}, true
}

// subjectMember reports whether a row rule may name the column (D108): it
// holds one subject the repositories filter by, a UUID, a to-one
// relation's key or text, or a list of UUIDs, which holds the caller where
// it holds its id (#735), and is the row's own to say: createdBy alone
// among the audit fields, no field a behavior owns, no secret.
func subjectMember(source *ir.TypeDef, c *sqlutil.ColumnModel) bool {
	_, anchors := source.FieldBehavior(c.Field)
	return (c.Filter == sqlutil.FilterUUID || c.Filter == sqlutil.FilterString || c.IsIDList()) &&
		(c.Audit == "" || c.Audit == sqlutil.AuditCreatedBy) &&
		!c.Secret && !c.Encrypted && !c.Internal && !anchors && (c.Def == nil || !c.Def.Owned())
}

// checkRowRule holds a table operation's row rule to its table or projection
// (D108): by names members of the row that hold a subject, as a view names
// them (an own field, a to-one relation's key, createdBy, the key itself), a
// dotted path through relations, or a seat of the table's Seats behavior
// (seat:<name>), on a route that requires a caller, since the rule compares
// the row with who is calling. A read, a list, an update and a delete then
// reach only the rows one member names the caller in. A create sets each
// member but createdBy, which the repository stamps, to the caller: it returns
// those, which the body may not carry, and refuses the key, which the table
// generates, a relation the path sets, a dotted path, and a seat.
func checkRowRule(owner, kind string, op *ir.FieldDef, db *tableDatabase, result *tableView, key string, parents map[string]bool, r *Result) map[string]bool {
	rule := op.TableOperation
	if rule == nil || len(rule.By) == 0 {
		if rule != nil && rule.OverridePermission != "" {
			r.errorOn(owner, "", "%s: its @tableOperation names overridePermission %q, which lifts a row rule, and names no by; list the row's members that name who may reach it", owner, rule.OverridePermission)
		}
		return nil
	}
	if !op.HasUserClause() {
		r.errorOn(owner, "", "%s: its row rule reaches the rows that name the caller, and the route admits a request with none; guard it with @auth or @requirePermission, or put it in an Authenticated set (D108)", owner)
	}
	var known []string
	for i := range result.model.Columns {
		if c := &result.model.Columns[i]; subjectMember(result.source, c) {
			known = append(known, viewMember(c))
		}
	}
	listed := "it has none"
	if len(known) > 0 {
		listed = strings.Join(known, ", ")
	}
	sets := map[string]bool{}
	seen := map[string]bool{}
	for _, name := range rule.By {
		if seat, ok := seatOfEntry(name); ok {
			again := seen[name]
			seen[name] = true
			if again {
				r.errorOn(owner, "", "%s: by names %s twice", owner, name)
				continue
			}
			if kind == ir.TableOperationCreate || kind == ir.TableOperationUpsert {
				r.errorOn(owner, "", "%s: by names %s, a seat of Seats, and a %s's row rule sets each member it names to the caller, which a seat cannot; seat the caller through Seats' takeSeat, or write the %s by hand (D108)", owner, name, kind, kind)
				continue
			}
			if why := seatProblem(result.source, seat); why != "" {
				r.errorOn(owner, "", "%s: by names %q, %s", owner, name, why)
				continue
			}
			if takelessName, takeless := takelessSeat(result.source, name); takeless {
				r.warnOn(owner, "", "%s: by names %q, and Seats' %s names no take permission: any caller may take it and so reach the row; name a take permission for %s (D104, D108)", owner, name, takelessName, takelessName)
			}
			continue
		}
		if strings.Contains(name, ".") {
			again := seen[name]
			seen[name] = true
			if again {
				r.errorOn(owner, "", "%s: by names %s twice", owner, name)
				continue
			}
			checkRowRulePath(owner, kind, db, result, name, r)
			continue
		}
		c := result.column(name)
		again := seen[name]
		seen[name] = true
		switch {
		case again:
			r.errorOn(owner, "", "%s: by names %s twice", owner, name)
		case c == nil:
			r.errorOn(owner, "", "%s: by names %s, which is no member of %s; a row rule names a member that holds a subject (%s)", owner, name, result.source.Name, listed)
		case c.Audit != "" && c.Audit != sqlutil.AuditCreatedBy:
			r.errorOn(owner, "", "%s: by names %s, which the repository stamps at a write and says nothing of who the row is for; name createdBy, or a member of the row (%s)", owner, name, listed)
		case !subjectMember(result.source, c):
			r.errorOn(owner, "", "%s: by names %s, which holds no subject a row rule compares the caller with: text, a UUID, a list of UUIDs, a to-one relation's key or createdBy, none of them secret or a behavior's (%s)", owner, name, listed)
		case (kind != ir.TableOperationCreate && kind != ir.TableOperationUpsert) || c.Audit == sqlutil.AuditCreatedBy:
		case name == key:
			r.errorOn(owner, "", "%s: by names %s, the key of %s, and a %s's row rule sets each member it names to the caller: a %s names no key", owner, name, result.source.Name, kind, kind)
		case parents[name]:
			r.errorOn(owner, "", "%s: by names %s, which the path's {%s} sets, and a %s's row rule sets each member it names to the caller: one of them sets it", owner, name, name, kind)
		default:
			sets[name] = true
		}
	}
	return sets
}

// subjectPathMode configures walkSubjectPath for row rules (which allow
// to-many hops and name relation columns by <field>Id) and notifier route
// recipient paths (which step through to-one relations and allow either
// <field> or <field>Id on the last step, #808).
type subjectPathMode struct {
	allowToMany        bool
	allowRelationField bool
}

// checkRowRulePath holds a row rule's path (D108, D156) to the tables:
// unit.contract.parties.party steps from the row through its to-one
// relation unit, that row's to-one relation contract, and that row's
// one-to-many relation parties, a @hasMany field or another table's
// relation that points back, to the member party of each party row, which
// holds a subject as a plain member of a rule does. Every step is a
// declared relation of the table the step before reached. A create sets
// the members of its rule to the caller, and a path names rows of other
// tables, so a create's rule names none.
func checkRowRulePath(owner, kind string, db *tableDatabase, result *tableView, path string, r *Result) {
	if kind == ir.TableOperationCreate || kind == ir.TableOperationUpsert {
		r.errorOn(owner, "", "%s: by names the path %s, and a %s's row rule sets each member it names to the caller, which a path through other tables cannot; hold the %s to the parent's rule, or write it by hand", owner, path, kind, kind)
		return
	}
	walkSubjectPath("", owner, "by", db, result.model, result.source, path, subjectPathMode{allowToMany: true}, r)
}

// walkSubjectPath walks a dot-separated subject path from startModel through
// declared relations and checks that its final step names a member holding a
// subject (D108, D156, #808).
func walkSubjectPath(file, owner, label string, db *tableDatabase, startModel *sqlutil.TableModel, startSource *ir.TypeDef, path string, mode subjectPathMode, r *Result) {
	if path == "" {
		r.errorOn(owner, file, "%s: %s names an empty path", owner, label)
		return
	}
	steps := strings.Split(path, ".")
	last := steps[len(steps)-1]
	end, problem := stepRelations(db, startModel, startSource, steps[:len(steps)-1], mode.allowToMany)
	if problem != "" {
		r.errorOn(owner, file, "%s: %s names the path %s, %s", owner, label, path, problem)
		return
	}
	at, source := end.model, end.source
	view := &tableView{source: source, model: at}
	c := view.subjectColumn(last, mode.allowRelationField)
	switch {
	case c == nil:
		r.errorOn(owner, file, "%s: %s names the path %s, which ends at %s, no member of %s; a path ends at a member that holds a subject", owner, label, path, last, at.Type)
	case c.Audit != "" && c.Audit != sqlutil.AuditCreatedBy:
		r.errorOn(owner, file, "%s: %s names the path %s, which ends at %s, a stamp of a write that says nothing of who the row is for", owner, label, path, last)
	case source == nil || !subjectMember(source, c):
		r.errorOn(owner, file, "%s: %s names the path %s, which ends at %s, which holds no subject a row rule compares the caller with: text, a UUID, a list of UUIDs, a to-one relation's key or createdBy", owner, label, path, last)
	}
}

// relationPathEnd is where a path's steps through relations lead (D156,
// #811): the table the last step reaches, its type, and whether a row may
// reach none of its rows, through a one-to-many relation or a to-one one
// that may find no row.
type relationPathEnd struct {
	model    *sqlutil.TableModel
	source   *ir.TypeDef
	optional bool
}

// stepRelations walks steps, each a relation of the table the step before
// reached, from start: a to-one relation by its field, and with
// allowToMany a one-to-many one by its name. The problem, worded to follow
// "names the path p, ", is the first step that is no relation or reaches
// no table.
func stepRelations(db *tableDatabase, start *sqlutil.TableModel, startSource *ir.TypeDef, steps []string, allowToMany bool) (relationPathEnd, string) {
	end := relationPathEnd{model: start, source: startSource}
	for _, step := range steps {
		at := end.model
		next, optional := "", false
		for _, rel := range at.ToOne {
			if rel.Field == step {
				next, optional = rel.Target, rel.Optional
			}
		}
		if allowToMany {
			for _, rel := range at.ToMany {
				if next == "" && rel.Name == step {
					next, optional = rel.Source, true
				}
			}
		}
		if next == "" {
			var known []string
			for _, rel := range at.ToOne {
				known = append(known, rel.Field)
			}
			if allowToMany {
				for _, rel := range at.ToMany {
					known = append(known, rel.Name)
				}
			}
			listed := "it has none"
			if len(known) > 0 {
				listed = strings.Join(known, ", ")
			}
			if allowToMany {
				return end, fmt.Sprintf("whose step %s is no relation of %s; a path steps through the to-one and one-to-many relations each table declares (%s)", step, at.Type, listed)
			}
			return end, fmt.Sprintf("whose step %s is no to-one relation of %s; a path steps through the to-one relations each table declares (%s)", step, at.Type, listed)
		}
		model := db.tables[next]
		if model == nil {
			return end, fmt.Sprintf("whose step %s reaches %s, which is no table of %s", step, next, db.name)
		}
		end = relationPathEnd{model: model, source: db.schema.Types[next], optional: end.optional || optional}
	}
	return end, ""
}

// viewMember is the name a view holds a column under: its field, or a
// to-one relation's key.
func viewMember(c *sqlutil.ColumnModel) string {
	if c.Relation != "" {
		return c.Field + "Id"
	}
	return c.Field
}

// checkBodyView holds a create's or an update's body to the columns a
// caller may set (D106). A create also sets every column the table
// requires and gives no value itself; an update's members are all
// optional, and so are a restore's (#1360), which are held as an update's
// are. parents are the path parameters that set a relation, and
// callerSets the members a create's row rule sets to the caller (D108),
// and tenantSets the member of a membership's tenant, the request's
// (#1123): the body may set none. A create's body may hold the field of a
// Workflow of the table, the state the row starts in (D109), which the
// handler reaches by the Workflow's transition; it returns those members,
// in the view's order. An update's may not: a row changes state through
// the Workflow's operations.
func checkBodyView(owner, kind string, body *tableView, variantUnion func(string) *ir.UnionDef, parents, callerSets, tenantSets map[string]bool, r *Result) ([]string, bool) {
	// An update and a restore write the members the body sets on a row
	// that is there.
	patches := kind == ir.TableOperationUpdate || kind == ir.TableOperationRestore
	set := map[string]bool{}
	hasField := make(map[string]bool, len(body.view.Fields))
	for _, f := range body.view.Fields {
		hasField[f.Name] = true
	}
	var starts []string
	hasBehaviors := false
	behaviorsType := behaviorops.CreateBehaviorsType(body.source.Name)
	for _, f := range body.view.Fields {
		if f.Virtual {
			r.errorOn(owner, "", "%s: its body %s has the @virtual field %s, which no column of %s holds, so a %s has nowhere to write it", owner, body.view.Name, f.Name, body.source.Name, kind)
			continue
		}
		if f.Computed != "" {
			r.errorOn(owner, "", "%s: its body %s has the @computed field %s, which a behavior of %s computes at a read and no column holds, so a %s has nowhere to write it", owner, body.view.Name, f.Name, body.source.Name, kind)
			continue
		}
		if kind == ir.TableOperationCreate && behaviorops.IsExpandedCreateBehaviorsField(f, behaviorsType) {
			hasBehaviors = true
			continue
		}
		column := body.column(f.Name)
		if column == nil {
			r.errorOn(owner, "", "%s: its body %s has the field %s, which the repository of %s writes no column for", owner, body.view.Name, f.Name, body.source.Name)
			continue
		}
		set[f.Name] = true
		if u := variantUnion(f.TypeRef.Name); u.IsVariant() {
			if !hasField[u.By] {
				r.errorOn(owner, "", "%s: its body %s sets the variant field %s (%s) without its discriminator sibling %s; add %s to the view (D149)", owner, body.view.Name, f.Name, u.Name, u.By, u.By)
			}
			if patches {
				r.errorOn(owner, "", "%s: its body %s sets the variant field %s (%s); a generated %s updates columns independently and cannot validate %s against the row's existing %s; leave %s out of the %s body, or write the operation by hand (D149)", owner, body.view.Name, f.Name, u.Name, patchWord(kind), f.Name, u.By, f.Name, kind)
			}
		}
		use, anchors := body.source.FieldBehavior(column.Field)
		if anchors && use.Name == ir.WorkflowBehavior && kind == ir.TableOperationCreate && column.Relation == "" {
			// The state the row starts in (D109): the create moves the
			// row there by the Workflow's own transition.
			if f.TypeRef.IsArray || f.TypeRef.IsMap {
				r.errorOn(owner, "", "%s: its body %s holds %s as %s; the state a row starts in is one state of %s.%s", owner, body.view.Name, f.Name, typeLabel(f.TypeRef), body.source.Name, column.Field)
				continue
			}
			starts = append(starts, f.Name)
			continue
		}
		why := ""
		switch {
		case column.Key && kind == ir.TableOperationUpsert:
			why = "the key, which the path's {" + f.Name + "} sets"
		case column.Key && (column.AutoGenerated || column.Def == nil):
			why = "the key, which " + body.source.Name + " generates"
		case column.Key && patches:
			why = "the key, which names the row and never changes"
		case column.Audit != "":
			why = "an audit field, which the repository stamps"
		case column.Internal || column.Name == sqlutil.VersionColumn:
			why = "internal metadata, which no write sets"
		case anchors || (column.Def != nil && column.Def.Owned()):
			why = "a field a behavior owns, which only its operations change"
			if anchors && use.Name == ir.WorkflowBehavior {
				why = "the state of a Workflow, which a row changes through its transition (" + ownerOperation(body.source.Name, column.Field) + "); only a create's body names the state a row starts in"
			}
		case (patches || kind == ir.TableOperationUpsert) && column.Relation != "" && workflowNamedOf(body.source, column.Field) != "":
			// A Workflow's named state (#817): the Workflow vetoes an
			// update that sets it; a create may name one of the initial
			// state's category, which the core holds it to.
			named := workflowNamedOf(body.source, column.Field)
			why = "the named state of the Workflow on " + body.source.Name + "." + named + ", which a row changes through its transition (" + ownerOperation(body.source.Name, named) + ") and " + article(kind) + " " + kind + " may not set; only a create's body names the state a row starts in"
		case parents[f.Name]:
			why = "the relation the path's {" + f.Name + "} sets"
		case callerSets[f.Name]:
			why = "the member its row rule sets to the caller"
		case tenantSets[f.Name]:
			why = "the tenant of a membership, which is the request's tenant: a request may not name another"
		}
		if why != "" {
			r.errorOn(owner, "", "%s: its body %s sets %s, %s; leave the field out of the view", owner, body.view.Name, f.Name, why)
			continue
		}
		if patches && f.Required {
			r.errorOn(owner, "", "%s: its body %s requires %s; %s %s's members are all optional, each one left out leaving its column as it is: write %s: Nullable<…>", owner, body.view.Name, f.Name, article(kind), kind, f.Name)
		}
	}
	if kind != ir.TableOperationCreate && kind != ir.TableOperationUpsert {
		if patches {
			for _, sf := range body.source.Fields {
				if u := variantUnion(sf.TypeRef.Name); u.IsVariant() && hasField[u.By] {
					r.errorOn(owner, "", "%s: its body %s sets %s, the discriminator of %s's variant field %s (%s); a generated %s updates columns independently and cannot keep %s valid when %s changes; leave %s out of the %s body, or write the operation by hand (D149)", owner, body.view.Name, u.By, body.source.Name, sf.Name, u.Name, patchWord(kind), sf.Name, u.By, u.By, kind)
				}
			}
		}
		return nil, false
	}
	var missing []string
	for _, c := range body.model.Columns {
		member := c.Field
		if c.Relation != "" {
			member += "Id"
		}
		_, anchors := body.source.FieldBehavior(c.Field)
		if set[member] || parents[member] || callerSets[member] || tenantSets[member] || c.Internal || c.Audit != "" || anchors || (c.Def != nil && c.Def.Owned()) {
			continue
		}
		if kind == ir.TableOperationUpsert && c.Key {
			// The path holds the key on an upsert (D106, #679).
			continue
		}
		if !c.Required || c.AutoGenerated || c.Default != nil || c.DefaultsToNow() || (c.Key && (c.Def == nil || c.Class.UUIDLike)) {
			continue
		}
		missing = append(missing, member)
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		r.errorOn(owner, "", "%s: its body %s leaves out %s, which %s requires and gives no default: no request could %s a row; add %s to the view, or name it in the path", owner, body.view.Name, strings.Join(missing, ", "), body.source.Name, kind, pluralIt(len(missing)))
	}
	return starts, hasBehaviors
}

// patchWord names a write of a body's members to a row that is there, for a
// message: a PATCH, or a restore.
func patchWord(kind string) string {
	if kind == ir.TableOperationUpdate {
		return "PATCH"
	}
	return kind
}

// article is the article a kind takes in a message: an update, a restore.
func article(kind string) string {
	if strings.ContainsRune("aeiou", rune(kind[0])) {
		return "an"
	}
	return "a"
}

// tenantMemberOf is the member of a @tenantMembers table's row that holds
// the membership's tenant (tenantId), as a view names it, for an operation
// over that table (#1123), and empty for any other table.
func tenantMemberOf(result *tableView) string {
	if result == nil || result.source == nil || result.source.TenantMembers == nil || result.model == nil {
		return ""
	}
	for _, c := range result.model.Columns {
		if c.Field == ir.TenantMemberTenantField && c.Relation != "" {
			return c.Field + "Id"
		}
	}
	return ""
}

// ownerOperation names a Workflow's transition as the repositories do,
// for a message: issue.status.transition.
func ownerOperation(table, field string) string {
	if table == "" {
		return field + ".transition"
	}
	return strings.ToLower(table[:1]) + table[1:] + "." + field + ".transition"
}

// pluralIt is "it" for one and "them" for more.
func pluralIt(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// checkListOperation holds a generated list to its page, its order and
// its search (D106): it reads the repository's findPage, so it is
// @paginated, sorts by columns the repository sorts by, and searches only
// a table with search fields. Its filter's fields are held to the view's
// columns by checkFilters, as any filter over a @source item is.
func checkListOperation(owner string, op *ir.FieldDef, result *tableView, sortArg, search *ir.ArgumentDef, r *Result) {
	if op.Page == nil {
		r.errorOn(owner, "", "%s: a generated list is @paginated: it reads a page of %s's rows, never the whole table", owner, result.source.Name)
	}
	if sortArg != nil {
		for _, field := range sortArg.Sort {
			column := result.column(field)
			if column == nil {
				// checkSorts and checkResultView name a field the view or
				// the table lacks.
				continue
			}
			if !column.Sortable {
				r.errorOn(owner, "", "%s: sort argument %s names %s, a column the repository of %s does not page by", owner, sortArg.Name, field, result.source.Name)
			}
		}
	}
	if search != nil && !result.model.Search {
		r.errorOn(owner, "", "%s: argument %s is a SearchQuery, and %s has no @searchField for it to search", owner, search.Name, result.source.Name)
	}
	if op.Page != nil {
		maxLimit := op.Page.MaxLimit
		if maxLimit == 0 {
			maxLimit = ir.DefaultPageMaxLimit
		}
		for _, f := range result.view.Fields {
			if f.Computed != "" && maxLimit > ir.DefaultPageMaxLimit {
				r.warnOn(owner, "", "%s: its result %s has the @computed field %s, which the list reads through the behaviors' core once for each row, and a page may hold %d rows; a maxLimit of %d or less keeps a page's reads bounded (#812)", owner, result.view.Name, f.Name, maxLimit, ir.DefaultPageMaxLimit)
				break
			}
		}
	}
	if op.Filter != nil {
		for _, field := range op.Filter.Fields {
			if field == nil {
				continue
			}
			if column := result.column(field.Name); column != nil && column.Filter == sqlutil.FilterNone {
				r.errorOn(owner, "", "%s: filter argument %s names %s, a column the repository of %s keeps no filter for", owner, op.Filter.Argument, field.Name, result.source.Name)
			}
		}
	}
}

// tableOperationUnsaid reports whether a written TableOperation says
// nothing, as the decorator's does.
func tableOperationUnsaid(t *ir.TableOperation) bool {
	return t == nil || (t.Kind == "" && t.Database == "" && t.Type == "" && !t.Projection && t.Key == "" && len(t.Parents) == 0 && t.Input == "" && len(t.Behaviors) == 0 && len(t.Include) == 0)
}

func tableOperationsEqual(a, b *ir.TableOperation) bool {
	return a.Kind == b.Kind && a.Database == b.Database && a.Type == b.Type && a.Projection == b.Projection &&
		a.Key == b.Key && a.Input == b.Input && slices.Equal(a.Parents, b.Parents) && slices.Equal(a.Behaviors, b.Behaviors) &&
		a.Member == b.Member && a.Of == b.Of && a.Max == b.Max && tableOperationIncludesEqual(a.Include, b.Include)
}

func tableOperationIncludesEqual(a, b []ir.TableOperationInclude) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Field != b[i].Field || a[i].Type != b[i].Type || a[i].View != b[i].View || a[i].Many != b[i].Many || !tableOperationIncludesEqual(a[i].Include, b[i].Include) {
			return false
		}
	}
	return true
}

// describeTableOperation words a TableOperation for a message: a create of
// shop-db.Order.
func describeTableOperation(t *ir.TableOperation) string {
	kind := t.Kind
	if kind == "" {
		kind = "an operation"
	} else {
		kind = "a " + kind
	}
	return kind + " of " + t.Database + "." + t.Type
}
