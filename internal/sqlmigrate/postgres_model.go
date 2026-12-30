package sqlmigrate

import (
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// model replays sqlgen's output in create.sql's order: entity tables, join
// tables, history tables with their indexes, then foreign keys, indexes,
// functions, triggers and views. The order matters only for the names
// Postgres chooses for unnamed constraints, which depend on the names taken
// before them.
func (postgresDialect) model(schema *ir.Schema, opts sqlgen.Options) (*Model, error) {
	m := &Model{Version: ModelVersion, Dialect: Postgres, Service: opts.SchemaName}
	out, err := sqlgen.Generate(schema, opts)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return m, nil
	}
	// A cascade a published service writes on a table it borrows reads the
	// table's own levels, which the service's output leaves out (#1325).
	resolved := out.AudienceTriggers
	out = out.Owned(schema)

	m.Extensions = append([]string(nil), out.Extensions...)
	sort.Strings(m.Extensions)

	ns := newPGNamespace()
	types := map[string]string{} // table name -> type name
	for i := range out.Tables {
		types[out.Tables[i].Name] = out.Tables[i].OriginalName
	}
	optimistic := map[string]bool{}
	for _, o := range out.OptimisticTables {
		optimistic[o.TableName] = true
	}
	histories := map[string]sqlgen.HistoryTable{}
	for _, h := range out.HistoryTables {
		histories[h.SourceTableName] = h
	}

	for i := range out.Tables {
		table, err := entityTable(&out.Tables[i], ns)
		if err != nil {
			return nil, err
		}
		table.Queue = queueKeyOf(schema, &out.Tables[i])
		table.Optimistic = optimistic[table.Name]
		if h, ok := histories[table.Name]; ok {
			table.History = h.Name
			table.HistoryExclude = append([]string(nil), h.ExcludedColumns...)
		}
		m.Tables = append(m.Tables, table)
	}
	for _, jt := range out.JoinTables {
		m.Tables = append(m.Tables, joinTable(jt, types[jt.LeftTable], ns))
	}
	for _, h := range out.HistoryTables {
		table, err := historyTable(h, types[h.SourceTableName], ns)
		if err != nil {
			return nil, err
		}
		m.Tables = append(m.Tables, table)

		capture, err := h.CaptureFunctionSQL()
		if err != nil {
			return nil, err
		}
		origin := types[h.SourceTableName]
		m.Functions = append(m.Functions, &Function{Name: h.FunctionName, Definition: capture, Origin: origin})
		if h.RetentionDays > 0 {
			prune, err := h.PruneFunctionSQL()
			if err != nil {
				return nil, err
			}
			m.Functions = append(m.Functions, &Function{
				Name: h.PruneFunctionName, Arguments: sqlgen.PruneFunctionArguments, Definition: prune, Origin: origin,
			})
		}
		for _, t := range h.Triggers() {
			trigger, err := modelTrigger(t, origin)
			if err != nil {
				return nil, err
			}
			m.Triggers = append(m.Triggers, trigger)
		}
	}
	for _, o := range out.OptimisticTables {
		bump, err := o.BumpFunctionSQL()
		if err != nil {
			return nil, err
		}
		origin := types[o.TableName]
		m.Functions = append(m.Functions, &Function{Name: o.FunctionName, Definition: bump, Origin: origin})
		trigger, err := modelTrigger(o.Trigger(), origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}

	for _, e := range out.EnqueueTriggers {
		m.Functions = append(m.Functions, &Function{Name: e.FunctionName, Definition: e.FunctionSQL(), Origin: e.Origin})
		trigger, err := modelTrigger(e.Trigger(), e.Origin)
		if err != nil {
			return nil, err
		}
		if e.Backfill {
			trigger.Backfill = e.BackfillSQL()
		}
		if e.BackfillOnWhenChange {
			trigger.BackfillOnWhenChange = e.BackfillSQL()
		}
		trigger.When = e.WhenSQL()
		m.Triggers = append(m.Triggers, trigger)
	}
	// A @notifyChanges table's pg_notify trigger (#696): created after the
	// table, replaced in place when `by` columns change, and dropped when
	// removed; no backfill.
	for _, s := range out.SubscriptionTriggers {
		m.Functions = append(m.Functions, &Function{Name: s.FunctionName, Definition: s.FunctionSQL(), Origin: s.Origin})
		trigger, err := modelTrigger(s.Trigger(), s.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	// A hearing table's change trigger (D103), which the planner creates
	// after the queue's table, replaces in place and drops as it does
	// @enqueueOnChange's; it has no backfill.
	for _, c := range out.ChangeTriggers {
		m.Functions = append(m.Functions, &Function{Name: c.FunctionName, Definition: c.FunctionSQL(), Origin: c.Origin})
		trigger, err := modelTrigger(c.Trigger(), c.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	// A relative recurrence's target trigger (#626), which writes the
	// recurring table's change queue: placed, replaced and dropped as the
	// change trigger is; no backfill.
	for _, c := range out.TargetChangeTriggers {
		m.Functions = append(m.Functions, &Function{Name: c.FunctionName, Definition: c.FunctionSQL(), Origin: c.Origin})
		trigger, err := modelTrigger(c.Trigger(), c.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}

	// A @stateMachine's guard (D118): its function, and the trigger that
	// refuses a move the machine does not list, which the planner places by
	// Trigger.Refuses and Trigger.StateGuard.
	for _, g := range out.StateGuards {
		m.Functions = append(m.Functions, &Function{Name: g.FunctionName, Definition: g.FunctionSQL(), Origin: g.Origin})
		trigger, err := modelTrigger(g.Trigger(), g.Origin)
		if err != nil {
			return nil, err
		}
		trigger.StateGuard = modelStateGuard(g)
		m.Triggers = append(m.Triggers, trigger)
	}

	// A @fenced counter (D119): its function, and the trigger that refuses
	// an update that does not advance the fence, placed as a guard's is.
	for _, f := range out.Fences {
		m.Functions = append(m.Functions, &Function{Name: f.FunctionName, Definition: f.FunctionSQL(), Origin: f.Origin})
		trigger, err := modelTrigger(f.Trigger(), f.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}

	// Cross-store erasure fenced-root check helper and fence triggers (#926).
	if h := out.ErasureFenceHelper; h != nil {
		m.Functions = append(m.Functions, &Function{
			Name:       h.FunctionName,
			Arguments:  sqlgen.ErasureFenceHelperArguments,
			Definition: h.FunctionSQL(),
			Origin:     h.Origin,
		})
	}
	for _, ef := range out.ErasureFenceTriggers {
		m.Functions = append(m.Functions, &Function{Name: ef.FunctionName, Definition: ef.FunctionSQL(), Origin: ef.Origin})
		trigger, err := modelTrigger(ef.Trigger(), ef.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}

	// An @audience table's trigger and a parent's cascade (D156): each
	// function, and the trigger that runs it. The audience trigger resolves
	// a table's rows once when it is created on one that holds rows, and
	// again when a plan changes its levels (#1324); the cascade then
	// resolves the children, which a plan may have resolved before their
	// parent.
	levels := map[string]string{}
	for _, a := range resolved {
		if key := a.LevelsKey(); key != "" {
			levels[a.Table] = key
		}
	}
	for _, a := range out.AudienceTriggers {
		m.Functions = append(m.Functions, &Function{Name: a.FunctionName, Definition: a.FunctionSQL(), Origin: a.Origin})
		trigger, err := modelTrigger(a.Trigger(), a.Origin)
		if err != nil {
			return nil, err
		}
		trigger.Backfill = a.BackfillSQL()
		trigger.BackfillNote = fmt.Sprintf("Backfilling %s resolves the audience of every row of %s while the new trigger's lock blocks writes to %s.", a.TriggerName, a.Table, a.Table)
		if key := a.LevelsKey(); key != "" {
			trigger.When, trigger.BackfillOnWhenChange = key, trigger.Backfill
		}
		if a.Public || a.Links {
			trigger.Audience = modelAudience(a)
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	for _, c := range out.AudienceCascades {
		m.Functions = append(m.Functions, &Function{Name: c.FunctionName, Definition: c.FunctionSQL(), Origin: c.Origin})
		trigger, err := modelTrigger(c.Trigger(), c.Origin)
		if err != nil {
			return nil, err
		}
		trigger.Backfill = c.BackfillSQL()
		trigger.BackfillNote = fmt.Sprintf("Backfilling %s resolves the audience of every row that inherits from %s while the new trigger's lock blocks writes to %s.", c.TriggerName, c.Table, c.Table)
		if key := levels[c.Table]; key != "" {
			trigger.When, trigger.BackfillOnWhenChange = key, trigger.Backfill
		}
		if c.Published {
			// A child that comes to inherit from a borrowed table another
			// child inherits from already changes the function alone (#1325).
			children := make([]string, len(c.Children))
			for i, child := range c.Children {
				children[i] = child.QuotedTable + "." + child.ParentColumn
			}
			trigger.When = strings.TrimSpace(trigger.When + " " + strings.Join(children, " "))
			trigger.BackfillOnWhenChange = trigger.Backfill
		}
		m.Triggers = append(m.Triggers, trigger)
	}

	// Team membership triggers (#809): member validation (Refuses: true) on
	// the @teamMembers table, and delete cleanup on the User and @team tables.
	for _, c := range out.TeamMemberChecks {
		m.Functions = append(m.Functions, &Function{Name: c.FunctionName, Definition: c.FunctionSQL(), Origin: c.Origin})
		trigger, err := modelTrigger(c.Trigger(), c.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	for _, c := range out.TeamMemberClears {
		m.Functions = append(m.Functions, &Function{Name: c.FunctionName, Definition: c.FunctionSQL(), Origin: c.Origin})
		trigger, err := modelTrigger(c.Trigger(), c.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	// The guards on the teams an issuer's directory keeps (#1323).
	for _, g := range out.DirectoryGuards {
		m.Functions = append(m.Functions, &Function{Name: g.FunctionName, Definition: g.FunctionSQL(), Origin: g.Origin})
		trigger, err := modelTrigger(g.Trigger(), g.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	for _, imm := range out.AuditImmutabilities {
		m.Functions = append(m.Functions, &Function{Name: imm.FunctionName, Definition: imm.FunctionSQL(), Origin: imm.Origin})
		trigger, err := modelTrigger(imm.Trigger(), imm.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}

	// References' and attachments' triggers (D154): a target's clear and a
	// file's release, each function and the statement trigger that runs it.
	for _, c := range out.ReferencesClears {
		m.Functions = append(m.Functions, &Function{Name: c.FunctionName, Definition: c.FunctionSQL(), Origin: c.Origin})
		trigger, err := modelTrigger(c.Trigger(), c.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	for _, r := range out.AttachmentsReleases {
		m.Functions = append(m.Functions, &Function{Name: r.FunctionName, Definition: r.FunctionSQL(), Origin: r.Origin})
		trigger, err := modelTrigger(r.Trigger(), r.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	// The trigger that keeps the references a table's documents hold
	// (#1348). The documents there are are read when a plan creates it, and
	// again when it comes to read more of them.
	for _, d := range out.ReferencesDocuments {
		m.Functions = append(m.Functions, &Function{Name: d.FunctionName, Definition: d.FunctionSQL(), Origin: d.Origin})
		trigger, err := modelTrigger(d.Trigger(), d.Origin)
		if err != nil {
			return nil, err
		}
		trigger.Backfill = d.BackfillSQL()
		trigger.BackfillNote = fmt.Sprintf("Backfilling %s reads the documents of every row of %s while the new trigger's lock blocks writes to %s.", d.TriggerName, d.Table, d.Table)
		trigger.When, trigger.BackfillOnWhenChange = d.Reads(), trigger.Backfill
		trigger.StaleOnWhenChange = d.StaleSQL()
		trigger.Cleanup, trigger.CleanupTable = d.CleanupSQL(), d.Sub
		m.Triggers = append(m.Triggers, trigger)
	}
	// The trigger that keeps whom a table's documents mention (#1348). The
	// documents there are are read when a plan creates it, and it tells
	// nobody of them.
	for _, t := range out.MentionsTriggers {
		m.Functions = append(m.Functions, &Function{Name: t.FunctionName, Definition: t.FunctionSQL(), Origin: t.Origin})
		trigger, err := modelTrigger(t.Trigger(), t.Origin)
		if err != nil {
			return nil, err
		}
		trigger.Backfill = t.BackfillSQL()
		trigger.BackfillNote = fmt.Sprintf("Backfilling %s reads the documents of every row of %s while the new trigger's lock blocks writes to %s; nobody is told of a mention that is there already.", t.TriggerName, t.Table, t.Table)
		trigger.When, trigger.BackfillOnWhenChange = t.Reads(), trigger.Backfill
		trigger.StaleOnWhenChange = t.StaleSQL()
		trigger.Cleanup, trigger.CleanupTable = t.CleanupSQL(), t.Sub
		m.Triggers = append(m.Triggers, trigger)
	}
	// The search index's triggers (D155): each @searchable table's, and
	// each of its conversation's and files' sub-tables'.
	for _, t := range out.SearchTriggers {
		m.Functions = append(m.Functions, &Function{Name: t.FunctionName, Definition: t.FunctionSQL(), Origin: t.Origin})
		trigger, err := modelTrigger(t.Trigger(), t.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}
	for _, c := range out.SearchChildTriggers {
		m.Functions = append(m.Functions, &Function{Name: c.FunctionName, Definition: c.FunctionSQL(), Origin: c.Origin})
		trigger, err := modelTrigger(c.Trigger(), c.Origin)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, trigger)
	}

	// The behavior wake table's half of the schema (#1095): the statement
	// that creates the settle function, which creates the database's wake
	// table when it is missing, the trigger function, and each queue
	// table's trigger. A plan creates, replaces and drops them as it does
	// any function and trigger; the table is the database's, and no plan
	// drops it.
	if w := out.BehaviorWake; w != nil {
		m.Functions = append(m.Functions,
			&Function{Name: sqlgen.BehaviorWakeSettleFunction, Arguments: sqlgen.BehaviorWakeSettleArguments, Definition: w.EnsureSQL()},
			&Function{Name: sqlgen.BehaviorWakeArmFunction, Definition: w.ArmFunctionSQL()},
		)
		for _, q := range w.Queues {
			m.Triggers = append(m.Triggers, &Trigger{Name: q.TriggerName, Table: q.Table, Definition: q.TriggerSQL(), Origin: q.Row})
		}
	}

	schemas := map[string]bool{}
	for _, view := range out.Projections {
		// A view without a pool is created beside the tables (D90), in a
		// schema the plan does not create.
		if view.Pool != "" {
			schemas[view.Pool] = true
		}
		m.Views = append(m.Views, modelView(view))
	}
	for name := range schemas {
		m.Schemas = append(m.Schemas, name)
	}
	sort.Strings(m.Schemas)

	// A table's row-rule view (#1097) and the functions the views call: a
	// plan creates a view after the functions, replaces one whose rule or
	// columns change, and drops one before them, as it does a projection's.
	for _, f := range out.RowRuleFunctions {
		m.Functions = append(m.Functions, &Function{Name: f.Name, Arguments: sqlgen.RowRuleFunctionArguments, Definition: f.FunctionSQL()})
	}
	for _, view := range out.RowRuleViews {
		m.Views = append(m.Views, modelRowRuleView(view))
	}

	graphs, err := modelGraphs(schema, m)
	if err != nil {
		return nil, err
	}
	m.Graphs = graphs
	m.RawSQL = modelRawSQL(out.RawSQL, m.Tables)
	for _, s := range out.RoleSeeds {
		m.Roles = append(m.Roles, modelRole(s, s.InsertSQL(), s.UpdateSQL()))
	}
	for _, s := range out.SeedRows {
		m.Rows = append(m.Rows, &SeedRow{Table: s.Table, Key: s.Key, Origin: s.Origin, Insert: s.InsertSQL()})
	}
	m.Enums = modelEnums(schema, opts.Dependencies, out, Postgres)

	m.sort()
	return m, nil
}

// modelRole is a @seedRoles role with its statements in the model's
// dialect (D88).
func modelRole(s sqlgen.RoleSeed, insert, update string) *RoleSeed {
	return &RoleSeed{
		Table: s.Table, Name: s.Name, Permissions: append([]string{}, s.Permissions...), Origin: s.Origin,
		Insert: insert, Update: update,
	}
}

// queueKeyOf is the key of the queue whose table t is, or nil for a table
// that is no queue's or a queue with no key (D80).
func queueKeyOf(schema *ir.Schema, t *sqlgen.Table) *QueueKey {
	td := schema.Types[t.OriginalName]
	if td == nil || td.Queue == nil || !td.Queue.HasKey() || t.Name != sqlgen.QueueTableName(td) {
		return nil
	}
	q := &QueueKey{OnDuplicate: td.Queue.OnDuplicate, Serialize: td.Queue.Serialize}
	// A key of one field is written as it always was, so the model of a
	// queue that has one, and its hash, stay as they were.
	columns := sqlutil.QueueKeyColumnNames(td)
	if t.TenantScoped && (len(columns) == 0 || columns[0] != ir.TenantIDColumn) {
		columns = append([]string{ir.TenantIDColumn}, columns...)
	}
	if len(columns) == 1 {
		q.Key = columns[0]
	} else {
		q.Keys = columns
	}
	return q
}

// Columns are the key's columns, in the key's order: Key alone, or Keys.
func (q *QueueKey) Columns() []string {
	switch {
	case q == nil:
		return nil
	case q.Key != "":
		return []string{q.Key}
	}
	return q.Keys
}

// describe names the key's columns for a hazard: one column, or several
// joined with "and".
func (q *QueueKey) describe() string {
	return strings.Join(q.Columns(), " and ")
}

// dedupes reports whether a queue keeps one ready message per key.
func (q *QueueKey) dedupes() bool {
	return q != nil && (q.OnDuplicate == ir.QueueOnDuplicateReplace || q.OnDuplicate == ir.QueueOnDuplicateSkip)
}

// modelRawSQL is the model's raw SQL, in the order it runs, with each
// piece's column dependencies resolved against tables.
func modelRawSQL(pieces []sqlutil.RawSQL, tables []*Table) []*RawSQL {
	var out []*RawSQL
	for _, p := range pieces {
		out = append(out, &RawSQL{
			ID: p.ID, Origin: p.Origin, Position: p.Position, After: p.After,
			Statements: append([]string{}, p.Statements...), Down: append([]string(nil), p.Down...),
			Reads:    resolveRawSQLReads(p.Statements, p.Reads, tables),
			Checksum: p.Checksum,
		})
	}
	return out
}

// entityTable is a DB type's table. The primary key and each UNIQUE clause
// get the name Postgres gives them when create.sql creates the table.
func entityTable(t *sqlgen.Table, ns *pgNamespace) (*Table, error) {
	table := &Table{Name: t.Name, Kind: TableEntity, Origin: t.OriginalName, Comment: t.Doc}
	if table.Comment == "" {
		table.Comment = "Generated from schema type: " + t.OriginalName
	}
	raw := map[string]string{} // quoted name -> name
	var key string
	for _, col := range t.Columns {
		raw[col.QuotedName] = col.Name
		table.Columns = append(table.Columns, &Column{
			Name: col.Name, Origin: col.Origin, Type: col.Type, Nullable: col.Nullable, Default: col.DefaultValue,
		})
		if col.IsPrimaryKey {
			key = col.Name
		}
	}
	if len(t.SearchFields) > 0 {
		table.Columns = append(table.Columns, &Column{
			Name: sqlgen.SearchTextColumn, Type: "TEXT", Nullable: true, Generated: sqlgen.SearchTextExpr(t.SearchFields),
		})
	}
	unquote := func(quoted []string) ([]string, error) {
		names := make([]string, len(quoted))
		for i, q := range quoted {
			name, ok := raw[q]
			if !ok {
				return nil, fmt.Errorf("sqlmigrate: table %s has no column %s", t.Name, q)
			}
			names[i] = name
		}
		return names, nil
	}

	ns.relation(t.Name)
	var pkCols []string
	if len(t.PrimaryKeyColumns) > 0 {
		var err error
		pkCols, err = unquote(t.PrimaryKeyColumns)
		if err != nil {
			return nil, err
		}
	} else if key != "" {
		pkCols = []string{key}
	}
	if len(pkCols) == 0 {
		return nil, fmt.Errorf("sqlmigrate: table %s has no primary key", t.Name)
	}
	table.PrimaryKey = &Constraint{Name: ns.chooseConstraintIndexName(t.Name, pkCols, true), Columns: pkCols}
	// Postgres drops a UNIQUE clause that repeats an earlier one.
	seen := map[string]bool{}
	for _, quoted := range t.Unique {
		columns, err := unquote(quoted)
		if err != nil {
			return nil, err
		}
		if seen[strings.Join(columns, ",")] {
			continue
		}
		seen[strings.Join(columns, ",")] = true
		table.Uniques = append(table.Uniques, &Constraint{
			Name: ns.chooseConstraintIndexName(t.Name, columns, false), Columns: columns,
		})
	}

	for _, fk := range t.ForeignKeys {
		onDelete := fk.OnDelete
		if onDelete == "" {
			onDelete = "CASCADE"
		}
		table.ForeignKeys = append(table.ForeignKeys, &ForeignKey{
			Name:           fk.ConstraintName,
			Columns:        append([]string(nil), fk.AllColumns()...),
			RefTable:       fk.RefTable,
			RefColumns:     append([]string(nil), fk.AllRefColumns()...),
			OnDelete:       onDelete,
			SetNullColumns: append([]string(nil), fk.SetNullColumns...),
		})
	}
	for _, idx := range t.Indexes {
		columns, err := unquote(idx.Columns)
		if err != nil {
			return nil, err
		}
		table.Indexes = append(table.Indexes, &Index{
			Name: idx.Name, Columns: columns, Method: idx.Type, Opclass: idx.Opclass, Unique: idx.Unique, NullsNotDistinct: idx.NullsNotDistinct, Where: idx.Where,
			Expression: idx.Expression, InTransaction: idx.InTransaction, With: idx.With, LeadTenant: idx.LeadTenant,
		})
	}
	for _, check := range t.Checks {
		spec := check.Spec
		table.Checks = append(table.Checks, &Check{
			Name: check.Name, Column: check.Column,
			In: append([]string(nil), spec.In...), ElementsIn: append([]string(nil), spec.ElementsIn...),
			Min: spec.Min, Max: spec.Max, MinLength: spec.MinLength, MaxLength: spec.MaxLength,
			Pattern: spec.Pattern, ListMin: spec.ListMin, ListMax: spec.ListMax,
			Variant: spec.Variant,
		})
	}
	if len(t.SearchFields) > 0 {
		table.Indexes = append(table.Indexes, &Index{
			Name: sqlgen.SearchIndexName(t.Name), Columns: []string{sqlgen.SearchTextColumn},
			Method: "GIN", Opclass: "gin_trgm_ops",
		})
	}
	if t.RLS != nil {
		table.RLS = true
		table.ForceRLS = true
		table.Policies = []*Policy{{
			Name:      t.RLS.PolicyName,
			Using:     t.RLS.UsingExpr,
			WithCheck: t.RLS.WithCheckExpr,
		}}
	}
	return table, nil
}

// joinTable is a @manyToMany join table. leftType is the type that declares
// the relation.
func joinTable(jt sqlgen.JoinTable, leftType string, ns *pgNamespace) *Table {
	leftRef := jt.LeftRef
	if leftRef == "" {
		leftRef = sqlutil.Unquote(jt.QuotedLeftRef)
	}
	if leftRef == "" {
		leftRef = "id"
	}
	rightRef := jt.RightRef
	if rightRef == "" {
		rightRef = sqlutil.Unquote(jt.QuotedRightRef)
	}
	if rightRef == "" {
		rightRef = "id"
	}
	var cols []*Column
	var pkCols []string
	var fks []*ForeignKey
	if jt.TenantScoped {
		cols = append(cols, &Column{Name: ir.TenantIDColumn, Type: "UUID"})
		pkCols = append(pkCols, ir.TenantIDColumn)
		fks = append(fks, &ForeignKey{
			Name:       jt.TenantConstraintName,
			Columns:    []string{ir.TenantIDColumn},
			RefTable:   jt.TenantTable,
			RefColumns: []string{jt.TenantRef},
			OnDelete:   "CASCADE",
		})
	}
	cols = append(cols,
		&Column{Name: jt.LeftColumn, Type: jt.LeftColumnType},
		&Column{Name: jt.RightColumn, Type: jt.RightColumnType},
	)
	pkCols = append(pkCols, jt.LeftColumn, jt.RightColumn)

	leftCols, leftRefCols := []string{jt.LeftColumn}, []string{leftRef}
	if jt.LeftTenantScoped {
		leftCols = []string{ir.TenantIDColumn, jt.LeftColumn}
		leftRefCols = []string{ir.TenantIDColumn, leftRef}
	}
	rightCols, rightRefCols := []string{jt.RightColumn}, []string{rightRef}
	if jt.RightTenantScoped {
		rightCols = []string{ir.TenantIDColumn, jt.RightColumn}
		rightRefCols = []string{ir.TenantIDColumn, rightRef}
	}
	fks = append(fks,
		&ForeignKey{Name: jt.LeftConstraintName, Columns: leftCols, RefTable: jt.LeftTable, RefColumns: leftRefCols, OnDelete: "CASCADE"},
		&ForeignKey{Name: jt.RightConstraintName, Columns: rightCols, RefTable: jt.RightTable, RefColumns: rightRefCols, OnDelete: "CASCADE"},
	)

	ns.relation(jt.Name)
	table := &Table{
		Name:        jt.Name,
		Kind:        TableJoin,
		Origin:      leftType + "." + jt.OriginalField,
		Comment:     "Join table for " + jt.LeftTable + "." + jt.OriginalField,
		Columns:     cols,
		PrimaryKey:  &Constraint{Name: ns.chooseConstraintIndexName(jt.Name, pkCols, true), Columns: pkCols},
		ForeignKeys: fks,
	}
	if jt.RLS != nil {
		table.RLS = true
		table.ForceRLS = true
		table.Policies = []*Policy{{
			Name:      jt.RLS.PolicyName,
			Using:     jt.RLS.UsingExpr,
			WithCheck: jt.RLS.WithCheckExpr,
		}}
	}
	return table
}

// historyTable is a @versioned table's history table, with its indexes and
// the default partition of a partitioned one. sourceType is the versioned
// type.
func historyTable(h sqlgen.HistoryTable, sourceType string, ns *pgNamespace) (*Table, error) {
	table := &Table{
		Name:    h.Name,
		Kind:    TableHistory,
		Origin:  sourceType,
		Comment: "Version history for " + h.SourceTableName,
	}
	for _, col := range h.Columns() {
		table.Columns = append(table.Columns, &Column{
			Name: col.Name, Type: col.Type, Nullable: col.Nullable, Default: col.DefaultValue,
		})
	}
	ns.relation(h.Name)
	versionCols := []string{h.KeyColumn, "_version"}
	recordedCols := []string{h.KeyColumn, "recorded_at"}
	if h.TenantScoped {
		versionCols = append([]string{ir.TenantIDColumn}, versionCols...)
		recordedCols = append([]string{ir.TenantIDColumn}, recordedCols...)
	}
	if h.Partitioned() {
		table.PartitionBy = h.PartitionClause()
		table.Partitions = []*Partition{{Name: h.DefaultPartitionName, Bound: "DEFAULT"}}
		ns.relation(h.DefaultPartitionName)
		table.Indexes = append(table.Indexes, &Index{Name: h.VersionIndexName, Columns: versionCols, Method: "BTREE"})
	} else {
		table.PrimaryKey = &Constraint{
			Name: ns.chooseConstraintIndexName(h.Name, []string{"history_id"}, true), Columns: []string{"history_id"},
		}
		table.Indexes = append(table.Indexes, &Index{Name: h.UniqueIndexName, Columns: versionCols, Method: "BTREE", Unique: true})
	}
	table.Indexes = append(table.Indexes, &Index{Name: h.RecordedIndexName, Columns: recordedCols, Method: "BTREE"})
	if h.RetentionDays > 0 {
		table.Indexes = append(table.Indexes, &Index{Name: h.RetentionIndexName, Columns: []string{"recorded_at"}, Method: "BTREE"})
	}
	for _, idx := range table.Indexes {
		ns.relation(idx.Name)
	}
	if h.RLS != nil {
		table.RLS = true
		table.ForceRLS = true
		table.Policies = []*Policy{{
			Name:      h.RLS.PolicyName,
			Using:     h.RLS.UsingExpr,
			WithCheck: h.RLS.WithCheckExpr,
		}}
	}
	return table, nil
}

func modelTrigger(t sqlgen.Trigger, origin string) (*Trigger, error) {
	definition, err := t.SQL()
	if err != nil {
		return nil, err
	}
	return &Trigger{Name: t.Name, Table: t.Table, Definition: definition, Origin: origin, Refuses: t.Refuses}, nil
}

func modelView(view sqlgen.ProjectionView) *View {
	v := &View{
		Schema:       view.Schema,
		Name:         view.Name,
		Materialized: view.Materialized,
		Owner:        view.ViewOwner,
		Definition:   sqlgen.ProjectionViewStatements(view),
		Origin:       view.TypeName,
	}
	for _, col := range view.Columns {
		v.Columns = append(v.Columns, &ViewColumn{Name: col.Name, Type: col.Type, Nullable: col.Nullable})
	}
	for _, read := range view.Reads {
		v.Reads = append(v.Reads, &ColumnRef{Table: read.Table, Column: read.Column})
	}
	return v
}

// modelRowRuleView is a table's row-rule view (#1097): a view beside the
// tables, of the table's own columns.
func modelRowRuleView(view sqlgen.RowRuleView) *View {
	v := &View{
		Name:       view.Name,
		Definition: sqlgen.RowRuleViewStatements(view),
		Origin:     view.TypeName,
		RowRule:    true,
	}
	for _, col := range view.Columns {
		v.Columns = append(v.Columns, &ViewColumn{Name: col.Name, Type: col.Type, Nullable: col.Nullable})
	}
	for _, read := range view.Reads {
		v.Reads = append(v.Reads, &ColumnRef{Table: read.Table, Column: read.Column})
	}
	return v
}

// modelGraphs lists the schema's version graphs with each member's content
// columns: every column of the member's table that is not one of the
// graph's role columns (D17: the entity key, id, ref, tombstone, version,
// root and author columns) and not excluded (the audit fields and
// @conflictUnit('excluded') fields), as the version-graph core decides.
func modelGraphs(schema *ir.Schema, m *Model) ([]*Graph, error) {
	graphs, err := graphdesc.Graphs(schema)
	if err != nil {
		return nil, err
	}
	tables := map[string]*Table{}
	for _, t := range m.Tables {
		tables[t.Name] = t
	}
	var out []*Graph
	for _, g := range graphs {
		graph := &Graph{Name: g.Name, SchemaEpoch: int(g.Root.VersionGraph.SchemaEpoch)}
		for _, kind := range g.Descriptor.Kinds {
			table := tables[kind.Table]
			if table == nil {
				return nil, fmt.Errorf("sqlmigrate: version graph %s: member table %s is not in the model", g.Name, kind.Table)
			}
			notContent := map[string]bool{
				kind.Key: true, kind.ID: true, kind.Ref: true, kind.Tombstone: true,
				kind.Version: true, kind.Root: true, kind.Author: true,
			}
			if td := schema.Types[table.Origin]; td != nil && td.TenantScoped {
				notContent[ir.TenantIDColumn] = true
			}
			for _, column := range kind.Excluded {
				notContent[column] = true
			}
			member := &GraphMember{Table: kind.Table, Content: []string{}}
			for _, col := range table.Columns {
				if !notContent[col.Name] {
					member.Content = append(member.Content, col.Name)
				}
			}
			sort.Strings(member.Content)
			graph.Members = append(graph.Members, member)
		}
		out = append(out, graph)
	}
	return out, nil
}

// sort puts every object list in name order, so the model's JSON, and its
// hash, depend only on the schema and the compiler. Columns keep
// create.sql's order.
func (m *Model) sort() {
	sort.Slice(m.Tables, func(i, j int) bool { return m.Tables[i].Name < m.Tables[j].Name })
	for _, t := range m.Tables {
		sort.Slice(t.Uniques, func(i, j int) bool { return t.Uniques[i].Name < t.Uniques[j].Name })
		sort.Slice(t.ForeignKeys, func(i, j int) bool { return t.ForeignKeys[i].Name < t.ForeignKeys[j].Name })
		sort.Slice(t.Indexes, func(i, j int) bool { return t.Indexes[i].Name < t.Indexes[j].Name })
		sort.Slice(t.Checks, func(i, j int) bool { return t.Checks[i].Name < t.Checks[j].Name })
		sort.Slice(t.Partitions, func(i, j int) bool { return t.Partitions[i].Name < t.Partitions[j].Name })
		sort.Slice(t.Policies, func(i, j int) bool { return t.Policies[i].Name < t.Policies[j].Name })
	}
	sort.Slice(m.Functions, func(i, j int) bool { return m.Functions[i].Name < m.Functions[j].Name })
	sort.Slice(m.Triggers, func(i, j int) bool {
		if m.Triggers[i].Name != m.Triggers[j].Name {
			return m.Triggers[i].Name < m.Triggers[j].Name
		}
		return m.Triggers[i].Table < m.Triggers[j].Table
	})
	sort.Slice(m.Views, func(i, j int) bool {
		if m.Views[i].Schema != m.Views[j].Schema {
			return m.Views[i].Schema < m.Views[j].Schema
		}
		return m.Views[i].Name < m.Views[j].Name
	})
	sort.Slice(m.Graphs, func(i, j int) bool { return m.Graphs[i].Name < m.Graphs[j].Name })
	for _, g := range m.Graphs {
		sort.Slice(g.Members, func(i, j int) bool { return g.Members[i].Table < g.Members[j].Table })
	}
	sort.SliceStable(m.Roles, func(i, j int) bool {
		if m.Roles[i].Table != m.Roles[j].Table {
			return m.Roles[i].Table < m.Roles[j].Table
		}
		return m.Roles[i].Name < m.Roles[j].Name
	})
	// A table's rows keep the order the schema declares them in.
	sort.SliceStable(m.Rows, func(i, j int) bool { return m.Rows[i].Table < m.Rows[j].Table })
	sort.Slice(m.Enums, func(i, j int) bool { return m.Enums[i].Name < m.Enums[j].Name })
	for _, e := range m.Enums {
		sort.Strings(e.Values)
		sortEnumUses(e.Uses)
	}
}
