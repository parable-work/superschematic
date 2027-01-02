package ormgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The Go ORM's repositories on SQLite (D116), for a database whose DB
// service lists the sqlite dialect: sqlite.go holds the SQLite database,
// its transaction and what every table's repository fills and runs its
// statements with, and sqlite_<table>.go each table's repository, which
// implements the table's <Type>RepositoryInterface as the Postgres one
// does. The statements are sqlutil's SQLite statements, the ones the Rust
// repositories run (sqlutil.SQLiteTableStatementsOf). The storage format
// matches TypeScript and Rust, with lowercase hyphenated UUIDs, RFC 3339
// timestamps in UTC to the millisecond, booleans as 1 or 0, lists and JSON
// values as JSON text, and decimals as text.

// SQLiteTable is a repository's table as sqlite_<table>.go writes it.
type SQLiteTable struct {
	// Refusal is why the table has no repository on SQLite, or "" when it
	// has one: its repository then refuses every call with it.
	Refusal string

	// Columns are the table's columns in the order its statements list
	// them, as the repository converts each.
	Columns []SQLiteColumn

	// Statements are the table's statements on SQLite.
	Statements sqlutil.TableStatements

	// TableOrder is the table's own order on SQLite, which a FindPage that
	// names no sort reads the rows of a table that composes Ordered in
	// (#1316, sqlutil.TableModel.SQLiteTableOrderSQL); empty for every
	// other table.
	TableOrder []sqlutil.OrderTermSQL

	// Merge is what MergeInto runs on SQLite (sqlutil.SQLiteMergePlanOf, D147);
	// nil for a table that does not implement Mergeable.
	Merge *sqlutil.MergePlan

	// Clauses are sqlutil.SQLiteClauses, used for list-update clauses (#814).
	Clauses sqlutil.Clauses

	// Filters are the conditions of each member of the table's filter, on
	// SQLite, and Search the condition of a word of its SearchText. At
	// execution time, sqlitert.RewriteSearch accelerates >=3-code-point terms
	// through the table's FTS5 trigram virtual table (<table_name>_search_fts)
	// and falls back to Search's LIKE clause for shorter terms (D62, #642).
	Filters []SQLiteFilter
	Search  string

	// UniqueKeys are the keys an upsert is keyed by, as SQLite reads the
	// rows that hold them.
	UniqueKeys []SQLiteUniqueKey

	// Updates are the members of <Type>Update, each with its column,
	// which an update and an upsert assign.
	Updates []SQLiteUpdate

	// Relations are the to-one relations a read hydrates when its fields
	// select them.
	Relations []SQLiteRelation

	// BlindIndexes are the filter's @blindIndex Encrypted<T> members
	// (#661), whose eq and in compare the companion column's tokens, and
	// StaleTenant is Statements.Stale kept to the tenant's rows, its id
	// ?3, for a @tenantScoped table with an Encrypted<T> field (D85).
	BlindIndexes []SQLiteBlindIndex
	StaleTenant  string

	// CreatedBy and UpdatedBy are the table's audit fields of who wrote a
	// row, nil without one, and UpdatedByColumn and DeletedByColumn the
	// indexes of updatedBy's and deletedBy's columns. HasUpdatedAt is a
	// table with updatedAt, which an update stamps.
	CreatedBy       *Field
	UpdatedBy       *Field
	UpdatedByColumn int
	DeletedByColumn int
	HasUpdatedAt    bool

	// Key is the index of the primary key's column, and DefaultLimit the
	// rows a page holds unless told. BatchRows is the most rows one
	// statement of UpsertMany or CreateMany writes on SQLite, as many as bind
	// sqlutil.SQLiteMaxParameters (TableModel.BatchRowsOf, D89).
	Key          int
	DefaultLimit int
	BatchRows    int
}

