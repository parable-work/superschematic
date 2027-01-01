package sqlgen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// linkedType is the name of the type a field that a foreign key holds names a
// row of: the field's own type for a relation that says none.
func linkedType(field *ir.FieldDef) string {
	if field.Relation != nil && field.Relation.Type != "" {
		return field.Relation.Type
	}
	return field.TypeRef.Name
}

// referredColumn is the column of the target that a link's column holds the
// value of: its key, or the field a ForeignKey's value names.
func referredColumn(schema *ir.Schema, link *ir.RelationDef, target string) string {
	td := schema.Types[target]
	if link != nil && link.Value != "" {
		if named := sqlutil.FieldNamed(td, link.Value); named != nil {
			return sqlutil.ColumnNameIn(schema, named)
		}
	}
	return sqlutil.KeyColumnOf(td)
}

// addPartners gives the foreign key of each link that says within the columns
// of its pairs: this table's, in the order of its fields' names, and then the
// reference. SET NULL empties the reference alone, since a pair is a required
// field of the row and stays true without the link.
//
// The database looks the row up by the same columns of the target, so the
// target needs a unique constraint over them. It is added when the target
// declares none. The reference alone is unique there, so the constraint
// refuses no row, and it holds deleted rows, so a link to one stays.
//
// It runs before the tables get their tenant, which then stands first in both.
func addPartners(tableTypes []*ir.TypeDef, tables map[string]*Table) error {
	for _, typeDef := range tableTypes {
		table := tables[typeDef.Name]
		for _, field := range typeDef.Fields {
			if field == nil || field.Relation == nil || len(field.Relation.Within) == 0 {
				continue
			}
			target := tables[linkedType(field)]
			own := fieldColumn(table, field.Name)
			if target == nil || own == nil {
				return fmt.Errorf("%s.%s says within, and %s is no table of the schema", typeDef.Name, field.Name, linkedType(field))
			}
			at := slices.IndexFunc(table.ForeignKeys, func(fk ForeignKey) bool { return fk.Column == own.Name })
			if at < 0 {
				return fmt.Errorf("%s.%s says within, and table %s has no foreign key over %s", typeDef.Name, field.Name, table.Name, own.Name)
			}
			fk := &table.ForeignKeys[at]
			fk.Columns, fk.QuotedColumns, fk.RefColumns, fk.QuotedRefColumns = nil, nil, nil, nil
			pair := func(mine, theirs *Column) {
				fk.Columns = append(fk.Columns, mine.Name)
				fk.QuotedColumns = append(fk.QuotedColumns, mine.QuotedName)
				fk.RefColumns = append(fk.RefColumns, theirs.Name)
				fk.QuotedRefColumns = append(fk.QuotedRefColumns, theirs.QuotedName)
			}
			for _, name := range field.Relation.Partners() {
				mine, theirs := fieldColumn(table, name), fieldColumn(target, field.Relation.Within[name])
				if mine == nil || theirs == nil {
					return fmt.Errorf("%s.%s within pairs %s with %s.%s, and one of them has no column", typeDef.Name, field.Name, name, target.OriginalName, field.Relation.Within[name])
				}
				pair(mine, theirs)
			}
			pair(own, &Column{Name: fk.RefColumn, QuotedName: fk.QuotedRefColumn})
			fk.Deferrable = true
			if fk.OnDelete == "SET NULL" {
				fk.SetNullColumns = []string{own.Name}
				fk.QuotedSetNullColumns = []string{sqlutil.QuoteIdentifierAlways(own.Name)}
			}
			if !sameColumns([]string{target.PrimaryKey}, fk.QuotedRefColumns) && uniqueIndexOver(target, fk.QuotedRefColumns) == nil && !uniqueConstraintOver(target, fk.QuotedRefColumns) {
				target.Unique = append(target.Unique, slices.Clone(fk.QuotedRefColumns))
			}
		}
	}
	return nil
}

// markReferred marks each unique index that a foreign key needs, which the
// file creates before the constraints: a value that a ForeignKey refers to is
// unique by an index the target declares.
func markReferred(tables []Table) {
	byName := make(map[string]*Table, len(tables))
	for i := range tables {
		byName[tables[i].Name] = &tables[i]
	}
	for i := range tables {
		for _, fk := range tables[i].ForeignKeys {
			target := byName[fk.RefTable]
			columns := fk.AllQuotedRefColumns()
			if target == nil || sameColumns([]string{target.PrimaryKey}, columns) || uniqueConstraintOver(target, columns) {
				continue
			}
			if idx := uniqueIndexOver(target, columns); idx != nil {
				idx.Referred = true
			}
		}
	}
}

// sameColumns reports whether two lists hold the same columns, in any order,
// as a foreign key reads a unique index.
func sameColumns(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(column string) bool { return !slices.Contains(b, column) })
}

func uniqueConstraintOver(table *Table, columns []string) bool {
	return slices.ContainsFunc(table.Unique, func(unique []string) bool { return sameColumns(unique, columns) })
}

// uniqueIndexOver is the unique index of table over columns alone that holds
// every row, or nil.
func uniqueIndexOver(table *Table, columns []string) *Index {
	for i := range table.Indexes {
		idx := &table.Indexes[i]
		if !idx.Unique || idx.Where != "" || idx.Type != "" && idx.Type != "BTREE" {
			continue
		}
		var keys []string
		for _, key := range idx.KeyList() {
			keys = append(keys, key.Column)
		}
		if sameColumns(keys, columns) {
			return idx
		}
	}
	return nil
}
