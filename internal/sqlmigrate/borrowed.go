package sqlmigrate

import (
	"fmt"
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
	return borrowedTables(schema, out, dialect)
}

func borrowedTables(schema *ir.Schema, out *sqlgen.DDLOutput, dialect Dialect) ([]*Table, error) {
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