// SQLiteColumn is a column of a table on SQLite: the member of the row's
// JSON it is, and how its column holds it.
type SQLiteColumn struct {
	// Name is the column, Quoted as a statement lists it, and Member the
	// member of the row's JSON. RelationKey is the member of the target's
	// key a to-one relation's column holds, under Member; empty for any
	// other column.
	Name        string
	Quoted      string
	Member      string
	RelationKey string

	// References is the table that a to-one relation's column, or a plain ID's
	// (ForeignKey), points at, and
	// Probe the read of whether a row of it holds a key, ?1, which names
	// the column a foreign key refused, since SQLite's refusal names none.
	References      string
	Probe           string
	RefTenantScoped bool
	// Pairs are the columns of the fields that the link holds equal on both
	// rows (within), quoted, whose values Probe takes after the key.
	Pairs []string

	// UUID, Timestamp, Boolean, Interval and Numeric say how the column,
	// or each element of a list, holds its value; JSON is a column that
	// holds a JSON value as its text, JSONNull is a required Generic.JSON
	// column whose explicit JSON null is preserved in history images, and
	// List one that holds a list as a JSON array.
	UUID      bool
	Timestamp bool
	Boolean   bool
	Interval  bool
	Numeric   bool
	Binary    bool
	JSON      bool
	JSONNull  bool
	List      bool
	// Empty is the JSON of an empty list or map, "[]" or "{}", for a column
	// that holds that kind of JSON alone (Field.JSONContainer), and Required
	// says that a create stores it for one left unset.
	Empty    string
	Required bool

	// Document is the types package's variable that checks what a RichText
	// column is written (#1348), "" for any other.
	Document string

	// Key is the primary key, which a create writes only when set; Auto a
	// column the database fills on a create, which a create never writes;
	// ZeroUnset one a create leaves to its default when it holds its zero
	// value (Default<T, "now">, D88); EnumDefault the schema default a
	// required enum takes when unset.
	Key         bool
	Auto        bool
	ZeroUnset   bool
	EnumDefault string

	// NullZero is an optional field with no default. A native scan can
	// leave it at its zero value when SQLite returns NULL.
	NullZero bool

	// Encrypted is an Encrypted<T> field's column (D85), which holds its
	// envelope as text: TypeTag is its v2 type tag, "" for a string's v1
	// one, and BlindIndex its @blindIndex companion column, quoted, or ""
	// (#661).
	Encrypted  bool
	TypeTag    string
	BlindIndex string
}

// SQLiteBlindIndex is a @blindIndex Encrypted<T> member of a table's filter
// (#661): GoField its member, Field the schema's field, TypeTag its v2 type
// tag, Qualified its companion column qualified by its table, and IsNull and
// IsNotNull the conditions on its own column.
type SQLiteBlindIndex struct {
	GoField   string
	Field     string
	TypeTag   string
	Qualified string
	IsNull    string
	IsNotNull string
}

// SQLiteFilter is a member of a table's filter, Field (f.Name, or
// f.AccountID for a relation's key), and its conditions on SQLite.
type SQLiteFilter struct {
	Field      string
	Conditions []SQLiteCondition
}

// SQLiteCondition is one operation of a filter on SQLite, as
// FilterCondition is on Postgres: SQL holds ?%d, and Placeholder is the
// placeholder of each value of In, ?%d, or the JSON value of one for a JSON
// column's. Value, MinValue and MaxValue are the Go expressions of the
// values it binds, as SQLite holds them.
type SQLiteCondition struct {
	Op          string
	Field       string
	Member      string
	SQL         string
	SQL2        string
	Value       string
	Loop        string
	Placeholder string
	MinValue    string
	MaxValue    string
}

// SQLiteUniqueKey is a key UpsertOne is keyed by on SQLite: Const names
// it, Conflict and Keep are its conflict target and the assignment of an
// update that sets nothing, Rows reads the rows that hold its tuples, %s,
// Held reads the row that holds an expression key's value, and Columns are
// its columns, quoted.
type SQLiteUniqueKey struct {
	Const         string
	Conflict      string
	Keep          string
	Rows          string
	Held          string
	Columns       []string
	Expression    bool
	ExpressionSQL string
	ExprEval      string
	ExprRows      string
}

