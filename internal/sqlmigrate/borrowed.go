package sqlmigrate

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// A published service's model holds what is the service's own (#1325):
// sqlgen.DDLOutput.Owned takes the tables it borrows, which another
// service's build made, out of what the model is built from. What the
// service adds to one of those is its foreign keys to it, and the two
// triggers sqlgen.PublishedTriggers names. So a trigger of the model may be
// on a table the model does not hold, which the planner treats as one with
// rows, and as one no step copies.

// checkBorrowed refuses a model that writes anything else on a table it
// borrows: what a declaration of a published type puts on another type's
// table, which is its build's to change.
func checkBorrowed(schema *ir.Schema, m *Model) error {
	borrowed := map[string]*ir.TypeDef{}
	for _, td := range schema.Types {
		if td != nil && td.Borrowed != "" {
			borrowed[sqlutil.TableName(td)] = td
		}
	}
	for _, t := range m.Triggers {
		td := borrowed[t.Table]
		if td == nil || slices.Contains(sqlgen.PublishedTriggers(t.Table), t.Name) {
			continue
		}
		return fmt.Errorf("sqlmigrate: the schema writes the trigger %s on %s, the table of %s's %s: a published service adds nothing to another service's table but what passes its audience on and clears the references to its rows (#1325)",
			t.Name, t.Table, td.Borrowed, td.Name)
	}
	return nil
}

// BorrowedTables are the tables of schema's borrowed types (#1325), each
// as the model of the service whose table it is holds it in dialect, by
// name: what a planner compares with the model that service's deploy
// recorded.
func BorrowedTables(schema *ir.Schema, opts sqlgen.Options, dialect Dialect) ([]*Table, error) {
	if _, err := dialectFor(dialect); err != nil {
		return nil, err
	}
	out, err := sqlgen.Generate(schema, opts)
	if err != nil || out == nil {
		return nil, err
	}
	ns := newPGNamespace()
	var tables []*Table
	for i := range out.Tables {
		if td := schema.Types[out.Tables[i].OriginalName]; td == nil || td.Borrowed == "" {
			continue
		}
		table, err := entityTable(&out.Tables[i], ns)
		if err != nil {
			return nil, err
		}
		if dialect == SQLite {
			if err := sqliteTable(table); err != nil {
				return nil, err
			}
		}
		tables = append(tables, table)
	}
	slices.SortFunc(tables, func(a, b *Table) int { return strings.Compare(a.Name, b.Name) })
	return tables, nil
}

// unheld reports whether table is no table of either model: one a
// published service borrows, on which it keeps triggers of its own.
func (d *differ) unheld(table string) bool {
	return table != "" && d.toTables[table] == nil && d.fromTables[table] == nil && d.fromTables[d.renames.prevTable(table)] == nil
}

// borrows reports whether a table that both models hold references table,
// one neither holds: a trigger on it that resolves the rows that reference
// it then has rows to resolve, as one on a table of the model has.
func (d *differ) borrows(table string) bool {
	if !d.unheld(table) {
		return false
	}
	for _, t := range d.to.Tables {
		if d.fromTables[d.renames.prevTable(t.Name)] != nil && slices.ContainsFunc(t.ForeignKeys, func(fk *ForeignKey) bool { return fk.RefTable == table }) {
			return true
		}
	}
	return false
}

// takeDownBorrowed has each of a phase's rebuilds take down the triggers on
// borrowed tables that name one of the tables it copies, and create them
// again (#1325). SQLite checks every trigger of the database when the copy
// takes the table's name, and refuses one that names a table that is gone,
// as the old one then is. A trigger on a table the step copies goes with it
// and comes back with it, but one on a borrowed table stays where it is. A
// change the phase makes to such a trigger after the copy is the step's to
// make then: it creates the trigger as the phase leaves it.
func (d *differ) takeDownBorrowed(phase Phase, changes []*change, rebuilds map[string]*tableRebuild) {
	if len(rebuilds) == 0 {
		return
	}
	// The triggers the phase finds, then as each change leaves them.
	found := map[string]*Trigger{}
	key := func(t *Trigger) string { return t.Table + "/" + t.Name }
	if phase == Expand {
		for _, t := range d.from.Triggers {
			if d.unheld(t.Table) {
				found[key(t)] = t
			}
		}
	} else {
		for _, t := range slices.Concat(d.from.Triggers, d.to.Triggers) {
			if d.unheld(t.Table) {
				for _, left := range d.phaseTriggers(Expand, t.Table) {
					found[key(left)] = left
				}
			}
		}
	}
	apply := func(c *change) {
		if c.oldTrigger != nil {
			delete(found, key(c.oldTrigger))
		}
		if c.trigger != nil {
			found[key(c.trigger)] = c.trigger
		}
	}
	for i, c := range changes {
		if d.unheld(c.table) && c.rebuild == nil {
			apply(c)
			continue
		}
		rb := d.rebuildOf(c, rebuilds)
		if rb == nil || rb.at != c {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(found)) {
			t := found[name]
			if !d.namesRebuilt(t, rb) {
				continue
			}
			rb.takeDown = append(rb.takeDown, t)
			for _, later := range changes[i+1:] {
				if later.oldTrigger != nil && later.rebuild == nil && key(later.oldTrigger) == name {
					later.rebuild = rb
					rb.changes = append(rb.changes, later)
					apply(later)
				}
			}
			// What a trigger the phase keeps as it was says of a table or
			// column the phase renames is no longer so. Contract drops it.
			if left := found[name]; left != nil && (left != t || phase == Contract || !d.renamesNamed(rb)) {
				rb.bringBack = append(rb.bringBack, left)
			} else {
				delete(found, name)
			}
		}
	}
}

// namesRebuilt reports whether t's definition names a table rb copies, by
// its name or by the one it had.
func (d *differ) namesRebuilt(t *Trigger, rb *tableRebuild) bool {
	return slices.ContainsFunc(rb.tables, func(rt *rebuiltTable) bool {
		return strings.Contains(t.Definition, qs(rt.name)) || strings.Contains(t.Definition, qs(d.renames.prevTable(rt.name)))
	})
}

// renamesNamed reports whether the plan renames a table rb copies, or one
// of its columns.
func (d *differ) renamesNamed(rb *tableRebuild) bool {
	return slices.ContainsFunc(rb.tables, func(rt *rebuiltTable) bool {
		return d.renames.prevTable(rt.name) != rt.name || slices.ContainsFunc(d.changes, func(c *change) bool {
			return c.op == opRenameColumn && c.table == rt.name
		})
	})
}
