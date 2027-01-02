package sqlmigrate

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"

	ir "github.com/parable-work/superschematic/ir"
)

// steps orders the changes, renders them through the dialect and numbers
// the steps: every expand step, then every contract step, each phase in
// D27's order.
func (d *differ) steps() ([]*Step, error) {
	phaseOrder := map[Phase]int{Expand: 0, Contract: 1}
	sort.SliceStable(d.changes, func(i, j int) bool {
		a, b := d.changes[i], d.changes[j]
		if a.phase != b.phase {
			return phaseOrder[a.phase] < phaseOrder[b.phase]
		}
		if rankOf(a) != rankOf(b) {
			return rankOf(a) < rankOf(b)
		}
		if a.order != b.order {
			return a.order < b.order
		}
		if a.subject != b.subject {
			return a.subject < b.subject
		}
		return a.op < b.op
	})

	steps := []*Step{}
	for _, phase := range []Phase{Expand, Contract} {
		var changes []*change
		for _, c := range d.changes {
			if c.phase == phase {
				changes = append(changes, c)
			}
		}
		rebuilds, err := d.rebuilds(phase, changes)
		if err != nil {
			return nil, err
		}
		for _, c := range changes {
			var r rendered
			var hazards []*Hazard
			var err error
			rb := d.rebuildOf(c, rebuilds)
			switch {
			case rb != nil && rb.at != c:
				continue
			case rb != nil:
				r, err = d.dialect.rebuild(rb)
				for _, bc := range rb.changes {
					hazards = append(hazards, bc.hazards...)
				}
			default:
				r, err = d.dialect.render(c)
				hazards = c.hazards
			}
			if err != nil {
				return nil, err
			}
			if len(r.steps) == 0 {
				continue
			}
			if r.main < 0 || r.main >= len(r.steps) {
				return nil, fmt.Errorf("sqlmigrate: %s %s: the dialect named step %d of %d", c.op, c.subject, r.main, len(r.steps))
			}
			main := r.steps[r.main]
			main.Hazards = append(main.Hazards, hazards...)
			for _, step := range r.steps {
				step.Phase = phase
				sortHazards(step.Hazards)
				steps = append(steps, step)
			}
		}
		if step := d.rawSQLAfterRebuilds(phase, rebuilds); step != nil {
			steps = append(steps, step)
		}
	}
	for i, step := range steps {
		step.Index = i + 1
	}
	return steps, nil
}

// compilerManagedFTSOwner returns the single table a compiler-managed SQLite
// FTS5 raw SQL piece indexes (search_index_fts or <table>_search_fts), or
// ("", false) for user-declared @rawSql pieces.
func compilerManagedFTSOwner(p *RawSQL) (string, bool) {
	if p == nil {
		return "", false
	}
	if index, ok := sqlutil.SearchIndexOfFTS(p.ID); ok {
		return index, true
	}
	if tbl, ok := strings.CutSuffix(p.ID, sqlutil.SearchTextFTSSuffix); ok && tbl != "" {
		if len(p.Reads) == 1 && p.Reads[0].Table == tbl && p.Reads[0].Column == sqlgen.SearchTextColumn {
			return tbl, true
		}
	}
	return "", false
}