// SQLiteUpdate is a member of <Type>Update and the column it assigns:
// GoField is its member, Column its column's index among Columns, Quoted
// the column as an assignment names it and Qualified as a comparison does,
// Nullable a member with a SetNull, and Deref a pointer member whose value
// is a pointer itself.
type SQLiteUpdate struct {
	GoField   string
	Column    int
	Name      string
	FieldName string
	Quoted    string
	Qualified string
	Nullable  bool
	IsIDList  bool
	GoType    string

	// Encrypted is an Encrypted<T> member, and BlindIndex its @blindIndex
	// companion column, quoted, or "": in a table that carries its sealed
	// values beside the row (UseSealedValues, #661), an update seals its
	// value under its row's key (sealedSets), and its null clears the
	// companion too.
	Encrypted  bool
	BlindIndex string
}

// UpdatableIDLists returns the mutable ID-list updates on this SQLite table (#814).
func (t *SQLiteTable) UpdatableIDLists() []SQLiteUpdate {
	if t == nil {
		return nil
	}
	var out []SQLiteUpdate
	for _, u := range t.Updates {
		if u.IsIDList {
			out = append(out, u)
		}
	}
	return out
}

// HasUpdatableIDLists reports whether this SQLite table has mutable ID-list fields (#814).
func (t *SQLiteTable) HasUpdatableIDLists() bool {
	return len(t.UpdatableIDLists()) > 0
}

// SQLiteRelation is a to-one relation a read hydrates: its field, its
// target, whether the row holds it by a pointer, whether its nested
// selection is a pointer, and the index of its column.
type SQLiteRelation struct {
	GoField         string
	Field           string
	Target          string
	Pointer         bool
	NestedByPointer bool
	TargetKeyIsPtr  bool
	Column          int
}

