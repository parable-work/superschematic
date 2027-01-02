package verify

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// checkNotifyChanges validates @notifyChanges on DB tables (#696):
//   - only DB table types may carry @notifyChanges;
//   - the table must have a primary key column;
//   - every `by` member must resolve to a non-secret, non-encrypted, scalar
//     column or to-one relation key on the table, with no duplicates.
func checkNotifyChanges(schema *ir.Schema, r *Result) {
	var tables map[string]*sqlutil.TableModel
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || td.NotifyChanges == nil {
			continue
		}
		if schema.Kind != ir.SchemaKindDB || td.Role != ir.RoleDBTable {
			r.typeError(td, "@notifyChanges on %s: only DB table types may declare @notifyChanges", td.Name)
			continue
		}
		if tables == nil {
			models, err := sqlutil.TablesOf(schema, nil)
			if err != nil {
				r.typeError(td, "@notifyChanges on %s: reading tables of %s: %v", td.Name, schema.Name, err)
				return
			}
			tables = make(map[string]*sqlutil.TableModel, len(models))
			for i := range models {
				tables[models[i].Type] = &models[i]
			}
		}
		model := tables[td.Name]
		if model == nil || model.Key == "" {
			r.typeError(td, "@notifyChanges on %s: table must declare a @key primary key column", td.Name)
			continue
		}
		seen := make(map[string]bool, len(td.NotifyChanges.By))
		seenCols := make(map[string]bool, len(td.NotifyChanges.By))
		for _, member := range td.NotifyChanges.By {
			if member == "" {
				r.typeError(td, "@notifyChanges on %s: by cannot contain an empty field name", td.Name)
				continue
			}
			if seen[member] {
				r.typeError(td, "@notifyChanges on %s: by names %s twice", td.Name, member)
				continue
			}
			seen[member] = true
			col := resolveNotifyByColumn(model, member)
			if col == nil {
				r.typeError(td, "@notifyChanges on %s: by names %q, which is not a column or to-one relation key of %s", td.Name, member, td.Name)
				continue
			}
			if col.Secret {
				r.typeError(td, "@notifyChanges on %s: by cannot include secret column %q (pg_notify payloads never carry secrets)", td.Name, member)
				continue
			}
			if col.Encrypted {
				r.typeError(td, "@notifyChanges on %s: by cannot include encrypted column %q (pg_notify payloads never carry encrypted fields)", td.Name, member)
				continue
			}
			if col.Class.JSON || col.Class.List || col.IsIDList() {
				r.typeError(td, "@notifyChanges on %s: by column %q must be a scalar or to-one relation key, not a JSON or array column", td.Name, member)
				continue
			}
			if seenCols[col.Name] {
				r.typeError(td, "@notifyChanges on %s: by names column %q (%s) more than once", td.Name, col.Name, member)
				continue
			}
			seenCols[col.Name] = true
		}
	}
}

// resolveNotifyByColumn finds the SQL column of model named by a @notifyChanges
// `by` entry: either an own field name, a to-one relation's key (`<rel>Id`),
// or a to-one relation's field name (`<rel>`).
func resolveNotifyByColumn(model *sqlutil.TableModel, name string) *sqlutil.ColumnModel {
	if model == nil {
		return nil
	}
	for i := range model.Columns {
		c := &model.Columns[i]
		if c.Relation == "" && c.Field == name {
			return c
		}
		if c.Relation != "" && (c.Field+"Id" == name || c.Field == name) {
			return c
		}
	}
	return nil
}

// notifyByColumnSet returns the set of SQL column names emitted in pg_notify's
// `by` JSON object for td.
func notifyByColumnSet(td *ir.TypeDef, model *sqlutil.TableModel) map[string]bool {
	if td == nil || td.NotifyChanges == nil || model == nil {
		return nil
	}
	out := make(map[string]bool, len(td.NotifyChanges.By))
	for _, member := range td.NotifyChanges.By {
		if c := resolveNotifyByColumn(model, member); c != nil {
			out[c.Name] = true
		}
	}
	return out
}

