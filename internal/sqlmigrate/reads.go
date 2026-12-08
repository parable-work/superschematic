package sqlmigrate

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// SourceReads returns the columns of database's tables that consumer's
// @source views read: for every view whose @source target is a table type
// of database, the column behind each field, found by its origin in model
// (a relation field reads its foreign-key column; a @virtual field reads
// nothing). A field <r>Id that the table type does not declare, where r is
// one Relation, is the relation's key (D61, amended): it reads r's
// foreign-key column too, as ir.RelationKey finds it in the IR. A field
// _version that the table type does not declare reads the row version a
// @versioned or @optimistic table keeps (#1054). Reads are sorted by
// table, column, then via.
//
// A target is split as the loader's @source verification splits it: the
// service is everything before the last dot. A view of a type that is not
// one of model's entity tables, such as a projection or a base class,
// reads nothing here. A nil model is an empty database and has no reads;
// a model of another service is an error.
func SourceReads(consumer *ir.Schema, database string, model *Model) ([]Read, error) {
	if consumer == nil || model == nil {
		return nil, nil
	}
	if model.Service != database {
		return nil, fmt.Errorf("reads of %s: the model is %s's", database, model.Service)
	}
	tables := make(map[string]*Table, len(model.Tables))
	for _, table := range model.Tables {
		if table.Kind == TableEntity && table.Origin != "" {
			tables[table.Origin] = table
		}
	}

	var reads []Read
	for _, view := range consumer.Types {
		if view.Source == nil {
			continue
		}
		service, typeName := splitSourceTarget(view.Source.Target)
		if service != database {
			continue
		}
		table := tables[typeName]
		if table == nil {
			continue
		}
		for _, field := range view.Fields {
			if field.Virtual || slices.Contains(view.Source.Virtual, field.Name) {
				continue
			}
			columns := originColumns(table, typeName+"."+field.Name)
			if len(columns) == 0 {
				columns = relationKeyColumns(table, typeName, field.Name)
			}
			if len(columns) == 0 && field.Name == rowVersionColumn {
				columns = rowVersionColumns(table)
			}
			for _, column := range columns {
				reads = append(reads, Read{
					Reader: consumer.Name,
					Via:    view.Name + "." + field.Name,
					Table:  table.Name,
					Column: column.Name,
				})
			}
		}
	}
	sortReads(reads)
	return reads, nil
}

// rowVersionColumn is the column a @versioned or @optimistic table keeps
// its row version in, and the field of a view that reads it (#1054).
const rowVersionColumn = "_version"

// rowVersionColumns lists the column a view's _version field reads: the
// table's _version, a column the generator adds, which has no origin. A
// table that keeps no version has none, and the field then reads nothing.
func rowVersionColumns(table *Table) []*Column {
	for _, column := range table.Columns {
		if column.Name == rowVersionColumn && column.Origin == "" {
			return []*Column{column}
		}
	}
	return nil
}

// originColumns lists the table's columns whose origin is origin
// ("Order.total").
func originColumns(table *Table, origin string) []*Column {
	var out []*Column
	for _, column := range table.Columns {
		if column.Origin == origin {
			out = append(out, column)
		}
	}
	return out
}

// relationKeyColumns lists the foreign-key column a relation's key field
// reads: for a field <r>Id that has no column of its own, the column of
// origin typeName.r that is the one column of one of the table's foreign
// keys, the column a single Relation r stores. A list relation stores no
// column in its own table, and a plain field r is no foreign key, so
// either reads nothing.
func relationKeyColumns(table *Table, typeName, field string) []*Column {
	relation, ok := strings.CutSuffix(field, "Id")
	if !ok || relation == "" {
		return nil
	}
	var out []*Column
	for _, column := range originColumns(table, typeName+"."+relation) {
		for _, fk := range table.ForeignKeys {
			if len(fk.Columns) == 1 && fk.Columns[0] == column.Name {
				out = append(out, column)
				break
			}
		}
	}
	return out
}

// MergeReads returns the reads of every set, each read once, sorted by
// table, column, reader, then via: the order SourceReads returns, extended
// to several readers. A service that is both in a schemas root and named
// with --reader reads each column once.
func MergeReads(sets ...[]Read) []Read {
	var reads []Read
	for _, set := range sets {
		reads = append(reads, set...)
	}
	sortReads(reads)
	return slices.Compact(reads)
}

func sortReads(reads []Read) {
	slices.SortFunc(reads, func(a, b Read) int {
		return cmp.Or(
			cmp.Compare(a.Table, b.Table),
			cmp.Compare(a.Column, b.Column),
			cmp.Compare(a.Reader, b.Reader),
			cmp.Compare(a.Via, b.Via),
		)
	})
}

// splitSourceTarget splits "service.Type" at its last dot, as
// verify.splitTarget does; an unqualified target has no service.
func splitSourceTarget(target string) (service, typeName string) {
	if i := strings.LastIndex(target, "."); i >= 0 {
		return target[:i], target[i+1:]
	}
	return "", target
}