// sqliteTableOf is repo's table on SQLite.
func sqliteTableOf(schema *ir.Schema, tables []sqlutil.TableModel, repo *Repository) (*SQLiteTable, error) {
	table := repo.Table
	out := &SQLiteTable{Refusal: sqliteRefusal(repo), DefaultLimit: sqlutil.DefaultLimit, BatchRows: table.BatchRowsOf(sqlutil.SQLiteMaxParameters)}
	if out.Refusal == "" && repo.Merge != nil {
		plan, err := sqlutil.SQLiteMergePlanOf(schema, tables, repo.TypeName)
		if err != nil {
			out.Refusal = err.Error()
		} else {
			out.Merge = plan
		}
	}
	if out.Refusal == "" {
		out.Statements = sqlutil.SQLiteTableStatementsOf(table)
		out.TableOrder = table.SQLiteTableOrderSQL()
		if err := out.Statements.CheckFormats(); err != nil {
			return nil, err
		}
	}
	if len(repo.OrderedMembers) != len(table.Columns) {
		return nil, fmt.Errorf("ormgen: %s has %d members and %d columns", repo.TypeName, len(repo.OrderedMembers), len(table.Columns))
	}
	clauses := sqlutil.SQLiteClauses()
	out.Clauses = clauses
	for i, c := range table.Columns {
		column := SQLiteColumn{
			Name:        c.Name,
			Quoted:      sqlutil.QuoteIdentifierAlways(c.Name),
			Member:      c.Field,
			Key:         c.Key,
			EnumDefault: c.EnumDefault,
			// A vector, or a list of them, is the JSON text of its numbers on
			// SQLite (#662).
			JSON:      c.Class.JSON || c.Class.Vector,
			List:      c.Class.List && !c.Class.Vector,
			UUID:      c.Class.UUIDLike,
			Timestamp: c.Class.DateTimeLike,
			Boolean:   c.Class.BoolLike,
			Interval:  c.Class.Interval,
			Numeric:   c.Class.Decimal,
			Binary:    c.Class.Binary || sqlutil.IsBinaryType(c.SQLType()),
		}
		member := repo.OrderedMembers[i]
		switch {
		case member.IsRelationship:
			rel := member.Relationship
			column.RelationKey = "id"
			if target, ok := relationTarget(repo, rel); ok {
				column.RelationKey = target.member
				column.probe(repo, target, c.Link)
			}
			if !rel.IsArray {
				out.Relations = append(out.Relations, SQLiteRelation{
					GoField:         codegen.ToPascalCase(rel.FieldName),
					Field:           rel.FieldName,
					Target:          rel.TargetType,
					Pointer:         !rel.IsRequired,
					NestedByPointer: rel.NestedByPointer,
					TargetKeyIsPtr:  rel.TargetPrimaryKeyIsPointer,
					Column:          i,
				})
				if !rel.IsRequired {
					out.Updates = append(out.Updates, SQLiteUpdate{GoField: codegen.ToPascalCase(rel.FieldName) + "ID", Column: i, Name: c.Name, Quoted: c.Quoted, Qualified: c.Qualified, Nullable: true})
				} else {
					out.Updates = append(out.Updates, SQLiteUpdate{GoField: codegen.ToPascalCase(rel.FieldName) + "ID", Column: i, Name: c.Name, Quoted: c.Quoted, Qualified: c.Qualified})
				}
				relFilterKind := rel.FilterKind
				if relFilterKind == "" {
					relFilterKind = sqlutil.FilterUUID
				}
				out.Filters = append(out.Filters, SQLiteFilter{
					Field:      "f." + codegen.ToPascalCase(rel.FieldName) + "ID",
					Conditions: sqliteConditions("f."+codegen.ToPascalCase(rel.FieldName)+"ID", relFilterKind, c.Qualified, false, false, clauses),
				})
			}
		default:
			f := member.Field
			column.Auto = f.IsAuditTimestamp || f.IsInternalMetadata
			column.ZeroUnset = f.DefaultsToNow
			column.NullZero = !f.IsRequired && !f.HasDefault
			column.JSONNull = f.PreservesExplicitJSONNull && f.IsRequired
			if c.Link != nil {
				// A plain ID that a foreign key holds.
				if target, ok := repo.sqliteTargets[c.Link.Type]; ok {
					column.probe(repo, target, c.Link)
				}
			}
			if f.JSONContainer() {
				column.Empty, column.Required = f.JSONKind.Empty(), f.IsRequired
			}
			if f.IsRichText {
				column.Document = repo.RichTextVar(*f)
			}
			if c.Encrypted {
				// The column holds the envelope's text, whatever T is.
				column.Encrypted, column.TypeTag, column.BlindIndex = true, c.EncryptedTypeTag, c.BlindIndexQuoted
				column.JSON, column.List, column.UUID, column.Timestamp, column.Binary = false, false, false, false, false
				column.Boolean, column.Interval, column.Numeric, column.JSONNull = false, false, false, false
			}
			if f.FilterKind == sqlutil.FilterBlindIndex {
				out.BlindIndexes = append(out.BlindIndexes, SQLiteBlindIndex{
					GoField:   codegen.ToPascalCase(f.Name),
					Field:     f.Name,
					TypeTag:   c.EncryptedTypeTag,
					Qualified: c.BlindIndexQualified,
					IsNull:    strings.Replace(clauses.IsNull, "%s", c.Qualified, 1),
					IsNotNull: strings.Replace(clauses.IsNotNull, "%s", c.Qualified, 1),
				})
			} else if f.FilterKind != "" {
				out.Filters = append(out.Filters, SQLiteFilter{
					Field:      "f." + codegen.ToPascalCase(f.Name),
					Conditions: sqliteConditions("f."+codegen.ToPascalCase(f.Name), f.FilterKind, c.Qualified, c.Filter == sqlutil.FilterJSON, f.StateEnum != "", clauses),
				})
			}
			if !f.IsPrimaryKey && !f.IsAuditField && !f.IsInternalMetadata && !f.IsOwned {
				out.Updates = append(out.Updates, SQLiteUpdate{
					GoField:    codegen.ToPascalCase(f.Name),
					Column:     i,
					Name:       c.Name,
					FieldName:  f.Name,
					Quoted:     c.Quoted,
					Qualified:  c.Qualified,
					Nullable:   !f.IsRequired,
					IsIDList:   f.IsIDList,
					GoType:     f.GoType,
					Encrypted:  c.Encrypted,
					BlindIndex: c.BlindIndexQuoted,
				})
			}
			switch f.Name {
			case sqlutil.AuditCreatedBy:
				field := *f
				out.CreatedBy = &field
			case sqlutil.AuditUpdatedBy:
				field := *f
				out.UpdatedBy, out.UpdatedByColumn = &field, i
			case sqlutil.AuditDeletedBy:
				out.DeletedByColumn = i
			case sqlutil.AuditUpdatedAt:
				out.HasUpdatedAt = true
			}
		}
		if c.Key {
			out.Key = i
		}
		out.Columns = append(out.Columns, column)
	}
	if table.Search {
		out.Search = strings.Replace(clauses.Search, "%s", table.SearchColumn, 1)
	}
	if bidx := len(out.BlindIndexes); bidx > 0 {
		// A row's insert binds each @blindIndex token beside its columns.
		out.BatchRows = max(1, (sqlutil.SQLiteMaxParameters-sqlutil.UpsertStamps)/(len(table.InsertColumns())+bidx))
	}
	if out.Refusal == "" && table.TenantScoped && out.Statements.Stale != "" {
		// Reencrypt reads the stale rows of the caller's tenant alone, as
		// Postgres's row-level security keeps it to them.
		tenant := table.TenantColumn
		if tenant == "" {
			tenant = ir.TenantIDColumn
		}
		stale := strings.Replace(out.Statements.Stale, " WHERE ", " WHERE (", 1)
		out.StaleTenant = strings.Replace(stale, " ORDER BY ", `) AND "`+tenant+`" = ?3 ORDER BY `, 1)
	}
	for i, key := range table.UniqueKeys {
		k := key.SQLite()
		out.UniqueKeys = append(out.UniqueKeys, SQLiteUniqueKey{
			Const:         repo.UniqueKeys[i].Const,
			Conflict:      k.Conflict,
			Keep:          k.Keep,
			Rows:          k.Rows,
			Held:          k.Held,
			Columns:       repo.UniqueKeys[i].QuotedColumns,
			Expression:    k.Expression,
			ExpressionSQL: k.ExpressionSQL,
			ExprEval:      k.ExprEval,
			ExprRows:      k.ExprRows,
		})
	}
	return out, nil
}

