package sqlmigrate

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// Diff plans the migration from one model to another. A nil from is an
// empty database. A plan with contract steps carries the model the
// database holds between its phases (Plan.Expanded). The returned plan is
// sealed ([Plan.Seal]). Diff is a pure function of its arguments.
func Diff(from, to *Model, opts Options) (*Plan, error) {
	if to == nil {
		return nil, errors.New("sqlmigrate: diff needs the model to plan to")
	}
	impl, err := dialectFor(to.Dialect)
	if err != nil {
		return nil, err
	}
	base := from
	if base == nil {
		base = &Model{Version: ModelVersion, Dialect: to.Dialect, Service: to.Service}
	}
	if base.Dialect != to.Dialect {
		return nil, fmt.Errorf("sqlmigrate: the previous model is for %s and the new one for %s", base.Dialect, to.Dialect)
	}
	if base.Service != to.Service {
		return nil, fmt.Errorf("sqlmigrate: the previous model is of service %s and the new one of %s", base.Service, to.Service)
	}

	d, err := newDiffer(base, to, opts, impl)
	if err != nil {
		return nil, err
	}
	d.empty = from == nil
	if err := d.diff(); err != nil {
		return nil, err
	}
	steps, err := d.steps()
	if err != nil {
		return nil, err
	}

	toHash, err := to.Hash()
	if err != nil {
		return nil, err
	}
	toModel, err := to.CanonicalJSON()
	if err != nil {
		return nil, err
	}
	plan := &Plan{
		Version: PlanVersion,
		Dialect: to.Dialect,
		Service: to.Service,
		To:      toHash,
		ToModel: toModel,
		Steps:   steps,
	}
	if from != nil {
		if plan.From, err = from.Hash(); err != nil {
			return nil, err
		}
	}
	for _, step := range steps {
		if step.Phase != Contract {
			continue
		}
		expanded, err := d.expandedModel()
		if err != nil {
			return nil, err
		}
		if plan.Expanded, err = expanded.Hash(); err != nil {
			return nil, err
		}
		if plan.ExpandedModel, err = expanded.CanonicalJSON(); err != nil {
			return nil, err
		}
		break
	}
	for _, rn := range opts.Renames {
		plan.Renames = append(plan.Renames, rn.From+"="+rn.To)
	}
	if err := plan.Seal(); err != nil {
		return nil, err
	}
	return plan, nil
}

// differ holds one diff in progress.
type differ struct {
	from, to *Model
	opts     Options
	dialect  dialect
	renames  *renames

	fromTables, toTables map[string]*Table
	// dropped are the previous model's tables the new one does not have.
	dropped map[string]bool
	// functionTo maps a function of the previous model to its new name;
	// droppedFunctions are the ones the new model does not have.
	functionTo       map[string]string
	droppedFunctions map[string]bool
	// replacedFunctions are the new model's functions whose definition the
	// plan replaces in place, by name; replaceFunctionChange maps each to
	// its opReplaceFunction change so diffTriggers can attach a
	// backfillOnWhenChange backfill atomically on Postgres (#667) or install
	// an intermediate union state guard (D118); createFunctionChange maps
	// newly created functions so renamed state-guard columns can do the same.
	replacedFunctions     map[string]bool
	replaceFunctionChange map[string]*change
	createFunctionChange  map[string]*change
	// expandedTriggers holds intermediate triggers (such as a Postgres union
	// @stateMachine guard whose Trigger.StateGuard differs from to's) that
	// expandedModel should record between expand and contract, keyed by
	// table/name.
	expandedTriggers map[string]*Trigger

	// audiences are the new model's @audience tables, by name
	// (readAudiences).
	audiences map[string]*tableAudience

	// alterations are the column changes that may need views or generated
	// columns taken down around them; they become changes once grouped.
	alterations []*pendingAlteration
	// regenerated are the generated columns dropped and added again, by
	// table and column in the new model.
	regenerated map[string]bool
	// seeds are the new history tables of tables that become versioned, by
	// source table.
	seeds map[string]*change
	// names are the relations of both versions, once relations collects them.
	names *pgNamespace
	// unlinked are the foreign keys of dropped tables that go before them.
	unlinked map[*ForeignKey]bool
	// empty is set when the plan starts from an empty database.
	empty bool

	changes []*change
}

func newDiffer(from, to *Model, opts Options, impl dialect) (*differ, error) {
	r, err := resolveRenames(from, to, opts.Renames)
	if err != nil {
		return nil, err
	}
	return &differ{
		from:                  from,
		to:                    to,
		opts:                  opts,
		dialect:               impl,
		renames:               r,
		fromTables:            tablesByName(from),
		toTables:              tablesByName(to),
		dropped:               map[string]bool{},
		functionTo:            map[string]string{},
		droppedFunctions:      map[string]bool{},
		replacedFunctions:     map[string]bool{},
		replaceFunctionChange: map[string]*change{},
		createFunctionChange:  map[string]*change{},
		expandedTriggers:      map[string]*Trigger{},
		regenerated:           map[string]bool{},
		seeds:                 map[string]*change{},
		unlinked:              map[*ForeignKey]bool{},
	}, nil
}

func (d *differ) add(c *change) *change {
	d.changes = append(d.changes, c)
	return c
}

// diff finds every change between the two models.
func (d *differ) diff() error {
	d.diffNamespaces()
	d.diffRenames()
	if err := d.diffTables(); err != nil {
		return err
	}
	d.diffGraphs()
	d.diffEnums()
	d.diffFunctions()
	d.diffTriggers()
	droppedViews, createdViews, droppedRaw, ranRaw, err := d.groupAlterations()
	if err != nil {
		return err
	}
	d.diffViews(droppedViews, createdViews)
	d.diffRawSQL(droppedRaw, ranRaw)
	d.diffRoles()
	if err := d.diffRows(); err != nil {
		return err
	}
	return nil
}

