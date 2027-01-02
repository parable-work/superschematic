package verify

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// checkSQLNames holds @table and @column (D85) to the identifiers
// sqlutil.CheckOverrideName takes, in every form a schema is written in
// (the TypeScript reader holds a decorator's argument to it too, and the
// JSON and YAML forms carry sqlName unread until here), and to the tables
// the generators name through sqlutil: a DB table the ORMs keep, and a field
// of one that is a column, a to-one relation's foreign key among them, and
// a queue's table and its message's columns. A version graph member's
// audit columns, and a name a projection view gives itself, take no
// override, and two tables, or two columns of one table, may not take one
// name, a column or a table the generator adds among them; checkQueues
// holds a queue's table and columns to the same. The join table a @manyToMany list is kept in, which sqlgen
// names after the two tables it joins, is held to the same: it is no
// declared table's and no other list's.
func checkSQLNames(schema *ir.Schema, r *Result) {
	bases := codegen.BaseTypeNames(schema)
	tables := map[string]string{}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td.SQLName != "" {
			if err := sqlutil.CheckOverrideName(td.SQLName); err != nil {
				r.typeError(td, "%s: @table(%q): %v", td.Name, td.SQLName, err)
			}
			checkTableName(schema, td, bases, r)
		}
		for _, fd := range td.Fields {
			if fd != nil && fd.SQLName != "" {
				if err := sqlutil.CheckOverrideName(fd.SQLName); err != nil && td.Role != ir.RoleProjection {
					r.fieldError(td, fd.Name, "%s.%s: @column(%q): %v", td.Name, fd.Name, fd.SQLName, err)
				}
				checkColumnName(schema, td, fd, bases, r)
			}
		}
		if !hasTable(td, bases) {
			continue
		}
		table := sqlutil.TableName(td)
		if other, taken := tables[table]; taken {
			r.typeError(td, "%s: its table is %s, the table of %s; give one of them another name with @table", td.Name, table, other)
		} else {
			tables[table] = td.Name
		}
		checkColumnCollisions(schema, td, r)
	}
	for table, owner := range tables {
		if other, taken := tables[table+"_history"]; taken && schema.Types[owner].Versioned {
			r.typeError(schema.Types[other], "%s: its table is %s, the history table of %s; give it another name with @table", other, table+"_history", owner)
		}
	}
	checkGraphTableNames(schema, tables, r)
	checkJoinTableNames(schema, bases, tables, r)
	checkDeclaredCheckNames(schema, tables, r)
}

// checkDeclaredCheckNames keeps the constraint name of each @check to it: the
// database says the name of the check that a row breaks and not its table, and a
// route answers with the sentence of the @check that has the name. So no other
// @check, and no column, has a constraint of that name too, as a check
// role_window of a table user and a column window of a table user_role would.
// All are cut as Postgres cuts them. tables are the declared tables by name,
// and a queue keeps its messages in one more.
func checkDeclaredCheckNames(schema *ir.Schema, tables map[string]string, r *Result) {
	named := func(table, of string) string {
		return sqlutil.ServerConstraintName(sqlutil.CheckName(table, of))
	}
	tables = maps.Clone(tables)
	for name, td := range schema.Types {
		if td.Queue != nil {
			tables[sqlutil.QueueTableName(td)] = name
		}
	}
	names := slices.Sorted(maps.Keys(tables))
	columns, declared := map[string][]string{}, map[string]string{} // constraint name -> tables; -> the @check
	for _, table := range names {
		for _, fd := range schema.Types[tables[table]].Fields {
			if fd != nil && (!sqlutil.IsTableRelation(schema, fd) || !fd.TypeRef.IsArray) {
				name := named(table, sqlutil.ColumnNameIn(schema, fd))
				columns[name] = append(columns[name], table)
			}
		}
	}
	for _, table := range names {
		td := schema.Types[tables[table]]
		for _, check := range td.Checks {
			if check == nil {
				continue
			}
			name, own := named(table, check.Name), check.Name+" on "+td.Name
			if other, taken := declared[name]; taken {
				// checkChecks refuses one name twice on a type.
				if other != own {
					r.typeError(td, "@check %s: its constraint is %s, as the one of the @check %s; give one of them another name", own, name, other)
				}
				continue
			}
			declared[name] = own
			for _, other := range columns[name] {
				r.typeError(td, "@check %s: its constraint is %s, the name of the check of a column of %s; give the @check another name", own, name, tables[other])
			}
		}
	}
}