// checkSubscribable validates @subscribable on API operations (#696) and fills
// SubscribableConfig.ResolvedWatches from @tableOperation, the result view's
// @source, or explicit `watches: [Table]` against the API's database.
// Must run after checkTableOperations so op.TableOperation is populated.
func checkSubscribable(schema *ir.Schema, in Input, r *Result) {
	type marked struct {
		set *ir.OperationSet
		op  *ir.FieldDef
	}
	var ops []marked
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil && op.Subscribable != nil {
				ops = append(ops, marked{set, op})
			}
		}
	}
	if len(ops) == 0 {
		return
	}

	first := ops[0].set.Name + "." + ops[0].op.Name
	if schema.Kind != ir.SchemaKindAPI {
		r.errorOn(first, "", "%s: @subscribable is only allowed on API operations, and %s is a %s schema", first, schema.Name, schema.Kind)
		return
	}

	dbName, _, hasDB := schema.Database()
	var dbTables map[string]*sqlutil.TableModel
	if hasDB && in.Database != nil {
		models, err := sqlutil.TablesOf(in.Database, nil)
		if err != nil {
			r.errorOn(first, "", "%s: reading the tables of %s, the API's database: %v", first, dbName, err)
			return
		}
		dbTables = make(map[string]*sqlutil.TableModel, len(models))
		for i := range models {
			dbTables[models[i].Type] = &models[i]
		}
	}

	for _, m := range ops {
		checkOneSubscribable(schema, in, dbName, hasDB, dbTables, m.set, m.op, r)
	}
}

// CheckSubscribable runs only the @subscribable verification pass (for targeted
// tests).
func CheckSubscribable(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkSubscribable(schema, in, r)
	return r
}

func checkOneSubscribable(schema *ir.Schema, in Input, dbName string, hasDB bool, dbTables map[string]*sqlutil.TableModel, set *ir.OperationSet, op *ir.FieldDef, r *Result) {
	owner := set.Name + "." + op.Name
	cfg := op.Subscribable

	if strings.ToUpper(op.HTTPMethod) != "GET" {
		method := op.HTTPMethod
		if method == "" {
			method = "non-GET"
		}
		r.errorOn(owner, "", "%s: @subscribable is only allowed on GET read operations, not %s", owner, method)
	}
	if op.Webhook {
		r.errorOn(owner, "", "%s: @subscribable cannot be combined with @webhook", owner)
	}
	if op.ManualRouteRegistration {
		r.errorOn(owner, "", "%s: @subscribable cannot be combined with @manualRouteRegistration", owner)
	}
	if op.FileDownload != nil {
		r.errorOn(owner, "", "%s: @subscribable cannot be used on a FileDownload operation", owner)
	}
	if op.HTTPBinaryStream != nil {
		r.errorOn(owner, "", "%s: @subscribable cannot be combined with @httpBinaryStream", owner)
	}
	if set.Encrypted || op.Encrypted {
		r.errorOn(owner, "", "%s: @subscribable cannot be used on an encrypted operation", owner)
	}
	for _, err := range ir.ValidateSubscribableConfig(owner, cfg) {
		r.errorf("", "%v", err)
	}

	if !hasDB {
		r.errorOn(owner, "", "%s: @subscribable watches tables of the API's database, and %s connects to no database: set its authDb or declare one DB dependency", owner, schema.Name)
		return
	}
	if in.Database == nil {
		r.errorOn(owner, "", "%s: @subscribable watches tables of %s, the API's database, which the loader could not read", owner, dbName)
		return
	}

	watches, ok := resolveSubscribableWatches(schema, in.Database, in.DatabaseQueryTables, dbName, dbTables, owner, op, r)
	if !ok {
		return
	}
	cfg.ResolvedWatches = watches
}