// diffNamespaces creates the extensions and pool schemas the new model
// adds. Neither is ever dropped, as drop.sql leaves them.
func (d *differ) diffNamespaces() {
	have := map[string]bool{}
	for _, ext := range d.from.Extensions {
		have[ext] = true
	}
	for _, ext := range d.to.Extensions {
		if !have[ext] {
			d.add(&change{op: opCreateExtension, phase: Expand, subject: "extension/" + ext, name: ext})
		}
	}
	have = map[string]bool{}
	for _, schema := range d.from.Schemas {
		have[schema] = true
	}
	for _, schema := range d.to.Schemas {
		if !have[schema] {
			d.add(&change{op: opCreateSchema, phase: Expand, subject: "schema/" + schema, name: schema})
		}
	}
}

// diffRenames turns each table and column rename into a change.
func (d *differ) diffRenames() {
	for prev, name := range d.renames.tableTo {
		c := d.add(&change{
			op: opRenameTable, phase: Expand, subject: tableSubject(name),
			table: name, name: name, oldName: prev, tableDef: d.toTables[name],
		})
		reason := fmt.Sprintf("Table %s is renamed to %s: servers built from the previous version still use the old name.", prev, name)
		if because := d.renames.because["table:"+name]; because != "" {
			reason = fmt.Sprintf("Table %s is renamed to %s, following %s: servers built from the previous version still use the old name.", prev, name, because)
		}
		c.addHazard(HazardCompat, "", reason)
		d.breaksReaders(c, prev, "", "renames its table to "+name)
	}
	for prevTable, columns := range d.renames.columnTo {
		table := d.renames.table(prevTable)
		for prev, name := range columns {
			ft, tt := d.fromTables[prevTable], d.toTables[table]
			c := d.add(&change{
				op: opRenameColumn, phase: Expand, subject: columnSubject(table, name),
				table: table, name: name, oldName: prev, column: columnNamed(tt, name),
			})
			reason := fmt.Sprintf("%s.%s is renamed to %s.%s%s: servers built from the previous version still use the old name.",
				prevTable, prev, table, name, originNote(columnNamed(tt, name)))
			if because := d.renames.because["column:"+table+"."+name]; because != "" {
				reason = fmt.Sprintf("%s.%s is renamed to %s.%s, following %s: servers built from the previous version still use the old name.",
					prevTable, prev, table, name, because)
			}
			c.addHazard(HazardCompat, "", reason)
			d.breaksReaders(c, prevTable, prev, "renames it to "+table+"."+name)
			if ft.History != "" && tt.History != "" {
				c.addHazard(HazardHistory, "", fmt.Sprintf(
					"%s is versioned: images recorded before this change keep the value under %s, which the history readers no longer read.",
					table, prev))
			}
			d.graphContent(c, ft, columnNamed(ft, prev), tt, columnNamed(tt, name))
		}
	}
}

// diffTables matches the tables of the two models and diffs each pair.
func (d *differ) diffTables() error {
	matched := map[string]bool{}
	for _, tt := range d.to.Tables {
		ft := d.fromTables[d.renames.prevTable(tt.Name)]
		if ft == nil {
			d.createTable(tt)
			continue
		}
		matched[ft.Name] = true
		if err := d.diffTable(ft, tt); err != nil {
			return err
		}
	}
	var dropped []*Table
	for _, ft := range d.from.Tables {
		if !matched[ft.Name] {
			d.dropped[ft.Name] = true
			dropped = append(dropped, ft)
		}
	}
	d.dropTables(dropped)
	return nil
}

// createTable creates a table the previous model does not have, with its
// constraints and indexes in the plain forms: the table is empty.
func (d *differ) createTable(tt *Table) {
	d.add(&change{
		op: opCreateTable, phase: Expand, subject: tableSubject(tt.Name),
		table: tt.Name, created: true, tableDef: tt, partitioned: tt.PartitionBy != "",
	})
	for _, fk := range tt.ForeignKeys {
		d.add(&change{
			op: opAddForeignKey, phase: Expand, subject: constraintSubject(tt.Name, fk.Name),
			table: tt.Name, created: true, foreignKey: fk,
		})
	}
	for _, idx := range tt.Indexes {
		d.add(&change{
			op: opCreateIndex, phase: Expand, subject: indexSubject(tt.Name, idx.Name),
			table: tt.Name, created: true, index: idx, partitioned: tt.PartitionBy != "",
		})
	}
	for _, p := range tt.Policies {
		d.add(&change{
			op: opCreatePolicy, phase: Expand, subject: policySubject(tt.Name, p.Name),
			table: tt.Name, created: true, policy: p,
		})
	}
	if tt.RLS {
		d.add(&change{
			op: opEnableRLS, phase: Expand, subject: rlsSubject(tt.Name),
			table: tt.Name, created: true, tableDef: tt,
		})
	}
	// A table that is new but whose source table is not, a history table,
	// is filled from its source table in the step that adds its triggers.
	if tt.Kind == TableHistory {
		for _, source := range d.to.Tables {
			if source.History == tt.Name && d.fromTables[d.renames.prevTable(source.Name)] != nil {
				d.seeds[source.Name] = d.add(&change{
					op: opSeedHistory, phase: Expand, subject: tableSubject(tt.Name), table: source.Name,
					seed: &historySeed{source: source, history: tt, replaced: map[string]bool{}},
				})
			}
		}
	}
}

