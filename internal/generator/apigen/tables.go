package apigen

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// An API's table operations (D106), the methods it marks @tableOperation,
// are the build's to serve: the Go server's router mounts each at its
// route behind the steps any route runs, on a generated handler that reads
// or writes one table of the API's database through its ORM, in one
// transaction, as the request's caller. The implementation the project
// writes has no method for them. The OpenAPI document, the SDKs, the
// permission catalog and the tool documents read them as any other
// operation, so they stay in APIOutput.Endpoints, and ImplementedOutput
// moves them to APIOutput.TableEndpoints for the Go server's writers and
// models tables.go, the file that holds their handlers, as TablesInfo.
//
// The loader has held each operation to what a handler can serve
// (verify.checkTableOperations) and filled ir.TableOperation. What is
// modelled here is Go's alone: how the generated Go types hold each value
// of a view and of a row, so that a view is filled from a row, and a row
// or an update from a body, member by member, with no reflection and no
// JSON between them; a view's @computed member alone is decoded from
// JSON, the value its use's view answers (#812, #1008). An operation whose
// views the Go handlers cannot fill that way stays one the project
// implements, and the build warns of it
// (UnservedTableOperations, D106's last rule); IR the loader did not fill
// is an error that names the operation.

// TableOperation is the table operation the endpoint serves (D106): the
// loader's record on its operation, nil for every other endpoint.
func (e EndpointInfo) TableOperation() *ir.TableOperation {
	if e.Operation == nil {
		return nil
	}
	return e.Operation.TableOperation
}

// ServedTable is the table operation tables.go serves the endpoint from:
// TableOperation, but nil for one the Go server writes no handler for yet
// (TableByHand), which the project implements as any operation of its
// own.
func (e EndpointInfo) ServedTable() *ir.TableOperation {
	if e.TableByHand {
		return nil
	}
	return e.TableOperation()
}

// TableFunc is the function of tables.go that serves the endpoint's table
// operation, which its handler factory calls: table and the handler's
// name, tableIssuesGetIssue.
func (e EndpointInfo) TableFunc() string {
	return "table" + strings.TrimSuffix(e.HandlerName, "Handler")
}

// HasTableEndpoints reports whether the Go server serves a table operation
// of the API from tables.go (ServedTableEndpoints): one of its
// TableEndpoints in the view ImplementedOutput returns, or of its
// Endpoints that it would move there. Its Config then takes the ORM of its
// database, and the module holds tables.go.
func (o *APIOutput) HasTableEndpoints() bool {
	return len(o.ServedTableEndpoints()) > 0
}

// TakesDatabase reports whether the Config of an API that is not public
// takes the ORM of its database: its behavior operations (D103) and its
// table operations (D106) run through it, and so do its graph operations
// (D138).
func (o *APIOutput) TakesDatabase() bool {
	return o.HasBehaviorEndpoints() || o.HasTableEndpoints() || o.HasGraphEndpoints() || o.HasRowFeatureEndpoints() || o.HasAccessGrantEndpoints() || o.HasShareEndpoints() || o.HasShareLinks() || o.DefaultTenantLookupFromDB()
}

// TablesWrite reports whether a table operation of the view creates, updates,
// upserts, restores, or mutates a list column of a row: tables.go then reads
// the database's refusal of one.
func (o *APIOutput) TablesWrite() bool {
	// What an importer's worker runs for a line (#820) creates a row.
	return o.HasImporters() || slices.ContainsFunc(o.TableEndpoints, func(ep EndpointInfo) bool {
		kind := ep.TableOperation().Kind
		return kind == ir.TableOperationCreate || kind == ir.TableOperationUpdate || kind == ir.TableOperationUpsert || kind == ir.TableOperationRestore || kind == ir.TableOperationAdd || kind == ir.TableOperationRemove
	})
}

// TablesDelete reports whether a table operation of the view deletes a
// row: tables.go then reads the database's refusal of one.
func (o *APIOutput) TablesDelete() bool {
	return slices.ContainsFunc(o.TableEndpoints, func(ep EndpointInfo) bool {
		return ep.TableOperation().Kind == ir.TableOperationDelete
	})
}

// TablesMerge reports whether a table operation of the view merges one row
// into another (D147): tables.go then reads the merge's refusals.
func (o *APIOutput) TablesMerge() bool {
	return slices.ContainsFunc(o.TableEndpoints, func(ep EndpointInfo) bool {
		return ep.TableOperation().Kind == ir.TableOperationMerge
	})
}

// TablesRequireCaller reports whether the handler factory of a table
// operation of the view checks for a caller itself
// (routeData.TableRequiresCaller): tables.go then holds requireTableCaller.
// A batch (#819) or an export (#820) of one checks as it does.
func (o *APIOutput) TablesRequireCaller() bool {
	requires := func(ep EndpointInfo) bool { return newRouteData(o, ep).TableRequiresCaller() }
	return slices.ContainsFunc(o.TableEndpoints, requires) || slices.ContainsFunc(o.RepeatedEndpoints, requires) || slices.ContainsFunc(o.ImporterEndpoints, requires)
}

// ExportRechecks reports whether the route is an export (#820) that lets
// some callers in and not others, whom it checks again before each page.
func (r routeData) ExportRechecks() bool {
	return r.ExportOf != nil && (r.RequiresAuth || r.ServiceCallers != nil || r.PublicLinkStep() != "")
}

// HasExportRechecks reports whether an export of the API checks its caller
// before each page.
func (o *APIOutput) HasExportRechecks() bool {
	return slices.ContainsFunc(o.RepeatedEndpoints, func(ep EndpointInfo) bool { return newRouteData(o, ep).ExportRechecks() })
}

// tableDatabase is the database the endpoints' table operations read and
// write, the API's database, or "" when none is one.
func tableDatabase(endpoints []EndpointInfo) string {
	for _, ep := range endpoints {
		if to := ep.TableOperation(); to != nil && to.Database != "" {
			return to.Database
		}
	}
	return ""
}

// setTableDeps gives Deps what tables.go imports beside the ORM: the Go
// types module of the API's database, whose rows the handlers read and
// write, under the name of its service. An API with workers has it already
// (D53). graphs.go reads the rows of a version graph's tables too (D138).
func (o *APIOutput) setTableDeps() {
	marked := slices.ContainsFunc(o.Endpoints, func(ep EndpointInfo) bool { return ep.TableOperation() != nil || ep.GraphOperation() != nil })
	if (!marked && len(o.TableEndpoints) == 0 && len(o.GraphEndpoints) == 0) || o.Deps.Database == "" {
		return
	}
	if o.Deps.DatabaseTypes == "" {
		o.Deps.DatabaseTypes = o.Naming.OrDefault().GoTypesModule(o.Deps.Database)
	}
	if o.Deps.DatabaseTypesAlias == "" {
		o.Deps.DatabaseTypesAlias = toPackageName(o.Deps.Database)
	}
	o.AddIndirectModules([]string{o.Deps.DatabaseTypes})
}

// tableSource is what the table operations' handlers are modelled from.
type tableSource struct {
	schema       *ir.Schema
	dependencies map[string]*ir.Schema
	types        *typeMapper
}

// TablesInfo is what tables.go is written from: a function per table
// operation, a function per view that fills it from a row, and what the
// refusals of a table's writes name.
type TablesInfo struct {
	// Database is the API's database, and Rules whether one of its tables
	// composes behaviors, whose writes run through the core (D103).
	Database string
	Rules    bool

	// Handlers are the table operations' functions, in the endpoints'
	// order; Views the functions that fill a view from a row, by view; Rows
	// what each table's refusals name, by table; and Filters the endpoints
	// whose filter type tables.go declares.
	Handlers []TableHandler
	Views    []TableView
	Rows     []TableRows
	Filters  []EndpointInfo

	// What tables.go imports and declares beside them.
	UsesJSON            bool
	UsesConvert         bool
	UsesTime            bool
	UsesPaging          bool
	UsesContains        bool
	UsesTexts           bool
	UsesStates          bool
	UsesMembers         bool
	UsesStateTransition bool
	// Linked: a table of Rows is Linked.
	Linked bool
	// UsesLiveParents: an operation sits under a parent whose table keeps
	// deleted rows, whose live row it reads first (tableLiveParent, #1046).
	UsesLiveParents bool
	// UsesRowRules: an operation parses the caller's UUID (tableCallerID);
	// UsesRowSubject: an operation reads the raw principal subject for a
	// text, seat, or non-UUID-scalar row rule;
	// UsesRowLift, one names the permission that lifts it; UsesRowCreate, a
	// create sets a member to the caller.
	UsesRowRules   bool
	UsesRowSubject bool
	UsesRowLift    bool
	UsesRowCreate  bool
	// TenantUUIDType is the Go type name in the API's types package of the
	// tenant table's key, which an operation over the @tenantMembers
	// table reads the request's tenant as (tableTenantID, #1123); empty
	// when no operation does.
	TenantUUIDType string
	// CallerUUIDType is the Go type name in the database's types package
	// returned by orm.ParseUserID (typically "IdentityUUID").
	CallerUUIDType string

	// Reveals are the functions that open a view's members a reveal
	// permission holds (D156, D180); UsesRevealKey, one names its row by a
	// key the row holds as a pointer.
	Reveals       []TableReveal
	UsesRevealKey bool

	// Tombstones are the functions that mask tombstoned Moderation fields
	// on non-moderator @source views (#931).
	Tombstones []TableTombstone

	// Computes are the functions that fill a view's @computed members from
	// the views of its table's behavior uses (#812, #1008).
	Computes []TableCompute
}

// TableRows is what the refusals of a table's writes name (D106): the
// table's type, for each column a write may break a constraint on the
// member a body sets it by and, for a foreign key, the type it points at,
// and for each @fenced counter the constraint its trigger raises (D119).
type TableRows struct {
	Var     string
	Type    string
	Columns []TableColumn
	Fences  []TableFence
	// Linked is a table with a field that a link of another row holds the
	// value of (sqlutil.LinkedFields): a write that changes it is refused while
	// such a row names this one, by that row's foreign key.
	Linked bool
}

// TableFence is one @fenced counter of TableRows (D119): the constraint its
// trigger raises (<table>_<column>_fence) and the schema field name.
type TableFence struct {
	Constraint string
	Field      string
}

// TableColumn is one column of TableRows.
type TableColumn struct {
	Column  string
	Member  string
	Related string
	// Keys are the names of the constraint of the column's foreign key: as
	// SQLite's ORM writes it, and as Postgres cuts a long one. None for a
	// column without one.
	Keys []string
}

// TableView is the function that fills a view from a row of its table.
type TableView struct {
	Func    string
	View    string
	RowType string
	Table   string
	Lines   []string
}

// TableHandler is the function that serves one table operation.
type TableHandler struct {
	// OfLine is set for what an importer runs for a line (#820).
	OfLine bool

	Endpoint EndpointInfo
	Kind     string
	Func     string
	Type     string

	// Params are the function's parameters after ctx and db, as Go
	// declares them, and Result its result's type beside the error, Zero
	// that type's zero value.
	Params string
	Result string
	Zero   string

	// Before are the statements before the transaction, which may return
	// an error, and Body those inside it, over ctx, tx and result.
	Before []string
	Body   []string

	// Rows is the table's TableRows, and Parents the columns of the path's
	// parents, as Go lists them after it, each with a leading comma.
	Rows    string
	Parents string
}

// goMember is how the generated Go types hold one value of a type or of a
// row: a pointer or a value, for an enum the enum's name (whose Go type is a
// string type of the package that declares it), and for slices, maps, JSON
// values, or embedded structs (#679) whether it is nilable, its Go value type
// in its package, and a canonical type key to detect cross-package differences.
type goMember struct {
	pointer   bool
	enum      string
	nilable   bool
	valueType string
	canonical string
}

// tableBuilder models the handlers of one API's table operations.
type tableBuilder struct {
	output *APIOutput
	source *tableSource
	db     *ir.Schema
	dbName string
	// dbTypes maps the database's own types, and alias is the name
	// tables.go imports its Go types module under.
	dbTypes         *typeMapper
	alias           string
	tables          map[string]*sqlutil.TableModel
	projections     map[string]*sqlutil.TableModel
	nestedByPointer map[string]map[string]bool

	info  *TablesInfo
	views map[string]bool
	rows  map[string]bool

	// reveals names, by a view's fill function, the function that opens
	// its members a reveal permission holds (D156); operation is the name
	// of the operation being modelled, which the access log records.
	reveals    map[string]string
	tombstones map[string]string
	// computes names, by a view's fill function, the function that fills
	// its @computed members (#812, #1008).
	computes  map[string]string
	operation string

	// helperPrefix overrides the "table" prefix on generated filter helper
	// functions (Text, Texts, State, States, Time, Times, Contains) when
	// emitting filters.go beside tables.go (D112).
	helperPrefix string
}

// helperName returns the generated filter helper name for suffix ("Text",
// "Texts", "State", "States", "Time", "Times", "Contains"), defaulting to the "table" prefix.
func (b *tableBuilder) helperName(suffix string) string {
	if b.helperPrefix != "" {
		return b.helperPrefix + suffix
	}
	return "table" + suffix
}

// UnservedTableOperation is a table operation the Go server writes no
// handler for yet (D106): the operation as the loader names it,
// Set.operation, and why, worded to follow its name ("its view IssueView
// holds labels, string[], and ..."). It stays a method of the
// implementation's interface and its scaffold, to be written by hand, and
// the build warns of it.
type UnservedTableOperation struct {
	Operation string
	Reason    string
}

// tablePlan is what the Go server does with an API's table operations: the
// ones tables.go serves, modelled as info, and the ones it leaves to the
// implementation, each with its reason.
type tablePlan struct {
	info     *TablesInfo
	served   []EndpointInfo
	unserved []UnservedTableOperation
	// byHand holds the operations of unserved.
	byHand map[*ir.FieldDef]bool
}

// UnservedTableOperations lists the table operations of output the Go
// server writes no handler for yet (D106), in the endpoints' order, as
// ImplementedOutput decides them: each stays an operation the project
// implements, in the interface, the scaffold and the routes, and the build
// warns of it. IR whose @tableOperation the loader did not fill is an
// error, as it is ImplementedOutput's.
func UnservedTableOperations(output *APIOutput) ([]UnservedTableOperation, error) {
	plan, err := planTables(output, false)
	if err != nil || plan == nil {
		return nil, err
	}
	return plan.unserved, nil
}

// ServedTableEndpoints are the table operations the Go server serves from
// tables.go: TableEndpoints in the view ImplementedOutput returns, and in
// any other output the ones it would move there. An output whose plan
// fails holds every one, so what reads it wires the database, and the
// writers report the error.
func (o *APIOutput) ServedTableEndpoints() []EndpointInfo {
	if len(o.TableEndpoints) > 0 {
		return o.TableEndpoints
	}
	plan, err := planTables(o, false)
	if err != nil {
		var all []EndpointInfo
		for _, ep := range o.Endpoints {
			if ep.ServedTable() != nil {
				all = append(all, ep)
			}
		}
		return all
	}
	if plan == nil {
		return nil
	}
	return plan.served
}