// graphTables are the suffixes of the tables a version graph's expansion
// adds, appended to the graph's name, and whether each is @versioned, with
// a history table beside it.
var graphTables = []struct {
	suffix    string
	versioned bool
}{{"Ref", true}, {"Commit", false}, {"Patch", false}, {"Release", true}, {"SnapshotEntry", false}}

// checkGraphTableNames holds the tables @table names to the tables a
// version graph's expansion adds after this pass: its ref, commit, patch,
// release and snapshot entry tables, named after the graph, the history
// tables of its ref and release, and the released table of each member
// with released: true, named after the member's table
// (sqlutil.ReleasedTableName). A declared table of one of those names
// would be created twice. A type named after a generated type is refused
// by checkVersionGraphs, so only a name @table gives is held here. tables
// are the declared tables by name.
func checkGraphTableNames(schema *ir.Schema, tables map[string]string, r *Result) {
	renamed := func(table string) (string, bool) {
		owner, taken := tables[table]
		return owner, taken && schema.Types[owner].SQLName != ""
	}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td.VersionGraph != nil && td.Role == ir.RoleDBTable {
			graph := td.VersionGraphName()
			for _, generated := range graphTables {
				table := codegen.ToSnakeCase(graph + generated.suffix)
				names := []string{table}
				if generated.versioned {
					names = append(names, table+"_history")
				}
				for _, table := range names {
					if owner, taken := renamed(table); taken {
						r.typeError(schema.Types[owner], "%s: its table is %s, a table version graph %q adds; give it another name with @table", owner, table, graph)
					}
				}
			}
		}
		if td.GraphMember == nil || !td.GraphMember.Released {
			continue
		}
		released := sqlutil.ReleasedTableName(td)
		if owner, taken := tables[released]; taken && (td.SQLName != "" || schema.Types[owner].SQLName != "") {
			r.typeError(td, "%s: its released rows are kept in %s, the table of %s; give one of them another name with @table", td.Name, released, owner)
		}
	}
}

// checkJoinTableNames holds the join table of each @manyToMany list to the
// names the schema's tables took: sqlgen writes it as <table>_<target's
// table> (buildJoinTable), with nothing to rename it by, so one that is a
// declared table's name, or another list's join table, would be created
// twice. tables are the declared tables by name.
func checkJoinTableNames(schema *ir.Schema, bases map[string]bool, tables map[string]string, r *Result) {
	joins := map[string]string{}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if !hasTable(td, bases) {
			continue
		}
		for _, fd := range td.Fields {
			if fd == nil || !fd.ManyToMany || !fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField {
				continue
			}
			target := schema.Types[fd.TypeRef.Name]
			if !hasTable(target, bases) {
				continue
			}
			join := sqlutil.TableName(td) + "_" + sqlutil.TableName(target)
			list := td.Name + "." + fd.Name
			switch {
			case tables[join] != "":
				r.typeError(td, "%s: its join table is %s, the table of %s; give %s another name with @table, or drop the list and keep %s as the join, with its two relations", list, join, tables[join], tables[join], tables[join])
			case joins[join] != "":
				r.typeError(td, "%s: its join table is %s, the join table of %s; a table keeps one @manyToMany list of another table, so declare the second join as a table of its own, with a relation to each", list, join, joins[join])
			default:
				joins[join] = list
			}
		}
	}
}