// sqliteTarget is a table a relation points at: the member of its key in
// its row's JSON, its table, and its table and key as a statement names
// them.
type sqliteTarget struct {
	member, table, quoted, key string
	tenantScoped               bool
	model                      *sqlutil.TableModel
}

// probe writes the read of whether a row of target is the one a link's column
// names: ?1 is what the column holds, then come the values of the link's pairs
// and the tenant.
func (c *SQLiteColumn) probe(repo *Repository, target sqliteTarget, link *sqlutil.Link) {
	column := target.key
	if link != nil && link.Field != "" {
		column = target.model.Referred(link).Quoted
	}
	c.References = target.table
	c.Probe = "SELECT 1 FROM " + target.quoted + " WHERE " + column + " = ?1"
	n := 1
	if link != nil {
		for _, pair := range link.Pairs {
			n++
			c.Probe += fmt.Sprintf(" AND %s = ?%d", target.model.ColumnOfField(pair.Theirs).Quoted, n)
			c.Pairs = append(c.Pairs, repo.Table.ColumnOfField(pair.Mine).Quoted)
		}
	}
	if target.tenantScoped {
		c.Probe += fmt.Sprintf(` AND "tenant_id" = ?%d`, n+1)
		c.RefTenantScoped = true
	}
}

// relationTarget is rel's target table, and whether the repository knows
// it.
func relationTarget(repo *Repository, rel *Relationship) (sqliteTarget, bool) {
	target, ok := repo.sqliteTargets[rel.TargetType]
	return target, ok
}

