package sqlutil

import (
	"github.com/parable-work/superschematic/internal/behaviorconfig"
	ir "github.com/parable-work/superschematic/ir"
)

// A table's own order (#1316). A table that composes Ordered has an order
// a person sets, and a page of its rows that names no sort reads them in
// it, as a list with no sort does in development and runtime mode
// (superschematic_rules_handler::filter::ordered_sort): by what the use's
// within holds, when it names a field that sorts, then by the use's
// position, then by the key, each ascending, a row that holds no value of a
// term after those that hold one. The order is the repositories' own: its
// columns are not sort fields a caller names, so within's foreign key
// orders a page though no sort takes a relation.

// orderedBehavior is the core's Ordered, whose value field is a row's
// position in the order a person sets (#1316).
const orderedBehavior = "Ordered"

// The core's Tree and its owned field that holds the key of the row whose
// delete took a row along (#1360).
const (
	treeBehavior         = "Tree"
	treeDeletedWithField = "deletedWith"
)

// deletedWith is the column of a table that composes Tree which holds the
// key of the row whose delete took a row along (#1360), or nil for any
// other table: a list of deleted rows shows the rows somebody deleted, not
// those.
func (t *TableModel) deletedWith() *ColumnModel {
	for i := range t.Columns {
		c := &t.Columns[i]
		if c.Def.Owned() && c.Def.Behavior.Behavior == treeBehavior && c.Def.Behavior.Field == treeDeletedWithField {
			return c
		}
	}
	return nil
}

// OrderTerm is one term of a table's own order (TableModel.TableOrder).
type OrderTerm struct {
	// Column is the column the term orders by, unquoted.
	Column string
	// Bytewise is a term over a column of text whose own collation is not
	// the order the behaviors' core compares text in: within's, a string
	// or an enum, which the core orders by code point. A position's column
	// is not one: the DDL gives it the bytewise collation itself
	// (sqlgen.OrderKeyCollation), and SQLite compares text that way.
	Bytewise bool
}

// tableOrderOf is the order of the first Ordered use of td, as
// ordered_sort reads it, or nil for a table that composes none: within's
// column, when the config names a field or a to-one relation whose column
// holds one value that sorts, then the position's.
func tableOrderOf(td *ir.TypeDef, table *TableModel) []OrderTerm {
	for _, ref := range td.FieldBehaviors() {
		if ref.Name != orderedBehavior {
			continue
		}
		position := table.columnOfField(ref.Field)
		if position == nil || position.Def == nil || position.Def.Behavior == nil || !position.Def.Behavior.Value {
			return nil
		}
		var order []OrderTerm
		config, read := behaviorconfig.Read[behaviorconfig.Ordered](ref)
		if len(ref.Config) > 0 && read && config.Within != nil {
			if within := table.columnOfField(*config.Within); within != nil && ordersGroups(within) {
				order = append(order, OrderTerm{Column: within.Name, Bytewise: within.Relation == "" && (within.Class.Enum || IsTextType(within.SQLType()))})
			}
		}
		return append(order, OrderTerm{Column: position.Name})
	}
	return nil
}

// ordersGroups reports whether an Ordered use's within column is a term of
// the table's order: one value the core's kinds sort, so no list, map,
// JSON, union, point or vector, and no Encrypted<T> column, whose
// ciphertext orders nothing.
func ordersGroups(c *ColumnModel) bool {
	cl := c.Class
	if c.IsArray() || (c.Def != nil && c.Def.TypeRef.IsMap) || c.Encrypted {
		return false
	}
	return !cl.JSON && !cl.JSONLike && !cl.AnyJSON && !cl.Union && !cl.Point && !cl.Vector && !cl.Binary
}

// OrderTermSQL is a term of a table's own order as a page writes it: SQL
// the term qualified by the table, PageKey the same of the row a page key
// names (Clauses.PageKey), and Nulls a column that may be null, whose nulls
// a page orders last.
type OrderTermSQL struct {
	SQL     string
	PageKey string
	Nulls   bool
}

// TableOrderSQL is the table's own order in Postgres's SQL, and
// SQLiteTableOrderSQL in SQLite's; nil for a table with none. A Bytewise
// term compares as runtime mode's statements compare text
// (superschematic_rules_runtime::query): as text under "C" on Postgres,
// and under BINARY on SQLite, where a CITEXT column is NOCASE.
func (t *TableModel) TableOrderSQL() []OrderTermSQL {
	return t.tableOrderSQL(func(column string) string { return "((" + column + `)::text COLLATE "C")` })
}

// SQLiteTableOrderSQL is TableOrderSQL on SQLite.
func (t *TableModel) SQLiteTableOrderSQL() []OrderTermSQL {
	return t.tableOrderSQL(func(column string) string { return "(" + column + " COLLATE BINARY)" })
}

func (t *TableModel) tableOrderSQL(bytewise func(column string) string) []OrderTermSQL {
	var out []OrderTermSQL
	for _, term := range t.TableOrder {
		c := t.Column(term.Column)
		if c == nil {
			return nil
		}
		sql, key := c.Qualified, ColumnStatementsOf(c).PageKey
		if term.Bytewise {
			sql, key = bytewise(sql), bytewise(key)
		}
		out = append(out, OrderTermSQL{SQL: sql, PageKey: key, Nulls: !c.Required})
	}
	return out
}

// TableOrderBy is the table's own order as the terms of an ORDER BY, the
// key last, for a read that orders by it with no page key; "" for a table
// with none. terms are TableOrderSQL's or SQLiteTableOrderSQL's.
func (t *TableModel) TableOrderBy(terms []OrderTermSQL) string {
	if len(terms) == 0 {
		return ""
	}
	out := ""
	for _, term := range terms {
		out += term.SQL + " ASC"
		if term.Nulls {
			out += " NULLS LAST"
		}
		out += ", "
	}
	return out + t.KeyColumn().Qualified + " ASC"
}