// diffTable diffs a table both models have. ft is the previous model's,
// tt the new one's.
func (d *differ) diffTable(ft, tt *Table) error {
	if ft.PartitionBy != tt.PartitionBy {
		return fmt.Errorf("sqlmigrate: table %s changes from PARTITION BY %q to %q, which a plan cannot express; change the table by hand and adopt the new model",
			tt.Name, ft.PartitionBy, tt.PartitionBy)
	}
	mapColumns := func(columns []string) []string {
		out := make([]string, len(columns))
		for i, c := range columns {
			out[i] = d.renames.column(ft.Name, c)
		}
		return out
	}

	// Primary key.
	switch {
	case ft.PrimaryKey == nil && tt.PrimaryKey == nil:
	case ft.PrimaryKey == nil || tt.PrimaryKey == nil ||
		strings.Join(mapColumns(ft.PrimaryKey.Columns), ",") != strings.Join(tt.PrimaryKey.Columns, ","):
		return fmt.Errorf("sqlmigrate: the primary key of table %s changes, which a plan cannot express; change the table by hand and adopt the new model", tt.Name)
	case ft.PrimaryKey.Name != tt.PrimaryKey.Name:
		d.renameConstraint(tt.Name, ft.PrimaryKey.Name, tt.PrimaryKey.Name)
	}

	// Partitions, matched by bound.
	for _, fp := range ft.Partitions {
		for _, tp := range tt.Partitions {
			if fp.Bound == tp.Bound && fp.Name != tp.Name {
				d.add(&change{
					op: opRenameTable, phase: Expand, subject: tableSubject(tp.Name),
					table: tp.Name, name: tp.Name, oldName: fp.Name,
				})
			}
		}
	}

	// A table read from a database may hold what the model has no form of
	// (Table.Unmodeled, D116). No ALTER TABLE drops it, so the table is
	// rebuilt as the new model writes it, in expand, before the new
	// version's servers write to a table whose constraints and actions
	// they do not know. What the new model's table lists too stays: it is
	// the same table read from the same file.
	if unmodeled := minus(ft.Unmodeled, tt.Unmodeled); len(unmodeled) > 0 {
		d.add(&change{
			op: opDropUnmodeled, phase: Expand, subject: tableSubject(tt.Name),
			table: tt.Name, unmodeled: unmodeled,
		})
	}

	if err := d.diffColumns(ft, tt); err != nil {
		return err
	}
	if err := d.diffUniques(ft, tt, mapColumns); err != nil {
		return err
	}
	d.diffForeignKeys(ft, tt, mapColumns)
	if err := d.diffIndexes(ft, tt, mapColumns); err != nil {
		return err
	}
	d.diffChecks(ft, tt)
	d.diffRLS(ft, tt)

	if ft.Comment != tt.Comment {
		d.add(&change{
			op: opCommentOnTable, phase: Expand, subject: tableSubject(tt.Name),
			table: tt.Name, tableDef: tt,
		})
	}
	return nil
}

// diffColumns diffs the columns of a table both models have.
func (d *differ) diffColumns(ft, tt *Table) error {
	matched := map[string]bool{}
	var added, dropped []*Column
	retyped := map[string]bool{} // previous column names
	type genPair struct{ before, after *Column }
	var generated []genPair
	for _, tc := range tt.Columns {
		fc := columnNamed(ft, d.renames.prevColumn(tt.Name, tc.Name))
		if fc == nil {
			added = append(added, tc)
			continue
		}
		matched[fc.Name] = true
		if (fc.Generated == "") != (tc.Generated == "") {
			return fmt.Errorf("sqlmigrate: column %s.%s changes between a generated and a stored column, which a plan cannot express", tt.Name, tc.Name)
		}
		if tc.Generated != "" {
			generated = append(generated, genPair{fc, tc})
			continue
		}
		conv := d.dialect.convert(fc, tc)
		switch conv.kind {
		case convertImpossible:
			before, after := typeNames(fc, tc)
			return fmt.Errorf("sqlmigrate: column %s.%s%s changes from %s to %s, which %s cannot convert; change the column by hand and adopt the new model",
				tt.Name, tc.Name, originNote(tc), before, after, d.dialect.name())
		case convertSame:
			d.diffDefault(tt, fc, tc)
		default:
			retyped[fc.Name] = true
			d.alterations = append(d.alterations, &pendingAlteration{
				prevTable: ft.Name, retype: &retype{table: tt.Name, before: fc, after: tc, conv: conv},
			})
		}
		d.diffNullability(tt, fc, tc)
	}

	// A generated column is dropped and added again when its expression
	// changes or a column it reads changes type.
	for _, g := range generated {
		reads := false
		for _, name := range identifiers(g.before.Generated) {
			if retyped[name] {
				reads = true
			}
		}
		if g.before.Generated == g.after.Generated && !reads {
			continue
		}
		d.regenerated[tt.Name+"."+g.after.Name] = true
		d.alterations = append(d.alterations, &pendingAlteration{
			prevTable: ft.Name, regenerate: &regeneration{table: tt.Name, before: g.before, after: g.after},
		})
	}

	for _, fc := range ft.Columns {
		if !matched[fc.Name] {
			dropped = append(dropped, fc)
		}
	}
	hint := ""
	if len(dropped) == 1 && len(added) == 1 && sameShape(dropped[0], added[0]) {
		hint = fmt.Sprintf(" It may be a rename: %s.%s is added with the same type, nullability and default. If it is, plan with --rename %s.%s=%s.%s.",
			tt.Name, added[0].Name, ft.Name, dropped[0].Name, tt.Name, added[0].Name)
	}
	for _, tc := range added {
		d.addColumn(ft, tt, tc)
	}
	for _, fc := range dropped {
		d.dropColumn(ft, tt, fc, hint)
	}
	return nil
}

// sameShape reports whether two columns differ only by name.
func sameShape(a, b *Column) bool {
	return a.Type == b.Type && a.Holds == b.Holds && a.Element == b.Element &&
		a.Nullable == b.Nullable && a.Default == b.Default && a.Generated == b.Generated
}

func (d *differ) addColumn(ft, tt *Table, tc *Column) {
	c := d.add(&change{
		op: opAddColumn, phase: Expand, subject: columnSubject(tt.Name, tc.Name),
		table: tt.Name, column: tc, tableDef: tt,
	})
	// A generated column is added after the plain columns the phase adds:
	// its expression may read them, and neither dialect adds a column whose
	// expression reads one the table does not have yet.
	if tc.Generated != "" {
		c.order = 1
	}
	if !tc.Nullable && tc.Default == "" && tc.Generated == "" {
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"%s is required and has no default: servers built from the previous version insert rows without it.", fieldOf(tt, tc)))
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"%s is required and has no default: adding it fails when %s has rows.", fieldOf(tt, tc), tt.Name))
	}
	d.graphContent(c, ft, nil, tt, tc)
}

