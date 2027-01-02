package sqlite

import (
	"fmt"
	"strings"
)

// DefaultTableName names each table and index of the layout: graph_ and its
// local name.
func DefaultTableName(local string) string {
	return "graph_" + local
}

// tableNames are the local names of the layout's tables, in the order the
// layout creates them.
var tableNames = []string{
	"ref",
	"ref_history",
	"commit",
	"patch",
	"snapshot_entry",
	"release",
	"release_history",
	"member",
	"member_history",
}

// Tables returns the local names of the layout's tables, in the order the
// layout creates them.
func Tables() []string {
	return append([]string(nil), tableNames...)
}

// ReleasedTable is the local name of the table that holds released rows
// (D139). It is not among Tables: ReleasedLayout creates it, for a graph
// with a kind that keeps its released rows.
const ReleasedTable = "released"

// tables are the layout's tables, each quoted, under one name function.
type tables struct {
	ref, refHistory, commit, patch, snapshot string
	release, releaseHistory                  string
	member, memberHistory                    string
	released                                 string
}

// quote quotes an identifier.
func quote(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// nameOf names one table or index, refusing a name function that gives no
// name.
func nameOf(tableName func(string) string, local string) (string, error) {
	name := tableName(local)
	if name == "" || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("sqlite: the table name function named %q %q", local, name)
	}
	return quote(name), nil
}

func tablesOf(tableName func(string) string) (tables, error) {
	var t tables
	for _, table := range []struct {
		dst   *string
		local string
	}{
		{&t.ref, "ref"}, {&t.refHistory, "ref_history"}, {&t.commit, "commit"}, {&t.patch, "patch"},
		{&t.snapshot, "snapshot_entry"}, {&t.release, "release"}, {&t.releaseHistory, "release_history"},
		{&t.member, "member"}, {&t.memberHistory, "member_history"},
	} {
		name, err := nameOf(tableName, table.local)
		if err != nil {
			return tables{}, err
		}
		*table.dst = name
	}
	return t, nil
}

// ReleasedLayout returns the statement that creates the released table
// (D139), under the name tableName gives it (DefaultTableName when nil).
// It is apart from Layout, whose nine tables every graph has: a graph
// needs this one only when a kind of its descriptor names a
// releasedTable, and Adapter.CreateTables creates it then. A released row
// holds its kind's content columns as one canonical JSON object, data,
// with the commit and the sequence of the release that wrote it, one row
// per entity of a kind of a root.
func ReleasedLayout(tableName func(local string) string) ([]string, error) {
	return renderLayout(tableName, released)
}

// Layout returns the statements that create the layout, each table and
// index under the name tableName gives it (DefaultTableName when nil): one
// statement each, CREATE TABLE IF NOT EXISTS or CREATE [UNIQUE] INDEX IF
// NOT EXISTS, with no trigger and no transaction control, for a caller that
// runs its own migrations. Adapter.CreateTables runs them.
func Layout(tableName func(local string) string) ([]string, error) {
	return renderLayout(tableName, statements)
}

// Ask for all nine tables in the usual order, then only for names used by
// this layout. A custom name may itself look like a placeholder.
func renderLayout(tableName func(string) string, render func(func(string) string) []string) ([]string, error) {
	if tableName == nil {
		tableName = DefaultTableName
	}
	names := make(map[string]string, len(tableNames))
	for _, local := range tableNames {
		name, err := nameOf(tableName, local)
		if err != nil {
			return nil, err
		}
		names[local] = name
	}
	var err error
	sql := render(func(local string) string {
		if name, found := names[local]; found || err != nil {
			return name
		}
		names[local], err = nameOf(tableName, local)
		return names[local]
	})
	if err != nil {
		return nil, err
	}
	return sql, nil
}
