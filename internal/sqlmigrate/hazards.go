package sqlmigrate

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/graphdesc"
)

// The shared hazards: the diff computes destructive, compat,
// data-dependent, api-breaking and history the same way for every dialect.
// A reason names the schema field a column stores where it has one.

// fieldOf names a column by the schema field it stores ("Order.total"), or
// by table and column when the generator added it.
func fieldOf(t *Table, c *Column) string {
	if c.Origin != "" {
		return c.Origin
	}
	return t.Name + "." + c.Name
}

// originNote is " (Order.total)" for a column that stores a field, else "".
func originNote(c *Column) string {
	if c == nil || c.Origin == "" {
		return ""
	}
	return " (" + c.Origin + ")"
}

// valuesOf says whose values a dropped column holds, ending the sentence.
func valuesOf(t *Table, c *Column) string {
	if c.Origin != "" {
		return "the values of " + c.Origin + "."
	}
	return "its values."
}

// uniqueWhat names what a unique constraint or index makes unique.
func uniqueWhat(t *Table, columns []string) string {
	if len(columns) == 1 {
		if c := columnNamed(t, columns[0]); c != nil {
			return fieldOf(t, c)
		}
	}
	return t.Name + " (" + strings.Join(columns, ", ") + ")"
}

func fkReason(t *Table, fk *ForeignKey) string {
	return fmt.Sprintf("Validating %s fails when a row of %s has a %s that %s(%s) does not hold.",
		fk.Name, t.Name, strings.Join(fk.Columns, ", "), fk.RefTable, strings.Join(fk.RefColumns, ", "))
}

// breaksReaders adds an api-breaking hazard to c for every read of
// table.column (any column of table when column is empty) by a reader live
// at c's phase: the readers before the rollout for an expand step, those
// after it for a contract step. table and column are the previous model's
// names; a contract step is checked against the new names too, which a
// reader of the new version reads by.
func (d *differ) breaksReaders(c *change, table, column, verb string) {
	readers := d.opts.ReadersBefore
	if c.phase == Contract {
		readers = d.opts.ReadersAfter
	}
	names := [][2]string{{table, column}}
	if c.phase == Contract && column != "" {
		names = append(names, [2]string{d.renames.table(table), d.renames.column(table, column)})
	} else if c.phase == Contract {
		names = append(names, [2]string{d.renames.table(table), ""})
	}
	matches := func(read Read) bool {
		for _, name := range names {
			if read.Table == name[0] && (name[1] == "" || read.Column == name[1]) {
				return true
			}
		}
		return false
	}
	reads := append([]Read(nil), readers...)
	sort.SliceStable(reads, func(i, j int) bool {
		if reads[i].Reader != reads[j].Reader {
			return reads[i].Reader < reads[j].Reader
		}
		return reads[i].Via < reads[j].Via
	})
	for _, read := range reads {
		if !matches(read) {
			continue
		}
		c.addHazard(HazardAPIBreaking, read.Reader+"/"+read.Via, fmt.Sprintf(
			"%s reads %s.%s through %s, and this step %s.", read.Reader, read.Table, read.Column, read.Via, verb))
	}
}

// graphContent adds a history hazard to c when it changes a content column
// of a version graph member: before is the column in the previous model
// (nil for an add), after in the new one (nil for a drop). Its reason says
// which epoch step reads the older commits.
func (d *differ) graphContent(c *change, ft *Table, before *Column, tt *Table, after *Column) {
	fromGraph, fromContent := graphOf(d.from, ft)
	toGraph, toContent := graphOf(d.to, tt)
	var field string
	switch {
	case before != nil && fromContent[before.Name]:
		field = fieldOf(ft, before)
	case after != nil && toContent[after.Name]:
		field = fieldOf(tt, after)
	default:
		d.graphHistory(c, ft, before, tt, after)
		return
	}
	graph := toGraph
	if graph == nil {
		graph = fromGraph
	}
	c.addHazard(HazardHistory, "", fmt.Sprintf(
		"%s is content of version graph %s: commits made before this change hash and merge rows of the old shape. %s%s",
		field, graph.Name, epochNote(fromGraph, toGraph), d.epochStepNote(fromGraph, toGraph, tt, before, after)))
}