func (d *differ) dropColumn(ft, tt *Table, fc *Column, hint string) {
	// The new servers insert rows without the column until contract drops
	// it, which a NOT NULL column without a default refuses.
	if !fc.Nullable && fc.Default == "" && fc.Generated == "" {
		d.add(&change{
			op: opDropNotNull, phase: Expand, subject: columnSubject(tt.Name, fc.Name),
			table: tt.Name, column: fc,
		})
	}
	c := d.add(&change{
		op: opDropColumn, phase: Contract, subject: columnSubject(tt.Name, fc.Name),
		table: tt.Name, column: fc,
	})
	// A generated column is dropped before the plain columns the phase
	// drops: its expression may read them, and neither dialect drops a
	// column a generated column reads.
	if fc.Generated != "" {
		c.order = -1
	}
	// A generated column's values follow from the columns it reads.
	if fc.Generated == "" {
		c.addHazard(HazardDestructive, "", fmt.Sprintf("Dropping %s.%s deletes %s%s", tt.Name, fc.Name, valuesOf(ft, fc), hint))
	}
	d.breaksReaders(c, ft.Name, fc.Name, "drops it")
	d.graphContent(c, ft, fc, tt, nil)
}

// diffNullability loosens a column in expand and tightens it in contract.
func (d *differ) diffNullability(tt *Table, fc, tc *Column) {
	switch {
	case !fc.Nullable && tc.Nullable:
		d.add(&change{
			op: opDropNotNull, phase: Expand, subject: columnSubject(tt.Name, tc.Name),
			table: tt.Name, column: tc,
		})
	case fc.Nullable && !tc.Nullable:
		c := d.add(&change{
			op: opSetNotNull, phase: Contract, subject: columnSubject(tt.Name, tc.Name),
			table: tt.Name, column: tc, tableDef: tt,
		})
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"%s becomes required: the step fails when %s has a row where %s is null.", fieldOf(tt, tc), tt.Name, tc.Name))
	}
}

// diffDefault sets a new or changed default in expand and drops one in
// contract. A column whose type changes has its default handled with the
// type.
func (d *differ) diffDefault(tt *Table, fc, tc *Column) {
	switch {
	case fc.Default == tc.Default:
	case tc.Default != "":
		d.add(&change{
			op: opSetDefault, phase: Expand, subject: columnSubject(tt.Name, tc.Name),
			table: tt.Name, column: tc,
		})
	default:
		d.add(&change{
			op: opDropDefault, phase: Contract, subject: columnSubject(tt.Name, tc.Name),
			table: tt.Name, column: tc,
		})
	}
}

func (d *differ) renameConstraint(table, prev, name string) *change {
	return d.add(&change{
		op: opRenameConstraint, phase: Expand, subject: constraintSubject(table, name),
		table: table, name: name, oldName: prev,
	})
}

// diffUniques matches unique constraints by their columns.
func (d *differ) diffUniques(ft, tt *Table, mapColumns func([]string) []string) error {
	from := map[string]*Constraint{}
	for _, u := range ft.Uniques {
		from[strings.Join(mapColumns(u.Columns), ",")] = u
	}
	for _, u := range tt.Uniques {
		key := strings.Join(u.Columns, ",")
		if fu := from[key]; fu != nil {
			delete(from, key)
			if fu.Name != u.Name {
				// A dialect whose unique constraint is an index it cannot
				// rename builds it again from its definition.
				d.renameConstraint(tt.Name, fu.Name, u.Name).constraint = u
			}
			continue
		}
		c := d.add(&change{
			op: opAddUnique, phase: Expand, subject: constraintSubject(tt.Name, u.Name),
			table: tt.Name, constraint: u, tableDef: tt,
		})
		if d.madeForPairs(ft, tt, u.Columns, mapColumns) {
			continue
		}
		what := uniqueWhat(tt, u.Columns)
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"%s becomes unique: servers built from the previous version may write duplicates.", what))
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"Building the unique index fails when %s holds duplicate values of %s.", tt.Name, what))
	}
	for _, fu := range sortedConstraints(from) {
		if err := d.dropsLinked(ft, tt, fu.Name, fu.Columns, mapColumns); err != nil {
			return err
		}
		d.add(&change{
			op: opDropUnique, phase: Contract, subject: constraintSubject(tt.Name, fu.Name),
			table: tt.Name, constraint: fu,
		})
	}
	return nil
}

// madeForPairs reports whether a unique constraint over columns of tt is one
// that the build adds for a link's pairs (within): a foreign key refers to it,
// and it holds the key of ft, its previous version, or columns that another
// unique index of ft holds alone, beside a column that is not the tenant's.
// Those alone are unique already, so it refuses no row, not one that a server
// of the previous version writes either.
func (d *differ) madeForPairs(ft, tt *Table, columns []string, mapColumns func([]string) []string) bool {
	alone := func(held []string) bool {
		held = mapColumns(held)
		pairs := len(columns) - len(held)
		if slices.Contains(columns, ir.TenantIDColumn) && !slices.Contains(held, ir.TenantIDColumn) {
			pairs--
		}
		return len(held) > 0 && pairs > 0 && !slices.ContainsFunc(held, func(name string) bool { return !slices.Contains(columns, name) })
	}
	if !(ft.PrimaryKey != nil && alone(ft.PrimaryKey.Columns) ||
		slices.ContainsFunc(ft.Uniques, func(u *Constraint) bool { return alone(u.Columns) }) ||
		slices.ContainsFunc(ft.Indexes, func(idx *Index) bool { return plainUnique(idx) && alone(idx.Columns) })) {
		return false
	}
	for _, holder := range d.to.Tables {
		if slices.ContainsFunc(holder.ForeignKeys, func(fk *ForeignKey) bool { return fk.RefTable == tt.Name && slices.Equal(fk.RefColumns, columns) }) {
			return true
		}
	}
	return false
}