func resolveSubscribableWatches(schema, db *ir.Schema, queryTablesLock map[string][]string, dbName string, dbTables map[string]*sqlutil.TableModel, owner string, op *ir.FieldDef, r *Result) ([]ir.SubscriptionWatch, bool) {
	cfg := op.Subscribable
	var tableNames []string
	var primaryTableOp *ir.TableOperation

	switch {
	case len(cfg.Watches) > 0:
		tableNames = append(tableNames, cfg.Watches...)
		if op.TableOperation != nil && !op.TableOperation.Projection {
			primaryTableOp = op.TableOperation
		}
	case op.TableOperation != nil && op.TableOperation.Type != "":
		if op.TableOperation.Projection {
			tableNames = projectionTables(db, op.TableOperation.Type)
		} else {
			tableNames = []string{op.TableOperation.Type}
			primaryTableOp = op.TableOperation
		}
	default:
		if td := schema.Types[op.TypeRef.Name]; td != nil && td.Source != nil {
			svc, target := splitTarget(td.Source.Target)
			if svc == dbName {
				if src := db.Types[target]; src != nil {
					switch {
					case src.Projection != nil:
						tableNames = projectionTables(db, target)
					case src.Role == ir.RoleDBTable:
						tableNames = []string{target}
					case src.Role == ir.RoleQuery && src.Query != nil:
						tableNames = queryWatchedTables(db, src, queryTablesLock)
					default:
						tableNames = queryWatchedTablesByRow(db, target, queryTablesLock)
					}
				}
			}
		} else if op.TypeRef.Name != "" {
			svc, target := splitTarget(op.TypeRef.Name)
			if svc == "" || svc == dbName {
				if target == "" {
					target = op.TypeRef.Name
				}
				tableNames = queryWatchedTablesByRow(db, target, queryTablesLock)
			}
		}
	}

	if len(tableNames) == 0 {
		r.errorOn(owner, "", "%s: @subscribable could not derive any watched tables; declare @tableOperation(), return a @source view of a %s table or @query row, or pass @subscribable({ watches: [Table] })", owner, dbName)
		return nil, false
	}

	var watches []ir.SubscriptionWatch
	allValid := true
	seen := make(map[string]bool, len(tableNames))
	for _, tableName := range tableNames {
		if seen[tableName] {
			continue
		}
		seen[tableName] = true
		td := db.Types[tableName]
		if td == nil || td.Role != ir.RoleDBTable {
			r.errorOn(owner, "", "%s: @subscribable watches %q, which is not a table of database %s", owner, tableName, dbName)
			allValid = false
			continue
		}
		model := dbTables[tableName]
		if model == nil || model.Key == "" {
			r.errorOn(owner, "", "%s: @subscribable watches %s, which has no primary key table model in %s", owner, tableName, dbName)
			allValid = false
			continue
		}
		if td.NotifyChanges == nil {
			r.errorOn(owner, "", "%s: @subscribable watches table %s of %s, which does not declare @notifyChanges(); add @notifyChanges() to %s in %s", owner, tableName, dbName, tableName, dbName)
			allValid = false
			continue
		}
		watch := ir.SubscriptionWatch{
			Table:          tableName,
			SQLTable:       model.Name,
			AudienceScoped: td.Audience != nil,
		}
		if td.Audience != nil && !op.Auth {
			r.errorOn(owner, "", "%s: @subscribable watches @audience table %s, which requires per-subscriber visibility filtering and cannot skip authentication", owner, tableName)
			allValid = false
			continue
		}
		if primaryTableOp != nil && primaryTableOp.Type == tableName {
			narrowTableOpWatch(&watch, primaryTableOp, td, model)
		}
		if keyed := watchKeyOf(cfg, tableName); keyed != nil {
			if primaryTableOp != nil && primaryTableOp.Type == tableName {
				r.errorOn(owner, "", "%s: @subscribable watches entry for %s names a key, and the operation's @tableOperation already narrows its watch of %s to its path; write the class alone, %s", owner, tableName, tableName, tableName)
				allValid = false
				continue
			}
			if !narrowKeyedWatch(&watch, keyed, op, td, model, owner, r) {
				allValid = false
				continue
			}
		}
		watches = append(watches, watch)
	}
	if !allValid || len(watches) == 0 {
		return nil, false
	}
	if cfg.IsDelta() {
		// Validate that mode: "delta" declares a monotonic cursor field present on
		// the primary watched table (#927).
		primaryTable := watches[0].Table
		if primaryTableOp != nil && primaryTableOp.Type != "" {
			primaryTable = primaryTableOp.Type
		}
		primaryModel := dbTables[primaryTable]
		col := resolveNotifyByColumn(primaryModel, cfg.CursorField)
		if col == nil {
			r.errorOn(owner, "", "%s: @subscribable mode %q cursorField %q is not a column of watched table %s", owner, ir.SubscribableModeDelta, cfg.CursorField, primaryTable)
			return nil, false
		}
		if col.Secret || col.Encrypted {
			r.errorOn(owner, "", "%s: @subscribable mode %q cursorField %q cannot be a secret or encrypted column", owner, ir.SubscribableModeDelta, cfg.CursorField)
			return nil, false
		}
		if col.Class.JSON || col.Class.List || col.IsIDList() || col.Class.BoolLike {
			r.errorOn(owner, "", "%s: @subscribable mode %q cursorField %q must be a monotonic orderable scalar column on %s", owner, ir.SubscribableModeDelta, cfg.CursorField, primaryTable)
			return nil, false
		}
	}
	return watches, true
}