// overrideRefusal is why td's table takes no @table, or "". A table the
// user model adds takes the names its User or UserRole trait gives it, which
// the identity runtimes read through the identity descriptor (#661). A
// version graph's root and members take one: graphdesc writes the name
// into the descriptor the version-graph runtimes read, and names a
// member's history and released tables after it.
func overrideRefusal(td *ir.TypeDef) string {
	if td.Role == ir.RoleProjection {
		return "it is a projection view, which @projection names"
	}
	return ""
}

// graphAuditColumns are the audit fields a version graph's storage
// adapters stamp on a member's row, by the column each has by default:
// the times of the row's first and last write and their actor.
var graphAuditColumns = []struct {
	field  string
	column string
}{
	{"createdAt", "created_at"},
	{"createdBy", "created_by"},
	{"updatedAt", "updated_at"},
	{"updatedBy", "updated_by"},
}

// columnOverrideRefusal is why fd, a field of td, takes no @column, or "".
// A version graph's root and members take one (#661): graphdesc writes
// every column into the descriptor the version-graph runtimes read rows
// by, and a member's released table copies its content columns and its
// root column. A member's audit fields are the exception: the storage
// adapters of every runtime stamp created_at, created_by, updated_at and
// updated_by by those names, which the descriptor does not carry, so
// neither may an audit field take another name nor another field take
// one of those.
func columnOverrideRefusal(td *ir.TypeDef, fd *ir.FieldDef) string {
	if td.GraphMember != nil {
		for _, audit := range graphAuditColumns {
			if fd.Name == audit.field && fd.SQLName != audit.column {
				return "a version graph's storage adapters write a member's " + fd.Name + " in the column " + audit.column + " (support follows)"
			}
		}
		for _, audit := range graphAuditColumns {
			if fd.SQLName == audit.column && fd.Name != audit.field {
				return "a version graph's storage adapters write a member's " + audit.field + " in the column " + audit.column + ", and would overwrite " + fd.Name + " there"
			}
		}
	}
	return overrideRefusal(td)
}

func checkTableName(schema *ir.Schema, td *ir.TypeDef, bases map[string]bool, r *Result) {
	switch {
	case schema.Kind != ir.SchemaKindDB:
		r.typeError(td, "%s: @table names a DB table, and %s is a schema of kind %s", td.Name, schema.Name, schema.Kind)
	case td.Queue != nil:
		// A queue's table takes @table's name whole, with no _queue.
	case bases[td.Name]:
		r.typeError(td, "%s: @table names a table, and %s is a base class, whose fields its subclasses' tables hold; name each subclass's table instead", td.Name, td.Name)
	case overrideRefusal(td) != "":
		r.typeError(td, "%s: @table names a table the ORMs keep, and %s: %s", td.Name, td.Name, overrideRefusal(td))
	case !hasTable(td, bases):
		r.typeError(td, "%s: @table names a table, and %s is none: its value is stored whole with the row that holds it", td.Name, td.Name)
	}
}

func checkColumnName(schema *ir.Schema, td *ir.TypeDef, fd *ir.FieldDef, bases map[string]bool, r *Result) {
	owner := td.Name + "." + fd.Name
	switch {
	case schema.Kind != ir.SchemaKindDB:
		r.typeError(td, "%s: @column names a DB table's column, and %s is a schema of kind %s", owner, schema.Name, schema.Kind)
	case td.Role == ir.RoleProjection:
		r.fieldError(td, fd.Name, "%s: a projection column's @column names the alias.field it reads, such as base.%s", owner, fd.Name)
	case td.Queue != nil:
		// A message's field is a column of the queue's table.
	case isQueryType(schema, td.Name):
		// A query's row field reads the result column @column names
		// (D86); checkQueries refuses one on a params field.
	case columnOverrideRefusal(td, fd) != "":
		r.typeError(td, "%s: @column names a column the ORMs keep, and %s: %s", owner, td.Name, columnOverrideRefusal(td, fd))
	case !hasTable(td, bases) && !bases[td.Name]:
		r.typeError(td, "%s: @column names a table's column, and %s is no table", owner, td.Name)
	case sqlutil.IsTableRelation(schema, fd) && fd.TypeRef.IsArray:
		r.typeError(td, "%s: @column names a column, and a list relation has none: its foreign key is a column of the other table", owner)
	}
}