// planTables decides, for each table operation among output's Endpoints,
// whether tables.go serves it, and models tables.go from the ones it does:
// the one decision ImplementedOutput and UnservedTableOperations share. It
// is nil for an output with none. strict holds the output to what writing
// tables.go needs, its Deps on the operations' database with its Go types
// module, which the dispatch layer sets before it writes.
func planTables(output *APIOutput, strict bool) (*tablePlan, error) {
	var candidates []EndpointInfo
	for _, ep := range output.Endpoints {
		if ep.ServedTable() != nil {
			candidates = append(candidates, ep)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	source := output.tables
	dbName := tableDatabase(candidates)
	first := candidates[0].Namespace + "." + candidates[0].Name
	if source != nil {
		first = (&tableBuilder{source: source}).owner(candidates[0])
	}
	if dbName == "" {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names no database; the loader fills it from the operation's views (D106)", first)
	}
	if source == nil || source.dependencies[dbName] == nil {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation reads and writes a table of %s, whose schema the generator was not given (Options.Dependencies), so the Go server cannot write its handler (D106)", first, dbName)
	}
	if strict && output.Deps.Database != dbName {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation reads and writes a table of %s, and the Go server's Deps hold the ORM of %q (D106)", first, dbName, output.Deps.Database)
	}
	db := source.dependencies[dbName]
	models, err := sqlutil.TablesOf(db, nil)
	if err != nil {
		return nil, fmt.Errorf("apigen: reading the tables of %s, the database of %s: %w", dbName, output.SchemaName, err)
	}
	projModels, err := sqlutil.ViewsOf(db, nil)
	if err != nil {
		return nil, fmt.Errorf("apigen: reading the projections of %s, the database of %s: %w", dbName, output.SchemaName, err)
	}
	b := &tableBuilder{
		output:      output,
		source:      source,
		db:          db,
		dbName:      dbName,
		dbTypes:     newTypeMapper(db, nil, codegen.GoOptionalShapes{KeepZero: output.Naming.Go.KeepsOptionalZero()}),
		alias:       output.Deps.DatabaseTypesAlias,
		tables:      make(map[string]*sqlutil.TableModel, len(models)),
		projections: make(map[string]*sqlutil.TableModel, len(projModels)),
		info:        &TablesInfo{Database: dbName, Rules: output.Deps.Rules, CallerUUIDType: callerUUIDSymbol(db)},
		views:       map[string]bool{},
		rows:        map[string]bool{},
	}
	if b.alias == "" {
		if strict {
			return nil, fmt.Errorf("apigen: %s serves table operations of %s, and its Deps name no Go types module of it", output.SchemaName, dbName)
		}
		b.alias = toPackageName(dbName)
	}
	for i := range models {
		b.tables[models[i].Type] = &models[i]
	}
	for i := range projModels {
		b.projections[projModels[i].Type] = &projModels[i]
	}
	b.nestedByPointer = computeNestedCycles(models)
	plan := &tablePlan{byHand: map[*ir.FieldDef]bool{}}
	for _, endpoint := range candidates {
		// What an operation left to the implementation added to the
		// model before it was, a view's function or an import, goes
		// with it.
		info, views, rows, reveals, computes := *b.info, maps.Clone(b.views), maps.Clone(b.rows), maps.Clone(b.reveals), maps.Clone(b.computes)
		handler, err := b.handler(endpoint)
		var left *unservedError
		if errors.As(err, &left) {
			*b.info, b.views, b.rows, b.reveals, b.computes = info, views, rows, reveals, computes
			plan.unserved = append(plan.unserved, UnservedTableOperation{Operation: b.owner(endpoint), Reason: left.reason})
			plan.byHand[endpoint.Operation] = true
			continue
		}
		if err != nil {
			return nil, err
		}
		b.info.Handlers = append(b.info.Handlers, *handler)
		if endpoint.Filter != nil {
			b.info.Filters = append(b.info.Filters, endpoint)
		}
		plan.served = append(plan.served, endpoint)
	}
	if strict {
		// What the worker of each @importer class runs for a line (#820),
		// which no implementation serves in its place.
		for i := range output.ImporterRows {
			if err := b.importerRows(&output.ImporterRows[i]); err != nil {
				return nil, err
			}
		}
	}
	if len(plan.served) > 0 {
		sort.Slice(b.info.Views, func(i, j int) bool { return b.info.Views[i].View < b.info.Views[j].View })
		sort.Slice(b.info.Rows, func(i, j int) bool { return b.info.Rows[i].Type < b.info.Rows[j].Type })
		plan.info = b.info
	}
	return plan, nil
}

// tableView is a view of a table operation held to its table or projection:
// the type, and the table's or projection's model.
type tableView struct {
	def        *ir.TypeDef
	model      *sqlutil.TableModel
	table      *ir.TypeDef
	projection bool
}

// computeNestedCycles mirrors ormgen.markNestedCycles: marks every to-one
// relation whose target's to-one relations reach back to the owner table,
// so tables.go knows whether <Rel>Nested on orm.<Type>Fields is a pointer.
func computeNestedCycles(models []sqlutil.TableModel) map[string]map[string]bool {
	toOne := make(map[string][]string, len(models))
	for _, m := range models {
		for _, rel := range m.ToOne {
			toOne[m.Type] = append(toOne[m.Type], rel.Target)
		}
	}
	reaches := func(from, to string) bool {
		seen := map[string]bool{}
		stack := []string{from}
		for len(stack) > 0 {
			name := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if name == to {
				return true
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			stack = append(stack, toOne[name]...)
		}
		return false
	}
	out := make(map[string]map[string]bool, len(models))
	for _, m := range models {
		for _, rel := range m.ToOne {
			if reaches(rel.Target, m.Type) {
				if out[m.Type] == nil {
					out[m.Type] = map[string]bool{}
				}
				out[m.Type][rel.Field] = true
			}
		}
	}
	return out
}

// column finds the column a view's field reads or sets, as the loader
// does: the column of the field's own name, or a to-one relation's, for
// its key (assigneeId).
func (v *tableView) column(field string) *sqlutil.ColumnModel {
	for i := range v.model.Columns {
		c := &v.model.Columns[i]
		if (c.Relation == "" && c.Field == field) || (c.Relation != "" && c.Field+"Id" == field) {
			return c
		}
	}
	return nil
}

// member is the name a body or a view holds a column under: its field, or
// a relation's key.
func member(c *sqlutil.ColumnModel) string {
	if c.Relation != "" {
		return c.Field + "Id"
	}
	return c.Field
}

// viewOf finds a view an operation names among the API's own types and
// holds it to the operation's table or projection.
func (b *tableBuilder) viewOf(owner, what, typeName string, to *ir.TableOperation) (*tableView, error) {
	def := b.source.schema.Types[typeName]
	if def == nil {
		def = b.source.schema.Inputs[typeName]
	}
	if def == nil || def.Source == nil {
		return nil, fmt.Errorf("apigen: operation %s: its %s %s is no @source view of %s; the loader holds a @tableOperation's views to its table (D106)", owner, what, typeName, b.dbName)
	}
	table := b.db.Types[to.Type]
	var model *sqlutil.TableModel
	if to.Projection {
		model = b.projections[to.Type]
	} else {
		model = b.tables[to.Type]
	}
	if model == nil || table == nil {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names %s, which is no table or keyed projection of %s with a repository (D106)", owner, to.Type, b.dbName)
	}
	return &tableView{def: def, model: model, table: table, projection: to.Projection}, nil
}

// handler models the function of one table operation.
func (b *tableBuilder) handler(endpoint EndpointInfo) (*TableHandler, error) {
	to := endpoint.TableOperation()
	owner := b.owner(endpoint)
	b.operation = endpoint.Name
	if !slices.Contains(ir.TableOperationKinds, to.Kind) || to.Type == "" || to.Database == "" {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation has no kind, table and database; the loader fills them from the operation's method, path and views (D106)", owner)
	}
	if to.Database != b.dbName {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation reads and writes a table of %s, and the API's other table operations one of %s; an API serves the tables of one database (D106)", owner, to.Database, b.dbName)
	}
	if to.Projection && to.Writes() {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation %s writes the projection %s, which is read-only (D90)", owner, to.Kind, to.Type)
	}
	if to.Deleted && (to.Kind != ir.TableOperationList || to.Projection) {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation lists the deleted rows of %s on a %s; the loader takes deleted on a list of a table alone (#1360)", owner, to.Type, to.Kind)
	}
	if len(to.Starts) > 0 && to.Kind != ir.TableOperationCreate {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names start states on a %s; the loader fills them on a create alone (D109)", owner, to.Kind)
	}
	if len(to.Behaviors) > 0 && to.Kind != ir.TableOperationCreate {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names create behaviors on a %s; the loader fills them on a create alone (#729)", owner, to.Kind)
	}
	result, err := b.viewOf(owner, "result", endpoint.OutputType, to)
	if err != nil {
		return nil, err
	}
	asView, err := b.view(owner, result, to.Include)
	if err != nil {
		return nil, err
	}
	rows, err := b.tableRows(owner, result)
	if err != nil {
		return nil, err
	}

	h := &TableHandler{
		Endpoint: endpoint,
		Kind:     to.Kind,
		Func:     endpoint.TableFunc(),
		Type:     to.Type,
		Result:   "*types." + endpoint.OutputType,
		Zero:     "nil",
		Rows:     rows,
	}
	repo := "tx.Get" + to.Type + "Repository()"
	if to.Projection {
		repo = "orm." + to.Type + "In(tx)"
	}

	// The path: the key and the parents, each a condition on the row.
	var params []string
	var conditions []string
	keyed := false
	var keyParam Param
	var keyCond string
	isListMutation := to.Kind == ir.TableOperationAdd || to.Kind == ir.TableOperationRemove
	memberParam := ""
	memberParamIsUUID := false
	// A merge's {into} names the row that stays (D147), by the table's key
	// as the path's key names the row merged away.
	intoCond := ""
	parents := map[string]*sqlutil.ColumnModel{}
	for _, parent := range to.Parents {
		column := result.column(parent.Param)
		if column == nil || column.Relation == "" || column.Field != parent.Relation {
			return nil, fmt.Errorf("apigen: operation %s: its @tableOperation holds the row to %s by {%s}, which is no key of a relation of %s (D106)", owner, parent.Relation, parent.Param, to.Type)
		}
		parents[parent.Param] = column
		h.Parents += ", " + strconv.Quote(column.Name)
	}
	for _, param := range endpoint.PathParams {
		params = append(params, param.GoName+" "+param.GoType)
		switch column, isParent := parents[param.Name]; {
		case isParent:
			condition, err := b.keyCondition(column, param)
			if err != nil {
				return nil, err
			}
			conditions = append(conditions, condition)
		case param.Name == to.Key && to.Key != "":
			column := result.model.KeyColumn()
			if column == nil || column.Field != to.Key {
				return nil, fmt.Errorf("apigen: operation %s: its @tableOperation's key is %s, which is not the key of %s (D106)", owner, to.Key, to.Type)
			}
			condition, err := b.keyCondition(column, param)
			if err != nil {
				return nil, err
			}
			conditions = append(conditions, condition)
			keyed = true
			keyParam = param
			keyCond = condition
		case isListMutation && to.Of == "" && param.Name == ir.TableOperationMemberParam:
			memberParam = param.GoName
			memberParamIsUUID = param.IsUUID
		case to.Kind == ir.TableOperationMerge && param.Name == ir.TableOperationInto:
			column := result.model.KeyColumn()
			if column == nil || column.Field != to.Key {
				return nil, fmt.Errorf("apigen: operation %s: its @tableOperation's key is %s, which is not the key of %s (D106)", owner, to.Key, to.Type)
			}
			condition, err := b.keyCondition(column, param)
			if err != nil {
				return nil, err
			}
			intoCond = condition
		default:
			return nil, fmt.Errorf("apigen: operation %s: path parameter %s names neither the key of %s nor the key of one of its relations; the loader fills a @tableOperation's key and parents (D106)", owner, param.Name, to.Type)
		}
	}
	expectedConditions := len(endpoint.PathParams)
	if memberParam != "" {
		expectedConditions--
	}
	if intoCond != "" {
		expectedConditions--
	}
	if len(parents) != len(to.Parents) || len(conditions) != expectedConditions {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation's parents are not its path's parameters (D106)", owner)
	}
	// An operation over the @tenantMembers table (#1123) holds the
	// membership's tenant as a parent the path never names: the request's
	// tenant, which a create writes and every other kind keeps to.
	var tenantLines []string
	writeEndpoint := endpoint
	if to.Tenant != "" {
		param, column, err := b.tenantParam(owner, result, to)
		if err != nil {
			return nil, err
		}
		condition, err := b.keyCondition(column, param)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, condition)
		parents[param.Name] = column
		writeEndpoint.PathParams = append(slices.Clone(endpoint.PathParams), param)
		tenantLines = []string{
			param.GoName + ", err := tableTenantID(ctx)",
			"if err != nil {",
			"", // the handler's zero, filled below
			"}",
		}
	}
	// The members the loader fixes, an importer's name on the rows of its
	// imports (#820), hold beside the path's.
	fixed, held, err := b.fixed(owner, result, to)
	if err != nil {
		return nil, err
	}
	conditions = append(conditions, held...)
	needsKey := to.Kind == ir.TableOperationRead || to.Kind == ir.TableOperationUpdate || to.Kind == ir.TableOperationUpsert || to.Kind == ir.TableOperationDelete || to.Kind == ir.TableOperationMerge || to.Kind == ir.TableOperationRestore || isListMutation
	if needsKey != keyed {
		return nil, fmt.Errorf("apigen: operation %s: a %s of %s %s; the loader fills a @tableOperation's key (D106)", owner, to.Kind, to.Type, map[bool]string{true: "names its row by the table's key, and its path holds none", false: "takes no key, and its path holds one"}[needsKey])
	}
	where := "&orm." + to.Type + "Filter{" + strings.Join(conditions, ", ") + "}"
	findOpts := "nil"
	var findFieldsSetup []string
	switch {
	case to.Kind == ir.TableOperationRestore:
		// A restore's row is one of the deleted (#1360), whatever deleted
		// it: a list of deleted rows leaves out one that went with the row
		// above it, and a caller who knows its key may still restore it.
		findFieldsSetup = []string{"deleted := false"}
		where = "&orm." + to.Type + "Filter{" + strings.Join(append(slices.Clone(conditions), "DeletedAt: &orm.DateTimeFilter{IsNull: &deleted}"), ", ") + "}"
		findOpts = "&orm." + to.Type + "FindOptions{IncludeDeleted: true}"
	case len(to.Include) > 0 && !to.Projection:
		findFieldsSetup = b.fieldsLines(to.Type, to.Include, "findFields")
		findOpts = "&orm." + to.Type + "FindOptions{Fields: findFields}"
	}
	find := append([]string{}, findFieldsSetup...)
	find = append(find,
		"row, err := repo.FindOne(ctx, "+where+", "+findOpts+")",
		"if err != nil {",
		"return err",
		"}",
	)
	// A row rule (D108) holds beside the key and the parents: a row that
	// names another caller is the 404 of one that is not there.
	reach, err := b.reach(owner, result, to, []string{"return orm.ErrNotFound"})
	if err != nil {
		return nil, err
	}
	if len(reach) > 0 {
		find = append([]string{}, findFieldsSetup...)
		find = append(find, "where := "+where)
		find = append(find, reach...)
		find = append(find,
			"row, err := repo.FindOne(ctx, where, "+findOpts+")",
			"if err != nil {",
			"return err",
			"}")
	}
	rowKey, err := b.rowKey(owner, result)
	if err != nil {
		return nil, err
	}

	switch to.Kind {
	case ir.TableOperationRead:
		if err := b.noArguments(owner, endpoint, to.Kind); err != nil {
			return nil, err
		}
		h.Body = append(h.Body, "repo := "+repo)
		h.Body = append(h.Body, find...)
		h.Body = append(h.Body, b.viewLines(asView, "row", "view", true)...)
		own, err := b.own(owner, result, to, "row", "view")
		if err != nil {
			return nil, err
		}
		h.Body = append(h.Body, own...)
		h.Body = append(h.Body, "result = &view", "return nil")

	case ir.TableOperationDelete:
		if err := b.noArguments(owner, endpoint, to.Kind); err != nil {
			return nil, err
		}
		h.Body = append(h.Body, "repo := "+repo)
		h.Body = append(h.Body, find...)
		remove := []string{
			"if err := repo.DeleteOne(ctx, " + rowKey + "); err != nil {",
			"return err",
			"}",
		}
		if b.computes[asView] != "" {
			// The view is the row's as it was: a @computed member is
			// read before the delete, while the row is there to read
			// (#812), as the TypeScript and Rust servers read it.
			h.Body = append(h.Body, b.viewLines(asView, "row", "view", true)...)
			h.Body = append(h.Body, remove...)
		} else {
			h.Body = append(h.Body, remove...)
			h.Body = append(h.Body, b.viewLines(asView, "row", "view", true)...)
		}
		h.Body = append(h.Body, "result = &view", "return nil")

	case ir.TableOperationList:
		if err := b.list(owner, endpoint, h, result, to, conditions, asView, repo, &params); err != nil {
			return nil, err
		}

	case ir.TableOperationCreate, ir.TableOperationUpdate, ir.TableOperationUpsert:
		if err := oneBody(owner, endpoint, to); err != nil {
			return nil, err
		}
		body, err := b.viewOf(owner, "body", endpoint.InputType, to)
		if err != nil {
			return nil, err
		}
		params = append(params, "input *types."+endpoint.InputType, "raw json.RawMessage")
		b.info.UsesJSON = true
		h.Body = append(h.Body, "repo := "+repo)
		switch to.Kind {
		case ir.TableOperationCreate:
			if err := b.create(owner, h, body, parents, writeEndpoint, asView, to); err != nil {
				return nil, err
			}
		case ir.TableOperationUpdate:
			h.Body = append(h.Body, find...)
			if err := b.update(owner, h, body, rowKey, asView, to); err != nil {
				return nil, err
			}
		case ir.TableOperationUpsert:
			if err := b.upsert(owner, h, result, body, parents, writeEndpoint, keyParam, keyCond, asView, to); err != nil {
				return nil, err
			}
		}

	case ir.TableOperationRestore:
		h.Body = append(h.Body, "repo := "+repo)
		h.Body = append(h.Body, find...)
		if !to.TakesPatch() {
			if err := b.noArguments(owner, endpoint, to.Kind); err != nil {
				return nil, err
			}
			h.Body = append(h.Body, b.restoreLines(to, rowKey, "nil", asView)...)
			break
		}
		if err := oneBody(owner, endpoint, to); err != nil {
			return nil, err
		}
		body, err := b.viewOf(owner, "body", endpoint.InputType, to)
		if err != nil {
			return nil, err
		}
		params = append(params, "input *types."+endpoint.InputType, "raw json.RawMessage")
		b.info.UsesJSON = true
		if err := b.update(owner, h, body, rowKey, asView, to); err != nil {
			return nil, err
		}

	case ir.TableOperationMerge:
		if err := b.merge(owner, endpoint, h, result, to, repo, where, intoCond, findOpts, findFieldsSetup, asView); err != nil {
			return nil, err
		}

	case ir.TableOperationAdd, ir.TableOperationRemove:
		if err := b.noArguments(owner, endpoint, to.Kind); err != nil {
			return nil, err
		}
		memberCol := result.column(to.Member)
		if memberCol == nil || !memberCol.IsIDList() {
			return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names %s, which is not an ID-list column of %s (#814)", owner, to.Member, to.Type)
		}
		elemScalar := rowScalar(b.tables, memberCol)
		elemDef, ok := b.dbTypes.findScalarDef(elemScalar)
		if !ok {
			return nil, unserved("its @tableOperation mutates %s, a list of %s, which the database's types package does not declare (#814)", to.Member, elemScalar)
		}
		elemTokens := codegen.BuildScalarTokens(elemScalar)
		if !codegen.BuildScalarTraits(elemDef, elemTokens, elemDef.TypeMappings["go"]).IsUUIDLike {
			return nil, unserved("its @tableOperation mutates %s, a list of %s, which is not a UUID scalar (#814)", to.Member, elemScalar)
		}
		elemType := b.alias + "." + elemTokens.Symbol
		memberGo := codegen.ToPascalCase(memberCol.Field)

		h.Body = append(h.Body, "repo := "+repo)
		var targetExpr string
		switch to.Of {
		case ir.TableOperationOfCaller:
			b.info.UsesRowRules, b.info.UsesRowCreate = true, true
			h.Body = append(h.Body,
				"targetID, named := tableCallerID(ctx)",
				"if !named {",
				"return tableUnnamedCaller(ctx, "+strconv.Quote(to.Type)+")",
				"}")
			targetExpr = "targetID"
		case "":
			if memberParam == "" {
				return nil, fmt.Errorf("apigen: operation %s: a %s without of:\"caller\" requires a {%s} path parameter (#814)", owner, to.Kind, ir.TableOperationMemberParam)
			}
			if !memberParamIsUUID {
				return nil, unserved("path parameter %s of %s is not a UUID, which the Go server does not support for list operations (#814)", ir.TableOperationMemberParam, to.Member)
			}
			targetExpr = memberParam
		default:
			return nil, fmt.Errorf("apigen: operation %s: unsupported @tableOperation of %q (#814)", owner, to.Of)
		}
		h.Body = append(h.Body, find...)
		if to.Kind == ir.TableOperationAdd {
			h.Body = append(h.Body,
				"maxLen := "+strconv.Itoa(to.EffectiveMax()),
				"updated, err := repo.UpdateOne(ctx, "+rowKey+", &orm."+to.Type+"Update{"+memberGo+"Add: []"+elemType+"{"+targetExpr+"}, "+memberGo+"Max: &maxLen})")
		} else {
			h.Body = append(h.Body,
				"updated, err := repo.UpdateOne(ctx, "+rowKey+", &orm."+to.Type+"Update{"+memberGo+"Remove: []"+elemType+"{"+targetExpr+"}})")
		}
		h.Body = append(h.Body,
			"if err != nil {",
			"return err",
			"}")
		if len(to.Include) > 0 {
			h.Body = append(h.Body, b.fieldsLines(to.Type, to.Include, "readFields")...)
			h.Body = append(h.Body,
				"if updated, err = repo.GetOne(ctx, "+rowKey+", &orm."+to.Type+"GetOptions{Fields: readFields}); err != nil {",
				"return err",
				"}")
		}
		h.Body = append(h.Body, b.viewLines(asView, "updated", "view", true)...)
		h.Body = append(h.Body, "result = &view", "return nil")
	}

	// An operation under a soft-deleted parent stops before it reads or
	// writes a row (#1046).
	live, err := b.liveParents(owner, endpoint, parents)
	if err != nil {
		return nil, err
	}
	h.Body = append(append(live, fixed...), h.Body...)
	if len(tenantLines) > 0 {
		tenantLines[2] = "return " + h.Zero + ", err"
		h.Before = append(tenantLines, h.Before...)
	}

	for _, param := range params {
		h.Params += ", " + param
	}
	return h, nil
}

// tenantParam is the request's tenant as an operation over the
// @tenantMembers table holds its rows to it (#1123): a parameter of the
// tenant table's key type the handler reads from the request's context
// (tableTenantID), and the column of the membership's tenant.
func (b *tableBuilder) tenantParam(owner string, result *tableView, to *ir.TableOperation) (Param, *sqlutil.ColumnModel, error) {
	column := result.column(to.Tenant)
	if column == nil || column.Relation == "" {
		return Param{}, nil, fmt.Errorf("apigen: operation %s: its @tableOperation holds its rows to the request's tenant by %s, which is no relation of %s (#1123)", owner, to.Tenant, to.Type)
	}
	tenant := b.db.Types[column.Relation]
	var key *ir.FieldDef
	if tenant != nil {
		key = sqlutil.KeyFieldOf(tenant)
	}
	if key == nil || column.Filter != sqlutil.FilterUUID {
		return Param{}, nil, unserved("the tenant of %s is no UUID, which the Go server reads a request's tenant as", to.Type)
	}
	symbol := codegen.BuildScalarTokens(key.TypeRef.Name).Symbol
	if b.info.TenantUUIDType != "" && b.info.TenantUUIDType != symbol {
		return Param{}, nil, unserved("the tenants of its tables are keyed by %s and %s", b.info.TenantUUIDType, symbol)
	}
	b.info.TenantUUIDType = symbol
	return Param{Name: to.Tenant, GoName: "tenantID", GoType: "types." + symbol, IsUUID: true}, column, nil
}

// liveParents are the statements that stop an operation under a
// soft-deleted parent (#1046), which every kind runs first in its
// transaction: for each parent the path names whose table keeps deleted
// rows, a read of the live row its key names, the 404 of the parent when
// there is none (tableLiveParent), as a create answers for a parent that
// does not exist and as a graph's routes and a behavior's answer for a
// soft-deleted row of theirs. The read is the system actor's, in the
// caller's tenant: the check is that the parent is live, and the
// operation's own rows stay held to its row rule and to what the
// repositories show its caller. A parent whose table has no deletedAt is
// not read, and an operation under none has no statement.
func (b *tableBuilder) liveParents(owner string, endpoint EndpointInfo, parents map[string]*sqlutil.ColumnModel) ([]string, error) {
	var lines []string
	for _, param := range endpoint.PathParams {
		column, isParent := parents[param.Name]
		if !isParent {
			continue
		}
		target := b.tables[column.Relation]
		if target == nil || !target.SoftDelete {
			continue
		}
		key := target.KeyColumn()
		if key == nil {
			return nil, fmt.Errorf("apigen: operation %s: its parent %s has no key to read its live row by (#1046)", owner, column.Relation)
		}
		condition, err := b.keyCondition(key, param)
		if err != nil {
			return nil, err
		}
		b.info.UsesLiveParents = true
		// The key alone is read: no other value of the parent's row, an
		// encrypted field's among them.
		fields := "orm." + column.Relation + "Fields{" + codegen.ToPascalCase(key.Field) + ": true}"
		lines = append(lines,
			"if _, err := tx.Get"+column.Relation+"Repository().FindOne(orm.AsSystem(ctx), &orm."+column.Relation+"Filter{"+condition+"}, &orm."+column.Relation+"FindOptions{Fields: "+fields+"}); err != nil {",
			"return tableLiveParent("+strconv.Quote(column.Relation)+", err)",
			"}")
	}
	return lines, nil
}

// merge models the body of a merge (D147): the live row of the path's key
// and the live row of {into}, each the 404 when it is not there, the one
// folded into the other through the repository's MergeInto, in the
// operation's transaction, and the row that stays read again as its view.
// A merge takes no row rule and no parent: the loader refuses both.
func (b *tableBuilder) merge(owner string, endpoint EndpointInfo, h *TableHandler, result *tableView, to *ir.TableOperation, repo, where, intoCond, findOpts string, findFieldsSetup []string, asView string) error {
	if err := b.noArguments(owner, endpoint, to.Kind); err != nil {
		return err
	}
	if intoCond == "" || len(to.By) > 0 || len(to.Parents) > 0 || to.Projection {
		return fmt.Errorf("apigen: operation %s: a merge of %s names the row that stays by {%s} and takes no row rule, no parent and no projection; the loader holds a @tableOperation to it (D147)", owner, to.Type, ir.TableOperationInto)
	}
	fromKey, err := b.rowKeyOf(owner, result, "from")
	if err != nil {
		return err
	}
	intoKey, err := b.rowKeyOf(owner, result, "into")
	if err != nil {
		return err
	}
	h.Body = append(h.Body, "repo := "+repo)
	h.Body = append(h.Body,
		"from, err := repo.FindOne(ctx, "+where+", nil)",
		"if err != nil {",
		"return err",
		"}",
		"into, err := repo.FindOne(ctx, &orm."+to.Type+"Filter{"+intoCond+"}, nil)",
		"if err != nil {",
		"return err",
		"}",
		"if _, err := repo.MergeInto(ctx, "+fromKey+", "+intoKey+"); err != nil {",
		"return err",
		"}")
	h.Body = append(h.Body, findFieldsSetup...)
	h.Body = append(h.Body,
		"row, err := repo.FindOne(ctx, &orm."+to.Type+"Filter{"+intoCond+"}, "+findOpts+")",
		"if err != nil {",
		"return err",
		"}")
	h.Body = append(h.Body, b.viewLines(asView, "row", "view", true)...)
	h.Body = append(h.Body, "result = &view", "return nil")
	return nil
}

// seatPrefix is the prefix a row-rule entry uses to name a seat of the table's
// Seats behavior (D104, D108).
const seatPrefix = "seat:"

// callerUUIDSymbol returns the Go type name in the database's types package
// returned by orm.ParseUserID (matching ormgen's resolveUserIDGoType /
// resolveUUIDGoType). Defaults to "IdentityUUID".
func callerUUIDSymbol(db *ir.Schema) string {
	if db == nil {
		return "IdentityUUID"
	}
	var tableNames []string
	for name, td := range db.Types {
		if td != nil && td.Role == ir.RoleDBTable && !td.JsonField && len(td.Fields) > 0 {
			tableNames = append(tableNames, name)
		}
	}
	sort.Strings(tableNames)
	for _, name := range tableNames {
		for _, f := range db.Types[name].Fields {
			switch f.Name {
			case "createdBy", "updatedBy", "deletedBy":
				if def := db.Scalars[f.TypeRef.Name]; def != nil {
					return codegen.BuildScalarTokens(f.TypeRef.Name).Symbol
				}
			}
		}
	}
	for _, name := range tableNames {
		for _, f := range db.Types[name].Fields {
			if !f.Key {
				continue
			}
			if def := db.Scalars[f.TypeRef.Name]; def != nil {
				tokens := codegen.BuildScalarTokens(f.TypeRef.Name)
				if codegen.BuildScalarTraits(def, tokens, def.TypeMappings["go"]).IsUUIDLike {
					return tokens.Symbol
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(db.Scalars)) {
		def := db.Scalars[name]
		if def == nil {
			continue
		}
		tokens := codegen.BuildScalarTokens(name)
		if codegen.BuildScalarTraits(def, tokens, def.TypeMappings["go"]).IsUUIDLike {
			return tokens.Symbol
		}
	}
	return "IdentityUUID"
}

// reach are the statements that hold where, a filter of the operation's
// table, to the rows its row rule reaches for the request's caller (D108):
// the rows one of the rule's members holds the caller's subject in, unless the
// caller holds the rule's override permission. none are the statements
// that answer a caller no row can name, one with no subject or (for UUID-only
// rules) no UUID id. No statements for an operation without a rule. A list of
// ids holds the caller where it holds its id (#735), through the filter's
// condition <Type>Holding<Field>; a seat of the table's Seats behavior holds
// the caller through <Type>SeatedIn(seat, subject).
func (b *tableBuilder) reach(owner string, result *tableView, to *ir.TableOperation, none []string) ([]string, error) {
	if len(to.By) == 0 {
		if to.OverridePermission != "" {
			return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names the override permission %s and no row rule; the loader refuses it (D108)", owner, to.OverridePermission)
		}
		return nil, nil
	}
	filter := "orm." + to.Type + "Filter"
	var uuidBranches []string
	var subjectBranches []string
	for _, name := range to.By {
		if seatName, ok := strings.CutPrefix(name, seatPrefix); ok {
			seats := sqlutil.SeatsOf(b.db, result.table)
			if !seats.HasSeat(seatName) {
				return nil, fmt.Errorf("apigen: operation %s: its row rule names %s, which is not a seat of %s's Seats; the loader holds a @tableOperation's rule to its table (D108)", owner, name, to.Type)
			}
			subjectBranches = append(subjectBranches, "*orm."+to.Type+"SeatedIn("+strconv.Quote(seatName)+", subject)")
			continue
		}
		if strings.Contains(name, ".") {
			condition, isUUID, err := b.rulePath(owner, to.Type, name)
			if err != nil {
				return nil, err
			}
			if isUUID {
				uuidBranches = append(uuidBranches, condition)
			} else {
				subjectBranches = append(subjectBranches, condition)
			}
			continue
		}
		column := result.column(name)
		if column == nil {
			return nil, fmt.Errorf("apigen: operation %s: its row rule names %s, which is no member of %s; the loader holds a @tableOperation's rule to its table (D108)", owner, name, to.Type)
		}
		if column.IsIDList() {
			uuidBranches = append(uuidBranches, "*orm."+to.Type+"Holding"+codegen.ToPascalCase(column.Field)+"(caller)")
			continue
		}
		switch column.Filter {
		case sqlutil.FilterUUID:
			member := codegen.ToPascalCase(column.Field)
			if column.Relation != "" {
				member += "ID"
			}
			uuidBranches = append(uuidBranches, "{"+member+": &orm.UUIDFilter{Eq: &caller}}")
		case sqlutil.FilterString:
			member := codegen.ToPascalCase(column.Field)
			if column.Relation != "" {
				member += "ID"
			}
			subjectBranches = append(subjectBranches, "{"+member+": &orm.StringFilter{Eq: &subject}}")
		default:
			return nil, unserved("its row rule names %s, which the Go repositories keep no subject filter for (D108)", name)
		}
	}
	open := "{"
	if to.OverridePermission != "" {
		b.info.UsesRowLift = true
		open = "if !tableLifted(ctx, " + strconv.Quote(to.OverridePermission) + ") {"
	}
	switch {
	case len(subjectBranches) == 0:
		b.info.UsesRowRules = true
		lines := []string{open, "caller, named := tableCallerID(ctx)", "if !named {"}
		lines = append(lines, none...)
		return append(lines, "}",
			"where.AllOf = append(where.AllOf, "+filter+"{AnyOf: []"+filter+"{"+strings.Join(uuidBranches, ", ")+"}})",
			"}"), nil
	case len(uuidBranches) == 0:
		b.info.UsesRowSubject = true
		lines := []string{open, "subject := runtimesession.GetPrincipalID(ctx)", `if subject == "" {`}
		lines = append(lines, none...)
		return append(lines, "}",
			"where.AllOf = append(where.AllOf, "+filter+"{AnyOf: []"+filter+"{"+strings.Join(subjectBranches, ", ")+"}})",
			"}"), nil
	default:
		// Mixed UUID and text/seat rules: if the caller's subject is not a
		// UUID, skip the UUID branches and keep the text/seat branches.
		b.info.UsesRowRules = true
		b.info.UsesRowSubject = true
		lines := []string{open, "subject := runtimesession.GetPrincipalID(ctx)", `if subject == "" {`}
		lines = append(lines, none...)
		return append(lines, "}",
			"branches := []"+filter+"{"+strings.Join(subjectBranches, ", ")+"}",
			"if caller, named := tableCallerID(ctx); named {",
			"branches = append(branches, []"+filter+"{"+strings.Join(uuidBranches, ", ")+"}...)",
			"}",
			"where.AllOf = append(where.AllOf, "+filter+"{AnyOf: branches})",
			"}"), nil
	}
}

// rulePath is the filter of the rows of table whose row rule's path, a
// dotted member such as unit.contract.parties.party, leads to a member that
// holds the caller (D108, D156, D180), as the repository's filter writes
// it: one condition of the row's WHERE, a semijoin per step. Each step but
// the last is a to-one relation of the table the step before reached, or a
// one-to-many one (a @hasMany field, or another table's relation that
// points back), whose member of the filter the ORM names after it; the
// last is a member that holds a UUID, a list of UUIDs, or text.
func (b *tableBuilder) rulePath(owner, table, path string) (string, bool, error) {
	steps := strings.Split(path, ".")
	suffix := b.output.Naming.Go.ORMRelationFilterSuffix
	at := b.tables[table]
	var opens []string
	for _, step := range steps[:len(steps)-1] {
		if at == nil {
			return "", false, fmt.Errorf("apigen: operation %s: its row rule's path %s steps through a table with no repository; the loader checks every step (D108)", owner, path)
		}
		next := ""
		for _, rel := range at.ToOne {
			if rel.Field == step {
				next = rel.Target
			}
		}
		if next == "" {
			for _, rel := range at.ToMany {
				if rel.Name == step {
					next = rel.Source
				}
			}
		}
		if next == "" || b.tables[next] == nil {
			return "", false, fmt.Errorf("apigen: operation %s: its row rule's path %s names %s, which is no relation of %s; the loader checks every step (D108)", owner, path, step, at.Type)
		}
		opens = append(opens, codegen.ToPascalCase(step)+suffix+": &orm."+next+"Filter{")
		at = b.tables[next]
	}
	last := steps[len(steps)-1]
	var column *sqlutil.ColumnModel
	for i := range at.Columns {
		c := &at.Columns[i]
		if (c.Relation == "" && c.Field == last) || (c.Relation != "" && (c.Field == last || c.Field+"Id" == last)) {
			column = c
		}
	}
	if column == nil {
		return "", false, fmt.Errorf("apigen: operation %s: its row rule's path %s ends at %s, which is no member of %s; the loader checks every step (D108)", owner, path, last, at.Type)
	}
	if column.IsIDList() && len(opens) > 0 {
		// The last step's filter is the list's condition (#735).
		holding := "orm." + at.Type + "Holding" + codegen.ToPascalCase(column.Field) + "(caller)"
		step := strings.TrimSuffix(opens[len(opens)-1], "&orm."+at.Type+"Filter{")
		return "{" + strings.Join(opens[:len(opens)-1], "") + step + holding + strings.Repeat("}", len(opens)-1) + "}", true, nil
	}
	switch column.Filter {
	case sqlutil.FilterUUID:
		member := codegen.ToPascalCase(column.Field)
		if column.Relation != "" {
			member += "ID"
		}
		return "{" + strings.Join(opens, "") + member + ": &orm.UUIDFilter{Eq: &caller}" + strings.Repeat("}", len(opens)) + "}", true, nil
	case sqlutil.FilterString:
		member := codegen.ToPascalCase(column.Field)
		if column.Relation != "" {
			member += "ID"
		}
		return "{" + strings.Join(opens, "") + member + ": &orm.StringFilter{Eq: &subject}" + strings.Repeat("}", len(opens)) + "}", false, nil
	default:
		return "", false, unserved("its row rule's path %s ends at %s, which the Go repositories keep no subject filter for (D108)", path, last)
	}
}

// owner names the endpoint's operation as the loader does, Set.operation,
// for a message.
func (b *tableBuilder) owner(endpoint EndpointInfo) string {
	for _, set := range b.source.schema.OperationSets {
		if set != nil && slices.Contains(set.Operations, endpoint.Operation) {
			return set.Name + "." + endpoint.Name
		}
	}
	return endpoint.Namespace + "." + endpoint.Name
}

// noArguments refuses an argument of a read or a delete beside its path's.
func (b *tableBuilder) noArguments(owner string, endpoint EndpointInfo, kind string) error {
	if endpoint.HasInput || len(endpoint.ScalarArgs) > 0 || len(endpoint.QueryParams) > 0 || endpoint.Filter != nil || endpoint.Page != nil {
		return fmt.Errorf("apigen: operation %s: a %s takes its path's parameters alone; the loader holds a @tableOperation to it (D106)", owner, kind)
	}
	return nil
}

// oneBody refuses a write that takes anything but one body beside its
// path's parameters.
func oneBody(owner string, endpoint EndpointInfo, to *ir.TableOperation) error {
	if !endpoint.HasInput || endpoint.InputType == "" || endpoint.HasFileUpload || len(endpoint.ScalarArgs) > 0 || len(endpoint.QueryParams) > 0 || endpoint.Filter != nil || endpoint.Page != nil {
		return fmt.Errorf("apigen: operation %s: a %s takes one body, a @source view of %s, beside its path's parameters; the loader holds a @tableOperation to it (D106)", owner, to.Kind, to.Type)
	}
	return nil
}

// keyCondition is the filter's member that keeps the row whose key or parent
// foreign key is the path parameter's.
func (b *tableBuilder) keyCondition(column *sqlutil.ColumnModel, param Param) (string, error) {
	name := codegen.ToPascalCase(column.Field)
	if column.Relation != "" {
		name += "ID"
	}
	switch {
	case column.Filter == sqlutil.FilterUUID && param.IsUUID:
		return name + ": &orm.UUIDFilter{Eq: &" + param.GoName + "}", nil
	case column.Filter == sqlutil.FilterString && !param.IsInt && !param.IsFloat && !param.IsBool && !param.IsDateTime && !param.IsUUID:
		b.info.UsesTexts = true
		return name + ": &orm.StringFilter{Eq: tableText(&" + param.GoName + ")}", nil
	case column.Filter == sqlutil.FilterInt && param.IsInt:
		return name + ": &orm.Int64Filter{Eq: &" + param.GoName + "}", nil
	case column.Filter == sqlutil.FilterFloat && param.IsFloat:
		return name + ": &orm.FloatFilter{Eq: &" + param.GoName + "}", nil
	case column.Filter == sqlutil.FilterBool && param.IsBool:
		return name + ": &orm.BoolFilter{Eq: &" + param.GoName + "}", nil
	case column.Filter == sqlutil.FilterDate && !param.IsInt && !param.IsFloat && !param.IsBool && !param.IsDateTime && !param.IsUUID:
		b.info.UsesTexts = true
		return name + ": &orm.DateFilter{Eq: tableText(&" + param.GoName + ")}", nil
	case column.Filter == sqlutil.FilterDecimal && !param.IsInt && !param.IsFloat && !param.IsBool && !param.IsDateTime && !param.IsUUID:
		b.info.UsesTexts = true
		return name + ": &orm.DecimalFilter{Eq: tableText(&" + param.GoName + ")}", nil
	case column.Filter == sqlutil.FilterDateTime && param.IsDateTime && param.GoType == "types.TemporalDateTime":
		b.info.UsesTime = true
		return name + ": &orm.DateTimeFilter{Eq: tableTime(&" + param.GoName + ")}", nil
	}
	return "", unserved("the key %s of its table is not a supported filter key type (%s), and the Go server finds a row by no other key so far", column.Field, column.Filter)
}

// fieldsLines emits statements building an orm.<tableType>Fields variable that
// selects all own fields plus every nested relation in includes recursively.
func (b *tableBuilder) fieldsLines(tableType string, includes []ir.TableOperationInclude, varName string) []string {
	lines := []string{varName + " := (orm." + tableType + "Fields{}).All()"}
	for _, inc := range includes {
		nestedField := codegen.ToPascalCase(inc.Field) + "Nested"
		usePointer := inc.Many || b.nestedByPointer[tableType][inc.Field]
		if len(inc.Include) == 0 {
			child := "(orm." + inc.Type + "Fields{}).All()"
			if usePointer {
				childVar := varName + codegen.ToPascalCase(inc.Field)
				lines = append(lines,
					childVar+" := "+child,
					varName+"."+nestedField+" = &"+childVar,
				)
			} else {
				lines = append(lines, varName+"."+nestedField+" = "+child)
			}
			continue
		}
		childVar := varName + codegen.ToPascalCase(inc.Field)
		lines = append(lines, b.fieldsLines(inc.Type, inc.Include, childVar)...)
		if usePointer {
			lines = append(lines, varName+"."+nestedField+" = &"+childVar)
		} else {
			lines = append(lines, varName+"."+nestedField+" = "+childVar)
		}
	}
	return lines
}

// goElemType resolves the Go type and canonical key of an element type name in
// pkg ("types" or the database types alias). Unions return ok=false.
func goElemType(tm *typeMapper, pkg, name string) (valueType, canonical, enumName string, ok bool) {
	switch name {
	case codegen.PrimitiveString:
		return "string", "string", "", true
	case codegen.PrimitiveNumber:
		return "float64", "float64", "", true
	case codegen.PrimitiveBoolean:
		return "bool", "bool", "", true
	}
	if _, found := tm.findScalarDef(name); found {
		return goutil.QualifiedType(pkg, name, func(string) bool { return true }), "scalar:" + codegen.ScalarSymbol(name), "", true
	}
	if tm.isEnum(name) {
		qualified := goutil.QualifiedType(pkg, name, nil)
		return qualified, qualified, name, true
	}
	if tm.isUnion(name) {
		return "", "", "", false
	}
	if tm.schema != nil && tm.schema.Types[name] != nil {
		qualified := goutil.QualifiedType(pkg, name, nil)
		return qualified, qualified, "", true
	}
	return "", "", "", false
}

// goMemberOf is how the Go types hold field, a field of a type of the
// schema types maps, as typegen declares it (codegen.GoOptionalShapes,
// go.optional_zero, D161). Supports primitives, scalars (including JSON
// scalars), enums, embedded structs (non-union), slices (T[], T[][]), and
// maps (Map<string, T>) (#679).
func goMemberOf(types *typeMapper, pkg string, field *ir.FieldDef) (goMember, bool) {
	if field == nil {
		return goMember{}, false
	}
	required := field.Required && !field.AutoGenerated
	name := field.TypeRef.Name

	if field.TypeRef.IsMap {
		elemVal, elemCanon, _, ok := goElemType(types, pkg, name)
		if !ok {
			return goMember{}, false
		}
		valType, valCanon := elemVal, elemCanon
		if !required {
			valType = "*" + valType
			valCanon = "*" + valCanon
		}
		if field.TypeRef.IsArray {
			depth := 1
			if field.TypeRef.IsArrayOfArrays {
				depth = 2
			}
			prefix := strings.Repeat("[]", depth)
			valType = prefix + valType
			valCanon = prefix + valCanon
		}
		return goMember{
			nilable:   true,
			valueType: "map[string]" + valType,
			canonical: "map[string]" + valCanon,
		}, true
	}

	if field.TypeRef.IsArray {
		elemVal, elemCanon, _, ok := goElemType(types, pkg, name)
		if !ok {
			return goMember{}, false
		}
		depth := 1
		if field.TypeRef.IsArrayOfArrays {
			depth = 2
		}
		prefix := strings.Repeat("[]", depth)
		return goMember{
			nilable:   true,
			valueType: prefix + elemVal,
			canonical: prefix + elemCanon,
		}, true
	}

	switch name {
	case codegen.PrimitiveString, codegen.PrimitiveNumber, codegen.PrimitiveBoolean:
		valType, valCanon, _, _ := goElemType(types, pkg, name)
		ptr := types.shapes.PrimitiveIsPointer(name, required, false, false, field.Default, false)
		return goMember{pointer: ptr, nilable: ptr, valueType: valType, canonical: valCanon}, true
	}
	if def, ok := types.findScalarDef(name); ok {
		sym := codegen.BuildScalarTokens(name).Symbol
		if sym == "" {
			sym = name
		}
		valType, valCanon := pkg+"."+sym, "scalar:"+sym
		if def.StructuredJSONType() != "" || def.IsAnyJSON() {
			ptr := !required
			return goMember{pointer: ptr, nilable: ptr, valueType: valType, canonical: valCanon}, true
		}
		traits := codegen.BuildScalarTraits(def, codegen.BuildScalarTokens(name), def.TypeMappings["go"])
		pointer := !required
		if traits.IsIntegerLike && !types.shapes.IntegerScalarIsPointer(required, false, false, field.Default, field.DistinctNull) {
			pointer = false
		}
		return goMember{pointer: pointer, nilable: pointer, valueType: valType, canonical: valCanon}, true
	}
	if types.isEnum(name) {
		valType := pkg + "." + name
		return goMember{pointer: !required, nilable: !required, enum: name, valueType: valType, canonical: valType}, true
	}
	if types.isUnion(name) {
		return goMember{}, false
	}
	if types.schema != nil && types.schema.Types[name] != nil {
		valType := pkg + "." + name
		return goMember{pointer: !required, nilable: !required, valueType: valType, canonical: valType}, true
	}
	return goMember{}, false
}

// unservedError is why the Go server writes no handler for a table
// operation yet (D106): the loader filled it, and what it reads or writes
// is past what tables.go copies member by member. The operation then stays
// one the project implements, and the build warns of it
// (UnservedTableOperations). Any other error of the model is the
// generator's.
type unservedError struct{ reason string }

func (e *unservedError) Error() string { return e.reason }

// unserved is an unservedError of the reason, worded to follow the
// operation's name: "its view IssueView holds labels, string[], ...".
func unserved(format string, args ...any) error {
	return &unservedError{reason: fmt.Sprintf(format, args...)}
}

// unservable is why a view's field keeps its operation from a handler: a
// value the Go handlers do not copy.
func unservable(_ string, view *tableView, field *ir.FieldDef) error {
	return unserved("its view %s holds %s, %s, and the Go server writes handlers for a view of single values so far, each a scalar, text, a number, a boolean or an enum", view.def.Name, field.Name, typeLabel(field.TypeRef))
}

// typeLabel words a type reference for a message: string[], a map of
// Money.
func typeLabel(ref ir.TypeRef) string {
	switch {
	case ref.IsMap:
		return "a map of " + ref.Name
	case ref.IsArrayOfArrays:
		return ref.Name + "[][]"
	case ref.IsArray:
		return ref.Name + "[]"
	}
	return "a value of " + ref.Name
}

// rowMember is how a row holds the value of a column: the expression of
// the member, how Go holds it, and, for the key of a relation that may be
// absent, the relation's member, a pointer that is nil without one.
type rowMember struct {
	expr     string
	held     goMember
	relation string
}

// rowMemberOf is how row, a Go expression of a row of view's table, holds
// the value of column.
func (b *tableBuilder) rowMemberOf(owner string, view *tableView, field *ir.FieldDef, column *sqlutil.ColumnModel, row string) (rowMember, error) {
	name := codegen.ToPascalCase(column.Field)
	if column.Relation == "" {
		if column.Def == nil {
			if column.Key {
				// A key the generator adds: a UUID the database generates.
				return rowMember{expr: row + "." + name, held: goMember{pointer: true, nilable: true, valueType: b.alias + ".IdentityUUID", canonical: "scalar:IdentityUUID"}}, nil
			}
			if column.Name == sqlutil.VersionColumn {
				// The row's version (#1054), which a view of a @versioned
				// or @optimistic table may list: the Go handlers copy no
				// version and fence no write on If-Match yet.
				return rowMember{}, unserved("its view %s holds %s, the row's version, and the Go server neither copies a row's version into a view nor fences a write on If-Match yet; write the operation by hand, with the row's Version and the repository's UpdateOneIfVersion", view.def.Name, field.Name)
			}
			return rowMember{}, unservable(owner, view, field)
		}
		held, ok := goMemberOf(b.dbTypes, b.alias, column.Def)
		if !ok {
			return rowMember{}, unservable(owner, view, field)
		}
		// A Workflow behavior field is a defined string type (<Table><Field>State)
		// in the DB's Go types, while @source views hold it as string (D109).
		if view.table != nil {
			if use, anchors := view.table.FieldBehavior(column.Field); anchors && use.Name == ir.WorkflowBehavior {
				stateType := view.model.Type + name + "State"
				held.valueType = b.alias + "." + stateType
				held.canonical = "workflow:" + stateType
			}
		}
		// In ormgen/projections.go, projection row structs hold embedded
		// non-scalar non-enum structs as values rather than pointers.
		if view.projection && !column.Def.TypeRef.IsArray && !column.Def.TypeRef.IsMap && held.enum == "" && !strings.HasPrefix(held.canonical, "scalar:") && held.canonical != "string" && held.canonical != "float64" && held.canonical != "bool" {
			held.pointer = false
			held.nilable = false
		}
		return rowMember{expr: row + "." + name, held: held}, nil
	}
	target := b.tables[column.Relation]
	if target == nil || target.KeyColumn() == nil {
		return rowMember{}, fmt.Errorf("apigen: operation %s: its view %s holds %s, the key of %s, which is no table of %s with a repository (D106)", owner, view.def.Name, field.Name, column.Relation, b.dbName)
	}
	key := target.KeyColumn()
	held := goMember{pointer: true, nilable: true, valueType: b.alias + ".IdentityUUID", canonical: "scalar:IdentityUUID"}
	if key.Def != nil {
		var ok bool
		if held, ok = goMemberOf(b.dbTypes, b.alias, key.Def); !ok {
			return rowMember{}, unservable(owner, view, field)
		}
	}
	out := rowMember{expr: row + "." + name + "." + codegen.ToPascalCase(key.Field), held: held}
	if !column.Required {
		out.relation = row + "." + name
	}
	return out, nil
}

// uuidScalar is the scalar a principal's id reads as (orm.ParseUserID).
const uuidScalar = "Identity.UUID"

// rowScalar names the scalar a row holds in column: the column's own, or,
// for a to-one relation's key, the key's of the row it points at, a UUID
// for one the generator adds.
func rowScalar(tables map[string]*sqlutil.TableModel, column *sqlutil.ColumnModel) string {
	def := column.Def
	if column.Relation != "" {
		def = nil
		if target := tables[column.Relation]; target != nil && target.KeyColumn() != nil {
			def = target.KeyColumn().Def
		}
	}
	if def == nil {
		return uuidScalar
	}
	return def.TypeRef.Name
}

// assign are the statements that set dst from src, each a Go expression
// and how Go holds it: a pointer's value is read when it is not nil and
// set through a variable, an enum's goes through convert, its Go type
// in the package dst is of, and a cross-package composite value goes
// through tableConvert[to.valueType] when convertJSON is true.
func assign(dst string, to goMember, src string, from goMember, convert string, convertJSON bool) []string {
	value := func(expr string) string {
		if convertJSON {
			return "tableConvert[" + to.valueType + "](" + expr + ")"
		}
		if convert == "" {
			return expr
		}
		return convert + "(" + expr + ")"
	}
	switch {
	case !from.pointer && !to.pointer:
		if convertJSON && from.nilable {
			return []string{"if " + src + " != nil {", dst + " = " + value(src), "}"}
		}
		return []string{dst + " = " + value(src)}
	case from.pointer && !to.pointer:
		return []string{"if " + src + " != nil {", dst + " = " + value("*"+src), "}"}
	case !from.pointer && to.pointer:
		if convertJSON && from.nilable {
			return []string{"if " + src + " != nil {", "value := " + value(src), dst + " = &value", "}"}
		}
		return []string{"{", "value := " + value(src), dst + " = &value", "}"}
	case convert == "" && !convertJSON:
		return []string{dst + " = " + src}
	}
	return []string{"if " + src + " != nil {", "value := " + value("*"+src), dst + " = &value", "}"}
}

// unbraced is lines without the block assign opens for a variable, when
// the statements around them are a block of their own already.
func unbraced(lines []string, scoped bool) []string {
	if scoped && len(lines) > 2 && lines[0] == "{" && lines[len(lines)-1] == "}" {
		return lines[1 : len(lines)-1]
	}
	return lines
}

// view models the function that fills view from a row of its table or
// projection, once per view, and returns its name. Nested @source views
// in includes are modeled recursively (#679).
func (b *tableBuilder) view(owner string, view *tableView, includes []ir.TableOperationInclude) (string, error) {
	name := "as" + view.def.Name
	if b.views[view.def.Name] {
		return name, nil
	}
	rowType := b.alias + "." + view.model.Type
	if view.projection {
		rowType = "orm." + view.model.Type
	}
	includeByField := make(map[string]ir.TableOperationInclude, len(includes))
	for _, inc := range includes {
		includeByField[inc.Field] = inc
	}
	fn := TableView{Func: name, View: view.def.Name, Table: view.model.Type, RowType: rowType}
	var computed []*ir.FieldDef
	for _, field := range view.def.Fields {
		if field == nil {
			continue
		}
		if inc, ok := includeByField[field.Name]; ok {
			childDef := b.source.schema.Types[inc.View]
			childModel := b.tables[inc.Type]
			childTable := b.db.Types[inc.Type]
			if childDef == nil || childModel == nil || childTable == nil {
				return "", fmt.Errorf("apigen: operation %s: its result %s includes %s (%s -> %s), which has no repository (D90)", owner, view.def.Name, field.Name, inc.View, inc.Type)
			}
			for _, nested := range childDef.Fields {
				if nested != nil && nested.Computed != "" {
					return "", fmt.Errorf("apigen: operation %s: its nested result %s holds %s, @computed(%q), which a nested include does not read through the behaviors' core; the loader refuses one (#812)", owner, childDef.Name, nested.Name, nested.Computed)
				}
			}
			childView := &tableView{def: childDef, model: childModel, table: childTable}
			childFunc, err := b.view(owner, childView, inc.Include)
			if err != nil {
				return "", err
			}
			goField := codegen.ToPascalCase(field.Name)
			if inc.Many {
				fn.Lines = append(fn.Lines,
					"view."+goField+" = make([]types."+inc.View+", len(row."+goField+"))",
					"for i := range row."+goField+" {",
					"view."+goField+"[i] = "+childFunc+"(&row."+goField+"[i])",
					"}",
				)
			} else {
				relCol := view.toOneColumn(field.Name)
				rowPtr := relCol == nil || !relCol.Required
				if rowPtr {
					fn.Lines = append(fn.Lines, "if row."+goField+" != nil {")
					if field.Required {
						fn.Lines = append(fn.Lines, "view."+goField+" = "+childFunc+"(row."+goField+")")
					} else {
						fn.Lines = append(fn.Lines,
							"nested := "+childFunc+"(row."+goField+")",
							"view."+goField+" = &nested",
						)
					}
					fn.Lines = append(fn.Lines, "}")
				} else {
					if field.Required {
						fn.Lines = append(fn.Lines, "view."+goField+" = "+childFunc+"(&row."+goField+")")
					} else {
						fn.Lines = append(fn.Lines,
							"{",
							"nested := "+childFunc+"(&row."+goField+")",
							"view."+goField+" = &nested",
							"}",
						)
					}
				}
			}
			continue
		}
		if field.Computed != "" {
			// A value a behavior computes at a read (#812): no column
			// holds it, so the fill from the row leaves it, and compute
			// reads it through its use's view, as the TypeScript and
			// Rust servers do (#1008).
			computed = append(computed, field)
			continue
		}
		column := view.column(field.Name)
		if column == nil || field.Virtual {
			return "", fmt.Errorf("apigen: operation %s: its result %s holds %s, which no column of %s holds; the loader holds a @tableOperation's view to its table (D106)", owner, view.def.Name, field.Name, view.model.Type)
		}
		if column.IsIDList() && field.TypeRef.IsArray && !field.TypeRef.IsArrayOfArrays && !field.TypeRef.IsMap && !field.JsonField && rowScalar(b.tables, column) == field.TypeRef.Name {
			fn.Lines = append(fn.Lines, "view."+codegen.ToPascalCase(field.Name)+" = row."+codegen.ToPascalCase(column.Field))
			continue
		}
		to, ok := goMemberOf(b.source.types, "types", field)
		if !ok {
			return "", unservable(owner, view, field)
		}
		from, err := b.rowMemberOf(owner, view, field, column, "row")
		if err != nil {
			return "", err
		}
		if (to.enum == "") != (from.held.enum == "") {
			return "", fmt.Errorf("apigen: operation %s: its result %s holds %s as %s, and %s holds %s as another kind of value (D106)", owner, view.def.Name, field.Name, typeLabel(field.TypeRef), view.model.Type, column.Field)
		}
		convert := ""
		if to.enum != "" {
			convert = "types." + to.enum
		} else if strings.HasPrefix(from.held.canonical, "workflow:") && to.canonical == "string" {
			convert = "string"
		}
		convertJSON := convert == "" && from.held.canonical != to.canonical
		if convertJSON {
			b.info.UsesConvert, b.info.UsesJSON = true, true
		}
		lines := assign("view."+codegen.ToPascalCase(field.Name), to, from.expr, from.held, convert, convertJSON)
		if from.relation != "" {
			lines = append(append([]string{"if " + from.relation + " != nil {"}, lines...), "}")
		}
		fn.Lines = append(fn.Lines, lines...)
	}
	if err := b.reveal(owner, view, name, includes); err != nil {
		return "", err
	}
	if err := b.compute(owner, view, name, computed); err != nil {
		return "", err
	}
	b.tombstone(view, name)
	b.views[view.def.Name] = true
	b.info.Views = append(b.info.Views, fn)
	return name, nil
}

// toOneColumn finds the to-one relation column on v's model named field.
func (v *tableView) toOneColumn(field string) *sqlutil.ColumnModel {
	for i := range v.model.Columns {
		c := &v.model.Columns[i]
		if c.Relation != "" && c.Field == field {
			return c
		}
	}
	return nil
}

// TableReveal is the function that opens the members of a view a reveal
// permission holds (@decrypted({ permission }), D156, D180) for a caller
// who holds it, recording each value it opens in the access log in the
// operation's transaction, and masks them for any other caller.
type TableReveal struct {
	Func    string
	View    string
	RowType string
	Table   string
	// Key is the Go expression of the row's key as text, which the access
	// log names the row by.
	Key    string
	Fields []TableRevealField
	Nested []TableRevealNested
}

// TableRevealField is one member a reveal permission holds: its Go member
// of the view, its field's name, the permission, and whether the view
// holds it as a pointer.
type TableRevealField struct {
	Member     string
	Field      string
	Permission string
	Pointer    bool
}

// TableRevealNested delegates reveal masking and access logging to a nested
// @source view's reveal function (#679).
type TableRevealNested struct {
	Member      string
	RowMember   string
	RevealFunc  string
	Many        bool
	RowPointer  bool
	ViewPointer bool
}

// reveal models the reveal of view, whose fill function is asView, when a
// field of it or of any nested included view is held by a reveal permission:
// each such member is text, the table's key a UUID, and the database has an
// @accessLog table to record each reveal in, or the build is refused, since a
// value is never opened unrecorded.
func (b *tableBuilder) reveal(owner string, view *tableView, asView string, includes []ir.TableOperationInclude) error {
	rowType := b.alias + "." + view.model.Type
	if view.projection {
		rowType = "orm." + view.model.Type
	}
	out := TableReveal{Func: "reveal" + view.def.Name, View: view.def.Name, RowType: rowType, Table: view.model.Type}
	for _, field := range view.def.Fields {
		if field == nil || field.RevealPermission == "" {
			continue
		}
		to, ok := goMemberOf(b.source.types, "types", field)
		if !ok || field.TypeRef.Name != "string" || field.TypeRef.IsArray {
			return unserved("its result %s reveals %s under %s, and the Go server masks a revealed field that holds text alone so far (D156)", view.def.Name, field.Name, field.RevealPermission)
		}
		out.Fields = append(out.Fields, TableRevealField{Member: codegen.ToPascalCase(field.Name), Field: field.Name, Permission: field.RevealPermission, Pointer: to.pointer})
	}
	fieldByName := make(map[string]*ir.FieldDef, len(view.def.Fields))
	for _, field := range view.def.Fields {
		if field != nil {
			fieldByName[field.Name] = field
		}
	}
	for _, inc := range includes {
		childReveal := b.reveals["as"+inc.View]
		if childReveal == "" {
			continue
		}
		f := fieldByName[inc.Field]
		goField := codegen.ToPascalCase(inc.Field)
		relCol := view.toOneColumn(inc.Field)
		out.Nested = append(out.Nested, TableRevealNested{
			Member:      goField,
			RowMember:   goField,
			RevealFunc:  childReveal,
			Many:        inc.Many,
			RowPointer:  !inc.Many && (relCol == nil || !relCol.Required),
			ViewPointer: !inc.Many && (f == nil || !f.Required),
		})
	}
	if len(out.Fields) == 0 && len(out.Nested) == 0 {
		return nil
	}
	if len(out.Fields) > 0 {
		if b.db.AccessLogTable() == nil {
			return fmt.Errorf("apigen: operation %s: its result %s reveals %s under %s, and %s has no @accessLog table to record each reveal in (D156); declare one", owner, view.def.Name, out.Fields[0].Field, out.Fields[0].Permission, b.dbName)
		}
		key := view.model.KeyColumn()
		if key == nil || key.Filter != sqlutil.FilterUUID {
			return unserved("its result %s reveals %s, and the Go server records a reveal of a row whose key is a UUID alone so far (D156)", view.def.Name, out.Fields[0].Field)
		}
		expr := "row." + codegen.ToPascalCase(key.Field)
		pointer := true
		if key.Def != nil {
			if held, ok := goMemberOf(b.dbTypes, b.alias, key.Def); ok {
				pointer = held.pointer
			}
		}
		if pointer {
			out.Key = "tableRevealKey(" + expr + ")"
			b.info.UsesRevealKey = true
		} else {
			out.Key = expr + ".String()"
		}
	}
	if b.reveals == nil {
		b.reveals = map[string]string{}
	}
	b.reveals[asView] = out.Func
	b.info.Reveals = append(b.info.Reveals, out)
	return nil
}

// TableCompute is the function that fills the @computed members of a view
// (#812, #1008): each the value its use's view answers for the row, which
// the table's repository reads through the behaviors' core as the
// operation's caller, once per use, in the operation's transaction.
type TableCompute struct {
	Func    string
	View    string
	RowType string
	Table   string
	// Key is the Go expression of the row's key, as the repository's View
	// takes it.
	Key  string
	Uses []TableComputeUse
}

// TableComputeUse is one behavior use a view's @computed members read:
// its member (rollups), the repository's method that returns its
// operations (Rollups), the variable that holds what its View answered,
// and the members it fills.
type TableComputeUse struct {
	Member string
	GoName string
	Var    string
	Fields []TableComputeField
}

// TableComputeField is one @computed member: its Go member of the view,
// and the behavior's field it holds (values).
type TableComputeField struct {
	Member string
	Field  string
}

// compute models the function that fills view's @computed members, fields,
// when it has any, and names it by the view's fill function asView. Each
// names a use of the view's table by its member, which the loader held it
// to (verify.checkComputed); a projection's repository runs no behavior,
// so the loader refuses one over a projection.
func (b *tableBuilder) compute(owner string, view *tableView, asView string, fields []*ir.FieldDef) error {
	if len(fields) == 0 {
		return nil
	}
	if view.projection {
		return fmt.Errorf("apigen: operation %s: its result %s holds %s, @computed(%q), over the projection %s, whose repository runs no behavior; the loader refuses one (#812)", owner, view.def.Name, fields[0].Name, fields[0].Computed, view.model.Type)
	}
	key, err := b.rowKeyOf(owner, view, "row")
	if err != nil {
		return err
	}
	out := TableCompute{Func: "compute" + view.def.Name, View: view.def.Name, RowType: b.alias + "." + view.model.Type, Table: view.model.Type, Key: key}
	for _, field := range fields {
		use, name, _ := strings.Cut(field.Computed, ".")
		if !computedUse(view.table, use) || name == "" {
			return fmt.Errorf("apigen: operation %s: its result %s holds %s, @computed(%q), and %s has no behavior use %s with such a field; the loader holds a @computed field to a use of its table (#812)", owner, view.def.Name, field.Name, field.Computed, view.model.Type, use)
		}
		at := slices.IndexFunc(out.Uses, func(u TableComputeUse) bool { return u.Member == use })
		if at < 0 {
			at = len(out.Uses)
			out.Uses = append(out.Uses, TableComputeUse{Member: use, GoName: codegen.ToPascalCase(use), Var: "read" + codegen.ToPascalCase(use)})
		}
		out.Uses[at].Fields = append(out.Uses[at].Fields, TableComputeField{Member: codegen.ToPascalCase(field.Name), Field: name})
	}
	if b.computes == nil {
		b.computes = map[string]string{}
	}
	b.computes[asView] = out.Func
	b.info.Computes = append(b.info.Computes, out)
	b.info.UsesJSON = true
	return nil
}

// computedUse reports whether use, the use a @computed field names, is a
// behavior use of table by its member: a field use's field, or the name of
// a behavior the table implements as its member writes it, in lower case
// without its punctuation (rollups for Rollups, acmeRating for
// acme.Rating; registry.BehaviorUseMember, which imports this package).
func computedUse(table *ir.TypeDef, use string) bool {
	if table == nil {
		return false
	}
	plain := func(name string) string {
		return strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
				return r
			case r >= 'A' && r <= 'Z':
				return r + 'a' - 'A'
			}
			return -1
		}, name)
	}
	for _, ref := range table.TableBehaviors() {
		if ref.FieldAnchored() {
			if ref.Field == use {
				return true
			}
			continue
		}
		if plain(ref.Name) == plain(use) {
			return true
		}
	}
	return false
}

// viewLines are the statements that set target to the view asView fills
// from row, its @computed members read through the behaviors' core
// (#812), opened for the operation's caller where it may reveal them
// (D156): declare declares target.
func (b *tableBuilder) viewLines(asView, row, target string, declare bool) []string {
	assign := " = "
	if declare {
		assign = " := "
	}
	lines := []string{target + assign + asView + "(" + row + ")"}
	if compute := b.computes[asView]; compute != "" {
		lines = append(lines, "if err := "+compute+"(ctx, tx, "+row+", &"+target+"); err != nil {", "return err", "}")
	}
	if reveal := b.reveals[asView]; reveal != "" {
		lines = append(lines, "if err := "+reveal+"(ctx, tx, "+strconv.Quote(b.operation)+", "+row+", &"+target+"); err != nil {", "return err", "}")
	}
	if tomb := b.tombstones[asView]; tomb != "" {
		lines = append(lines, tomb+"(ctx, "+row+", &"+target+")")
	}
	return lines
}

// TableTombstone masks a Moderation-enabled source table's tombstone field on
// non-moderator reads (#931).
type TableTombstone struct {
	Func                string
	View                string
	RowType             string
	FieldMember         string
	FieldPointer        bool
	ModeratorPermission string
	HasRemovedBy        bool
	RemovedByPointer    bool
}

func (b *tableBuilder) tombstone(view *tableView, asView string) {
	if b.db == nil || view == nil || view.model == nil {
		return
	}
	td := b.db.Types[view.model.Type]
	cfg, ok := td.ModerationConfig()
	if !ok || cfg == nil || cfg.TombstoneField == "" {
		return
	}
	out := TableTombstone{
		Func:                "tombstone" + view.def.Name,
		View:                view.def.Name,
		RowType:             b.alias + "." + view.model.Type,
		ModeratorPermission: cfg.ModeratorPermission,
	}
	for _, field := range view.def.Fields {
		if field == nil {
			continue
		}
		if field.Name == cfg.TombstoneField {
			if to, ok := goMemberOf(b.source.types, "types", field); ok {
				out.FieldMember = codegen.ToPascalCase(field.Name)
				out.FieldPointer = to.pointer
			}
		}
		if field.Name == "moderationRemovedBy" {
			if to, ok := goMemberOf(b.source.types, "types", field); ok {
				out.HasRemovedBy = true
				out.RemovedByPointer = to.pointer
			}
		}
	}
	if out.FieldMember == "" && !out.HasRemovedBy {
		return
	}
	if b.tombstones == nil {
		b.tombstones = map[string]string{}
	}
	b.tombstones[asView] = out.Func
	b.info.Tombstones = append(b.info.Tombstones, out)
}

// tableRows models what the refusals of the writes of view's table name,
// once per table, and returns the name of its variable.
func (b *tableBuilder) tableRows(owner string, view *tableView) (string, error) {
	name := "rowsOf" + view.model.Type
	if b.rows[view.model.Type] {
		return name, nil
	}
	rows := TableRows{Var: name, Type: view.model.Type}
	for i := range view.model.Columns {
		c := &view.model.Columns[i]
		if c.Internal || c.Audit != "" || c.Def == nil {
			continue
		}
		column := TableColumn{Column: c.Name, Member: member(c), Related: c.Names()}
		if c.Link != nil {
			whole := "fk_" + view.model.Name + "_" + c.Name
			column.Keys = slices.Compact([]string{sqlutil.ServerConstraintName(whole), whole})
		}
		rows.Columns = append(rows.Columns, column)
	}
	for _, table := range b.tables {
		rows.Linked = rows.Linked || len(sqlutil.LinkedFields([]sqlutil.TableModel{*table}, view.model.Type)) > 0
	}
	b.info.Linked = b.info.Linked || rows.Linked
	for _, fence := range view.model.Fences {
		rows.Fences = append(rows.Fences, TableFence{Constraint: fence.Constraint, Field: fence.Field})
	}
	b.rows[view.model.Type] = true
	b.info.Rows = append(b.info.Rows, rows)
	return name, nil
}

// rowKey is the key of the row a handler found, as the repository's
// UpdateOne and DeleteOne take it.
func (b *tableBuilder) rowKey(owner string, view *tableView) (string, error) {
	return b.rowKeyOf(owner, view, "row")
}

// rowKeyOf is the key of variable, a row pointer of view's table, as the
// repository's GetOne, UpdateOne, DeleteOne and behavior operations take it.
func (b *tableBuilder) rowKeyOf(owner string, view *tableView, variable string) (string, error) {
	key := view.model.KeyColumn()
	if key == nil {
		return "", fmt.Errorf("apigen: operation %s: %s has no key (D106)", owner, view.model.Type)
	}
	expr := variable + "." + codegen.ToPascalCase(key.Field)
	pointer := true
	if key.Def != nil {
		held, ok := goMemberOf(b.dbTypes, b.alias, key.Def)
		if !ok {
			return "", fmt.Errorf("apigen: operation %s: the key %s of %s is no single scalar, text or number (D106)", owner, key.Field, view.model.Type)
		}
		pointer = held.pointer
	}
	if pointer {
		return "*" + expr, nil
	}
	return expr, nil
}

// list models the body of a list: the repository's FindPage under the
// path's parents, the request's filter member for member, its search text,
// its sort and its cursor, the repository's page key.
func (b *tableBuilder) list(owner string, endpoint EndpointInfo, h *TableHandler, result *tableView, to *ir.TableOperation, conditions []string, asView, repo string, params *[]string) error {
	if endpoint.Page == nil || endpoint.HasInput || len(endpoint.ScalarArgs) > 0 || !endpoint.OutputIsArray {
		return fmt.Errorf("apigen: operation %s: a generated list is a @paginated GET of its path's parameters, a SortBy, a SearchQuery and a FilterBy; the loader holds a @tableOperation to it (D106)", owner)
	}
	b.info.UsesPaging = true
	typeName := to.Type
	h.Result = "paging.Page[types." + endpoint.OutputType + "]"
	h.Zero = h.Result + "{}"
	body := []string{"where := &orm." + typeName + "Filter{" + strings.Join(conditions, ", ") + "}"}

	// The arguments beside the path's: the search text, and the sort,
	// which the page holds.
	for _, param := range endpoint.ArgQueryParams() {
		if !param.Search {
			return fmt.Errorf("apigen: operation %s: argument %s is a query parameter, and nothing says what a generated list compares it with; the loader refuses one on a @tableOperation (D106)", owner, param.Name)
		}
		if !result.model.Search {
			return fmt.Errorf("apigen: operation %s: argument %s is a SearchQuery, and %s has no search field (D106)", owner, param.Name, typeName)
		}
		if param.IsArray || param.IsInt || param.IsFloat || param.IsBool || param.IsUUID || param.IsDateTime {
			return fmt.Errorf("apigen: operation %s: its search argument %s is no text (D106)", owner, param.Name)
		}
		if param.Required {
			*params = append(*params, param.GoName+" "+param.GoType)
			b.info.UsesTexts = true
			body = append(body, "where.SearchText = tableText(&"+param.GoName+")")
		} else {
			*params = append(*params, param.GoName+" *"+param.GoType)
			b.info.UsesTexts = true
			body = append(body, "where.SearchText = tableText("+param.GoName+")")
		}
	}

	if filter := endpoint.Filter; filter != nil {
		*params = append(*params, "filters "+endpoint.GoFilterTypeName())
		held := map[string]bool{}
		for _, parent := range to.Parents {
			held[parent.Param] = true
		}
		for _, field := range filter.Fields {
			lines, err := b.filterMember(owner, result, field, held[field.Name])
			if err != nil {
				return err
			}
			body = append(body, lines...)
		}
		if filter.Or {
			// The groups (#816): each one's members, paths among them, as
			// a filter of its own, the same statements over a where and
			// filters of the group's, and one of them must hold, the
			// repository's AnyOf, beside every member above.
			body = append(body,
				"if len(filters.Or) > 0 {",
				"groups := make([]orm."+typeName+"Filter, 0, len(filters.Or))",
				"for _, filters := range filters.Or {",
				"where := &orm."+typeName+"Filter{}")
			for _, field := range filter.Fields {
				lines, err := b.filterMember(owner, result, field, false)
				if err != nil {
					return err
				}
				body = append(body, lines...)
			}
			body = append(body,
				"groups = append(groups, *where)",
				"}",
				"where.AllOf = append(where.AllOf, orm."+typeName+"Filter{AnyOf: groups})",
				"}")
		}
	}

	// A row rule (D108) holds beside the parents and whatever the filter
	// says: a caller no row can name lists none.
	reach, err := b.reach(owner, result, to, []string{"result.Items = []types." + endpoint.OutputType + "{}", "return nil"})
	if err != nil {
		return err
	}
	body = append(body, reach...)

	*params = append(*params, "page paging.Request")
	var options string
	switch {
	case to.Projection:
		options = "Limit: page.Limit"
	case len(to.Include) > 0:
		body = append(body, b.fieldsLines(typeName, to.Include, "pageFields")...)
		options = "Fields: pageFields, Limit: page.Limit"
	default:
		options = "Fields: orm." + typeName + "Fields{}.All(), Limit: page.Limit"
	}
	if sort := endpoint.Page.Sort; sort != nil {
		for _, field := range sort.Fields {
			column := result.column(field)
			if column == nil || column.Relation != "" || !column.Sortable {
				return fmt.Errorf("apigen: operation %s: its sort names %s, a column the repository of %s does not page by (D106)", owner, field, typeName)
			}
		}
		body = append(body,
			"sorts := make([]orm."+typeName+"Sort, 0, len(page.Sort.All()))",
			"for _, term := range page.Sort.All() {",
			"sorts = append(sorts, orm."+typeName+"Sort{Field: orm."+typeName+"SortField(term.Field), Desc: term.Desc})",
			"}",
		)
		options += ", Sorts: sorts"
	}
	if to.Deleted {
		// The deleted rows alone, the last deleted first (#1360).
		options += ", DeletedOnly: true"
	}
	body = append(body,
		"options := &orm."+typeName+"PageOptions{"+options+"}",
		"if page.Cursor != \"\" {",
		"options.After = &orm."+typeName+"PageKey{}",
		"if err := paging.DecodeCursor(page.Cursor, options.After); err != nil {",
		"return err",
		"}",
		"}",
		"rows, err := "+repo+".FindPage(ctx, where, options)",
		"if err != nil {",
		"return err",
		"}",
		"result.Items = make([]types."+endpoint.OutputType+", len(rows.Rows))",
		"for i, row := range rows.Rows {")
	body = append(body, b.viewLines(asView, "row", "result.Items[i]", false)...)
	own, err := b.own(owner, result, to, "row", "result.Items[i]")
	if err != nil {
		return err
	}
	body = append(body, own...)
	body = append(body,
		"}",
		"if rows.Next != nil {",
		"next, err := paging.EncodeCursor(rows.Next)",
		"if err != nil {",
		"return err",
		"}",
		"result.Next = &next",
		"}",
		"return nil",
	)
	h.Body = body
	return nil
}

// filterMember are the statements that turn one member of the request's
// filter into the repository's: each operator the request sent as the
// repository's of the same name, ne and notIn among them (D112), contains
// as its ilike of the value with its \, % and _ escaped. A member the path's parent holds too, parent,
// is ANDed with it. A member of a path (#811) is pathMember's.
func (b *tableBuilder) filterMember(owner string, view *tableView, field FilterFieldInfo, parent bool) ([]string, error) {
	if field.Path != "" {
		return b.pathMember(owner, view, field)
	}
	column := view.column(field.Name)
	if column == nil {
		return nil, fmt.Errorf("apigen: operation %s: its filter names %s, which no column of %s holds (D106)", owner, field.Name, view.model.Type)
	}
	target := codegen.ToPascalCase(column.Field)
	if column.Relation != "" {
		target += "ID"
	}
	filterType, convert, err := b.filterOf(owner, view, field, column)
	if err != nil {
		return nil, err
	}
	members, err := b.filterOperators(owner, view, field, column, field.Operators, convert)
	if err != nil {
		return nil, err
	}
	condition := "&orm." + filterType + "{" + strings.Join(members, ", ") + "}"
	set := "where." + target + " = " + condition
	if parent {
		// The path's parent holds the member already: the request's
		// filter on it holds beside it, not in its place.
		set = "where.AllOf = append(where.AllOf, orm." + view.model.Type + "Filter{" + target + ": " + condition + "})"
	}
	return []string{"if filter := filters." + field.GoName + "; filter != nil {", set, "}"}, nil
}

// pathMember are the statements of one member of the request's filter
// that names a path (#811), each a condition of where's AllOf through the
// relations the path steps through, which the repository holds to the
// related rows the caller sees: eq, in, gt, gte, lt, lte and contains on
// one related row together; ne and notIn as the Not of eq and in, so an
// item no related row matches, one with none among them, is kept; isNull
// false the items some related row holds a value on, and true the Not of
// those.
func (b *tableBuilder) pathMember(owner string, view *tableView, field FilterFieldInfo) ([]string, error) {
	steps := strings.Split(field.Path, ".")
	last := steps[len(steps)-1]
	steps = steps[:len(steps)-1]
	suffix := b.output.Naming.Go.ORMRelationFilterSuffix
	at := b.tables[view.model.Type]
	var opens []string
	for _, step := range steps {
		if at == nil {
			return nil, fmt.Errorf("apigen: operation %s: its filter %s names the path %s, which steps through a table with no repository; the loader checks every step (#811)", owner, field.Name, field.Path)
		}
		next := ""
		for _, rel := range at.ToOne {
			if rel.Field == step {
				next = rel.Target
			}
		}
		if next == "" {
			for _, rel := range at.ToMany {
				if rel.Name == step {
					next = rel.Source
				}
			}
		}
		if next == "" || b.tables[next] == nil {
			return nil, fmt.Errorf("apigen: operation %s: its filter %s names the path %s, whose step %s is no relation of %s; the loader checks every step (#811)", owner, field.Name, field.Path, step, at.Type)
		}
		opens = append(opens, codegen.ToPascalCase(step)+suffix+": &orm."+next+"Filter{")
		at = b.tables[next]
	}
	end := &tableView{model: at}
	column := end.column(last)
	if column == nil || len(opens) == 0 {
		return nil, fmt.Errorf("apigen: operation %s: its filter %s names the path %s, which ends at %s, no column of %s; the loader checks every step (#811)", owner, field.Name, field.Path, last, at.Type)
	}
	target := codegen.ToPascalCase(column.Field)
	if column.Relation != "" {
		target += "ID"
	}
	filterType, convert, err := b.filterOf(owner, end, field, column)
	if err != nil {
		return nil, err
	}
	through := func(condition string) string {
		return "orm." + view.model.Type + "Filter{" + strings.Join(opens, "") + condition + strings.Repeat("}", len(opens)) + "}"
	}
	lines := []string{"if filter := filters." + field.GoName + "; filter != nil {"}
	var some, present []string
	for _, op := range field.Operators {
		switch op {
		case ir.FilterOpEq, ir.FilterOpGt, ir.FilterOpGte, ir.FilterOpLt, ir.FilterOpLte, ir.FilterOpContains:
			some = append(some, op)
			name := codegen.ToPascalCase(op)
			present = append(present, "filter."+name+" != nil")
		case ir.FilterOpIn:
			some = append(some, op)
			present = append(present, "len(filter.In) > 0")
		}
	}
	if len(some) > 0 {
		members, err := b.filterOperators(owner, end, field, column, some, convert)
		if err != nil {
			return nil, err
		}
		lines = append(lines,
			"if "+strings.Join(present, " || ")+" {",
			"where.AllOf = append(where.AllOf, "+through(target+": &orm."+filterType+"{"+strings.Join(members, ", ")+"}")+")",
			"}")
	}
	for _, negated := range [][2]string{{ir.FilterOpNe, ir.FilterOpEq}, {ir.FilterOpNotIn, ir.FilterOpIn}} {
		if !field.Takes(negated[0]) {
			continue
		}
		members, err := b.filterOperators(owner, end, field, column, []string{negated[1]}, convert)
		if err != nil {
			return nil, err
		}
		member := strings.Replace(members[0], "filter."+codegen.ToPascalCase(negated[1]), "filter."+codegen.ToPascalCase(negated[0]), 1)
		check := "filter." + codegen.ToPascalCase(negated[0]) + " != nil"
		if negated[0] == ir.FilterOpNotIn {
			check = "len(filter.NotIn) > 0"
		}
		lines = append(lines,
			"if "+check+" {",
			"where.AllOf = append(where.AllOf, orm."+view.model.Type+"Filter{Not: &"+through(target+": &orm."+filterType+"{"+member+"}")+"})",
			"}")
	}
	if field.Takes(ir.FilterOpIsNull) {
		lines = append(lines, "if filter.IsNull != nil {")
		if column.Required {
			lines = append(lines, "held := "+through(""))
		} else {
			if _, err := b.filterOperators(owner, end, field, column, []string{ir.FilterOpIsNull}, convert); err != nil {
				return nil, err
			}
			lines = append(lines, "present := false", "held := "+through(target+": &orm."+filterType+"{IsNull: &present}"))
		}
		lines = append(lines,
			"if *filter.IsNull {",
			"where.AllOf = append(where.AllOf, orm."+view.model.Type+"Filter{Not: &held})",
			"} else {",
			"where.AllOf = append(where.AllOf, held)",
			"}",
			"}")
	}
	return append(lines, "}"), nil
}

// filterOf is the Go repositories' filter type of a column a filter's
// field compares, and how a value of the field converts to the type's.
func (b *tableBuilder) filterOf(owner string, view *tableView, field FilterFieldInfo, column *sqlutil.ColumnModel) (string, func(string, bool) string, error) {
	goType := field.Value.GoType
	text := func(expr string, list bool) string {
		b.info.UsesTexts = true
		if list {
			return b.helperName("Texts") + "(" + expr + ")"
		}
		return b.helperName("Text") + "(" + expr + ")"
	}
	same := func(expr string, _ bool) string { return expr }
	var filterType string
	convert := same
	switch column.Filter {
	case sqlutil.FilterUUID:
		filterType = "UUIDFilter"
		if !field.Value.IsUUID {
			return "", nil, b.unfiltered(owner, view, field, column)
		}
	case sqlutil.FilterString:
		filterType, convert = "StringFilter", text
		if field.Value.IsInt || field.Value.IsFloat || field.Value.IsBool || field.Value.IsUUID || field.Value.IsDateTime {
			return "", nil, b.unfiltered(owner, view, field, column)
		}
		if enum := b.output.Deps.StateEnums[view.model.Type][column.Field]; enum != "" {
			filterType = "StateFilter[orm." + enum + "]"
			convert = func(expr string, list bool) string {
				b.info.UsesStates = true
				if list {
					return b.helperName("States") + "[orm." + enum + "](" + expr + ")"
				}
				return b.helperName("State") + "[orm." + enum + "](" + expr + ")"
			}
		}
	case sqlutil.FilterDate:
		filterType, convert = "DateFilter", text
	case sqlutil.FilterDecimal:
		filterType, convert = "DecimalFilter", text
	case sqlutil.FilterInt:
		filterType = "Int64Filter"
		if goType != "int64" {
			return "", nil, b.unfiltered(owner, view, field, column)
		}
	case sqlutil.FilterFloat:
		filterType = "FloatFilter"
		if goType != "float64" {
			return "", nil, b.unfiltered(owner, view, field, column)
		}
	case sqlutil.FilterBool:
		filterType = "BoolFilter"
		if goType != "bool" {
			return "", nil, b.unfiltered(owner, view, field, column)
		}
	case sqlutil.FilterDateTime:
		filterType = "DateTimeFilter"
		if goType != "types.TemporalDateTime" {
			return "", nil, b.unfiltered(owner, view, field, column)
		}
		b.info.UsesTime = true
		convert = func(expr string, list bool) string {
			if list {
				return b.helperName("Times") + "(" + expr + ")"
			}
			return b.helperName("Time") + "(" + expr + ")"
		}
	default:
		return "", nil, b.unfiltered(owner, view, field, column)
	}
	return filterType, convert, nil
}

// filterOperators are the members of the repository's filter that carry
// operators of the request's filter, each its operator of the same name.
func (b *tableBuilder) filterOperators(owner string, view *tableView, field FilterFieldInfo, column *sqlutil.ColumnModel, operators []string, convert func(string, bool) string) ([]string, error) {
	held := map[string]bool{}
	for _, op := range sqlutil.FilterOps(column.Filter) {
		held[op] = true
	}
	var members []string
	for _, op := range operators {
		switch op {
		case ir.FilterOpEq, ir.FilterOpNe, ir.FilterOpGt, ir.FilterOpGte, ir.FilterOpLt, ir.FilterOpLte:
			if !held[op] {
				return nil, b.unfiltered(owner, view, field, column)
			}
			name := codegen.ToPascalCase(op)
			members = append(members, name+": "+convert("filter."+name, false))
		case ir.FilterOpIn, ir.FilterOpNotIn:
			if !held[op] {
				return nil, b.unfiltered(owner, view, field, column)
			}
			name := codegen.ToPascalCase(op)
			members = append(members, name+": "+convert("filter."+name, true))
		case ir.FilterOpContains:
			if !held[sqlutil.FilterILike] || column.Filter != sqlutil.FilterString {
				return nil, b.unfiltered(owner, view, field, column)
			}
			b.info.UsesContains = true
			members = append(members, "ILike: "+b.helperName("Contains")+"(filter.Contains)")
		case ir.FilterOpIsNull:
			if !held[sqlutil.FilterIsNull] {
				return nil, b.unfiltered(owner, view, field, column)
			}
			members = append(members, "IsNull: filter.IsNull")
		default:
			return nil, b.unfiltered(owner, view, field, column)
		}
	}
	return members, nil
}

// unfiltered is the error of a filter's field the Go repositories keep no
// such filter for.
func (b *tableBuilder) unfiltered(_ string, view *tableView, field FilterFieldInfo, column *sqlutil.ColumnModel) error {
	return unserved("its filter names %s, %s with %s, and the Go repository of %s keeps no such filter on %s", field.Name, field.Kind, strings.Join(field.Operators, ", "), view.model.Type, column.Field)
}

// bodyMember is one member of a create's or an update's body held to its
// column: how the view holds it, how the body's Go type does, the enum's Go
// type in the database's types package for an enum, and whether it names a
// Workflow start state for a create (D109).
type bodyMember struct {
	field   *ir.FieldDef
	column  *sqlutil.ColumnModel
	held    goMember
	input   string
	convert string
	start   bool
}

// bodyMembers are the members of body, a create's or an update's, in the
// view's order; operation is nil for an update's. On a create carrying
// expanded behavior create parameters (#729), the expanded behaviors member
// is left out here and handed to repo.CreateOne through orm.CreateOptions. On
// a create naming Workflow start states (D109), those owned fields are
// accepted here with start=true so create leaves them off row and transitions
// them after CreateOne.
func (b *tableBuilder) bodyMembers(owner string, body *tableView, operation *ir.TableOperation) ([]bodyMember, error) {
	var out []bodyMember
	for _, field := range body.def.Fields {
		if field == nil {
			continue
		}
		if operation != nil && operation.Kind == ir.TableOperationCreate && len(operation.Behaviors) > 0 &&
			field.Name == ir.TableOperationBehaviors && field.Origin == ir.OriginBehavior {
			continue
		}
		start := operation != nil && operation.Kind == ir.TableOperationCreate && slices.Contains(operation.Starts, field.Name)
		column := body.column(field.Name)
		if column == nil || field.Virtual || column.Internal || column.Audit != "" || (!start && column.Def != nil && column.Def.Owned()) {
			return nil, fmt.Errorf("apigen: operation %s: its body %s sets %s, which is no column of %s a caller may set; the loader holds a @tableOperation's body to its table (D106)", owner, body.def.Name, field.Name, body.model.Type)
		}
		if start {
			if column.Relation != "" {
				return nil, fmt.Errorf("apigen: operation %s: its body %s starts %s, which is a relation of %s and no Workflow state (D109)", owner, body.def.Name, field.Name, body.model.Type)
			}
			use, anchors := body.table.FieldBehavior(column.Field)
			if !anchors || use.Name != ir.WorkflowBehavior {
				return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names %s in starts, which is no Workflow field of %s (D109)", owner, field.Name, body.model.Type)
			}
			if field.TypeRef.Name != codegen.PrimitiveString || field.TypeRef.IsArray || field.TypeRef.IsMap {
				return nil, fmt.Errorf("apigen: operation %s: its body %s holds %s as %s, and a Workflow's state is string (D109)", owner, body.def.Name, field.Name, typeLabel(field.TypeRef))
			}
		}
		held, ok := goMemberOf(b.source.types, "types", field)
		if !ok {
			return nil, unservable(owner, body, field)
		}
		input := "input." + codegen.ToPascalCase(field.Name)
		if field.TakesNull || (body.def.Role == ir.RoleAPIInput && (!field.Required || field.AutoGenerated)) {
			input, held = input+".Value", inputFieldMember(b.source.types, field, held)
		}
		if operation != nil && field.Default != nil && !field.Required && column.Required && column.Relation == "" && !column.Key {
			// The row takes the default the member declares before the table's.
			// Where Go has no literal of it, the table's stands, and with none
			// there needed asks the request for a value (#1260).
			own := *column
			own.Default = field.Default
			if _, err := b.defaultOf(body.model, &own); err == nil {
				column = &own
			}
		}
		m := bodyMember{field: field, column: column, held: held, input: input, start: start}
		if held.enum != "" {
			if column.Def == nil || !b.dbTypes.isEnum(column.Def.TypeRef.Name) {
				return nil, fmt.Errorf("apigen: operation %s: its body %s holds %s as the enum %s, and %s holds %s as another kind of value (D106)", owner, body.def.Name, field.Name, held.enum, body.model.Type, column.Field)
			}
			m.convert = b.alias + "." + column.Def.TypeRef.Name
		}
		out = append(out, m)
	}
	return out, nil
}

// inputFieldMember is how an input type's optional member holds its value,
// and a view's whose null is a value (ir.FieldDef.TakesNull): typegen
// declares it InputField[T], and the handlers read its Value, whose
// T is the optional field's Go type with no pointer for text, a number, a
// boolean or a scalar, and a pointer for an enum or a type. A list or a map
// is held as it is anywhere. Whether the member is present or null the
// handlers read from the body's own JSON, as they do for a view's.
func inputFieldMember(types *typeMapper, field *ir.FieldDef, held goMember) goMember {
	if field.TypeRef.IsArray || field.TypeRef.IsMap {
		return held
	}
	name := field.TypeRef.Name
	if _, scalar := types.findScalarDef(name); scalar || name == codegen.PrimitiveString || name == codegen.PrimitiveNumber || name == codegen.PrimitiveBoolean {
		held.pointer, held.nilable = false, false
		return held
	}
	held.pointer, held.nilable = true, true
	return held
}

// set is the Go condition under which the request sets a member of its
// body to a value: a pointer that is not nil, and for a value Go holds as
// its zero the body's own JSON, which tells a member left out and a null
// from a zero. "" for a member the body requires.
func (b *tableBuilder) set(m bodyMember) string {
	switch {
	case m.field.Required:
		return ""
	case m.held.pointer:
		return m.input + " != nil"
	}
	b.info.UsesMembers = true
	return "members.set(" + strconv.Quote(m.field.Name) + ")"
}

// needed are the quoted names of the members that the body of a create or an
// upsert may leave out and the row it writes may not: the column of each
// requires a value, and no default, no repository and no operation of a
// behavior gives it one, as the loader's checkBodyView tells the columns such a
// body has to hold. The row would hold Go's zero value there (#1260).
func needed(members []bodyMember) []string {
	var names []string
	for _, m := range members {
		c := m.column
		if m.field.Required || m.start || !c.Required || c.AutoGenerated || c.Default != nil || c.DefaultsToNow() || (c.Key && (c.Def == nil || c.Class.UUIDLike)) {
			continue
		}
		names = append(names, strconv.Quote(m.field.Name))
	}
	return names
}

// The two ways a body lacks a member, as refuseEach tests them: it holds a
// null, or it holds no value, a null or nothing at all.
const (
	memberIsNull  = "members.null(name)"
	memberIsUnset = "!members.set(name)"
)

// refuseEach are the statements that add to refusal an error at each of
// names, quoted, that the body lacks.
func refuseEach(names []string, lacks string) []string {
	if len(names) == 0 {
		return nil
	}
	return []string{
		"for _, name := range []string{" + strings.Join(names, ", ") + "} {",
		"if " + lacks + " {",
		`refusal.AddFieldError(name, "required", "required field")`,
		"}",
		"}",
	}
}

// defaultOf is the Go literal of the default of column, a column a row
// requires, as the row holds it: the ORM's CreateOne writes the row's
// value of such a column, so a create that leaves it unsaid writes the
// schema's default itself.
func (b *tableBuilder) defaultOf(table *sqlutil.TableModel, c *sqlutil.ColumnModel) (string, error) {
	raw := *c.Default
	name := c.Def.TypeRef.Name
	trimmed := strings.TrimSpace(raw)
	switch {
	case c.Def.TypeRef.IsArray || c.Def.TypeRef.IsMap:
		// Only an empty one: a default is JSON text, which Go has no literal of.
		if held, ok := goMemberOf(b.dbTypes, b.alias, c.Def); ok && (trimmed == "[]" || trimmed == "{}") {
			return held.valueType + "{}", nil
		}
	case b.dbTypes.isEnum(name):
		return b.alias + "." + name + "(" + strconv.Quote(raw) + ")", nil
	case name == codegen.PrimitiveBoolean || c.Class.BoolLike:
		if lower := strings.ToLower(trimmed); lower == "true" || lower == "false" {
			return lower, nil
		}
	case c.Class.IntLike:
		if _, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return trimmed, nil
		}
	case name == codegen.PrimitiveNumber || c.Class.FloatLike:
		if _, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return trimmed, nil
		}
	case name == codegen.PrimitiveString || ((c.Class.StringLike || c.Class.Decimal || c.Class.DateLike) && !c.Class.UUIDLike && !c.Class.DateTimeLike):
		return strconv.Quote(raw), nil
	}
	return "", unserved("a create of %s leaves %s to its default, %s, which the Go server cannot write as a value of %s", table.Type, c.Field, raw, name)
}

// create models the body of a create: a row of the path's parents, the
// members the body sets and the defaults of the columns it leaves unsaid,
// through the repository's CreateOne.
func (b *tableBuilder) create(owner string, h *TableHandler, body *tableView, parents map[string]*sqlutil.ColumnModel, endpoint EndpointInfo, asView string, operation *ir.TableOperation) error {
	members, err := b.bodyMembers(owner, body, operation)
	if err != nil {
		return err
	}
	typeName := body.model.Type
	// A table that composes behaviors is created from <Type>Create, which
	// leaves the fields its behaviors own to the core (D103).
	if len(body.table.TableBehaviors()) > 0 {
		h.Body = append(h.Body, "row := &orm."+typeName+"Create{}")
	} else {
		h.Body = append(h.Body, "row := &"+b.alias+"."+typeName+"{}")
	}

	// to is the row's member a write sets for column, and the statements
	// that make it settable: a relation that may be absent is a pointer.
	to := func(field *ir.FieldDef, column *sqlutil.ColumnModel) (rowMember, []string, error) {
		target, err := b.rowMemberOf(owner, body, field, column, "row")
		if err != nil {
			return rowMember{}, nil, err
		}
		var before []string
		if target.relation != "" {
			before = []string{target.relation + " = &" + b.alias + "." + column.Relation + "{}"}
		}
		return target, before, nil
	}

	byMember := map[string]bodyMember{}
	for _, m := range members {
		byMember[m.field.Name] = m
	}
	for i := range body.model.Columns {
		c := &body.model.Columns[i]
		name := member(c)
		m, inBody := byMember[name]
		if inBody {
			c = m.column
		}
		_, isParent := parents[name]
		if c.Def == nil || c.Internal || c.Audit != "" || c.Def.Owned() || c.Relation != "" || c.Key || isParent {
			continue
		}
		if !c.Required || c.Default == nil || c.DefaultsToNow() {
			continue
		}
		if inBody && m.field.Required {
			continue
		}
		// A column the row requires and the request may leave unsaid:
		// the schema's default, which a member the body sets replaces.
		literal, err := b.defaultOf(body.model, c)
		if err != nil {
			return err
		}
		h.Body = append(h.Body, "row."+codegen.ToPascalCase(c.Field)+" = "+literal)
	}

	for _, param := range endpoint.PathParams {
		column, ok := parents[param.Name]
		if !ok {
			continue
		}
		field := &ir.FieldDef{Name: param.Name}
		target, before, err := to(field, column)
		if err != nil {
			return err
		}
		h.Body = append(h.Body, before...)
		paramFrom := goMember{valueType: target.held.valueType, canonical: target.held.canonical}
		paramConvert := ""
		if target.held.enum != "" {
			paramConvert = target.held.valueType
		}
		h.Body = append(h.Body, assign(target.expr, target.held, param.GoName, paramFrom, paramConvert, false)...)
	}

	for _, m := range members {
		if m.start {
			continue
		}
		if _, isParent := parents[m.field.Name]; isParent {
			return fmt.Errorf("apigen: operation %s: its body %s sets %s, the relation the path's {%s} sets; the loader refuses it on a @tableOperation (D106)", owner, body.def.Name, m.field.Name, m.field.Name)
		}
		target, before, err := to(m.field, m.column)
		if err != nil {
			return err
		}
		if (m.held.enum == "") != (target.held.enum == "") {
			return fmt.Errorf("apigen: operation %s: its body %s holds %s as %s, and %s holds %s as another kind of value (D106)", owner, body.def.Name, m.field.Name, typeLabel(m.field.TypeRef), typeName, m.column.Field)
		}
		// Under its condition a pointer is not nil: its value is read.
		condition := b.set(m)
		source, held := m.input, m.held
		convertJSON := m.convert == "" && m.held.canonical != target.held.canonical
		if convertJSON {
			b.info.UsesConvert, b.info.UsesJSON = true, true
		}
		if condition != "" && held.pointer && (m.convert != "" || convertJSON || !target.held.pointer) {
			source, held = "*"+m.input, goMember{enum: held.enum, valueType: held.valueType, canonical: held.canonical}
		}
		lines := append(before, unbraced(assign(target.expr, target.held, source, held, m.convert, convertJSON), condition != "")...)
		if condition != "" {
			lines = append(append([]string{"if " + condition + " {"}, lines...), "}")
		}
		h.Body = append(h.Body, lines...)
	}
	// The row rule's members name the caller in the new row (D108):
	// createdBy as the repository stamps it, each other one set here,
	// after the body's, which the loader holds from setting one.
	type createCallerMember struct {
		name   string
		column *sqlutil.ColumnModel
		held   string
	}
	var callerMembers []createCallerMember
	allIdentityUUID := b.info.CallerUUIDType == "IdentityUUID"
	for _, name := range operation.By {
		column := body.column(name)
		if column == nil {
			return fmt.Errorf("apigen: operation %s: its row rule names %s, which is no member of %s; the loader holds a @tableOperation's rule to its table (D108)", owner, name, typeName)
		}
		if column.Audit != "" {
			continue
		}
		if _, set := byMember[name]; set {
			return fmt.Errorf("apigen: operation %s: its body %s sets %s, the member its row rule sets to the caller; the loader refuses it on a @tableOperation (D108)", owner, body.def.Name, name)
		}
		held := rowScalar(b.tables, column)
		if held != uuidScalar || (!column.IsIDList() && column.Filter != sqlutil.FilterUUID) {
			allIdentityUUID = false
		}
		callerMembers = append(callerMembers, createCallerMember{name: name, column: column, held: held})
	}
	if len(callerMembers) > 0 && allIdentityUUID {
		var callers []string
		for _, cm := range callerMembers {
			if cm.column.IsIDList() {
				// A list of ids holds the caller alone (#735).
				callers = append(callers, "row."+codegen.ToPascalCase(cm.column.Field)+" = []"+b.alias+".IdentityUUID{caller}")
				continue
			}
			target, before, err := to(&ir.FieldDef{Name: cm.name}, cm.column)
			if err != nil {
				return err
			}
			callers = append(callers, before...)
			callers = append(callers, assign(target.expr, target.held, "caller", goMember{valueType: target.held.valueType, canonical: target.held.canonical}, "", false)...)
		}
		b.info.UsesRowRules, b.info.UsesRowCreate = true, true
		h.Body = append(h.Body,
			"caller, named := tableCallerID(ctx)",
			"if !named {",
			"return tableUnnamedCaller(ctx, "+strconv.Quote(typeName)+")",
			"}")
		h.Body = append(h.Body, callers...)
	} else if len(callerMembers) > 0 {
		var callers []string
		for _, cm := range callerMembers {
			goField := codegen.ToPascalCase(cm.column.Field)
			varName := "caller" + goField
			switch {
			case cm.column.IsIDList():
				def, ok := b.dbTypes.findScalarDef(cm.held)
				if !ok {
					return unserved("its row rule names %s, a list of %s, which the database's types package has no parser for (D108)", cm.name, cm.held)
				}
				tokens := codegen.BuildScalarTokens(cm.held)
				if !codegen.BuildScalarTraits(def, tokens, def.TypeMappings["go"]).IsUUIDLike {
					return unserved("its row rule names %s, a list of %s, which is no UUID scalar (D108)", cm.name, cm.held)
				}
				callers = append(callers,
					varName+", err := "+b.alias+".Parse"+tokens.Symbol+"(subject)",
					"if err != nil {",
					"return tableUnnamedCaller(ctx, "+strconv.Quote(typeName)+")",
					"}",
					"row."+goField+" = []"+b.alias+"."+tokens.Symbol+"{"+varName+"}")
			case cm.column.Filter == sqlutil.FilterUUID:
				def, ok := b.dbTypes.findScalarDef(cm.held)
				if !ok {
					return unserved("its row rule names %s, which holds %s, which the database's types package has no parser for (D108)", cm.name, cm.held)
				}
				tokens := codegen.BuildScalarTokens(cm.held)
				if !codegen.BuildScalarTraits(def, tokens, def.TypeMappings["go"]).IsUUIDLike {
					return unserved("its row rule names %s, which holds %s, which is no UUID scalar (D108)", cm.name, cm.held)
				}
				target, before, err := to(&ir.FieldDef{Name: cm.name}, cm.column)
				if err != nil {
					return err
				}
				callers = append(callers,
					varName+", err := "+b.alias+".Parse"+tokens.Symbol+"(subject)",
					"if err != nil {",
					"return tableUnnamedCaller(ctx, "+strconv.Quote(typeName)+")",
					"}")
				callers = append(callers, before...)
				callers = append(callers, assign(target.expr, target.held, varName, goMember{valueType: target.held.valueType, canonical: target.held.canonical}, "", false)...)
			case cm.column.Filter == sqlutil.FilterString:
				target, before, err := to(&ir.FieldDef{Name: cm.name}, cm.column)
				if err != nil {
					return err
				}
				switch {
				case cm.held == codegen.PrimitiveString:
					callers = append(callers, before...)
					callers = append(callers, assign(target.expr, target.held, "subject", goMember{valueType: target.held.valueType, canonical: target.held.canonical}, "", false)...)
				case b.dbTypes.isEnum(cm.held):
					callers = append(callers, before...)
					callers = append(callers, assign(target.expr, target.held, "subject", goMember{valueType: "string", canonical: "string"}, b.alias+"."+cm.held, false)...)
				default:
					def, ok := b.dbTypes.findScalarDef(cm.held)
					if !ok || def.StructuredJSONType() != "" || def.IsAnyJSON() {
						return unserved("its row rule names %s, which holds %s, which the Go server cannot set from the caller's subject (D108)", cm.name, cm.held)
					}
					tokens := codegen.BuildScalarTokens(cm.held)
					traits := codegen.BuildScalarTraits(def, tokens, def.TypeMappings["go"])
					if !def.HasCustomParse && (def.LanguagePrimitive != ir.LanguageString || traits.IsObjectLike) {
						return unserved("its row rule names %s, which holds %s, which the database's types package has no parser for (D108)", cm.name, cm.held)
					}
					callers = append(callers,
						varName+", err := "+b.alias+".Parse"+tokens.Symbol+"(subject)",
						"if err != nil {",
						"return tableUnnamedCaller(ctx, "+strconv.Quote(typeName)+")",
						"}")
					callers = append(callers, before...)
					callers = append(callers, assign(target.expr, target.held, varName, goMember{valueType: target.held.valueType, canonical: target.held.canonical}, "", false)...)
				}
			default:
				return unserved("its row rule names %s, which holds %s, which the Go server cannot set from the caller's subject (D108)", cm.name, cm.held)
			}
		}
		b.info.UsesRowSubject, b.info.UsesRowCreate = true, true
		h.Body = append(h.Body,
			"{",
			"subject := runtimesession.GetPrincipalID(ctx)",
			`if subject == "" {`,
			"return tableUnnamedCaller(ctx, "+strconv.Quote(typeName)+")",
			"}")
		h.Body = append(h.Body, callers...)
		h.Body = append(h.Body, "}")
	}
	if len(operation.Behaviors) > 0 {
		behaviorLines, err := b.createBehaviorOpts(owner, body, operation)
		if err != nil {
			return err
		}
		h.Body = append(h.Body, behaviorLines...)
		h.Body = append(h.Body,
			"created, err := repo.CreateOne(ctx, row, createOpts...)",
			"if err != nil {",
			"return err",
			"}")
	} else {
		h.Body = append(h.Body,
			"created, err := repo.CreateOne(ctx, row)",
			"if err != nil {",
			"return err",
			"}")
	}
	if len(operation.Starts) > 0 {
		// The state the body names for the row to start in (D109): the row is
		// created in its Workflow's initial state, then moved by the Workflow's
		// own transition inside this transaction as the route's caller. Any
		// refusal rolls the create back.
		createdKey, err := b.rowKeyOf(owner, body, "created")
		if err != nil {
			return err
		}
		h.Body = append(h.Body, "moved := false")
		for _, name := range operation.Starts {
			m, ok := byMember[name]
			if !ok || !m.start {
				return fmt.Errorf("apigen: operation %s: its @tableOperation starts %s, which its body %s does not hold (D109)", owner, name, body.def.Name)
			}
			current, err := b.rowMemberOf(owner, body, m.field, m.column, "created")
			if err != nil {
				return err
			}
			value := m.input
			if m.held.pointer {
				value = "*" + m.input
			}
			curExpr := current.expr
			if current.held.pointer {
				curExpr = "*" + current.expr
			}
			if strings.HasPrefix(current.held.canonical, "workflow:") {
				curExpr = "string(" + curExpr + ")"
			}
			diff := value + " != " + curExpr
			if current.held.pointer {
				diff = "(" + current.expr + " == nil || " + diff + ")"
			}
			condition := diff
			if setCond := b.set(m); setCond != "" {
				condition = setCond + " && " + diff
			}
			fieldGo := codegen.ToPascalCase(m.column.Field)
			paramsType := "orm." + typeName + fieldGo + "TransitionParams"
			stateType := "orm." + typeName + fieldGo + "State"
			h.Body = append(h.Body,
				"if "+condition+" {",
				"if _, err := repo."+fieldGo+"().Transition(ctx, "+createdKey+", "+paramsType+"{To: "+stateType+"("+value+")}); err != nil {",
				"return err",
				"}",
				"moved = true",
				"}")
		}
		if len(operation.Include) == 0 {
			h.Body = append(h.Body,
				"if moved {",
				"if created, err = repo.GetOne(ctx, "+createdKey+", nil); err != nil {",
				"return err",
				"}",
				"}")
		}
	}
	if len(operation.Include) > 0 {
		createdKey, err := b.rowKeyOf(owner, body, "created")
		if err != nil {
			return err
		}
		h.Body = append(h.Body, b.fieldsLines(typeName, operation.Include, "readFields")...)
		h.Body = append(h.Body,
			"if created, err = repo.GetOne(ctx, "+createdKey+", &orm."+typeName+"GetOptions{Fields: readFields}); err != nil {",
			"return err",
			"}")
	}
	refusals := b.refusals(refuseEach(needed(members), memberIsUnset), members, false)
	if len(refusals) > 0 || slices.ContainsFunc(h.Body, func(line string) bool { return strings.Contains(line, "members.set(") }) {
		b.info.UsesMembers = true
		h.Before = append(append(h.Before, tableMembersLines...), refusals...)
	}
	h.Body = append(h.Body, b.viewLines(asView, "created", "view", true)...)
	h.Body = append(h.Body, "result = &view", "return nil")
	return nil
}

// createBehaviorOpts models the statements that collect each non-absent
// create-parameter member of input.Behaviors into orm.CreateOptions (#729),
// omitting absent or null members so the repository passes only provided
// behavior entries to the behaviors' core.
func (b *tableBuilder) createBehaviorOpts(owner string, body *tableView, operation *ir.TableOperation) ([]string, error) {
	var behaviorsField *ir.FieldDef
	for _, field := range body.def.Fields {
		if field != nil && field.Name == ir.TableOperationBehaviors && field.Origin == ir.OriginBehavior {
			behaviorsField = field
			break
		}
	}
	if behaviorsField == nil {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names create behaviors %v, and its body %s holds no expanded %s field; load the schema before generating (#729)", owner, operation.Behaviors, body.def.Name, ir.TableOperationBehaviors)
	}
	behaviorsType := b.source.schema.Types[behaviorsField.TypeRef.Name]
	if behaviorsType == nil {
		return nil, fmt.Errorf("apigen: operation %s: its body %s.%s names %s, which %s does not declare (#729)", owner, body.def.Name, ir.TableOperationBehaviors, behaviorsField.TypeRef.Name, b.source.schema.Name)
	}
	fieldByName := make(map[string]*ir.FieldDef, len(behaviorsType.Fields))
	for _, field := range behaviorsType.Fields {
		if field != nil {
			fieldByName[field.Name] = field
		}
	}
	b.info.UsesJSON = true
	var lines []string
	lines = append(lines, "var createOpts []orm.CreateOptions")
	if body.def.Role == ir.RoleAPIInput {
		lines = append(lines, "if givenBehaviors, ok := input.Behaviors.Get(); ok && givenBehaviors != nil {")
	} else {
		lines = append(lines, "if givenBehaviors := input.Behaviors; givenBehaviors != nil {")
	}
	lines = append(lines, "createBehaviors := map[string]any{}")
	for _, member := range operation.Behaviors {
		memberField := fieldByName[member]
		if memberField == nil {
			return nil, fmt.Errorf("apigen: operation %s: its @tableOperation names create behavior %q, which %s does not declare (#729)", owner, member, behaviorsType.Name)
		}
		if memberField.TypeRef.IsArray || memberField.TypeRef.IsMap || b.source.schema.Types[memberField.TypeRef.Name] == nil {
			return nil, unserved("its create behavior %s has non-struct create parameters (%s), which the Go ORM does not take in CreateOptions so far (#729)", member, typeLabel(memberField.TypeRef))
		}
		goField := codegen.ToPascalCase(member)
		paramsType := "orm." + memberField.TypeRef.Name
		if behaviorsType.Role == ir.RoleAPIInput {
			lines = append(lines,
				"if v, ok := givenBehaviors."+goField+".Get(); ok && v != nil {",
				"var params "+paramsType,
				"if data, err := json.Marshal(v); err != nil {",
				"return err",
				"} else if err := json.Unmarshal(data, &params); err != nil {",
				"return err",
				"}",
				"createBehaviors["+strconv.Quote(member)+"] = params",
				"}")
		} else {
			lines = append(lines,
				"if v := givenBehaviors."+goField+"; v != nil {",
				"var params "+paramsType,
				"if data, err := json.Marshal(v); err != nil {",
				"return err",
				"} else if err := json.Unmarshal(data, &params); err != nil {",
				"return err",
				"}",
				"createBehaviors["+strconv.Quote(member)+"] = params",
				"}")
		}
	}
	lines = append(lines,
		"if len(createBehaviors) > 0 {",
		"createOpts = append(createOpts, orm.CreateOptions{Behaviors: createBehaviors})",
		"}",
		"}")
	return lines, nil
}

// refusals are the statements that refuse a body at its members, with the
// 400 a field validation error of the input gets, before a create's
// transaction and, in an update's, once the row is found, so a row that
// does not exist is not found whatever the body holds: what checks, the
// statements of refuseEach, refuse, and a zero the body holds for a member Go
// declares as a value, text or a number that may be absent, when the
// member's rules refuse it. The generated type's Validate reads such a
// zero as a member left out, and checks nothing of it; the body's own
// JSON says it is there.
func (b *tableBuilder) refusals(checks []string, members []bodyMember, inTransaction bool) []string {
	for _, m := range members {
		if m.field.Required || m.held.pointer || m.held.nilable || m.held.enum != "" {
			continue
		}
		name := strconv.Quote(m.field.Name)
		refuse := func(zero, validator, message string) {
			checks = append(checks,
				"if members.set("+name+") && "+m.input+" == "+zero+" {",
				"refusal.AddFieldError("+name+", "+strconv.Quote(validator)+", "+strconv.Quote(message)+")",
				"}")
		}
		switch m.field.TypeRef.Name {
		case codegen.PrimitiveString:
			if min := m.field.ValidateMinLength; min != nil && *min > 0 {
				refuse(`""`, "minLength", fmt.Sprintf("must be at least %d characters", *min))
			}
			if pattern, err := regexp.Compile(m.field.ValidatePattern); m.field.ValidatePattern != "" && err == nil && !pattern.MatchString("") {
				refuse(`""`, "pattern", "invalid format")
			}
		case codegen.PrimitiveNumber:
			if min := m.field.ValidateMin; min != nil && *min > 0 {
				refuse("0", "min", fmt.Sprintf("must be at least %g", *min))
			}
			if max := m.field.ValidateMax; max != nil && *max < 0 {
				refuse("0", "max", fmt.Sprintf("must be at most %g", *max))
			}
		}
	}
	if len(checks) == 0 {
		return nil
	}
	refused := "return nil, &tableRefusal{errors: refusal}"
	if inTransaction {
		refused = "return &tableRefusal{errors: refusal}"
	}
	lines := append([]string{"refusal := types.NewValidationErrors()"}, checks...)
	return append(lines, "if refusal.HasErrors() {", refused, "}")
}

// tableMembersLines read the members of a body from its own JSON.
var tableMembersLines = []string{
	"members, err := tableMembersOf(raw)",
	"if err != nil {",
	"return nil, err",
	"}",
}

// update models the body of an update: the members the request's JSON
// holds, a value set and a null clearing a column that may be null, through
// the repository's UpdateOne, which a body of no member does not call. A
// null for a column that may not be null is refused at its member, once
// the row is found. A restore's body (#1360) is an update's, whose members
// the repository's Restore writes in the statement that brings the row
// back, which it runs for a body of no member too.
func (b *tableBuilder) update(owner string, h *TableHandler, body *tableView, rowKey, asView string, operation *ir.TableOperation) error {
	members, err := b.bodyMembers(owner, body, nil)
	if err != nil {
		return err
	}
	typeName := body.model.Type
	var td *ir.TypeDef
	if b.db != nil {
		td = b.db.Types[typeName]
	}
	b.info.UsesMembers = true
	h.Before = append(h.Before, tableMembersLines...)
	var required []string
	restores := operation != nil && operation.Kind == ir.TableOperationRestore
	lines := []string{"update := &orm." + typeName + "Update{}"}
	var changed []string
	if !restores {
		lines = append(lines, "changed := false")
		changed = []string{"changed = true"}
	}
	for _, m := range members {
		if m.field.Required {
			return fmt.Errorf("apigen: operation %s: its body %s requires %s; an update's members are all optional, which the loader holds a @tableOperation to (D106)", owner, body.def.Name, m.field.Name)
		}
		if m.column.Key {
			return fmt.Errorf("apigen: operation %s: its body %s sets %s, the key of %s, which never changes (D106)", owner, body.def.Name, m.field.Name, typeName)
		}
		goField := codegen.ToPascalCase(m.column.Field)
		target := "update." + goField
		var dbHeld goMember
		if m.column.Relation != "" {
			target += "ID"
			rm, err := b.rowMemberOf(owner, body, m.field, m.column, "row")
			if err != nil {
				return err
			}
			dbHeld = rm.held
		} else {
			if (m.held.enum == "") != (m.column.Def == nil || !b.dbTypes.isEnum(m.column.Def.TypeRef.Name)) {
				return fmt.Errorf("apigen: operation %s: its body %s holds %s as %s, and %s holds %s as another kind of value (D106)", owner, body.def.Name, m.field.Name, typeLabel(m.field.TypeRef), typeName, m.column.Field)
			}
			var ok bool
			dbHeld, ok = goMemberOf(b.dbTypes, b.alias, m.column.Def)
			if !ok {
				return unservable(owner, body, m.field)
			}
		}
		name := strconv.Quote(m.field.Name)
		updateTo := goMember{pointer: true, nilable: true, enum: dbHeld.enum, valueType: dbHeld.valueType, canonical: dbHeld.canonical}
		convertJSON := m.convert == "" && m.held.canonical != updateTo.canonical
		if convertJSON {
			b.info.UsesConvert, b.info.UsesJSON = true, true
		}
		value := assign(target, updateTo, m.input, m.held, m.convert, convertJSON)
		// An update's member is a pointer to the value, whatever the
		// body's Go type holds: a pointer's value is copied.
		if m.held.pointer && m.convert == "" && !convertJSON {
			value = []string{"if " + m.input + " != nil {", "value := *" + m.input, target + " = &value", "}"}
		}
		value = unbraced(value, true)
		canTransition := ""
		if td != nil && m.column.Relation == "" && m.column.Def != nil && td.StateMachineOf(m.column.Field) != nil {
			canTransition = b.alias + "." + typeName + "CanTransition" + goField
		}
		if m.column.Required {
			required = append(required, name)
			lines = append(lines, "if members.set("+name+") {")
			lines = append(lines, value...)
			if canTransition != "" {
				label := strconv.Quote(typeName + "." + m.field.Name + " cannot move from ")
				lines = append(lines,
					"if "+target+" != nil && !"+canTransition+"(row."+goField+", *"+target+") {",
					`return ConflictError(`+label+`+string(row.`+goField+`)+" to "+string(*`+target+`), nil).WithCode("conflict")`,
					"}")
			}
			lines = append(append(lines, changed...), "}")
			continue
		}
		lines = append(lines, "switch {", "case members.null("+name+"):")
		if canTransition != "" {
			b.info.UsesStateTransition = true
			label := strconv.Quote(typeName + "." + m.field.Name + " cannot move from ")
			lines = append(lines,
				"if !"+canTransition+"(row."+goField+", nil) {",
				`return ConflictError(`+label+`+tableStateName(row.`+goField+`)+" to null", nil).WithCode("conflict")`,
				"}")
		}
		lines = append(append(append(lines, target+"SetNull = true"), changed...), "case members.set("+name+"):")
		lines = append(lines, value...)
		if canTransition != "" {
			b.info.UsesStateTransition = true
			label := strconv.Quote(typeName + "." + m.field.Name + " cannot move from ")
			lines = append(lines,
				"if "+target+" != nil && !"+canTransition+"(row."+goField+", "+target+") {",
				`return ConflictError(`+label+`+tableStateName(row.`+goField+`)+" to "+tableStateName(`+target+`), nil).WithCode("conflict")`,
				"}")
		}
		lines = append(append(lines, changed...), "}")
	}
	h.Body = append(h.Body, b.refusals(refuseEach(required, memberIsNull), members, true)...)
	h.Body = append(h.Body, lines...)
	if restores {
		h.Body = append(h.Body, b.restoreLines(operation, rowKey, "update", asView)...)
		return nil
	}
	h.Body = append(h.Body,
		"if changed {",
		"if row, err = repo.UpdateOne(ctx, "+rowKey+", update); err != nil {",
		"return err",
		"}")
	if operation != nil && len(operation.Include) > 0 {
		h.Body = append(h.Body, b.fieldsLines(typeName, operation.Include, "readFields")...)
		h.Body = append(h.Body,
			"if row, err = repo.GetOne(ctx, "+rowKey+", &orm."+typeName+"GetOptions{Fields: readFields}); err != nil {",
			"return err",
			"}")
	}
	h.Body = append(h.Body, "}")
	h.Body = append(h.Body, b.viewLines(asView, "row", "view", true)...)
	h.Body = append(h.Body, "result = &view", "return nil")
	return nil
}

// restoreLines bring back the deleted row a restore found, with patch, the
// members its body sets, or nil, and answer its view as it is live (#1360).
func (b *tableBuilder) restoreLines(to *ir.TableOperation, rowKey, patch, asView string) []string {
	lines := []string{
		"restored, err := repo.Restore(ctx, " + rowKey + ", " + patch + ")",
		"if err != nil {",
		"return err",
		"}",
	}
	if len(to.Include) > 0 {
		lines = append(lines, b.fieldsLines(to.Type, to.Include, "readFields")...)
		lines = append(lines,
			"if restored, err = repo.GetOne(ctx, "+rowKey+", &orm."+to.Type+"GetOptions{Fields: readFields}); err != nil {",
			"return err",
			"}")
	}
	lines = append(lines, b.viewLines(asView, "restored", "view", true)...)
	return append(lines, "result = &view", "return nil")
}

// upsert models the body of a PUT upsert (#679): creates or replaces the row
// named by the path's {key} through repo.UpsertOne keyed by its primary key.
func (b *tableBuilder) upsert(owner string, h *TableHandler, result, body *tableView, parents map[string]*sqlutil.ColumnModel, endpoint EndpointInfo, keyParam Param, keyCond, asView string, operation *ir.TableOperation) error {
	members, err := b.bodyMembers(owner, body, operation)
	if err != nil {
		return err
	}
	typeName := body.model.Type
	keyCol := result.model.KeyColumn()
	if keyCol == nil {
		return fmt.Errorf("apigen: operation %s: %s has no key (D106)", owner, typeName)
	}
	var td *ir.TypeDef
	if b.db != nil {
		td = b.db.Types[typeName]
	}

	if len(body.table.TableBehaviors()) > 0 {
		h.Body = append(h.Body, "row := &orm."+typeName+"Create{}")
	} else {
		h.Body = append(h.Body, "row := &"+b.alias+"."+typeName+"{}")
	}
	h.Body = append(h.Body, "update := &orm."+typeName+"Update{}")

	to := func(field *ir.FieldDef, column *sqlutil.ColumnModel) (rowMember, []string, error) {
		target, err := b.rowMemberOf(owner, body, field, column, "row")
		if err != nil {
			return rowMember{}, nil, err
		}
		var before []string
		if target.relation != "" {
			before = []string{target.relation + " = &" + b.alias + "." + column.Relation + "{}"}
		}
		return target, before, nil
	}

	// Set the primary key from the path parameter.
	keyTarget, _, err := to(&ir.FieldDef{Name: keyParam.Name}, keyCol)
	if err != nil {
		return err
	}
	keyFrom := goMember{valueType: keyTarget.held.valueType, canonical: keyTarget.held.canonical}
	keyConvert := ""
	if keyTarget.held.enum != "" {
		keyConvert = keyTarget.held.valueType
	}
	h.Body = append(h.Body, assign(keyTarget.expr, keyTarget.held, keyParam.GoName, keyFrom, keyConvert, false)...)

	byMember := map[string]bodyMember{}
	for _, m := range members {
		byMember[m.field.Name] = m
	}
	for i := range body.model.Columns {
		c := &body.model.Columns[i]
		name := member(c)
		m, inBody := byMember[name]
		if inBody {
			c = m.column
		}
		_, isParent := parents[name]
		if c.Def == nil || c.Internal || c.Audit != "" || c.Def.Owned() || c.Relation != "" || c.Key || isParent {
			continue
		}
		if !c.Required || c.Default == nil || c.DefaultsToNow() {
			continue
		}
		if inBody && m.field.Required {
			continue
		}
		literal, err := b.defaultOf(body.model, c)
		if err != nil {
			return err
		}
		h.Body = append(h.Body, "row."+codegen.ToPascalCase(c.Field)+" = "+literal)
	}

	// Set parents on both row and update.
	var parentConds []string
	for _, param := range endpoint.PathParams {
		column, ok := parents[param.Name]
		if !ok {
			continue
		}
		cond, err := b.keyCondition(column, param)
		if err != nil {
			return err
		}
		parentConds = append(parentConds, cond)
		field := &ir.FieldDef{Name: param.Name}
		target, before, err := to(field, column)
		if err != nil {
			return err
		}
		h.Body = append(h.Body, before...)
		paramFrom := goMember{valueType: target.held.valueType, canonical: target.held.canonical}
		paramConvert := ""
		if target.held.enum != "" {
			paramConvert = target.held.valueType
		}
		h.Body = append(h.Body, assign(target.expr, target.held, param.GoName, paramFrom, paramConvert, false)...)
		updateTarget := "update." + codegen.ToPascalCase(column.Field) + "ID"
		updateTo := goMember{pointer: true, nilable: true, enum: target.held.enum, valueType: target.held.valueType, canonical: target.held.canonical}
		h.Body = append(h.Body, assign(updateTarget, updateTo, param.GoName, paramFrom, paramConvert, false)...)
	}

	unset := needed(members)
	var required []string
	var stateChecks []string
	for _, m := range members {
		if m.column.Key {
			return fmt.Errorf("apigen: operation %s: its body %s sets %s, the key of %s, which the path sets (D106)", owner, body.def.Name, m.field.Name, typeName)
		}
		if _, isParent := parents[m.field.Name]; isParent {
			return fmt.Errorf("apigen: operation %s: its body %s sets %s, the relation the path's {%s} sets; the loader refuses it on a @tableOperation (D106)", owner, body.def.Name, m.field.Name, m.field.Name)
		}
		target, before, err := to(m.field, m.column)
		if err != nil {
			return err
		}
		if (m.held.enum == "") != (target.held.enum == "") {
			return fmt.Errorf("apigen: operation %s: its body %s holds %s as %s, and %s holds %s as another kind of value (D106)", owner, body.def.Name, m.field.Name, typeLabel(m.field.TypeRef), typeName, m.column.Field)
		}
		condition := b.set(m)
		source, held := m.input, m.held
		convertJSON := m.convert == "" && m.held.canonical != target.held.canonical
		if convertJSON {
			b.info.UsesConvert, b.info.UsesJSON = true, true
		}
		if condition != "" && held.pointer && (m.convert != "" || convertJSON || !target.held.pointer) {
			source, held = "*"+m.input, goMember{enum: held.enum, valueType: held.valueType, canonical: held.canonical}
		}
		rowLines := append(before, unbraced(assign(target.expr, target.held, source, held, m.convert, convertJSON), condition != "")...)
		if condition != "" {
			rowLines = append(append([]string{"if " + condition + " {"}, rowLines...), "}")
		}
		h.Body = append(h.Body, rowLines...)

		// Mirror into update (PUT replaces: optional nullable members omitted or null clear the column).
		goField := codegen.ToPascalCase(m.column.Field)
		updateTarget := "update." + goField
		if m.column.Relation != "" {
			updateTarget += "ID"
		}
		updateTo := goMember{pointer: true, nilable: true, enum: target.held.enum, valueType: target.held.valueType, canonical: target.held.canonical}
		updateVal := assign(updateTarget, updateTo, m.input, m.held, m.convert, convertJSON)
		if m.held.pointer && m.convert == "" && !convertJSON {
			updateVal = []string{"if " + m.input + " != nil {", "value := *" + m.input, updateTarget + " = &value", "}"}
		}
		updateVal = unbraced(updateVal, true)
		name := strconv.Quote(m.field.Name)
		canTransition := ""
		if td != nil && m.column.Relation == "" && m.column.Def != nil && td.StateMachineOf(m.column.Field) != nil {
			canTransition = b.alias + "." + typeName + "CanTransition" + goField
		}
		if m.column.Required {
			if !m.field.Required {
				if m.field.Default == nil && !slices.Contains(unset, name) {
					required = append(required, name)
				}
				h.Body = append(h.Body, "if members.set("+name+") {")
				h.Body = append(h.Body, updateVal...)
				if m.column.Default != nil && !m.column.DefaultsToNow() {
					// The row holds the default already, in the column's type.
					h.Body = append(h.Body, "} else {", "value := row."+goField, updateTarget+" = &value", "}")
				} else {
					h.Body = append(h.Body, "}")
				}
			} else {
				h.Body = append(h.Body, "{")
				h.Body = append(h.Body, updateVal...)
				h.Body = append(h.Body, "}")
			}
			if canTransition != "" {
				label := strconv.Quote(typeName + "." + m.field.Name + " cannot move from ")
				stateChecks = append(stateChecks,
					"if "+updateTarget+" != nil && !"+canTransition+"(existing."+goField+", *"+updateTarget+") {",
					`return ConflictError(`+label+`+string(existing.`+goField+`)+" to "+string(*`+updateTarget+`), nil).WithCode("conflict")`,
					"}")
			}
		} else {
			if m.field.Required {
				h.Body = append(h.Body, "{")
				h.Body = append(h.Body, updateVal...)
				h.Body = append(h.Body, "}")
			} else {
				h.Body = append(h.Body, "if members.set("+name+") {")
				h.Body = append(h.Body, updateVal...)
				h.Body = append(h.Body, "} else {", updateTarget+"SetNull = true", "}")
			}
			if canTransition != "" {
				b.info.UsesStateTransition = true
				label := strconv.Quote(typeName + "." + m.field.Name + " cannot move from ")
				stateChecks = append(stateChecks,
					"if "+updateTarget+"SetNull {",
					"if !"+canTransition+"(existing."+goField+", nil) {",
					`return ConflictError(`+label+`+tableStateName(existing.`+goField+`)+" to null", nil).WithCode("conflict")`,
					"}",
					"} else if "+updateTarget+" != nil && !"+canTransition+"(existing."+goField+", "+updateTarget+") {",
					`return ConflictError(`+label+`+tableStateName(existing.`+goField+`)+" to "+tableStateName(`+updateTarget+`), nil).WithCode("conflict")`,
					"}")
			}
		}
	}

	// Row-rule caller stamps on insert (same as create) and ownership / parent /
	// state-machine guard if a row with that key already exists.
	if len(operation.By) > 0 {
		reach, err := b.reach(owner, result, operation, []string{"return orm.ErrNotFound"})
		if err != nil {
			return err
		}
		conds := append([]string{keyCond}, parentConds...)
		h.Body = append(h.Body,
			"existing, existErr := repo.FindOne(ctx, &orm."+typeName+"Filter{"+keyCond+"}, nil)",
			"if existErr != nil && !errors.Is(existErr, orm.ErrNotFound) {",
			"return existErr",
			"}",
			"if existing != nil {",
			"where := &orm."+typeName+"Filter{"+strings.Join(conds, ", ")+"}",
		)
		h.Body = append(h.Body, reach...)
		h.Body = append(h.Body,
			"if _, err := repo.FindOne(ctx, where, nil); err != nil {",
			"return err",
			"}",
		)
		h.Body = append(h.Body, stateChecks...)
		h.Body = append(h.Body, "}")
	} else if len(parentConds) > 0 || len(stateChecks) > 0 {
		h.Body = append(h.Body,
			"existing, existErr := repo.FindOne(ctx, &orm."+typeName+"Filter{"+keyCond+"}, nil)",
			"if existErr != nil && !errors.Is(existErr, orm.ErrNotFound) {",
			"return existErr",
			"}",
			"if existing != nil {",
		)
		if len(parentConds) > 0 {
			conds := append([]string{keyCond}, parentConds...)
			h.Body = append(h.Body,
				"if _, err := repo.FindOne(ctx, &orm."+typeName+"Filter{"+strings.Join(conds, ", ")+"}, nil); err != nil {",
				"return err",
				"}",
			)
		}
		h.Body = append(h.Body, stateChecks...)
		h.Body = append(h.Body, "}")
	}

	// The statement inserts a whole row whether or not one holds the key, so a
	// member the row needs is refused either way.
	refusals := b.refusals(append(refuseEach(unset, memberIsUnset), refuseEach(required, memberIsNull)...), members, false)
	if len(refusals) > 0 || slices.ContainsFunc(h.Body, func(line string) bool {
		return strings.Contains(line, "members.set(") || strings.Contains(line, "members.null(")
	}) {
		b.info.UsesMembers = true
		h.Before = append(append(h.Before, tableMembersLines...), refusals...)
	}

	uniqueKey := "orm." + typeName + "UniqueBy" + codegen.ToPascalCase(keyCol.Field)
	h.Body = append(h.Body,
		"upserted, err := repo.UpsertOne(ctx, row, "+uniqueKey+", update)",
		"if err != nil {",
		"return err",
		"}",
	)
	if len(operation.Include) > 0 {
		upsertedKey, err := b.rowKeyOf(owner, body, "upserted")
		if err != nil {
			return err
		}
		h.Body = append(h.Body, b.fieldsLines(typeName, operation.Include, "readFields")...)
		h.Body = append(h.Body,
			"if upserted, err = repo.GetOne(ctx, "+upsertedKey+", &orm."+typeName+"GetOptions{Fields: readFields}); err != nil {",
			"return err",
			"}",
		)
	}
	h.Body = append(h.Body, b.viewLines(asView, "upserted", "view", true)...)
	h.Body = append(h.Body, "result = &view", "return nil")
	return nil
}

// TableRequiresCaller reports whether the handler factory of a table
// operation's route checks for a caller itself: the route requires one
// (@auth), names no permission, whose check answers a request without one,
// and no service clause, and the API's Config takes no auth middleware to
// have put one on the request (AuthWired). A project that mounts
// RegisterRoutes behind a middleware of its own is then answered 401 for a
// request it let through with no caller, where an operation it wrote would
// run its implementation.
func (r routeData) TableRequiresCaller() bool {
	served := r.ServedTable() != nil ||
		(r.BatchOf != nil && r.BatchOf.ServedTable() != nil) || r.ExportOf != nil || r.ImportOperation() != nil
	return served && r.Output != nil && !r.Output.AuthWired() &&
		r.RequiresAuth && len(r.RequiredPerms) == 0 && r.ServiceCallers == nil
}
