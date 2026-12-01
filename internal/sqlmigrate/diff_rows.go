package sqlmigrate

import (
	"fmt"
	"sort"
	"strings"
)

// diffRows seeds the rows @seedRows declares (#625): a row whose table and
// key the previous model does not hold is inserted in expand, with no
// hazard, since its insert leaves a row of its key alone. A row the
// previous model holds has no step, whatever its other values now are:
// once seeded it is the app's to edit, so a changed seed reaches only a
// database that does not hold its key, and a removed one stays. A row's
// change names no table, so a SQLite rebuild of its table never takes it
// in: it runs after the rebuild, at its own rank.
//
// Seeded tables are topologically ordered by foreign-key dependencies so
// parent rows insert before child rows (breaking ties by table name, and
// keeping declaration order within each table). Self-references are
// ignored; cyclic FK dependencies among seeded tables are refused.
func (d *differ) diffRows() error {
	from := map[string]bool{}
	for _, r := range d.from.Rows {
		from[r.Table+"/"+r.Key] = true
	}
	byTable := map[string][]*SeedRow{}
	for _, tr := range d.to.Rows {
		if from[d.renames.prevTable(tr.Table)+"/"+tr.Key] {
			continue
		}
		byTable[tr.Table] = append(byTable[tr.Table], tr)
	}
	if len(byTable) == 0 {
		return nil
	}
	tables := make([]string, 0, len(byTable))
	for name := range byTable {
		tables = append(tables, name)
	}
	sort.Strings(tables)
	ordered, err := seedTableOrder(tables, d.toTables)
	if err != nil {
		return err
	}
	seq := 0
	for _, table := range ordered {
		for _, tr := range byTable[table] {
			seq++
			d.add(&change{op: opSeedRow, phase: Expand, subject: seedRowSubject(tr.Table, tr.Key), order: seq, row: tr})
		}
	}
	return nil
}

// seedTableOrder orders tables topologically so any parent table referenced
// by a foreign key of another seeded table precedes it. Self-references are
// ignored and ties are broken alphabetically (tables is already sorted).
func seedTableOrder(tables []string, defs map[string]*Table) ([]string, error) {
	n := len(tables)
	if n <= 1 {
		return tables, nil
	}
	idxByName := make(map[string]int, n)
	for i, name := range tables {
		idxByName[name] = i
	}
	inDegree := make([]int, n)
	dependents := make([][]int, n)
	for i, name := range tables {
		td := defs[name]
		if td == nil {
			continue
		}
		seenParent := map[int]bool{}
		for _, fk := range td.ForeignKeys {
			if fk.RefTable == name {
				continue
			}
			parent, ok := idxByName[fk.RefTable]
			if !ok || seenParent[parent] {
				continue
			}
			seenParent[parent] = true
			dependents[parent] = append(dependents[parent], i)
			inDegree[i]++
		}
	}
	placed := make([]bool, n)
	out := make([]string, 0, n)
	for len(out) < n {
		next := -1
		for i := 0; i < n; i++ {
			if !placed[i] && inDegree[i] == 0 {
				next = i
				break
			}
		}
		if next < 0 {
			var cycle []string
			for i := 0; i < n; i++ {
				if !placed[i] {
					cycle = append(cycle, tables[i])
				}
			}
			return nil, fmt.Errorf("sqlmigrate: cyclic foreign key dependency among seeded tables: %s", strings.Join(cycle, ", "))
		}
		placed[next] = true
		out = append(out, tables[next])
		for _, child := range dependents[next] {
			inDegree[child]--
		}
	}
	return out, nil
}