// rawSQLAfterRebuilds is the step that ends a phase that rebuilds tables
// by copying them, when the new model has raw SQL: it runs every piece
// again, in order, since dropping the old table dropped the indexes and
// triggers raw SQL made on it, and each piece can run again over what it
// made (D83). Compiler-managed FTS5 pieces only rerun when the table they
// index was rebuilt (and not when opRunRawSQL already runs them in the same
// phase). It is nil when no piece needs rerunning.
func (d *differ) rawSQLAfterRebuilds(phase Phase, rebuilds map[string]*tableRebuild) *Step {
	if len(rebuilds) == 0 {
		return nil
	}
	ranInPhase := map[string]bool{}
	undoInContract := map[string]bool{}
	for _, c := range d.changes {
		if c.phase == phase && c.op == opRunRawSQL && c.raw != nil {
			ranInPhase[c.raw.ID] = true
		}
		if c.phase == Contract && c.op == opUndoRawSQL && c.oldRaw != nil {
			undoInContract[c.oldRaw.ID] = true
		}
	}
	var ids, statements []string
	seen := map[string]bool{}
	for _, p := range d.to.RawSQL {
		if owner, managed := compilerManagedFTSOwner(p); managed {
			if rebuilds[owner] == nil || ranInPhase[p.ID] {
				continue
			}
		}
		seen[p.ID] = true
		ids = append(ids, p.ID)
		statements = append(statements, p.Statements...)
	}
	if phase == Expand {
		for _, p := range d.from.RawSQL {
			if seen[p.ID] || !undoInContract[p.ID] {
				continue
			}
			if owner, managed := compilerManagedFTSOwner(p); managed && rebuilds[owner] != nil {
				ids = append(ids, p.ID)
				statements = append(statements, p.Statements...)
			}
		}
	}
	if len(statements) == 0 {
		return nil
	}
	tables := slices.Sorted(maps.Keys(rebuilds))
	step := &Step{Op: "rerunRawSQL", Phase: phase, Subject: "rawSql", Statements: statements, Transactional: true}
	step.Hazards = []*Hazard{{
		ID: HazardID(HazardRawSQL, step.Subject, ""), Class: HazardRawSQL, Subject: step.Subject,
		Reason: fmt.Sprintf("The phase rebuilds %s, which drops what raw SQL made on them, so the step runs the raw SQL again: %s; the planner cannot judge what it does.",
			ir.JoinAnd(tables), strings.Join(ids, ", ")),
	}}
	return step
}