// diffForeignKeys matches foreign keys by their columns and the columns
// they reference, then by name.
func (d *differ) diffForeignKeys(ft, tt *Table, mapColumns func([]string) []string) {
	key := func(fk *ForeignKey, columns []string, refTable string, refColumns []string) string {
		return strings.Join(columns, ",") + "->" + refTable + "(" + strings.Join(refColumns, ",") + ")"
	}
	fromByKey, fromByName := map[string]*ForeignKey{}, map[string]*ForeignKey{}
	for _, fk := range ft.ForeignKeys {
		ref := d.renames.table(fk.RefTable)
		refColumns := make([]string, len(fk.RefColumns))
		for i, rc := range fk.RefColumns {
			refColumns[i] = d.renames.column(fk.RefTable, rc)
		}
		fromByKey[key(fk, mapColumns(fk.Columns), ref, refColumns)] = fk
	}
	used := map[string]bool{}
	var unmatched []*ForeignKey
	for _, fk := range tt.ForeignKeys {
		fromFK := fromByKey[key(fk, fk.Columns, fk.RefTable, fk.RefColumns)]
		if fromFK == nil || used[fromFK.Name] {
			unmatched = append(unmatched, fk)
			continue
		}
		used[fromFK.Name] = true
		if fromFK.Name != fk.Name {
			d.renameConstraint(tt.Name, fromFK.Name, fk.Name)
		}
		if fromFK.OnDelete != fk.OnDelete || fromFK.Deferrable != fk.Deferrable || !slices.Equal(mapColumns(fromFK.SetNullColumns), fk.SetNullColumns) {
			d.add(&change{
				op: opReplaceFK, phase: Contract, subject: constraintSubject(tt.Name, fk.Name),
				table: tt.Name, foreignKey: fk, oldFK: fromFK,
			})
		}
	}
	for _, fk := range ft.ForeignKeys {
		if !used[fk.Name] {
			fromByName[fk.Name] = fk
		}
	}
	for _, fk := range unmatched {
		// A foreign key over columns the previous version already has
		// checks rows its servers wrote: contract, validated online.
		preexisting := !d.emptyInOldRows(ft, tt, fk)
		phase := Expand
		if preexisting {
			phase = Contract
		}
		if fromFK := fromByName[fk.Name]; fromFK != nil {
			delete(fromByName, fk.Name)
			c := d.add(&change{
				op: opReplaceFK, phase: Contract, subject: constraintSubject(tt.Name, fk.Name),
				table: tt.Name, foreignKey: fk, oldFK: fromFK,
			})
			c.addHazard(HazardDataDependent, "", fkReason(tt, fk))
			continue
		}
		c := d.add(&change{
			op: opAddForeignKey, phase: phase, subject: constraintSubject(tt.Name, fk.Name),
			table: tt.Name, foreignKey: fk,
		})
		if preexisting {
			c.addHazard(HazardDataDependent, "", fkReason(tt, fk))
		}
	}
	names := slices.Sorted(maps.Keys(fromByName))
	for _, name := range names {
		d.add(&change{
			op: opDropForeignKey, phase: Contract, subject: constraintSubject(tt.Name, name),
			table: tt.Name, foreignKey: fromByName[name],
		})
	}
}

// emptyInOldRows reports whether no row of the previous version has a link by
// fk, a foreign key of tt: a column of it is new, and no default fills it in
// those rows. One that is required besides is added to no table with rows.
func (d *differ) emptyInOldRows(ft, tt *Table, fk *ForeignKey) bool {
	return slices.ContainsFunc(fk.Columns, func(name string) bool {
		col := columnNamed(tt, name)
		return columnNamed(ft, d.renames.prevColumn(tt.Name, name)) == nil && col.Default == "" && col.Generated == ""
	})
}

// diffIndexes matches indexes by their definition, then by name. An index
// over a generated column that is dropped and added again goes with it, so
// it is created again.
func (d *differ) diffIndexes(ft, tt *Table, mapColumns func([]string) []string) error {
	regenerated := func(columns []string) bool {
		for _, col := range columns {
			if d.regenerated[tt.Name+"."+col] {
				return true
			}
		}
		return false
	}
	fromByDefinition := map[string]*Index{}
	fromByName := map[string]*Index{}
	for _, idx := range ft.Indexes {
		renamed := idx.renamed(mapColumns)
		if regenerated(renamed.holds()) {
			continue
		}
		if vectorRetyped(ft, tt, idx.Columns, renamed.Columns) {
			// Its operator class is the old type's, which Postgres
			// cannot rebuild the index with once the column is retyped:
			// drop it before the column changes, and build the new
			// model's index after (#662).
			d.add(&change{
				op: opDropIndex, phase: Expand, subject: indexSubject(tt.Name, idx.Name),
				table: tt.Name, index: idx,
			})
			continue
		}
		fromByDefinition[renamed.definition()] = idx
		fromByName[idx.Name] = idx
	}
	var unmatched []*Index
	for _, idx := range tt.Indexes {
		if regenerated(idx.holds()) {
			unmatched = append(unmatched, idx)
			continue
		}
		fromIdx := fromByDefinition[idx.definition()]
		if fromIdx == nil || fromByName[fromIdx.Name] == nil {
			unmatched = append(unmatched, idx)
			continue
		}
		delete(fromByName, fromIdx.Name)
		if fromIdx.Name != idx.Name {
			d.add(&change{
				op: opRenameIndex, phase: Expand, subject: indexSubject(tt.Name, idx.Name),
				table: tt.Name, name: idx.Name, oldName: fromIdx.Name, index: idx,
			})
		}
	}
	for _, idx := range unmatched {
		c := &change{
			op: opCreateIndex, phase: Expand, subject: indexSubject(tt.Name, idx.Name),
			table: tt.Name, index: idx, partitioned: tt.PartitionBy != "",
		}
		fromIdx := fromByName[idx.Name]
		if fromIdx != nil && !regenerated(idx.holds()) {
			delete(fromByName, idx.Name)
			c.op = opReplaceIndex
			c.building, c.leaving = d.relations().workName(idx.Name, "new"), d.relations().workName(idx.Name, "old")
			if err := d.replacesLinked(ft, fromIdx); err != nil {
				return err
			}
		}
		d.add(c)
		switch {
		case idx.Unique && tt.Queue != nil && slices.Equal(idx.Columns, tt.Queue.Columns()):
			queueKeyHazards(c, tt, idx)
		case idx.Unique && idx.leavesOutDeleted(ft, tt, fromIdx, mapColumns):
			c.addHazard(HazardCompat, "", fmt.Sprintf(
				"%s becomes unique among live rows alone: an upsert by it fails in servers built from the previous version, whose ON CONFLICT names the whole index.", idx.uniqueOver(tt)))
		case idx.Unique:
			what := idx.uniqueOver(tt)
			c.addHazard(HazardCompat, "", fmt.Sprintf(
				"%s becomes unique: servers built from the previous version may write duplicates.", what))
			if idx.countsDeleted(ft, tt, fromIdx) {
				what += ", deleted rows among them"
			}
			c.addHazard(HazardDataDependent, "", fmt.Sprintf(
				"Building the unique index fails when %s holds duplicate values of %s.", tt.Name, what))
		}
	}
	names := slices.Sorted(maps.Keys(fromByName))
	for _, name := range names {
		idx := fromByName[name]
		if plainUnique(idx) && !uniqueWithout(ft, idx.Columns) {
			if err := d.dropsLinked(ft, tt, name, idx.Columns, mapColumns); err != nil {
				return err
			}
		}
		d.add(&change{
			op: opDropIndex, phase: Contract, subject: indexSubject(tt.Name, name),
			table: tt.Name, index: fromByName[name],
		})
	}
	return nil
}

