package sqlmigrate

import (
	"sort"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// expandedModel is the model the database holds between the plan's phases:
// the previous model with every expand step applied (D27, amended). It has
// the new model's objects, with what contract removes or tightens still
// there, under the names expand gave them:
//
//   - every table of the new model, as betweenPhases puts back what
//     contract drops or tightens, and the previous model's tables contract
//     drops, as their renames leave them;
//   - every extension and pool schema of either model, since neither is
//     ever dropped;
//   - the new model's functions, triggers and views, and those of the
//     previous model contract drops or replaces, without the triggers
//     contract creates, which refuse a write (D118);
//   - the version graphs of both models (expandedGraphs);
//   - the new model's raw SQL, then the previous model's pieces contract
//     undoes, in the order they ran (D83);
//   - the new model's seeded roles, a role contract takes permissions
//     from with its previous permissions (D88).
//
// Diff sets it on a plan with contract steps only.
func (d *differ) expandedModel() (*Model, error) {
	m := &Model{
		Version:    d.to.Version,
		Dialect:    d.to.Dialect,
		Service:    d.to.Service,
		Extensions: union(d.from.Extensions, d.to.Extensions),
		Schemas:    union(d.from.Schemas, d.to.Schemas),
		Graphs:     d.expandedGraphs(),
	}

	for _, tt := range d.to.Tables {
		ft := d.fromTables[d.renames.prevTable(tt.Name)]
		if ft == nil {
			m.Tables = append(m.Tables, tt)
			continue
		}
		t := d.betweenPhases(ft, tt)
		t.History, t.HistoryExclude = tt.History, tt.HistoryExclude
		if tt.History == "" && ft.History != "" {
			// Contract drops the history table and its triggers, so the
			// table records history until then.
			t.History = ft.History
			t.HistoryExclude = d.renamedColumns(ft.Name, ft.HistoryExclude)
		}
		t.Optimistic = (ft.Optimistic || tt.Optimistic) && t.History == ""
		m.Tables = append(m.Tables, t)
	}
	for _, ft := range d.from.Tables {
		if d.dropped[ft.Name] {
			m.Tables = append(m.Tables, d.renamedTable(ft))
		}
	}

	contractFunctions := map[string]*Function{}
	for _, c := range d.changes {
		if c.phase == Contract && c.op == opReplaceFunction {
			contractFunctions[c.function.Name] = c.oldFunc
		}
	}
	for _, tf := range d.to.Functions {
		if old := contractFunctions[tf.Name]; old != nil {
			tf = old
		}
		m.Functions = append(m.Functions, tf)
	}
	for _, ff := range d.from.Functions {
		if d.droppedFunctions[ff.Name] {
			m.Functions = append(m.Functions, ff)
		}
	}

	// A trigger contract replaces or drops is the previous one, on its
	// table as renamed and under the name expand gave it, and one contract
	// creates is not there yet.
	contractTriggers := map[string]*Trigger{}
	created := map[string]bool{}
	var dropped []*Trigger
	for _, c := range d.changes {
		if c.phase != Contract {
			continue
		}
		switch c.op {
		case opCreateTrigger:
			created[c.trigger.Table+"/"+c.trigger.Name] = true
		case opReplaceTrigger:
			old, err := d.renamedTrigger(c.oldTrigger, c.table, c.trigger.Name)
			if err != nil {
				return nil, err
			}
			contractTriggers[c.trigger.Table+"/"+c.trigger.Name] = old
		case opDropTrigger:
			old, err := d.renamedTrigger(c.oldTrigger, c.table, c.oldTrigger.Name)
			if err != nil {
				return nil, err
			}
			dropped = append(dropped, old)
		}
	}
	for _, t := range d.to.Triggers {
		if created[t.Table+"/"+t.Name] {
			continue
		}
		if expanded := d.expandedTriggers[t.Table+"/"+t.Name]; expanded != nil {
			t = expanded
		} else if old := contractTriggers[t.Table+"/"+t.Name]; old != nil {
			t = old
		}
		m.Triggers = append(m.Triggers, t)
	}
	m.Triggers = append(m.Triggers, dropped...)

	m.Views = append(m.Views, d.to.Views...)
	for _, c := range d.changes {
		if c.phase == Contract && (c.op == opDropView || c.op == opDropMaterializedView) {
			m.Views = append(m.Views, d.renamedView(c.oldView))
		}
	}

	undoInContract := map[string]bool{}
	for _, c := range d.changes {
		if c.phase == Contract && c.op == opUndoRawSQL {
			undoInContract[c.oldRaw.ID] = true
		}
	}
	m.RawSQL = append(m.RawSQL, d.to.RawSQL...)
	for _, p := range d.from.RawSQL {
		if undoInContract[p.ID] {
			m.RawSQL = append(m.RawSQL, p)
		}
	}

	// A role contract takes permissions from holds the previous ones until
	// then (D88).
	contractRoles := map[string]*RoleSeed{}
	for _, c := range d.changes {
		if c.phase == Contract && c.op == opUpdateRole {
			contractRoles[c.role.Table+"/"+c.role.Name] = c.oldRole
		}
	}
	for _, r := range d.to.Roles {
		if old := contractRoles[r.Table+"/"+r.Name]; old != nil {
			kept := *r
			kept.Permissions = old.Permissions
			kept.Insert, kept.Update = old.Insert, old.Update
			r = &kept
		}
		m.Roles = append(m.Roles, r)
	}
	// Every new seed row is inserted in expand (#625).
	m.Rows = append(m.Rows, d.to.Rows...)
	// Expand carries every enum wire-contract hazard, so the expanded model
	// holds the new model's enum snapshots (D31, #647).
	m.Enums = cloneEnums(d.to.Enums)

	m.sort()
	return m, nil
}

// union returns the names in a or b, sorted, once each.
func union(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range [][]string{a, b} {
		for _, name := range list {
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// renamedTrigger is a trigger of the previous model on table, as the
// expand phase leaves it: renamed to name, on the table's new name, and
// executing its function's new name. Postgres follows each rename in the
// trigger, so the definition is written again only when one applies.
func (d *differ) renamedTrigger(t *Trigger, table, name string) (*Trigger, error) {
	if link := d.renamedLinkTrigger(t); link != nil {
		return link, nil
	}
	out := *t
	out.Table, out.Name = table, name
	timing, function, ok := parseTrigger(t)
	if !ok {
		return &out, nil
	}
	renamedFunction := function
	if fn, ok := d.functionTo[function]; ok {
		renamedFunction = fn
	}
	if table == t.Table && name == t.Name && renamedFunction == function {
		return &out, nil
	}
	definition, err := sqlgen.Trigger{
		Name: name, Timing: timing, Table: table, QuotedTable: sqlutil.QuoteIdentifier(table), Function: renamedFunction,
	}.SQL()
	if err != nil {
		return nil, err
	}
	out.Definition = definition
	return &out, nil
}

// renamedView is a view of the previous model as the expand phase leaves
// it: Postgres follows a renamed table or column in a view, so its CREATE
// VIEW statement and the columns it reads take the new names.
func (d *differ) renamedView(v *View) *View {
	out := *v
	out.Definition = append([]string(nil), v.Definition...)
	if len(out.Definition) > 0 {
		out.Definition[0] = renameInView(out.Definition[0], d.renames)
	}
	out.Reads = nil
	for _, r := range v.Reads {
		out.Reads = append(out.Reads, &ColumnRef{Table: d.renames.table(r.Table), Column: d.renames.column(r.Table, r.Column)})
	}
	sort.Slice(out.Reads, func(i, j int) bool {
		if out.Reads[i].Table != out.Reads[j].Table {
			return out.Reads[i].Table < out.Reads[j].Table
		}
		return out.Reads[i].Column < out.Reads[j].Column
	})
	return &out
}

// expandedGraphs are the version graphs between the phases: the graphs of
// both models, with the members of both. A member's content is the new
// model's for every column the new model's table has, since expand makes
// every change of content that leaves a column in place, and the previous
// model's for the columns contract drops, renamed as expand renames them.
// A graph keeps the previous model's schema epoch: commits made before the
// plan ran hash rows of the previous shape, and the history hazards of the
// contract's drops compare that epoch with the new one. Its epoch steps are
// the new model's, which expand has reported where they change behind that
// epoch.
func (d *differ) expandedGraphs() []*Graph {
	var out []*Graph
	graphs := map[string]*Graph{}
	members := map[string]*GraphMember{} // graph/table
	member := func(of *Graph, table string) *GraphMember {
		g := graphs[of.Name]
		if g == nil {
			g = &Graph{Name: of.Name, SchemaEpoch: of.SchemaEpoch, EpochSteps: of.EpochSteps}
			graphs[of.Name] = g
			out = append(out, g)
		}
		m := members[of.Name+"/"+table]
		if m == nil {
			m = &GraphMember{Table: table}
			members[of.Name+"/"+table] = m
			g.Members = append(g.Members, m)
		}
		return m
	}
	for _, g := range d.from.Graphs {
		for _, fm := range g.Members {
			table := d.renames.table(fm.Table)
			tt := d.toTables[table]
			m := member(g, table)
			for _, col := range d.renamedColumns(fm.Table, fm.Content) {
				if tt == nil || columnNamed(tt, col) == nil {
					m.Content = append(m.Content, col)
				}
			}
		}
	}
	for _, g := range d.to.Graphs {
		for _, tm := range g.Members {
			m := member(g, tm.Table)
			m.Content = append(m.Content, tm.Content...)
		}
		if out := graphs[g.Name]; out != nil {
			out.EpochSteps = g.EpochSteps
		}
	}
	for _, m := range members {
		m.Content = union(m.Content, nil)
		if m.Content == nil {
			m.Content = []string{}
		}
	}
	return out
}