// rebuilds groups the tables a phase rebuilds by copying them, by table
// name. A table the previous model has is rebuilt when the dialect cannot
// make one of the phase's changes to it in place. So is every table that
// references a rebuilt one, directly or through another table: dropping the
// old table would run the ON DELETE actions of the tables that reference
// it, and the copies of those tables reference the new one instead. The
// rebuilt tables that reference one another, before or after the phase,
// share one step, at the place of the first change among them the dialect
// cannot make, so a table is copied at most once per phase. The step makes
// every change the phase makes to its tables but the renames of the tables
// and their columns, including the drop of a table that contract drops.
func (d *differ) rebuilds(phase Phase, changes []*change) (map[string]*tableRebuild, error) {
	first := map[string]*change{}
	for _, c := range changes {
		if d.existing(c) && first[c.table] == nil && !d.dialect.canAlter(c) {
			first[c.table] = c
		}
	}
	if len(first) == 0 {
		return nil, nil
	}
	tables := d.phaseTableSet(phase)
	names := slices.Sorted(maps.Keys(tables))

	rebuilt := map[string]bool{}
	for name := range first {
		rebuilt[name] = true
	}
	for grew := true; grew; {
		grew = false
		for _, name := range names {
			if rebuilt[name] {
				continue
			}
			for _, fk := range tables[name].before.ForeignKeys {
				if rebuilt[fk.RefTable] {
					rebuilt[name] = true
					grew = true
					break
				}
			}
		}
	}

	// Rebuilt tables that reference one another share a step.
	group := map[string]string{}
	var root func(string) string
	root = func(name string) string {
		if group[name] == "" || group[name] == name {
			return name
		}
		r := root(group[name])
		group[name] = r
		return r
	}
	for _, name := range names {
		if !rebuilt[name] {
			continue
		}
		for _, t := range []*Table{tables[name].before, tables[name].after} {
			if t == nil {
				continue
			}
			for _, fk := range t.ForeignKeys {
				if a, b := root(name), root(fk.RefTable); rebuilt[fk.RefTable] && a != b {
					group[max(a, b)] = min(a, b)
				}
			}
		}
	}
	out := map[string]*tableRebuild{}
	byRoot := map[string]*tableRebuild{}
	for _, name := range names {
		if !rebuilt[name] {
			continue
		}
		rb := byRoot[root(name)]
		if rb == nil {
			rb = &tableRebuild{}
			byRoot[root(name)] = rb
		}
		rb.tables = append(rb.tables, tables[name])
		out[name] = rb
	}
	for _, c := range changes {
		rb := d.rebuildOf(c, out)
		if rb == nil {
			continue
		}
		// What waits for another table's triggers has the step wait too.
		if rb.at == nil && first[c.table] == c || c.afterTriggers {
			rb.at = c
		}
		rb.changes = append(rb.changes, c)
	}
	for name, rb := range out {
		if rb.triggers == nil {
			rb.triggers = map[string][]*Trigger{}
		}
		rb.triggers[name] = d.phaseTriggers(phase, name)
		if phase == Expand && d.seeds[name] != nil {
			// The seed creates these, once the rebuild has resolved the
			// rows it copies.
			seeded := d.seeds[name].seed.triggers
			rb.triggers[name] = slices.DeleteFunc(rb.triggers[name], func(t *Trigger) bool { return slices.Contains(seeded, t) })
		}
	}
	d.passWithin(changes, out)
	d.takeDownTriggers(phase, changes, out)

	// Collect dependent raw SQL pieces to take down before each rebuild.
	var uniqueRebuilds []*tableRebuild
	seenRB := map[*tableRebuild]bool{}
	for _, c := range changes {
		if rb := d.rebuildOf(c, out); rb != nil && rb.at == c && !seenRB[rb] {
			seenRB[rb] = true
			uniqueRebuilds = append(uniqueRebuilds, rb)
		}
	}
	droppedInPhase := map[string]bool{}
	for _, rb := range uniqueRebuilds {
		activeRaw := d.phaseRawSQL(phase, rb.at)
		activeIdx := make(map[string]int, len(activeRaw))
		activeChildren := map[string][]*RawSQL{}
		for idx, p := range activeRaw {
			activeIdx[p.ID] = idx
			if p.After != "" {
				activeChildren[p.After] = append(activeChildren[p.After], p)
			}
		}
		fromIdx := make(map[string]int, len(d.from.RawSQL))
		for idx, p := range d.from.RawSQL {
			fromIdx[p.ID] = idx
		}

		rbDrops := map[string]*RawSQL{}
		for _, c := range rb.changes {
			if c.alter == nil {
				continue
			}
			for _, p := range c.alter.dropRawSQL {
				rbDrops[p.ID] = p
			}
		}
		if d.dialect.name() == SQLite {
			rebuiltSet := map[string]bool{}
			var rebuiltNames []string
			for _, rt := range rb.tables {
				rebuiltSet[rt.name] = true
				rebuiltNames = append(rebuiltNames, rt.name)
				if phase == Expand {
					rebuiltSet[d.renames.prevTable(rt.name)] = true
				}
			}
			sort.Strings(rebuiltNames)
			modelTables := d.from.Tables
			if phase == Contract {
				modelTables = d.to.Tables
			}
			for _, p := range activeRaw {
				if !rawSQLBlocksSQLiteRebuild(p, modelTables, rebuiltSet) {
					continue
				}
				if len(p.Down) == 0 {
					return nil, fmt.Errorf(
						"sqlmigrate: cannot rebuild %s: raw SQL %s (%s) references it in a SQLite view or external trigger and has no down; add down to @rawSql %q",
						ir.JoinAnd(rebuiltNames), p.ID, p.Origin, p.ID,
					)
				}
				for _, dep := range append([]*RawSQL{p}, rawSQLDescendants(p.ID, activeChildren)...) {
					rbDrops[dep.ID] = dep
				}
			}
		}
		if len(rbDrops) == 0 {
			continue
		}
		var drops []*RawSQL
		for _, p := range rbDrops {
			if droppedInPhase[p.ID] {
				continue
			}
			droppedInPhase[p.ID] = true
			drops = append(drops, p)
		}
		orderOf := func(id string) int {
			if idx, ok := activeIdx[id]; ok {
				return idx
			}
			if idx, ok := fromIdx[id]; ok {
				return idx
			}
			return 0
		}
		sort.Slice(drops, func(i, j int) bool { return orderOf(drops[i].ID) > orderOf(drops[j].ID) })
		rb.dropRawSQL = drops
	}
	return out, nil
}

// phaseRawSQL returns the raw SQL pieces present in the database when at runs
// in phase, in run order.
func (d *differ) phaseRawSQL(phase Phase, at *change) []*RawSQL {
	if phase == Expand {
		return d.from.RawSQL
	}
	out := append([]*RawSQL(nil), d.to.RawSQL...)
	if at != nil && rankOf(at) < rank[opUndoRawSQL]*10+5 {
		undo := map[string]bool{}
		for _, c := range d.changes {
			if c.phase == Contract && c.op == opUndoRawSQL {
				undo[c.oldRaw.ID] = true
			}
		}
		for _, p := range d.from.RawSQL {
			if undo[p.ID] {
				out = append(out, p)
			}
		}
	}
	return out
}