// linkTo is a foreign key of one version, with the table that holds it.
type linkTo struct {
	holder *Table
	fk     *ForeignKey
}

// linksTo are the foreign keys of tables that refer to columns of the table
// name, in any order.
func linksTo(tables []*Table, name string, columns []string) []linkTo {
	var out []linkTo
	for _, holder := range tables {
		for _, fk := range holder.ForeignKeys {
			if fk.RefTable == name && sameNames(fk.RefColumns, columns) {
				out = append(out, linkTo{holder, fk})
			}
		}
	}
	return out
}

// sameNames reports whether a and b hold the same names, in any order.
func sameNames(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// plainUnique reports whether a foreign key may refer to the columns of idx.
func plainUnique(idx *Index) bool {
	return idx.Unique && idx.Where == "" && idx.overColumns()
}

// uniqueWithout reports whether t holds columns unique without an index of its
// own: as its key or by a unique constraint. Both come with the table, before
// its indexes, so Postgres ties a foreign key to them.
func uniqueWithout(t *Table, columns []string) bool {
	return t.PrimaryKey != nil && sameNames(t.PrimaryKey.Columns, columns) ||
		slices.ContainsFunc(t.Uniques, func(u *Constraint) bool { return sameNames(u.Columns, columns) })
}

// replacesLinked refuses to replace idx, an index of ft that a foreign key of
// the previous version refers to: Postgres drops no index that a key is tied
// to, and no key goes before contract.
func (d *differ) replacesLinked(ft *Table, idx *Index) error {
	if d.dialect.name() != Postgres || !plainUnique(idx) || uniqueWithout(ft, idx.Columns) {
		return nil
	}
	if links := linksTo(d.from.Tables, ft.Name, idx.Columns); len(links) > 0 {
		return tiedIndexError(idx.Name, ft.Name, links[0])
	}
	return nil
}

// dropsLinked readies a unique constraint or index of ft over columns to be
// dropped in contract. Postgres ties a foreign key to the first unique index
// over the columns that it refers to, and to no other afterwards. So a plan
// whose new version has a link to them is refused, whatever holds them unique
// there. The link of a table that goes too would only go with it, after the
// index, so it is taken out first.
func (d *differ) dropsLinked(ft, tt *Table, name string, columns []string, mapColumns func([]string) []string) error {
	if d.dialect.name() != Postgres {
		return nil
	}
	if links := linksTo(d.to.Tables, tt.Name, mapColumns(columns)); len(links) > 0 {
		return tiedIndexError(name, ft.Name, links[0])
	}
	for _, link := range linksTo(d.from.Tables, ft.Name, columns) {
		if d.toTables[d.renames.table(link.holder.Name)] == nil && !d.unlinked[link.fk] {
			d.unlinked[link.fk] = true
			d.add(&change{
				op: opDropForeignKey, phase: Contract, subject: constraintSubject(link.holder.Name, link.fk.Name),
				table: link.holder.Name, foreignKey: link.fk,
			})
		}
	}
	return nil
}

// tiedIndexError says which foreign key stops a plan that changes a unique
// index, and how to change it.
func tiedIndexError(index, table string, link linkTo) error {
	return fmt.Errorf("sqlmigrate: the unique index %s of %s changes, and the foreign key %s of %s refers to it; Postgres drops no index that a foreign key refers to: take the link out in one deploy, change the index in the next, and put the link back in a third",
		index, table, link.fk.Name, link.holder.Name)
}

// sqlWords finds the words of a SQL text, as every name in it is.
var sqlWords = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_$]*`)

// relations are the names of the relations of both versions.
func (d *differ) relations() *pgNamespace {
	if d.names == nil {
		d.names = newPGNamespace()
		for _, t := range slices.Concat(d.from.Tables, d.to.Tables) {
			d.names.relation(t.Name)
			for _, p := range t.Partitions {
				d.names.relation(p.Name)
			}
			if t.PrimaryKey != nil {
				d.names.relation(t.PrimaryKey.Name)
			}
			for _, u := range t.Uniques {
				d.names.relation(u.Name)
			}
			for _, idx := range t.Indexes {
				d.names.relation(idx.Name)
			}
		}
		// What a view or a piece of raw SQL makes has its name in the text. It is
		// that word, between quotes, or the same in small letters without them,
		// and Postgres cuts both.
		var texts []string
		for _, v := range slices.Concat(d.from.Views, d.to.Views) {
			d.names.relation(v.Name)
			texts = append(texts, v.Definition...)
		}
		for _, raw := range slices.Concat(d.from.RawSQL, d.to.RawSQL) {
			texts = append(texts, raw.Statements...)
		}
		for _, word := range sqlWords.FindAllString(strings.Join(texts, "\n"), -1) {
			d.names.relation(clipUTF8(word, namedataLen-1))
			d.names.relation(clipUTF8(strings.ToLower(word), namedataLen-1))
		}
	}
	return d.names
}

// vectorRetyped reports whether one of an index's columns, fromColumns in
// ft and the same columns toColumns in tt, changes from one of pgvector's
// types to the other, vector(n) to halfvec(n) or back (#662).
func vectorRetyped(ft, tt *Table, fromColumns, toColumns []string) bool {
	for i, name := range fromColumns {
		if i >= len(toColumns) {
			break
		}
		fc, tc := columnNamed(ft, name), columnNamed(tt, toColumns[i])
		if fc == nil || tc == nil {
			continue
		}
		f, t := parsePGType(fc.Type), parsePGType(tc.Type)
		if isPGVector(f.base) && isPGVector(t.base) && f.base != t.base {
			return true
		}
	}
	return false
}

// queueKeyHazards are the hazards of building a unique index of a queue's
// messages by key on its table, which exists (D80). The index of its
// ready messages keeps one per key: its step first marks done the ready
// messages it would refuse, keeping the one onDuplicate keeps, so it
// fails only when a server built from the previous version enqueues a
// duplicate between the two. That server's enqueue has no ON CONFLICT, so
// once the index is built it fails on a key a ready message holds, and
// the write that enqueued it with it. The index of its claimed messages
// holds a key to one claim, and its build fails while two hold one.
func queueKeyHazards(c *change, tt *Table, idx *Index) {
	q := tt.Queue
	origin := tt.Origin
	if strings.Contains(idx.Where, "'"+ir.QueueStateReady+"'") && q.dedupes() {
		c.dedupe = q
		kept := "the latest enqueued, which replace keeps"
		if q.OnDuplicate == ir.QueueOnDuplicateSkip {
			kept = "the earliest enqueued, which skip keeps"
		}
		c.addHazard(HazardDestructive, "", fmt.Sprintf(
			"The step marks done every ready message of %s but one per %s, %s: the others do not run.", origin, q.describe(), kept))
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"Servers built from the previous version enqueue %s without ON CONFLICT: once the index is built, such an enqueue of a message whose %s a ready message holds fails, and the write that enqueued it with it.", origin, q.describe()))
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"Building the index fails when such a server enqueues a duplicate %s between the step's two statements; run the plan again.", q.describe()))
		return
	}
	c.addHazard(HazardDataDependent, "", fmt.Sprintf(
		"Building the index fails while two claims hold one %s of %s: let them finish or expire, and run the plan again.", q.describe(), origin))
}

// dedupeSQL marks done the ready messages of a queue's table but one per
// key: the latest enqueued under replace, the earliest under skip (D80).
// now is the dialect's clock.
func dedupeSQL(table string, q *QueueKey, now string, quote func(string) string) string {
	order := "created_at DESC, id DESC"
	if q.OnDuplicate == ir.QueueOnDuplicateSkip {
		order = "created_at, id"
	}
	ready := fmt.Sprintf("state = '%s'", ir.QueueStateReady)
	partition := make([]string, 0, len(q.Columns()))
	for _, column := range q.Columns() {
		partition = append(partition, quote(column))
	}
	return "UPDATE " + quote(table) + " SET state = '" + ir.QueueStateDone + "', updated_at = " + now + ",\n" +
		"  last_error = 'another ready message of its key was kept when the queue began to keep one per key'\n" +
		"WHERE " + ready + " AND id NOT IN (\n" +
		"  SELECT id FROM (SELECT id, row_number() OVER (PARTITION BY " + strings.Join(partition, ", ") + " ORDER BY " + order + ") AS n FROM " + quote(table) + " WHERE " + ready + ") AS kept WHERE n = 1\n" +
		")"
}

// dropTables drops the previous model's tables the new one does not have,
// in reverse dependency order: a table before the tables it references.
func (d *differ) dropTables(tables []*Table) {
	// A dropped table that has the same columns as exactly one new table
	// may be that table renamed.
	var created []*Table
	for _, tt := range d.to.Tables {
		if d.fromTables[d.renames.prevTable(tt.Name)] == nil && tt.Kind == TableEntity {
			created = append(created, tt)
		}
	}
	order := dropOrder(tables, d.dropped)
	position := map[string]int{}
	for i, ft := range order {
		position[ft.Name] = i
	}
	// A table that references one dropped before it, in a reference cycle,
	// loses that foreign key first. A dialect that cannot drop the foreign
	// key in place (SQLite, which would rebuild a table the plan drops)
	// drops the tables of each cycle together instead, in one step.
	var cycleFKs []*change
	together := false
	for i, ft := range order {
		for _, fk := range ft.ForeignKeys {
			if j, ok := position[fk.RefTable]; ok && j < i {
				c := &change{
					op: opDropForeignKey, phase: Contract, subject: constraintSubject(ft.Name, fk.Name),
					table: ft.Name, foreignKey: fk,
				}
				cycleFKs = append(cycleFKs, c)
				together = together || !d.dialect.canAlter(c)
			}
		}
	}
	if together {
		for i, unit := range dropUnits(tables, d.dropped) {
			c := d.add(&change{
				op: opDropTable, phase: Contract, subject: tableSubject(unit[0].Name),
				table: unit[0].Name, tableDef: unit[0], dropsWith: unit[1:], order: i,
			})
			for _, ft := range unit {
				member := &change{phase: Contract, subject: tableSubject(ft.Name)}
				d.dropTableHazards(member, ft, created)
				c.hazards = append(c.hazards, member.hazards...)
			}
		}
		return
	}
	for _, c := range cycleFKs {
		d.add(c)
	}
	for i, ft := range order {
		c := d.add(&change{
			op: opDropTable, phase: Contract, subject: tableSubject(ft.Name),
			table: ft.Name, tableDef: ft, order: i,
		})
		d.dropTableHazards(c, ft, created)
	}
}

// dropTableHazards adds the hazards of dropping table ft to c: destructive,
// with a note when a table the plan creates may be ft renamed, and
// api-breaking for its readers.
func (d *differ) dropTableHazards(c *change, ft *Table, created []*Table) {
	reason := fmt.Sprintf("Dropping table %s deletes its rows (%s).", ft.Name, ft.Origin)
	if ft.Origin == "" {
		// A table read from a database that no schema declares (D116).
		reason = fmt.Sprintf("Dropping table %s deletes its rows.", ft.Name)
	}
	switch ft.Kind {
	case TableHistory:
		reason = fmt.Sprintf("Dropping %s deletes every recorded version of %s.", ft.Name, ft.Origin)
	case TableJoin:
		reason = fmt.Sprintf("Dropping join table %s deletes the links of %s.", ft.Name, ft.Origin)
	}
	if ft.Kind == TableEntity {
		var same []*Table
		for _, tt := range created {
			if sameColumns(ft, tt) {
				same = append(same, tt)
			}
		}
		if len(same) == 1 {
			reason += fmt.Sprintf(" It may be a rename: table %s has the same columns. If it is, plan with --rename %s=%s.",
				same[0].Name, ft.Name, same[0].Name)
		}
	}
	c.addHazard(HazardDestructive, "", reason)
	d.breaksReaders(c, ft.Name, "", "drops its table")
}

// dropUnits groups the dropped tables for a dialect that drops a reference
// cycle's tables together: the tables of each cycle, which reach one
// another through their references, share a unit, and every other table is
// a unit of its own. Each unit comes before the units it references, by
// its first table's name among equals, and holds its tables in name order.
// SQLite's step for a unit defers the foreign key checks to its end, when
// every table that references a dropped one is gone too (sqliteDrops); its
// rebuild drops the old tables in the same order.
func dropUnits(tables []*Table, dropped map[string]bool) [][]*Table {
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
	byName := map[string]*Table{}
	for _, t := range tables {
		byName[t.Name] = t
	}
	reach := map[string]map[string]bool{} // table -> the tables its references reach
	for _, t := range tables {
		seen := map[string]bool{}
		stack := refsOf(t, dropped)
		for len(stack) > 0 {
			name := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if !seen[name] {
				seen[name] = true
				stack = append(stack, refsOf(byName[name], dropped)...)
			}
		}
		reach[t.Name] = seen
	}

	unitOf := map[string]int{}
	var units [][]*Table
	for _, t := range tables {
		if _, ok := unitOf[t.Name]; ok {
			continue
		}
		unitOf[t.Name] = len(units)
		unit := []*Table{t}
		for _, other := range tables {
			if other != t && reach[t.Name][other.Name] && reach[other.Name][t.Name] {
				unitOf[other.Name] = len(units)
				unit = append(unit, other)
			}
		}
		units = append(units, unit)
	}

	// The units and their references form no cycle, so one is always free:
	// no unit not yet placed references it.
	references := make([]map[int]bool, len(units))
	referencedBy := make([]int, len(units))
	for i, unit := range units {
		references[i] = map[int]bool{}
		for _, t := range unit {
			for _, ref := range refsOf(t, dropped) {
				if j := unitOf[ref]; j != i && !references[i][j] {
					references[i][j] = true
					referencedBy[j]++
				}
			}
		}
	}
	var out [][]*Table
	placed := make([]bool, len(units))
	for len(out) < len(units) {
		for i, unit := range units {
			if placed[i] || referencedBy[i] > 0 {
				continue
			}
			placed[i] = true
			out = append(out, unit)
			for j := range references[i] {
				referencedBy[j]--
			}
			break
		}
	}
	return out
}

// dropOrder sorts tables so that each comes before the tables it
// references, by name among equals. A reference cycle is broken in name
// order; dropTables drops the foreign keys that point back first, or, for
// a dialect that cannot, drops by dropUnits instead.
func dropOrder(tables []*Table, dropped map[string]bool) []*Table {
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
	referencedBy := map[string]int{} // dropped table -> dropped tables that reference it, not yet placed
	for _, t := range tables {
		for _, ref := range refsOf(t, dropped) {
			referencedBy[ref]++
		}
	}
	var out []*Table
	placed := map[string]bool{}
	for len(out) < len(tables) {
		progress := false
		for _, t := range tables {
			if placed[t.Name] || referencedBy[t.Name] > 0 {
				continue
			}
			placed[t.Name] = true
			out = append(out, t)
			for _, ref := range refsOf(t, dropped) {
				referencedBy[ref]--
			}
			progress = true
			break
		}
		if !progress {
			for _, t := range tables {
				if !placed[t.Name] {
					placed[t.Name] = true
					out = append(out, t)
					break
				}
			}
		}
	}
	return out
}

// refsOf lists the other dropped tables t references, once each.
func refsOf(t *Table, dropped map[string]bool) []string {
	seen := map[string]bool{}
	var refs []string
	for _, fk := range t.ForeignKeys {
		if fk.RefTable != t.Name && dropped[fk.RefTable] && !seen[fk.RefTable] {
			seen[fk.RefTable] = true
			refs = append(refs, fk.RefTable)
		}
	}
	return refs
}

// sameColumns reports whether two tables have the same columns, by name
// and shape, in any order.
func sameColumns(a, b *Table) bool {
	if len(a.Columns) != len(b.Columns) {
		return false
	}
	for _, ac := range a.Columns {
		bc := columnNamed(b, ac.Name)
		if bc == nil || !sameShape(ac, bc) {
			return false
		}
	}
	return true
}

func sortedConstraints(m map[string]*Constraint) []*Constraint {
	out := make([]*Constraint, 0, len(m))
	for _, c := range m {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// identifiers lists the identifiers in a SQL expression as Postgres reads
// them, a bare one folded to lowercase: the columns a generated column
// reads.
func identifiers(expr string) []string {
	var out []string
	for _, tok := range tokenizeSQL(expr) {
		if tok.kind != tokIdent {
			continue
		}
		if strings.HasPrefix(tok.text, `"`) {
			out = append(out, tok.value)
		} else {
			out = append(out, strings.ToLower(tok.value))
		}
	}
	return out
}