// checkColumnCollisions refuses two of td's columns that take one name: two
// fields, or a field and a column the generator adds (the id of a table
// without a @key, _version). checkSearchColumns refuses a field whose
// column is search_text, and a field whose column is a @hasMany's foreign
// key is that key, as sqlgen keeps it.
func checkColumnCollisions(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	columns := map[string]string{}
	hasKey := false
	for _, fd := range td.Fields {
		if fd == nil || (sqlutil.IsTableRelation(schema, fd) && fd.TypeRef.IsArray) {
			continue
		}
		hasKey = hasKey || fd.Key
		column := sqlutil.ColumnNameIn(schema, fd)
		if other, taken := columns[column]; taken {
			r.fieldError(td, fd.Name, "%s.%s: its column is %s, the column of %s.%s; give one of them another name with @column", td.Name, fd.Name, column, td.Name, other)
			continue
		}
		columns[column] = fd.Name
	}
	added := func(column, why string) {
		if field, taken := columns[column]; taken {
			r.typeError(td, "%s.%s: its column is %s, the column %s; give it another name with @column", td.Name, field, column, why)
		}
	}
	if !hasKey && sqlutil.FieldNamed(td, "id") == nil {
		added("id", "the generator adds a table without a @key")
	}
	if td.Versioned || td.Optimistic {
		added(sqlutil.VersionColumn, "a @versioned or @optimistic table keeps its version in")
	}
	for _, fd := range td.Fields {
		if fd == nil || !fd.EncryptedAtRest || !fd.BlindIndex {
			continue
		}
		bidxCol := sqlutil.ColumnName(fd) + "_bidx"
		if other, taken := columns[bidxCol]; taken {
			r.fieldError(td, fd.Name, "%s.%s: its column is %s, the blind index column of %s.%s; give one of them another name with @column", td.Name, other, bidxCol, td.Name, fd.Name)
		} else {
			columns[bidxCol] = fd.Name + " (blind index)"
		}
	}
}

// isQueryType reports whether name is the params or row type of a query of
// schema (D86).
func isQueryType(schema *ir.Schema, name string) bool {
	for _, td := range schema.Types {
		if td.Query != nil && (td.Query.Params == name || td.Query.Row == name) {
			return true
		}
	}
	return false
}

// checkSQLText refuses, in a DB schema, an enum member's wire value and a
// field's default that hold a NUL: the DDL writes each as a SQL string
// literal (a CHECK's list, an enum type's label, a DEFAULT), and no
// PostgreSQL text holds a NUL, which also ends a statement SQLite reads
// (#1223).
func checkSQLText(schema *ir.Schema, r *Result) {
	if schema.Kind != ir.SchemaKindDB {
		return
	}
	for _, name := range sortedTypeNames(schema.Enums) {
		e := schema.Enums[name]
		if e == nil {
			continue
		}
		for _, v := range e.Values {
			if strings.ContainsRune(v.Serialized(), 0) {
				r.errorOn(e.Name+"."+v.Name, e.Owner, "enum %s: member %s's wire value %q holds a NUL, which no PostgreSQL text holds", e.Name, v.Name, v.Serialized())
			}
		}
	}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		for _, fd := range td.Fields {
			if fd != nil && fd.Default != nil && strings.ContainsRune(*fd.Default, 0) {
				r.fieldError(td, fd.Name, "%s.%s: its default %q holds a NUL, which no PostgreSQL text holds", td.Name, fd.Name, *fd.Default)
			}
		}
	}
}