// sqliteRefusal is why repo's table has no repository on SQLite, or "":
// what the SQLite DDL does not hold (sqlutil.SQLiteTableRefusal), and what
// the Go repositories do not hold there yet.
func sqliteRefusal(repo *Repository) string {
	if reason := sqlutil.SQLiteTableRefusal(repo.Table); reason != "" {
		return reason
	}
	switch {
	case repo.HasPruneHistory:
		// A @versioned table's rows and version are served on SQLite, whose
		// DDL's triggers keep its history (D189, #618); a history kept for
		// some days is Postgres's prune function's alone.
		return "it is @versioned with a history kept for some days (retentionDays), which SQLite has no prune of"
	case repo.Released:
		return "it holds a version graph's released rows, which the version graph keeps on Postgres alone"
	}
	for _, f := range repo.Fields {
		if f.IsGeoPoint || f.IsGeoPointList {
			return fmt.Sprintf("its column %s is a POINT column, which SQLite has no storage for", f.DBName)
		}
	}
	return ""
}

// sqliteConditions are the conditions of a filter of kind on the member
// field over the column qualified, on SQLite: json is a Generic.JSON
// column, whose values compare as JSON values (sqlutil.SQLiteJSONClauses);
// asString converts named ~string enum values (Workflow state filters) to
// string when binding SQLite args.
func sqliteConditions(field string, kind sqlutil.FilterKind, qualified string, json, asString bool, clauses sqlutil.Clauses) []SQLiteCondition {
	on := func(clause string) string { return strings.Replace(clause, "%s", qualified, 1) }
	rangeOn := on
	rangeValue := func(expr string) string { return "" }
	placeholder := clauses.Placeholder
	eq, ne, in, noneOf := on(clauses.Eq), on(clauses.Ne), on(clauses.In), on(clauses.NoneOf)
	if json {
		j := sqlutil.SQLiteJSONClauses()
		eq, ne, in, noneOf = on(j.Eq), on(j.Ne), on(j.In), on(j.NoneOf)
		placeholder = j.Value
	}
	if kind == sqlutil.FilterDuration {
		nsExpr := sqlutil.SQLiteDurationNanoseconds(qualified)
		rangeOn = func(clause string) string { return strings.Replace(clause, "%s", nsExpr, 1) }
		rangeValue = func(expr string) string { return "int64(" + expr + ")" }
	}
	if kind == sqlutil.FilterDecimal {
		numCol := "CAST(" + qualified + " AS NUMERIC)"
		numOn := func(clause string) string {
			s := strings.Replace(clause, "%s", numCol, 1)
			return strings.Replace(s, "?%d", "CAST(?%d AS NUMERIC)", 1)
		}
		eq, ne = numOn(clauses.Eq), numOn(clauses.Ne)
		rangeOn = numOn
	}
	value := func(expr string) string {
		if asString {
			return "string(" + expr + ")"
		}
		switch kind {
		case sqlutil.FilterUUID:
			return "sqliteUUIDText(" + expr + ")"
		case sqlutil.FilterDateTime:
			return "sqlitert.TimeText(" + expr + ")"
		case sqlutil.FilterBool:
			return "sqlitert.BoolValue(" + expr + ")"
		case sqlutil.FilterDuration:
			return "sqlitert.DurationText(" + expr + ")"
		case sqlutil.FilterUUIDList:
			return "sqliteUUIDListJSON(" + expr + ")"
		case sqlutil.FilterDateTimeList:
			return "sqlitert.TimeListJSON(" + expr + ")"
		case sqlutil.FilterDurationList:
			return "sqlitert.DurationListJSON(" + expr + ")"
		}
		if kind.IsList() {
			return "sqlitert.ListJSON(" + expr + ")"
		}
		return expr
	}
	valForRange := func(expr string) string {
		if v := rangeValue(expr); v != "" {
			return v
		}
		return value(expr)
	}
	min, max := "Min", "Max"
	if kind == sqlutil.FilterDateTime || kind == sqlutil.FilterDate {
		min, max = "Start", "End"
	}
	var out []SQLiteCondition
	for _, op := range sqlutil.FilterOps(goFilterKind(kind)) {
		c := SQLiteCondition{Op: op, Field: field, Placeholder: placeholder}
		switch op {
		case sqlutil.FilterEq:
			if kind.IsList() {
				c.Member, c.SQL, c.Value = "Eq", on(clauses.ListEq), value(field+".Eq")
			} else {
				c.Member, c.SQL, c.Value = "Eq", eq, value("*"+field+".Eq")
			}
		case sqlutil.FilterContains:
			c.Member, c.SQL, c.Value = "Contains", on(clauses.ListContains), value(field+".Contains")
		case sqlutil.FilterOverlaps:
			c.Member, c.SQL, c.Value = "Overlaps", on(clauses.ListOverlaps), value(field+".Overlaps")
		case sqlutil.FilterNe:
			c.Member, c.SQL, c.Value = "Ne", ne, value("*"+field+".Ne")
		case sqlutil.FilterGt:
			c.Member, c.SQL, c.Value = "Gt", rangeOn(clauses.Gt), valForRange("*"+field+".Gt")
		case sqlutil.FilterGte:
			c.Member, c.SQL, c.Value = "Gte", rangeOn(clauses.Gte), valForRange("*"+field+".Gte")
		case sqlutil.FilterLt:
			c.Member, c.SQL, c.Value = "Lt", rangeOn(clauses.Lt), valForRange("*"+field+".Lt")
		case sqlutil.FilterLte:
			c.Member, c.SQL, c.Value = "Lte", rangeOn(clauses.Lte), valForRange("*"+field+".Lte")
		case sqlutil.FilterILike:
			c.Member, c.SQL, c.Value = "ILike", on(clauses.ILike), `"%"+*`+field+`.ILike+"%"`
		case sqlutil.FilterIn:
			c.Member, c.SQL, c.Loop, c.Value = "In", in, "value", value("value")
		case sqlutil.FilterNotIn:
			c.Op, c.Member, c.SQL, c.Loop, c.Value = sqlutil.FilterIn, "NotIn", noneOf, "value", value("value")
		case sqlutil.FilterBetween:
			c.Member, c.SQL, c.SQL2 = "Between", rangeOn(clauses.Gte), rangeOn(clauses.Lte)
			c.MinValue, c.MaxValue = valForRange(field+".Between."+min), valForRange(field+".Between."+max)
		case sqlutil.FilterIsNull:
			c.Member, c.SQL, c.SQL2 = "IsNull", on(clauses.IsNull), on(clauses.IsNotNull)
		}
		out = append(out, c)
	}
	return out
}

