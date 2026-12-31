package sqlutil

import (
	"fmt"
	"strings"
)

// addParts finds what the merge of target means for each link that holds pairs
// of fields equal on both rows (within).
//
// A merge moves every column that names the row merged away. Three things can
// happen to a pair:
//
//   - neither side moves, and the row that the link names does: the pair holds
//     only if the row that stays has the same value;
//   - one side of it moves alone, because the other holds the same key without
//     a foreign key: it is parted for every row there is;
//   - both sides move, or the row and a field it shares with the link: the
//     pair is whole again after the last statement, and not before. The
//     constraints wait until then.
//
// The merge refuses the first two before it writes, when a row is there.
func (plan *MergePlan) addParts(tables []TableModel, target *TableModel, sqlite bool) error {
	byType := map[string]*TableModel{}
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	moves := func(column *ColumnModel) bool { return column.Link != nil && column.Link.Type == target.Type }
	var waits []string
	for i := range tables {
		source := &tables[i]
		for c := range source.Columns {
			column := &source.Columns[c]
			if column.Link == nil {
				continue
			}
			if moves(column) && column.Link.Field != "" && !target.Referred(column.Link).Required {
				plan.Parts = append(plan.Parts, MergePart{
					Source: source.Type, Field: column.Field,
					Parted: "SELECT 1 FROM " + source.Quoted + " WHERE " + column.Qualified + " = " + mergedValue(target, column.Link, "$1") +
						" AND " + mergedValue(target, column.Link, "$2") + " IS NULL LIMIT 1",
					Why: fmt.Sprintf("%s.%s names it by its %s, and the row that stays has none", source.Type, column.Field, column.Link.Field),
				})
			}
			if len(column.Link.Pairs) == 0 {
				continue
			}
			named := byType[column.Link.Type]
			if named == nil {
				return fmt.Errorf("sqlutil: %s.%s pairs fields with %s, which is no table of the schema", source.Type, column.Field, column.Link.Type)
			}
			var differs, fields []string
			wait := false
			for _, pair := range column.Link.Pairs {
				mine, theirs := source.columnOfField(pair.Mine), named.columnOfField(pair.Theirs)
				if mine == nil || theirs == nil {
					return fmt.Errorf("sqlutil: %s.%s pairs %s with %s.%s, and one of them has no column", source.Type, column.Field, pair.Mine, named.Type, pair.Theirs)
				}
				fields = append(fields, pair.Mine)
				switch {
				case named == target:
					// The row that the link names is the one merged away.
					differs = append(differs, moved(target, mine, mine.Qualified)+" <> "+moved(target, theirs, "merge_stays."+theirs.Quoted))
					wait = wait || moves(mine) || moves(theirs)
				case moves(mine) != moves(theirs):
					link := mine.Link
					if !moves(mine) {
						link = theirs.Link
					}
					plan.Parts = append(plan.Parts, MergePart{
						Source: source.Type, Field: column.Field,
						Parted: "SELECT 1 FROM " + source.Quoted + " WHERE " + mine.Qualified + " = " + mergedValue(target, link, "$1") + " AND " + mine.Qualified + " <> " + mergedValue(target, link, "$2") + " AND " + column.Qualified + " IS NOT NULL LIMIT 1",
						Why:    fmt.Sprintf("%s.%s holds %s and %s.%s to one value, and one of them alone names it by a foreign key", source.Type, column.Field, pair.Mine, named.Type, pair.Theirs),
					})
				default:
					wait = wait || moves(mine)
				}
			}
			if named == target {
				plan.Parts = append(plan.Parts, MergePart{
					Source: source.Type, Field: column.Field,
					Parted: "SELECT 1 FROM " + source.Quoted + ", " + target.Quoted + " AS merge_stays WHERE " + column.Qualified + " = " + mergedValue(target, column.Link, "$1") +
						" AND merge_stays." + QuoteIdentifier(target.Key) + " = $2 AND (" + strings.Join(differs, " OR ") + ") LIMIT 1",
					Why: fmt.Sprintf("%s.%s names it within %s, where the row that stays holds another value", source.Type, column.Field, strings.Join(fields, " and ")),
				})
			}
			if wait {
				waits = append(waits, QuoteIdentifier(ServerConstraintName("fk_"+source.Name+"_"+column.Name)))
			}
		}
	}
	switch {
	case len(waits) == 0:
	case sqlite:
		// One switch has every foreign key of the transaction wait. Turned
		// off, it forgets what waits, a caller's too, so the commit turns it
		// off, which refuses what is left first.
		plan.Defer = "PRAGMA defer_foreign_keys = ON"
	default:
		constraints := "SET CONSTRAINTS " + strings.Join(waits, ", ")
		plan.Defer, plan.Settle = constraints+" DEFERRED", constraints+" IMMEDIATE"
	}
	return nil
}

// moved is what column holds once target's merge is done, text naming it.
func moved(target *TableModel, column *ColumnModel, text string) string {
	if column.Link == nil || column.Link.Type != target.Type {
		return text
	}
	return "CASE WHEN " + text + " = " + mergedValue(target, column.Link, "$1") + " THEN " + mergedValue(target, column.Link, "$2") + " ELSE " + text + " END"
}