// narrowTableOpWatch narrows a @tableOperation watch using the operation's key,
// parent relation path params (ANDed), and caller row-rule `by` members (ORed
// when every row-rule member is present in the table's @notifyChanges `by`
// payload). Omitting a filter is always conservative (the handler still runs
// with full row rules); narrowing never produces false negatives.
func narrowTableOpWatch(watch *ir.SubscriptionWatch, top *ir.TableOperation, td *ir.TypeDef, model *sqlutil.TableModel) {
	if top.Kind == ir.TableOperationRead && top.Key != "" {
		watch.Key = top.Key
	}
	notifiedBy := notifyByColumnSet(td, model)
	if len(notifiedBy) == 0 {
		return
	}
	// Parent path parameters are ANDed: each parent column carried in the
	// notice's `by` object can safely narrow notices independently.
	for _, parent := range top.Parents {
		col := resolveNotifyByColumn(model, parent.Relation)
		if col == nil {
			col = resolveNotifyByColumn(model, parent.Param)
		}
		if col != nil && notifiedBy[col.Name] {
			watch.By = append(watch.By, ir.SubscriptionWatchFilter{
				Column: col.Name,
				Param:  parent.Param,
			})
		}
	}
	// @audience tables must never narrow notices by caller-only `by` columns
	// because revoking a caller from audienceNamed / effectiveAudience would
	// otherwise suppress the wakeup needed to emit a `gone` redaction frame (#927).
	if td != nil && td.Audience != nil {
		return
	}
	// Caller row-rule members are ORed: only narrow by caller when every `by`
	// member is a direct column present in the notice's `by` object.
	if len(top.By) > 0 {
		var callerFilters []ir.SubscriptionWatchFilter
		allCovered := true
		for _, member := range top.By {
			if strings.Contains(member, ".") {
				allCovered = false
				break
			}
			col := resolveNotifyByColumn(model, member)
			if col == nil || !notifiedBy[col.Name] {
				allCovered = false
				break
			}
			callerFilters = append(callerFilters, ir.SubscriptionWatchFilter{Column: col.Name})
		}
		if allCovered && len(callerFilters) > 0 {
			watch.By = append(watch.By, callerFilters...)
			watch.OverridePermission = top.OverridePermission
		}
	}
}

// watchKeyOf returns the watches entry that narrows table (#1052), or nil
// when the operation watches the whole table.
func watchKeyOf(cfg *ir.SubscribableConfig, table string) *ir.SubscribableWatchKey {
	for i := range cfg.WatchKeys {
		if cfg.WatchKeys[i].Table == table {
			return &cfg.WatchKeys[i]
		}
	}
	return nil
}

