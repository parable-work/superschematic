package sqlmigrate

import (
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// tableAudience is an @audience table in both models, or in the new one
// alone.
type tableAudience struct {
	// is is where the new model's trigger finds whom a row is for. was is
	// where the previous model's did, and renamed the same by the new
	// model's names; both are nil when the table had no @audience.
	is           sqlgen.AudienceSource
	was, renamed *sqlgen.AudienceSource
	// trigger is the new model's trigger that resolves the rows a table
	// has, Postgres's one or SQLite's update's.
	trigger *Trigger
}

// readAudiences reads the @audience tables of both models, by the new
// model's names. A plan learns from their triggers alone that an owner or a
// parent changed (sqlgen.AudienceSource), so a model tells it whichever
// compiler recorded it.
func (d *differ) readAudiences() {
	d.audiences = map[string]*tableAudience{}
	for _, t := range d.to.Triggers {
		if source, ok := sqlgen.ReadAudienceSource(triggerSQL(d.to, t)); ok && t.Backfill != "" {
			d.audiences[t.Table] = &tableAudience{is: source, trigger: t}
		}
	}
	for _, t := range d.from.Triggers {
		a := d.audiences[d.renames.table(t.Table)]
		if a == nil {
			continue
		}
		if was, ok := sqlgen.ReadAudienceSource(triggerSQL(d.from, t)); ok {
			a.was = &was
			a.renamed = &sqlgen.AudienceSource{
				Owner:        d.renames.column(t.Table, was.Owner),
				Parent:       d.renames.table(was.Parent),
				ParentColumn: d.renames.column(t.Table, was.ParentColumn),
			}
		}
	}
}

// triggerSQL is what a trigger of m runs: its function's definition on
// Postgres, its own on SQLite.
func triggerSQL(m *Model, t *Trigger) string {
	if _, name, ok := parseTrigger(t); ok {
		for _, f := range m.Functions {
			if f.Name == name {
				return f.Definition
			}
		}
	}
	return t.Definition
}

// resolveAudiences has the plan resolve the rows of each @audience table
// whose owner or inheritFrom changes (D156). Each row holds the lists the
// previous ones gave it, so without that whoever they opened it to reads it
// until something writes it, and whom it is for now does not.
//
// The rows are resolved in the step that replaces the trigger, or on
// Postgres its function, under a lock that keeps every write out until the
// step commits. What a parent's row holds may change after that, in a later
// step of the plan or by a write between two, so:
//
//   - the parent's cascade comes to name the table first (passFirst), and
//     passes on every change from then on, down the whole chain;
//   - a table whose new parent has no @audience yet waits until the plan has
//     resolved the parent's rows. Until then their lists are null, which is
//     everyone.
//
// A plan whose tables and columns are renamed alone, or that a newer
// compiler makes of the same schema, changes neither and resolves nothing.
func (d *differ) resolveAudiences() {
	for _, table := range slices.Sorted(maps.Keys(d.audiences)) {
		a := d.audiences[table]
		if d.fromTables[d.renames.prevTable(table)] == nil {
			continue // a new table has no rows
		}
		moved := a.is.Parent != "" && (a.renamed == nil || a.renamed.Parent != a.is.Parent || a.renamed.ParentColumn != a.is.ParentColumn)
		if moved {
			d.passFirst(a.is.Parent, table)
		}
		c := d.audienceChange(a)
		if a.was == nil || c == nil || *a.renamed == a.is && !c.backfill {
			continue
		}
		c.backfill, c.trigger = true, a.trigger
		if moved && d.gainsAudience(a.is.Parent) {
			for _, other := range d.changes {
				if other == c || other.op == opReplaceTrigger && other.table == table && other.trigger.Audience != nil {
					other.afterTriggers = true
				}
			}
		}
		if a.was.Parent == "" && moved && d.to.Dialect == Postgres {
			d.inheritLast(table)
		}
		if a.was.Parent != "" && a.is.Parent == "" {
			d.takeParent(c, a)
		}
	}
}

// inheritLast has the default of table's audience, which may become inherit
// with an inheritFrom it did not have, change after the function that takes
// one: until then a row whose write names no audience would be refused.
// SQLite changes the default where it creates the triggers, in the rebuild.
func (d *differ) inheritLast(table string) {
	for _, c := range d.changes {
		if c.op == opSetDefault && c.table == table && c.column.Name == ir.AudienceField {
			c.afterTriggers, c.order = true, 1
		}
	}
}

// audienceChange is the change that replaces what resolves a's rows: on
// SQLite its update's trigger, on Postgres its function. Nil when the plan
// replaces neither.
func (d *differ) audienceChange(a *tableAudience) *change {
	if _, function, ok := parseTrigger(a.trigger); ok {
		return d.replaceFunctionChange[function]
	}
	return d.triggerChange(a.trigger)
}

// triggerChange is the change that creates or replaces t, or nil.
func (d *differ) triggerChange(t *Trigger) *change {
	for _, c := range d.changes {
		if c.trigger == t && (c.op == opCreateTrigger || c.op == opReplaceTrigger) {
			return c
		}
	}
	return nil
}

// gainsAudience reports whether the plan gives a table that may hold rows
// its @audience.
func (d *differ) gainsAudience(table string) bool {
	a := d.audiences[table]
	return a != nil && a.was == nil && d.fromTables[d.renames.prevTable(table)] != nil
}

// passFirst has the cascade of table, which comes to name a child it did not,
// go before the step that resolves that child's rows: a change of table's
// rows after the child has read them then reaches it. On Postgres a write may
// be running the function the plan replaces, so the step waits for it, and
// what it wrote is there for the child to read. A cascade the plan creates
// there resolves the children itself, under its table's lock, as does one
// whose levels change.
func (d *differ) passFirst(table, child string) {
	for _, t := range d.to.Triggers {
		if t.Table != table || !sqlgen.IsAudienceCascade(triggerSQL(d.to, t)) {
			continue
		}
		c := d.triggerChange(t)
		if _, function, ok := parseTrigger(t); ok {
			if c = d.replaceFunctionChange[function]; c == nil || c.backfill {
				continue
			}
			c.locks = table
		}
		if c != nil {
			c.order, c.passesTo = -1, append(c.passesTo, child)
		}
	}
}

// takeParent has c, which resolves the rows of a, say of each that inherits
// what that means with no parent, since the trigger refuses inherit from
// then on, and tells whom it closes the row to.
func (d *differ) takeParent(c *change, a *tableAudience) {
	t := a.trigger
	links := t.Audience != nil && t.Audience.Links
	quote := q
	if d.to.Dialect == SQLite {
		quote = qs
	}
	c.resolve = sqlgen.AudienceWithoutParentSQL(quote(t.Table), quote(ir.AudienceField), links)
	key := "*"
	if pk := d.toTables[t.Table].PrimaryKey; pk != nil && len(pk.Columns) == 1 {
		key = sqlutil.QuoteIdentifier(pk.Columns[0])
	}
	whose := "its owner's alone"
	if links {
		whose = "its owner's and theirs whom its own lists name"
	}
	c.addHazard(HazardDataDependent, "", fmt.Sprintf(
		"Taking inheritFrom off %s closes its rows that inherit their audience to whom their parents are for: the step sets the audience of each to %s, so it is %s. The rows: SELECT %s FROM %s WHERE audience = %s.",
		t.Origin, sqlgen.AudienceWithoutParent(links), whose, key, sqlutil.QuoteIdentifier(t.Table), sqlutil.QuoteLiteral(ir.AudienceInherit)))
	c.addHazard(HazardCompat, "", fmt.Sprintf(
		"Servers built from the previous version cannot make a row of %s inherit its audience once the step is done.", t.Origin))
}