// graphHistory adds a history hazard to c when it drops or renames a column
// of a version graph member that is not content: an audit field, an excluded
// conflict unit, the tenant column or a role column, which the member's
// history images hold as they hold content, so an older commit reads through
// an epoch step that names it (#1254). The one no step helps with is the
// rows' key. A column @versioned leaves out of history has no hazard.
func (d *differ) graphHistory(c *change, ft *Table, before *Column, tt *Table, after *Column) {
	fromGraph, _ := graphOf(d.from, ft)
	toGraph, _ := graphOf(d.to, tt)
	switch {
	case fromGraph == nil || toGraph == nil || before == nil:
		return
	case after != nil && after.Name == before.Name:
		return
	case slices.Contains(ft.HistoryExclude, before.Name):
		return
	}
	note := d.epochStepNote(fromGraph, toGraph, tt, before, after)
	if ft.PrimaryKey != nil && slices.Contains(ft.PrimaryKey.Columns, before.Name) {
		note = " It is the key of their rows, which no epoch step gives a new name, so they do not read."
	}
	c.addHazard(HazardHistory, "", fmt.Sprintf(
		"%s is not content of version graph %s, but the history images of commits made before this change hold it. %s%s",
		fieldOf(ft, before), toGraph.Name, epochNote(fromGraph, toGraph), note))
}

// graphRole reports whether column c of member table t is one of its graph's
// role columns (D17), which no epoch step of t's version may name. A model
// lists a member's content and not its roles, which a recorded model cannot
// gain without a new hash, so they are told by what the compiler writes: the
// primary key, the columns the expansion names, the author and the key to the
// root's table, which the graph's refs name by root_id.
func graphRole(m *Model, t *Table, c *Column) bool {
	switch c.Name {
	case graphdesc.EntityKeyColumn, graphdesc.RefColumn, graphdesc.TombstoneColumn, graphdesc.VersionColumn:
		return true
	}
	if t.PrimaryKey != nil && slices.Contains(t.PrimaryKey.Columns, c.Name) || strings.HasSuffix(c.Origin, ".updatedBy") {
		return true
	}
	references := func(t *Table, column string) string {
		for _, key := range t.ForeignKeys {
			if len(key.Columns) == 1 && key.Columns[0] == column {
				return key.RefTable
			}
		}
		return ""
	}
	target := references(t, c.Name)
	if target == "" {
		return false
	}
	refs := references(t, graphdesc.RefColumn)
	i := slices.IndexFunc(m.Tables, func(t *Table) bool { return t.Name == refs })
	return i >= 0 && references(m.Tables[i], "root_id") == target
}

// epochNote says whether a version graph's schemaEpoch rose between the
// two models. One of the graphs is nil when the table is a member in one
// model only.
func epochNote(from, to *Graph) string {
	switch {
	case from != nil && from.epochUnknown:
		return "The database does not say which schemaEpoch they were made at."
	case from == nil:
		return fmt.Sprintf("The graph's schemaEpoch stays %d.", to.SchemaEpoch)
	case to == nil || to.SchemaEpoch == from.SchemaEpoch:
		return fmt.Sprintf("The graph's schemaEpoch stays %d.", from.SchemaEpoch)
	case to.SchemaEpoch > from.SchemaEpoch:
		return fmt.Sprintf("The graph's schemaEpoch rose from %d to %d.", from.SchemaEpoch, to.SchemaEpoch)
	}
	return fmt.Sprintf("The graph's schemaEpoch fell from %d to %d.", from.SchemaEpoch, to.SchemaEpoch)
}

// graphOf returns the version graph t is a member of in m, with t's
// content columns, or nil.
func graphOf(m *Model, t *Table) (*Graph, map[string]bool) {
	if t == nil {
		return nil, nil
	}
	for _, g := range m.Graphs {
		for _, member := range g.Members {
			if member.Table == t.Name {
				content := map[string]bool{}
				for _, col := range member.Content {
					content[col] = true
				}
				return g, content
			}
		}
	}
	return nil, nil
}

// retypeHazards are the shared hazards of changing a column's type.
func (d *differ) retypeHazards(c *change, prevTable string, r *retype) {
	ft, tt := d.fromTables[prevTable], d.toTables[r.table]
	field := fieldOf(tt, r.after)
	before, after := typeNames(r.before, r.after)
	change := fmt.Sprintf("%s changes from %s to %s", field, before, after)
	c.addHazard(HazardCompat, "", fmt.Sprintf(
		"%s: servers built from the previous version still read and write %s.", change, before))
	if r.conv.lossy {
		loss := r.conv.loss
		if loss == "" {
			loss = fmt.Sprintf("the cast truncates or rounds values %s cannot hold exactly.", after)
		}
		c.addHazard(HazardDestructive, "", change+": "+loss)
	}
	switch {
	case r.conv.kind != convertMayFail:
	case r.after.document:
		// Text that becomes a RichText field (#1348): the cast parses it as
		// JSON, and only the core's converter reads Markdown.
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"%s, and %s becomes a RichText field, whose documents SQL cannot make from text: the cast fails on a value that is no JSON, as Markdown is, and keeps JSON that is no document, such as 12. Add the RichText field beside the text column and fill it with the converter instead, as \"From a Markdown column\" in the Rich text guide shows.",
			change, field))
	default:
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"%s: the cast fails on a value %s cannot hold.", change, after))
	}
	if ft.History != "" && tt.History != "" {
		c.addHazard(HazardHistory, "", fmt.Sprintf(
			"%s is versioned: images recorded before this change keep %s as %s, which the history readers read as %s.",
			tt.Name, field, before, after))
	}
	d.graphContent(c, ft, r.before, tt, r.after)
	d.breaksReaders(c, prevTable, r.before.Name, "changes its type to "+after)
}