// narrowKeyedWatch narrows an explicit watch by its watches entry (#1052),
// with what narrows a @tableOperation read's: Key, the path parameter that
// holds the row's key, and By, each a column the table's notices carry held
// to a path parameter (ANDed). A name that is no path parameter of the
// operation, and a member the table's @notifyChanges({ by }) does not list,
// are refused: a notice that does not carry the column narrows nothing, and
// the stream would wake for every row while its schema says otherwise.
func narrowKeyedWatch(watch *ir.SubscriptionWatch, keyed *ir.SubscribableWatchKey, op *ir.FieldDef, td *ir.TypeDef, model *sqlutil.TableModel, owner string, r *Result) bool {
	inPath := restPathParams(op.RestPath)
	var params []string
	for _, match := range pathParameter.FindAllStringSubmatch(op.RestPath, -1) {
		params = append(params, "{"+match[1]+"}")
	}
	has := "it has none"
	if len(params) > 0 {
		has = "it has " + strings.Join(params, ", ")
	}
	ok := true
	if keyed.Key != "" {
		if inPath[keyed.Key] {
			watch.Key = keyed.Key
		} else {
			r.errorOn(owner, "", "%s: @subscribable watches entry for %s names key %q, which is no parameter of the operation's path %s; %s", owner, keyed.Table, keyed.Key, op.RestPath, has)
			ok = false
		}
	}
	notifiedBy := notifyByColumnSet(td, model)
	for _, member := range keyed.By {
		if !inPath[member.Param] {
			r.errorOn(owner, "", "%s: @subscribable watches entry for %s holds %s to %q, which is no parameter of the operation's path %s; %s", owner, keyed.Table, member.Member, member.Param, op.RestPath, has)
			ok = false
			continue
		}
		col := resolveNotifyByColumn(model, member.Member)
		if col == nil {
			r.errorOn(owner, "", "%s: @subscribable watches entry for %s names %q in by, which is not a column or to-one relation key of %s", owner, keyed.Table, member.Member, keyed.Table)
			ok = false
			continue
		}
		if !notifiedBy[col.Name] {
			r.errorOn(owner, "", "%s: @subscribable watches entry for %s names %q in by, which a notice of %s does not carry; add it to the table: @notifyChanges({ by: [%q] }) on %s", owner, keyed.Table, member.Member, keyed.Table, member.Member, keyed.Table)
			ok = false
			continue
		}
		if slices.ContainsFunc(watch.By, func(f ir.SubscriptionWatchFilter) bool { return f.Column == col.Name && f.Param != "" }) {
			r.errorOn(owner, "", "%s: @subscribable watches entry for %s names column %q (%s) more than once in by", owner, keyed.Table, col.Name, member.Member)
			ok = false
			continue
		}
		watch.By = append(watch.By, ir.SubscriptionWatchFilter{Column: col.Name, Param: member.Param})
	}
	return ok
}

// projectionTables returns the deduplicated list of DB table names underlying
// a projection (its source table and joined tables) in declaration order.
func projectionTables(db *ir.Schema, projName string) []string {
	td := db.Types[projName]
	if td == nil || td.Projection == nil {
		return nil
	}
	var out []string
	add := func(name string) {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	add(td.Projection.Source)
	for _, join := range td.Projection.Joins {
		if join != nil {
			add(join.Type)
		}
	}
	return out
}

// queryWatchedTables returns the DB table schema type names watched by a
// declared @query, preferring the entries recorded in queries.lock when
// available and falling back to scanning the query's SQL (#696).
func queryWatchedTables(db *ir.Schema, td *ir.TypeDef, locked map[string][]string) []string {
	if db == nil || td == nil || td.Query == nil {
		return nil
	}
	if tables := locked[td.Query.Name]; len(tables) > 0 {
		return append([]string(nil), tables...)
	}
	tables, err := sqlutil.QueryTableTypes(db, td)
	if err != nil {
		return nil
	}
	return tables
}

// queryWatchedTablesByRow returns the deduplicated union of DB table schema
// type names watched by every declared @query in db whose Row type is rowType
// (#696).
func queryWatchedTablesByRow(db *ir.Schema, rowType string, locked map[string][]string) []string {
	if db == nil || rowType == "" {
		return nil
	}
	var out []string
	for _, qtd := range db.Queries() {
		if qtd == nil || qtd.Query == nil || qtd.Query.Row != rowType {
			continue
		}
		for _, table := range queryWatchedTables(db, qtd, locked) {
			if !slices.Contains(out, table) {
				out = append(out, table)
			}
		}
	}
	return out
}