// phaseTriggers are the triggers a phase leaves on table: the new model's,
// and in expand also the previous model's that contract drops, on a table
// that keeps its name, since their definitions name it. Expand leaves
// neither a trigger contract creates nor one expand itself drops, as a
// trigger that refuses a write is placed (D118).
func (d *differ) phaseTriggers(phase Phase, table string) []*Trigger {
	var out []*Trigger
	named := map[string]bool{}
	later, gone := map[string]bool{}, map[string]bool{}
	replaced := map[string]*Trigger{}
	for _, c := range d.changes {
		switch {
		case c.table != table || phase != Expand:
		case c.op == opCreateTrigger && c.phase == Contract:
			later[c.trigger.Name] = true
		case c.op == opReplaceTrigger && c.phase == Contract:
			replaced[c.trigger.Name] = c.oldTrigger
		case c.op == opDropTrigger && c.phase == Expand:
			gone[c.oldTrigger.Name] = true
		}
	}
	for _, t := range d.to.Triggers {
		if t.Table == table {
			named[t.Name] = true
			if later[t.Name] {
				continue
			}
			if mid := replaced[t.Name]; mid != nil {
				if link := d.renamedLinkTrigger(mid); link != nil {
					mid = link
				}
				out = append(out, mid)
				continue
			}
			out = append(out, t)
		}
	}
	if phase == Expand {
		for _, t := range d.from.Triggers {
			if named[t.Name] || gone[t.Name] || d.renames.table(t.Table) != table {
				continue
			}
			if link := d.renamedLinkTrigger(t); link != nil {
				out = append(out, link)
			} else if t.Table == table {
				out = append(out, t)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// takeDownTriggers has each of a phase's rebuilds take down the triggers on
// tables it does not copy that name one it does: the parent's that passes
// its audience on to the copied table (D156), one that enqueues on it. When
// the copy takes the table's name, SQLite checks every trigger of the
// database, and refuses one that names a table that is gone, as the old one
// then is. A trigger on a table the step copies goes with it, and comes
// back with it.
//
// Expand brings each back as it was, for the previous version's servers,
// and the step that replaces it does so after. One whose text a rename has
// made stale is left for that step to create, but a link's, which comes back
// with the new names: no step replaces it before contract. Contract may drop
// a column that the old one names, so it brings back the new model's, or
// none.
func (d *differ) takeDownTriggers(phase Phase, changes []*change, rebuilds map[string]*tableRebuild) {
	if len(rebuilds) == 0 {
		return
	}
	// The triggers the database has when the phase starts, by name, then as
	// each change leaves them.
	found := map[string]*Trigger{}
	if phase == Expand {
		for _, t := range d.from.Triggers {
			found[t.Name] = t
		}
	} else {
		for _, t := range slices.Concat(d.from.Triggers, d.to.Triggers) {
			for _, left := range d.phaseTriggers(Expand, d.renames.table(t.Table)) {
				found[left.Name] = left
			}
		}
	}
	after := map[string]*Trigger{}
	for _, t := range d.to.Triggers {
		after[t.Name] = t
	}
	leave := func(c *change) {
		if c.op == opRenameTrigger || c.op == opReplaceTrigger {
			delete(found, c.oldName)
		}
		if c.oldTrigger != nil {
			delete(found, c.oldTrigger.Name)
		}
		if c.trigger != nil {
			found[c.trigger.Name] = c.trigger
		}
	}
	for _, c := range changes {
		rb := d.rebuildOf(c, rebuilds)
		if rb == nil {
			leave(c)
			continue
		}
		if rb.at != c {
			continue
		}
		copied, names := map[string]bool{}, map[string]string{}
		for _, rt := range rb.tables {
			copied[rt.name] = true
			for _, name := range []string{rt.name, d.renames.prevTable(rt.name)} {
				names[strings.ToLower(name)] = rt.name
			}
		}
		for _, name := range slices.Sorted(maps.Keys(found)) {
			t := found[name]
			if copied[d.renames.table(t.Table)] {
				delete(found, name)
				continue
			}
			if _, refs := scanTriggerTables(t.Definition, names); len(refs) == 0 {
				continue
			}
			rb.takeDown = append(rb.takeDown, t)
			left := t
			switch {
			case phase == Contract:
				left = after[name]
			case d.renamed(t):
				left = d.renamedLinkTrigger(t)
			}
			if left == nil {
				delete(found, name)
				continue
			}
			found[name] = left
			rb.bringBack = append(rb.bringBack, left)
		}
		for name := range copied {
			for _, t := range rb.triggers[name] {
				found[t.Name] = t
			}
		}
		for _, c := range rb.changes {
			if c.within != nil {
				leave(c)
			}
		}
	}
}

// passWithin has a rebuild of a table that comes to inherit from another
// write that one's cascade too, when the cascade's own place is after it
// (passFirst): the step resolves the rows it copies, and a change of their
// parent's reaches them from then on. Of several such rebuilds the first
// writes it.
func (d *differ) passWithin(changes []*change, rebuilds map[string]*tableRebuild) {
	passing := map[string][]*change{}
	for _, c := range changes {
		for _, child := range c.passesTo {
			passing[child] = append(passing[child], c)
		}
	}
	for i, at := range changes {
		rb := d.rebuildOf(at, rebuilds)
		if rb == nil || rb.at != at {
			continue
		}
		for _, rt := range rb.tables {
			for _, c := range passing[rt.name] {
				if d.rebuildOf(c, rebuilds) == nil && slices.Index(changes, c) > i {
					c.within = rb
					rb.changes = append(rb.changes, c)
				}
			}
		}
	}
}

// renamed reports whether the plan renames a table t's definition names, or
// a column of one.
func (d *differ) renamed(t *Trigger) bool {
	names := map[string]string{}
	for _, table := range d.from.Tables {
		names[strings.ToLower(table.Name)] = table.Name
	}
	_, refs := scanTriggerTables(t.Definition, names)
	return slices.ContainsFunc(refs, func(table string) bool {
		return d.renames.table(table) != table || len(d.renames.columnTo[table]) > 0
	})
}

// rebuildOf returns the rebuild that makes c, or nil: c changes a table a
// rebuild copies, or drops one, and is not a rename of a table or of a
// column, nor the seed of the table's history, which comes after every
// rebuild; or passWithin had the rebuild make it.
func (d *differ) rebuildOf(c *change, rebuilds map[string]*tableRebuild) *tableRebuild {
	if c.within != nil {
		return c.within
	}
	rb := rebuilds[c.table]
	if rb == nil || c.op == opRenameTable || c.op == opRenameColumn || c.op == opSeedHistory {
		return nil
	}
	if c.op == opDropTable || d.existing(c) {
		return rb
	}
	return nil
}

// phaseTableSet returns the tables a phase may rebuild, by name, as the
// phase finds them and leaves them: the previous model's tables as their
// renames leave them in expand, the ones contract drops among them, and
// every table expand leaves in contract, with no after for the ones
// contract drops. The tables expand creates are left out of expand: no
// server writes to them before the rollout, so dropping a table they
// reference runs no ON DELETE action, and their keys name the new table
// once it takes the name.
func (d *differ) phaseTableSet(phase Phase) map[string]*rebuiltTable {
	out := map[string]*rebuiltTable{}
	for _, tt := range d.to.Tables {
		switch {
		case d.fromTables[d.renames.prevTable(tt.Name)] != nil:
			before, after := d.phaseTables(tt.Name, phase)
			out[tt.Name] = &rebuiltTable{name: tt.Name, before: before, after: after}
		case phase == Contract:
			out[tt.Name] = &rebuiltTable{name: tt.Name, before: tt, after: tt}
		}
	}
	for _, ft := range d.from.Tables {
		if !d.dropped[ft.Name] {
			continue
		}
		t := d.renamedTable(ft)
		rt := &rebuiltTable{name: t.Name, before: t}
		if phase == Expand {
			rt.after = t
		}
		out[t.Name] = rt
	}
	return out
}

// existing reports whether c changes a table the previous model has, as
// opposed to one the plan creates or an object outside any table.
func (d *differ) existing(c *change) bool {
	return c.table != "" && !c.created && d.fromTables[d.renames.prevTable(c.table)] != nil && !d.dropped[c.table]
}

// phaseTables returns a table as the given phase finds it and as it leaves
// it, for a dialect that rebuilds the table. Expand finds the previous
// model's table as its renames leave it, since they run first, and leaves
// the new table with what contract still removes or tightens: the columns
// it drops, the constraints and indexes it drops, the nullability and
// defaults it tightens. Contract finds that and leaves the new model's
// table.
func (d *differ) phaseTables(table string, phase Phase) (before, after *Table) {
	tt := d.toTables[table]
	ft := d.fromTables[d.renames.prevTable(table)]
	middle := d.betweenPhases(ft, tt)
	if phase == Expand {
		return d.renamedTable(ft), middle
	}
	return middle, tt
}

// renamedTable is a table of the previous model with the renames applied:
// its name, its columns, the columns its key, constraints and indexes
// cover, and the tables and columns its foreign keys reference.
func (d *differ) renamedTable(ft *Table) *Table {
	t := *ft
	t.Name = d.renames.table(ft.Name)
	t.Columns = nil
	for _, col := range ft.Columns {
		c := *col
		c.Name = d.renames.column(ft.Name, col.Name)
		t.Columns = append(t.Columns, &c)
	}
	if ft.PrimaryKey != nil {
		t.PrimaryKey = d.renamedConstraint(ft.Name, ft.PrimaryKey)
	}
	t.Uniques = nil
	for _, u := range ft.Uniques {
		t.Uniques = append(t.Uniques, d.renamedConstraint(ft.Name, u))
	}
	t.ForeignKeys = nil
	for _, fk := range ft.ForeignKeys {
		t.ForeignKeys = append(t.ForeignKeys, d.renamedFK(ft.Name, fk))
	}
	t.Indexes = nil
	for _, idx := range ft.Indexes {
		t.Indexes = append(t.Indexes, d.renamedIndex(ft.Name, idx))
	}
	t.Checks = nil
	for _, c := range ft.Checks {
		t.Checks = append(t.Checks, d.renamedCheck(ft.Name, c, c.Name))
	}
	if len(ft.Policies) > 0 {
		t.Policies = make([]*Policy, len(ft.Policies))
		for i, p := range ft.Policies {
			cp := *p
			t.Policies[i] = &cp
		}
	} else {
		t.Policies = nil
	}
	return &t
}

// renamedColumns maps columns of the previous model's table prevTable to
// their new names.
func (d *differ) renamedColumns(prevTable string, columns []string) []string {
	out := make([]string, len(columns))
	for i, col := range columns {
		out[i] = d.renames.column(prevTable, col)
	}
	return out
}

func (d *differ) renamedConstraint(prevTable string, c *Constraint) *Constraint {
	out := *c
	out.Columns = d.renamedColumns(prevTable, c.Columns)
	return &out
}

func (d *differ) renamedIndex(prevTable string, idx *Index) *Index {
	return idx.renamed(func(columns []string) []string { return d.renamedColumns(prevTable, columns) })
}

func (d *differ) renamedFK(prevTable string, fk *ForeignKey) *ForeignKey {
	out := *fk
	out.Columns = d.renamedColumns(prevTable, fk.Columns)
	out.RefTable = d.renames.table(fk.RefTable)
	out.RefColumns = d.renamedColumns(fk.RefTable, fk.RefColumns)
	if len(fk.SetNullColumns) > 0 {
		out.SetNullColumns = d.renamedColumns(prevTable, fk.SetNullColumns)
	}
	return &out
}

// betweenPhases is the table between expand and contract: the new table
// with what contract still drops or tightens put back. A column contract
// drops is nullable when expand drops its NOT NULL (dropColumn), and keeps
// it when it has a default or is generated, and its check. A foreign key
// contract replaces is the previous one under the name expand gave it. A
// check contract adds is not there yet, and one it narrows is the previous
// one (D83).
func (d *differ) betweenPhases(ft, tt *Table) *Table {
	t := *tt
	t.Columns = nil
	for _, col := range tt.Columns {
		c := *col
		for _, ch := range d.changes {
			if ch.phase != Contract || ch.table != tt.Name || ch.column == nil || ch.column.Name != col.Name {
				continue
			}
			switch ch.op {
			case opSetNotNull:
				c.Nullable = true
			case opDropDefault:
				if fc := columnNamed(ft, d.renames.prevColumn(tt.Name, col.Name)); fc != nil {
					c.Default = fc.Default
				}
			}
		}
		t.Columns = append(t.Columns, &c)
	}
	t.Uniques = append([]*Constraint(nil), tt.Uniques...)
	t.Indexes = append([]*Index(nil), tt.Indexes...)
	if len(tt.Policies) > 0 {
		t.Policies = make([]*Policy, len(tt.Policies))
		for i, p := range tt.Policies {
			cp := *p
			t.Policies[i] = &cp
		}
	} else {
		t.Policies = nil
	}
	t.Checks = nil
	contractChecks := map[string]*Check{} // name -> the check between the phases, nil for none
	for _, ch := range d.changes {
		if ch.phase != Contract || ch.table != tt.Name {
			continue
		}
		switch ch.op {
		case opAddCheck:
			contractChecks[ch.check.Name] = nil
		case opReplaceCheck:
			contractChecks[ch.check.Name] = ch.oldCheck
		case opDropColumn:
			for _, fc := range ft.Checks {
				if fc.Row == nil && d.renames.column(ft.Name, fc.Column) == ch.column.Name {
					t.Checks = append(t.Checks, d.renamedCheck(ft.Name, fc, fc.Name))
				}
			}
		}
	}
	for _, c := range tt.Checks {
		if between, ok := contractChecks[c.Name]; ok {
			if between != nil {
				t.Checks = append(t.Checks, between)
			}
			continue
		}
		t.Checks = append(t.Checks, c)
	}
	sort.Slice(t.Checks, func(i, j int) bool { return t.Checks[i].Name < t.Checks[j].Name })
	t.ForeignKeys = nil
	contractFKs := map[string]*ForeignKey{}
	for _, ch := range d.changes {
		if ch.phase != Contract || ch.table != tt.Name {
			continue
		}
		switch ch.op {
		case opDropColumn:
			c := *ch.column
			if c.Default == "" && c.Generated == "" {
				c.Nullable = true
			}
			t.Columns = append(t.Columns, &c)
		case opDropUnique:
			t.Uniques = append(t.Uniques, d.renamedConstraint(ft.Name, ch.constraint))
		case opDropIndex:
			t.Indexes = append(t.Indexes, d.renamedIndex(ft.Name, ch.index))
		case opAddForeignKey:
			contractFKs[ch.foreignKey.Name] = nil
		case opReplaceFK:
			old := d.renamedFK(ft.Name, ch.oldFK)
			old.Name = ch.foreignKey.Name
			contractFKs[ch.foreignKey.Name] = old
		case opDropForeignKey:
			contractFKs[ch.foreignKey.Name] = d.renamedFK(ft.Name, ch.foreignKey)
		case opEnableRLS:
			if ch.forceOnly {
				t.ForceRLS = false
			} else {
				t.RLS = false
				t.ForceRLS = false
			}
		case opDisableRLS:
			if ch.forceOnly {
				t.ForceRLS = true
			} else {
				t.RLS = true
				t.ForceRLS = ch.hadForce
			}
		case opDropPolicy:
			cp := *ch.oldPolicy
			t.Policies = append(t.Policies, &cp)
		}
	}
	if len(t.Policies) > 0 {
		sort.Slice(t.Policies, func(i, j int) bool { return t.Policies[i].Name < t.Policies[j].Name })
	}
	for _, fk := range tt.ForeignKeys {
		if old, ok := contractFKs[fk.Name]; ok {
			if old != nil {
				t.ForeignKeys = append(t.ForeignKeys, old)
			}
			delete(contractFKs, fk.Name)
			continue
		}
		t.ForeignKeys = append(t.ForeignKeys, fk)
	}
	for _, old := range contractFKs {
		if old != nil {
			t.ForeignKeys = append(t.ForeignKeys, old)
		}
	}
	sort.Slice(t.ForeignKeys, func(i, j int) bool { return t.ForeignKeys[i].Name < t.ForeignKeys[j].Name })
	return &t
}