// typeNames names the types of a column before and after a change, in a
// reason or an error. Where what the column holds changes (Column.Holds),
// each name says whether the column is a scalar, a list or a JSON value,
// since a SQLite type alone does not. Where a list's element changes
// (Column.Element), each name gives the element.
func typeNames(before, after *Column) (string, string) {
	if before.Holds == after.Holds && before.Element != after.Element {
		return "a list of " + before.Element, "a list of " + after.Element
	}
	if before.Holds == after.Holds {
		return before.Type, after.Type
	}
	name := func(c *Column) string {
		switch c.Holds {
		case holdsList:
			return "a list (" + c.Type + " holding a JSON array)"
		case holdsJSON:
			return "a JSON value (" + c.Type + ")"
		}
		return "a scalar (" + c.Type + ")"
	}
	return name(before), name(after)
}

// viewHazard adds an api-breaking hazard for a projection view whose
// published columns change (after nil: the view is dropped). The reader is
// the view: its Arrow schema is its readers' contract.
func viewHazard(c *change, before, after *View) {
	reader := viewRelation(before)
	h := &Hazard{
		ID:      HazardID(HazardAPIBreaking, viewSubject(before), reader),
		Class:   HazardAPIBreaking,
		Subject: viewSubject(before),
		Reader:  reader,
	}
	switch {
	case after == nil && before.RowRule:
		h.Reason = fmt.Sprintf("The row-rule view %s is dropped: its readers lose the relation.", reader)
	case after == nil:
		h.Reason = fmt.Sprintf("The projection view %s is dropped: its readers lose the relation and its Arrow schema.", reader)
	case before.RowRule && after.RowRule:
		// A reader of a row-rule view names the columns it reads, so one
		// the view gains breaks none: only a column it loses, or one whose
		// type changes, does (#1097).
		lost := lostViewColumns(before, after)
		if len(lost) == 0 {
			return
		}
		h.Reason = fmt.Sprintf("The row-rule view %s no longer publishes %s as it did: a reader of it breaks.", reader, strings.Join(lost, ", "))
	case viewColumns(before) != viewColumns(after):
		h.Reason = fmt.Sprintf("The projection view %s publishes (%s) and now publishes (%s): its readers' Arrow schema changes.",
			reader, viewColumns(before), viewColumns(after))
	default:
		return
	}
	for _, existing := range c.hazards {
		if existing.ID == h.ID {
			return
		}
	}
	c.hazards = append(c.hazards, h)
}

// lostViewColumns lists the columns before publishes that after does not,
// by name and type, in before's order.
func lostViewColumns(before, after *View) []string {
	kept := map[string]bool{}
	for _, col := range after.Columns {
		kept[col.Name+" "+col.Type] = true
	}
	var lost []string
	for _, col := range before.Columns {
		if !kept[col.Name+" "+col.Type] {
			lost = append(lost, col.Name+" "+col.Type)
		}
	}
	return lost
}

// viewColumns lists a view's published columns by name and type, in order.
func viewColumns(v *View) string {
	parts := make([]string, len(v.Columns))
	for i, col := range v.Columns {
		parts[i] = col.Name + " " + col.Type
	}
	return strings.Join(parts, ", ")
}

// sortHazards orders a step's hazards by class, in D27's order, then by
// subject and reader.
func sortHazards(hazards []*Hazard) {
	order := map[HazardClass]int{}
	for i, class := range HazardClasses {
		order[class] = i
	}
	sort.SliceStable(hazards, func(i, j int) bool {
		a, b := hazards[i], hazards[j]
		if order[a.Class] != order[b.Class] {
			return order[a.Class] < order[b.Class]
		}
		if a.Subject != b.Subject {
			return a.Subject < b.Subject
		}
		return a.Reader < b.Reader
	})
}