// SQLiteRepositories are the repositories of an output that runs on
// SQLite, and SQLiteRefused those of them whose table SQLite does not
// hold.
func (o *ORMOutput) SQLiteRefused() []Repository {
	var out []Repository
	for _, repo := range o.Repositories {
		if repo.SQLite != nil && repo.SQLite.Refusal != "" {
			out = append(out, repo)
		}
	}
	return out
}

// HasSQLiteRepositories is a database whose DB service lists the sqlite
// dialect: sqlite.go and a sqlite_<table>.go per repository are written.
func (o *ORMOutput) HasSQLiteRepositories() bool {
	return o.SQLite && len(o.Repositories) > 0
}

// HasSQLiteEmpties reports whether a repository on SQLite has a column that
// stores a nil list or map as empty (SQLiteColumn.Empty).
func (o *ORMOutput) HasSQLiteEmpties() bool {
	return slices.ContainsFunc(o.Repositories, func(repo Repository) bool {
		return repo.SQLite != nil && slices.ContainsFunc(repo.SQLite.Columns, func(c SQLiteColumn) bool { return c.Empty != "" })
	})
}

// HasSQLiteVersionedRepositories reports whether any repository served on
// SQLite is @versioned and therefore needs the SQLite history read helpers.
func (o *ORMOutput) HasSQLiteVersionedRepositories() bool {
	for _, repo := range o.Repositories {
		if repo.Versioned && repo.SQLite != nil && repo.SQLite.Refusal == "" {
			return true
		}
	}
	return false
}
