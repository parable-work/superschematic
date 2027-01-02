package sqlutil

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// A table as the ORMs read and write it (D79): the Go ORM (ormgen) and the
// TypeScript repositories (tsgen's ./orm entry) both take their tables from
// TablesOf, and their statements from TableStatementsOf, as they take a
// queue's from QueueStatements, so the two run the same SQL and cannot
// drift. The model holds what the statements are written from and what each
// column is (ColumnClass), which decides how a value binds, reads back,
// filters and sorts.

// SearchTextColumn is the generated column @searchField adds, which sqlgen
// writes and a filter's search text compares (D62).
const SearchTextColumn = "search_text"

// BlindIndexColumn returns the companion column name for a @blindIndex
// Encrypted<T> column (#661).
func BlindIndexColumn(column string) string {
	return column + "_bidx"
}

// EncryptedTypeTag returns the v2 envelope type tag for an Encrypted<T>
// field (#661), or "" for a plain string field which uses the v1 envelope.
func EncryptedTypeTag(ref ir.TypeRef) string {
	if ref.Name == "string" && !ref.IsArray && !ref.IsMap {
		return ""
	}
	base := ref.Name
	switch {
	case ref.IsMap && ref.IsArray:
		return "map.list." + base
	case ref.IsMap:
		return "map." + base
	case ref.IsArrayOfArrays:
		return "list.list." + base
	case ref.IsArray:
		return "list." + base
	default:
		return base
	}
}

// TableName is the table a table type is stored in: the name @table gives
// it (D85), else its name in snake case. Every generator that names a
// table names it here (D79).
func TableName(td *ir.TypeDef) string {
	if td.SQLName != "" {
		return td.SQLName
	}
	return codegen.ToSnakeCase(td.Name)
}

// TableNameOf is TableName of the type named typeName in schema, or the
// name in snake case when the schema holds no such type.
func TableNameOf(schema *ir.Schema, typeName string) string {
	if schema != nil {
		if td := schema.Types[typeName]; td != nil {
			return TableName(td)
		}
	}
	return codegen.ToSnakeCase(typeName)
}

// ReleasedTableName is the table of the released rows of member, a
// version-graph member with released: true (D139): member's table and
// _released, so a member @table names (D85) gets a released table named
// after that name, as one named by default does. The loader gives the
// <Member>Released type this name and graphdesc writes it into the
// descriptor.
func ReleasedTableName(member *ir.TypeDef) string {
	return TableName(member) + "_released"
}

// QueueTableName is the table of the queue td declares (D53): the name
// @table gives it (D85), else the class's name in snake case and
// ir.QueueTableSuffix, order_placed_queue. sqlgen's DDL and every queue
// client name it here, and its key indexes and @enqueueOnChange triggers
// are named from it.
func QueueTableName(td *ir.TypeDef) string {
	if td.SQLName != "" {
		return td.SQLName
	}
	return codegen.ToSnakeCase(td.Name) + ir.QueueTableSuffix
}

// ColumnName is the column a field is stored in: the name @column gives it
// (D85), else its name in snake case. Like TableName, it is the one place a
// column is named; a CHECK's name (CheckName) and an @index key's column
// (KeyColumnIn) follow from it, so the DDL's names (D83) and the ORMs'
// columns come from one place.
func ColumnName(f *ir.FieldDef) string {
	if f.SQLName != "" {
		return f.SQLName
	}
	return ColumnNameOf(f.Name)
}

// ColumnNameOf is the column of a field named field with no @column: its
// name in snake case.
func ColumnNameOf(field string) string {
	return codegen.ToSnakeCase(field)
}

// ForeignKeyColumn is the column a to-one relation field stores its
// target's key in: the name @column gives it (D85), else the field's
// column with _id.
func ForeignKeyColumn(f *ir.FieldDef) string {
	if f.SQLName != "" {
		return f.SQLName
	}
	return ColumnNameOf(f.Name) + "_id"
}

// IsTableRelation reports whether f is a to-one or list relation to a
// table of schema, which holds a foreign key and no value of its own.
func IsTableRelation(schema *ir.Schema, f *ir.FieldDef) bool {
	return !f.JsonField && !f.TypeRef.IsMap && relationalTarget(schema, f.TypeRef.Name)
}

// ColumnNameIn is the name of the column that holds f, a field of a table
// of schema: a to-one relation's foreign key (ForeignKeyColumn), any other
// field's column (ColumnName). ColumnOf adds its type.
func ColumnNameIn(schema *ir.Schema, f *ir.FieldDef) string {
	if IsTableRelation(schema, f) && !f.TypeRef.IsArray {
		return ForeignKeyColumn(f)
	}
	return ColumnName(f)
}

// FieldNamed is td's field named name, or nil.
func FieldNamed(td *ir.TypeDef, name string) *ir.FieldDef {
	if td == nil {
		return nil
	}
	for _, f := range td.Fields {
		if f != nil && f.Name == name {
			return f
		}
	}
	return nil
}

// KeyColumnIn is the column an @index key of td, a table of schema, names:
// its field's column (ColumnNameIn), or the key in snake case when td has no
// field of its name.
func KeyColumnIn(schema *ir.Schema, td *ir.TypeDef, key string) string {
	if f := FieldNamed(td, key); f != nil {
		return ColumnNameIn(schema, f)
	}
	return ColumnNameOf(key)
}

// AuditColumnIn is the column of td's audit field name (AuditCreatedAt,
// ...): its field's column, or the field's name in snake case when td
// has no such field.
func AuditColumnIn(td *ir.TypeDef, name string) string {
	if f := FieldNamed(td, name); f != nil {
		return ColumnName(f)
	}
	return ColumnNameOf(name)
}

// KeyFieldOf is td's primary key field: its @key field, else its field named
// id, else nil when the table declares neither and relies on the generated id
// column.
func KeyFieldOf(td *ir.TypeDef) *ir.FieldDef {
	if td != nil {
		for _, f := range td.Fields {
			if f != nil && f.Key {
				return f
			}
		}
	}
	return FieldNamed(td, "id")
}

// KeyColumnOf is the column of td's primary key: its @key field's, else
// its field named id's, else id, the column the generator adds.
func KeyColumnOf(td *ir.TypeDef) string {
	if f := KeyFieldOf(td); f != nil {
		return ColumnName(f)
	}
	return "id"
}

// Qualify is column of table as a condition names it: each quoted where it
// must be (QuoteIdentifier), joined by a dot.
func Qualify(table, column string) string {
	return QuoteIdentifier(table) + "." + QuoteIdentifier(column)
}

// The audit fields a table may carry, by schema name. createdAt and
// updatedAt are stamped by the database and by an update; createdBy,
// updatedBy and deletedBy by the acting user; deletedAt by a soft delete.
const (
	AuditCreatedAt = "createdAt"
	AuditUpdatedAt = "updatedAt"
	AuditCreatedBy = "createdBy"
	AuditUpdatedBy = "updatedBy"
	AuditDeletedAt = "deletedAt"
	AuditDeletedBy = "deletedBy"
)

// AuditField reports whether name is one of the audit fields.
func AuditField(name string) bool {
	switch name {
	case AuditCreatedAt, AuditCreatedBy, AuditUpdatedAt, AuditUpdatedBy, AuditDeletedAt, AuditDeletedBy:
		return true
	}
	return false
}

// VersionColumn is the column a @versioned or @optimistic table keeps its
// row version in.
const VersionColumn = "_version"

// ScalarClass is what the ORMs know of a scalar: its traits and its SQL
// type mapping (POINT for Geo.Location, INTERVAL for Temporal.Duration).
type ScalarClass struct {
	Traits  codegen.ScalarTraits
	SQLType string
}

// ScalarClasses returns each scalar of schema by name, as the ORMs classify
// a field of it.
func ScalarClasses(schema *ir.Schema) map[string]ScalarClass {
	classes := make(map[string]ScalarClass, len(schema.Scalars))
	for name, def := range schema.Scalars {
		classes[name] = ScalarClass{
			Traits:  codegen.BuildScalarTraits(def, codegen.BuildScalarTokens(name), ""),
			SQLType: def.TypeMappings["sql"],
		}
	}
	return classes
}

// ColumnClass is what a column holds, as both ORMs bind, read back, filter
// and sort it. The flags with Like are the field type's traits; the others
// say how the column stores it.
type ColumnClass struct {
	UUIDLike     bool
	DateTimeLike bool
	DateLike     bool
	// LocalDateTimeLike is a wall date-time (Temporal.LocalDateTime): a
	// TIMESTAMP column, whose value is text in the row, as a date's is.
	LocalDateTimeLike bool
	StringLike        bool
	IntLike           bool
	FloatLike         bool
	BoolLike          bool
	JSONLike          bool

	// JSON is a value the column holds as JSONB: a @jsonField field or
	// type, a map, a list of lists, or a single scalar that is JSON
	// (Generic.JSON, Generic.StringMap).
	JSON bool
	// List is a list the column holds as a native Postgres array.
	List bool
	// Point is a POINT column, or each element of a POINT[]; Interval an
	// INTERVAL, or each element of an INTERVAL[].
	Point    bool
	Interval bool
	// Vector is a vector(n) column, or each element of a vector(n)[] column,
	// an Embedding.Vector with dimensions (D84), which both ORMs bind and read
	// as pgvector's text, [1,2,3].
	// Decimal is a NUMERIC column, or each element of a NUMERIC[], a
	// Generic.Decimal whose text reads back canonical.
	Vector  bool
	Decimal bool
	// Binary is a BYTEA column, or each element of a BYTEA[] column, which
	// crosses the wire as standard base64 text and stores as BLOB on SQLite.
	Binary bool
	// AnyJSON is a scalar that holds any JSON value (Generic.JSON).
	AnyJSON bool
	// Enum and Union are an enum and a union type, local or imported.
	Enum  bool
	Union bool
	// Scalar is a scalar type, as opposed to a primitive, an enum or an
	// object type.
	Scalar bool
	// SQLType is the column's SQL type, of each element for a list, as
	// ScalarSQLTypes maps the field's type.
	SQLType string
}

// ClassifyColumn classifies the column of the field f, whose type is a
// scalar of class scalar when isScalar, and an enum or a union when the
// flags say so. It is the Go ORM's classification, which the TypeScript
// repositories take too. It leaves SQLType to the caller, which knows the
// schema's SQL types (ScalarSQLTypes).
func ClassifyColumn(f *ir.FieldDef, schema *ir.Schema, scalar ScalarClass, isScalar, isEnum, isUnion bool) ColumnClass {
	ref := f.TypeRef
	traits := scalar.Traits
	if !isScalar {
		traits = codegen.GuessScalarTraits(ref.Name)
	}
	target := schema.Types[ref.Name]
	jsonPayload := target != nil && target.JsonField
	explicitJSONNull := isScalar && ref.Name == "Generic.JSON" && !ref.IsArray && !ref.IsMap
	stored := isScalar && !ref.IsMap && !f.JsonField && !ref.IsArrayOfArrays
	// One value of a scalar that is an object or a list (Generic.StringMap).
	structured := stored && !ref.IsArray && traits.StructuredJSON != "" && jsonCast(scalar.SQLType) != ""
	class := ColumnClass{
		UUIDLike:          traits.IsUUIDLike,
		DateTimeLike:      traits.IsDateTimeLike,
		DateLike:          traits.IsDateLike,
		LocalDateTimeLike: traits.IsLocalDateTimeLike,
		StringLike:        traits.IsStringLike || ref.Name == codegen.PrimitiveString,
		IntLike:           traits.IsIntegerLike,
		FloatLike:         traits.IsFloatLike || ref.Name == codegen.PrimitiveNumber,
		BoolLike:          traits.IsBooleanLike || ref.Name == codegen.PrimitiveBoolean,
		JSONLike:          traits.IsJSONLike || traits.IsObjectLike || ref.IsMap,
		JSON:              f.JsonField || ref.IsMap || ref.IsArrayOfArrays || jsonPayload || explicitJSONNull || structured || isUnion,
		Point:             stored && strings.EqualFold(scalar.SQLType, "POINT"),
		Interval:          stored && strings.EqualFold(scalar.SQLType, "INTERVAL"),
		Vector:            stored && ref.Name == ir.VectorScalarName && f.ValidateDimensions != nil,
		Decimal:           stored && strings.EqualFold(scalar.SQLType, "NUMERIC"),
		Binary:            stored && strings.EqualFold(scalar.SQLType, "BYTEA"),
		AnyJSON:           isScalar && traits.IsAnyJSON,
		Enum:              isEnum,
		Union:             isUnion,
		Scalar:            isScalar,
	}
	class.List = ref.IsArray && !class.JSON
	return class
}

// FilterKind is the kind of a column's filter, which decides its
// operations (FilterOps). FilterNone is a column a filter does not compare:
// a vector, a nested list, or an object/map JSON value.
type FilterKind string

const (
	FilterNone     FilterKind = ""
	FilterUUID     FilterKind = "uuid"
	FilterString   FilterKind = "string"
	FilterInt      FilterKind = "int"
	FilterFloat    FilterKind = "float"
	FilterBool     FilterKind = "bool"
	FilterDateTime FilterKind = "datetime"
	FilterDate     FilterKind = "date"
	// FilterLocalDateTime is a wall date-time column's (a TIMESTAMP):
	// its values compare as times, each bound as its text, as a date's
	// are.
	FilterLocalDateTime FilterKind = "localDateTime"
	FilterDuration      FilterKind = "duration"
	FilterPoint         FilterKind = "point"
	// FilterJSON is a Generic.JSON column's: equality of JSON values, as
	// JSONB compares them, and IS NULL (D79).
	FilterJSON FilterKind = "json"
	// FilterDecimal is a NUMERIC column's (D84): its values compare as
	// numbers, each bound as its text.
	FilterDecimal FilterKind = "decimal"
	// FilterBlindIndex is a @blindIndex Encrypted<T> column's (#661): equality
	// lookups (eq, in) over the companion `<col>_bidx` column plus isNull.
	FilterBlindIndex FilterKind = "blindIndex"
	// List filters compare native array columns by containment (@>),
	// overlap (&&), equality (=) and IS NULL. POINT[] uses FilterPoint
	// (IS NULL alone), since Postgres defines no =, @> or && on POINT[].
	FilterUUIDList          FilterKind = "uuidList"
	FilterStringList        FilterKind = "stringList"
	FilterIntList           FilterKind = "intList"
	FilterFloatList         FilterKind = "floatList"
	FilterBoolList          FilterKind = "boolList"
	FilterDateTimeList      FilterKind = "datetimeList"
	FilterDateList          FilterKind = "dateList"
	FilterLocalDateTimeList FilterKind = "localDateTimeList"
	FilterDurationList      FilterKind = "durationList"
	FilterDecimalList       FilterKind = "decimalList"
)

// IsList reports whether k is a list column's filter (contains, overlaps,
// equality and IS NULL over a native array).
func (k FilterKind) IsList() bool {
	switch k {
	case FilterUUIDList, FilterStringList, FilterIntList, FilterFloatList, FilterBoolList,
		FilterDateTimeList, FilterDateList, FilterLocalDateTimeList, FilterDurationList, FilterDecimalList:
		return true
	}
	return false
}

// FilterKind is the kind of the filter on a column of the class: for a
// native array, POINT[] gets FilterPoint (IS NULL alone), each scalar or
// enum array gets its typed list filter, and JSON, vector, nested-list and
// object lists get FilterNone; for a single column, the first that holds of
// a vector (none), a column of any JSON value (Generic.JSON's JSONB
// equality), a POINT, an INTERVAL, a DECIMAL, a UUID, a time, a date, a
// wall date-time, text, an integer, a number and a boolean; any other value
// but JSON compares as text, and other JSON, an object's or a map's, not at
// all.
func (c ColumnClass) FilterKind(isArray bool) FilterKind {
	if isArray {
		switch {
		case c.JSON, c.Vector, c.AnyJSON:
			return FilterNone
		case c.Point:
			return FilterPoint
		case c.JSONLike:
			return FilterNone
		case c.Interval:
			return FilterDurationList
		case c.Decimal:
			return FilterDecimalList
		case c.UUIDLike:
			return FilterUUIDList
		case c.DateTimeLike:
			return FilterDateTimeList
		case c.DateLike:
			return FilterDateList
		case c.LocalDateTimeLike:
			return FilterLocalDateTimeList
		case c.StringLike:
			return FilterStringList
		case c.IntLike:
			return FilterIntList
		case c.FloatLike:
			return FilterFloatList
		case c.BoolLike:
			return FilterBoolList
		case c.Enum:
			return FilterStringList
		}
		return FilterNone
	}
	switch {
	case c.Vector:
		return FilterNone
	case c.AnyJSON:
		return FilterJSON
	case c.Point:
		return FilterPoint
	case c.Interval:
		return FilterDuration
	case c.Decimal:
		return FilterDecimal
	case c.UUIDLike:
		return FilterUUID
	case c.DateTimeLike:
		return FilterDateTime
	case c.DateLike:
		return FilterDate
	case c.LocalDateTimeLike:
		return FilterLocalDateTime
	case c.StringLike:
		return FilterString
	case c.IntLike:
		return FilterInt
	case c.FloatLike:
		return FilterFloat
	case c.BoolLike:
		return FilterBool
	case !c.JSONLike && !c.JSON:
		return FilterString
	}
	return FilterNone
}

// The operations of a filter, as the ORMs name them: Eq, Ne, In, NotIn,
// ILike, Gt, Gte, Lt, Lte, Between, Contains, Overlaps and IsNull in Go,
// and eq, ne, in, notIn, ilike, gt, gte, lt, lte, between, contains,
// overlaps and isNull in TypeScript and Rust. Ne and NotIn negate Eq and In
// (D112): each keeps the rows the other leaves out, a row whose column is
// NULL among them.
const (
	FilterEq       = "eq"
	FilterNe       = "ne"
	FilterIn       = "in"
	FilterNotIn    = "notIn"
	FilterILike    = "ilike"
	FilterGt       = "gt"
	FilterGte      = "gte"
	FilterLt       = "lt"
	FilterLte      = "lte"
	FilterBetween  = "between"
	FilterContains = "contains"
	FilterOverlaps = "overlaps"
	FilterIsNull   = "isNull"
)

// filterOps are the operations of each kind of filter, in the order a
// filter writes their conditions.
var filterOps = map[FilterKind][]string{
	FilterUUID:              {FilterEq, FilterNe, FilterIn, FilterNotIn, FilterIsNull},
	FilterString:            {FilterEq, FilterNe, FilterIn, FilterNotIn, FilterILike, FilterIsNull},
	FilterInt:               {FilterEq, FilterNe, FilterGt, FilterGte, FilterLt, FilterLte, FilterBetween, FilterIn, FilterNotIn, FilterIsNull},
	FilterFloat:             {FilterEq, FilterNe, FilterGt, FilterGte, FilterLt, FilterLte, FilterBetween, FilterIn, FilterNotIn, FilterIsNull},
	FilterDateTime:          {FilterEq, FilterNe, FilterGt, FilterGte, FilterLt, FilterLte, FilterBetween, FilterIn, FilterNotIn, FilterIsNull},
	FilterDate:              {FilterEq, FilterNe, FilterGt, FilterGte, FilterLt, FilterLte, FilterBetween, FilterIn, FilterNotIn, FilterIsNull},
	FilterLocalDateTime:     {FilterEq, FilterNe, FilterGt, FilterGte, FilterLt, FilterLte, FilterBetween, FilterIn, FilterNotIn, FilterIsNull},
	FilterDuration:          {FilterEq, FilterNe, FilterGt, FilterGte, FilterLt, FilterLte, FilterBetween, FilterIsNull},
	FilterBool:              {FilterEq, FilterNe, FilterIn, FilterNotIn, FilterIsNull},
	FilterPoint:             {FilterIsNull},
	FilterJSON:              {FilterEq, FilterNe, FilterIn, FilterNotIn, FilterIsNull},
	FilterDecimal:           {FilterEq, FilterNe, FilterGt, FilterGte, FilterLt, FilterLte, FilterBetween, FilterIn, FilterNotIn, FilterIsNull},
	FilterBlindIndex:        {FilterEq, FilterIn, FilterIsNull},
	FilterUUIDList:          {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterStringList:        {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterIntList:           {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterFloatList:         {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterBoolList:          {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterDateTimeList:      {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterDateList:          {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterLocalDateTimeList: {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterDurationList:      {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
	FilterDecimalList:       {FilterContains, FilterOverlaps, FilterEq, FilterIsNull},
}

// FilterOps are the operations of a filter of kind, in the order its
// conditions are written; none for FilterNone.
func FilterOps(kind FilterKind) []string {
	return filterOps[kind]
}

// FilterConditions are a column's conditions for each operation, over the
// column as Qualify names it. Each holds one placeholder, $%d, the
// parameter's number, but In and NotIn, whose %s is its placeholders joined
// by ", ", and IsNull and IsNotNull, which hold none. Between is its two
// conditions, Gte then Lte.
type FilterConditions struct {
	Eq, Ne, Gt, Gte, Lt, Lte, ILike string
	In, NotIn                       string
	Contains, Overlaps, ListEq      string
	IsNull, IsNotNull               string
}

// FilterConditionsOf are the conditions of the column qualified, as
// Qualify writes it, from the clauses (PostgresClauses).
func FilterConditionsOf(qualified string) FilterConditions {
	c := PostgresClauses()
	on := func(clause string) string { return strings.Replace(clause, "%s", qualified, 1) }
	return FilterConditions{
		Eq:        on(c.Eq),
		Ne:        on(c.Ne),
		Gt:        on(c.Gt),
		Gte:       on(c.Gte),
		Lt:        on(c.Lt),
		Lte:       on(c.Lte),
		ILike:     on(c.ILike),
		In:        on(c.In),
		NotIn:     on(c.NoneOf),
		Contains:  on(c.ListContains),
		Overlaps:  on(c.ListOverlaps),
		ListEq:    on(c.ListEq),
		IsNull:    on(c.IsNull),
		IsNotNull: on(c.IsNotNull),
	}
}

// SearchCondition is the condition of one word of a search text (D62) on a
// table's search column, qualified: its pattern is the parameter.
func SearchCondition(qualified string) string {
	return strings.Replace(PostgresClauses().Search, "%s", qualified, 1)
}

// TableModel is a table as the ORMs read and write it.
type TableModel struct {
	// Type is the table type, Name its table, unquoted, and Quoted its
	// table as a statement names it.
	Type   string
	Name   string
	Quoted string

	// Key is the primary key's column, unquoted, and KeyField its field.
	Key      string
	KeyField string

	// Columns are the table's columns in the order every statement lists
	// them, the DDL's: its fields and the foreign keys of its to-one
	// relations in schema order, an added id first and _version last.
	Columns []ColumnModel

	// HasMany are the table's one-to-many relations, which hold no column.
	HasMany []RelationModel

	// ManyToMany are the table's many-to-many relations, whose pairs live in
	// a join table (<owner>_<target>) and hold no column on the table itself.
	ManyToMany []RelationModel

	// SoftDelete is a table with a deletedAt field, which a delete stamps
	// rather than removes; DeletedBy one whose delete also stamps deletedBy.
	SoftDelete bool
	DeletedBy  bool

	// LiveRoot is, on the table of a graph member's released rows (D139)
	// whose graph's root has a deletedAt field, the condition that keeps a
	// read to the rows of a live root: a row goes out of every read while
	// its root is soft-deleted, and comes back when the root is restored,
	// since the delete clears no row. Its statements' Live, LiveWhere and
	// LiveCondition hold it. Empty for every other table.
	LiveRoot string

	// Versioned is a @versioned table, and HasVersion one with the _version
	// column, @versioned or @optimistic. HistoryActor is the column a
	// versioned table's delete tombstone takes its actor in, or "".
	Versioned    bool
	HasVersion   bool
	HistoryActor string

	// Search is a table with search fields, whose filter holds a search
	// text over its search_text column, or a projection's view whose
	// filter holds one over its source's (D99). SearchColumn is that
	// column, qualified by its table.
	Search       bool
	SearchColumn string

	// SearchProbe is, on a view, the condition a search text makes: the
	// view's key in the keys of its source's rows of the WHERE %s, which
	// the words' conditions on SearchColumn write. Empty on a table, whose
	// words are each a condition of its own.
	SearchProbe string

	// UniqueKeys are the unique keys an upsert may be keyed by: the
	// primary key, each @unique field and each unique @index.
	UniqueKeys []UniqueKey

	// ReferencedBy are the to-one relations of other tables, and of this
	// one, that point at the table, sorted by filter name.
	ReferencedBy []Reference

	// ToOne are the table's to-one relations to the tables of its schema,
	// in column order, and ToMany its one-to-many relations, which a read
	// includes and a filter reaches through (D90, attachRelations).
	ToOne  []ToOne
	ToMany []ToMany

	// Fences are the table's @fenced counters, in the order declared, which
	// its statements advance (D119, FenceBumps); none for most tables.
	Fences []FenceModel

	// Checks are the @check declarations the database holds its rows to, in
	// the order declared; none for most tables.
	Checks []CheckModel

	// Audience is an @audience table's resolved columns, qualified by its
	// table, which a read compares its caller with (D156); on a projection
	// of one, its source's, which AudienceProbe holds the view to. Nil for
	// a table or view no audience holds.
	Audience *AudienceModel

	// Access names what the table is to the runtime's per-record access
	// (D156): AccessGrants for the @accessGrants table, AccessLog for the
	// @accessLog one, AccessRoles for the UserRole table of a schema with
	// grants, whose rows a grant's role names. Empty for every other.
	Access string

	// TenantScoped reports whether the table is row-level tenant-scoped (#923).
	// TenantColumn is ir.TenantIDColumn ("tenant_id") when TenantScoped is
	// true, and empty otherwise.
	TenantScoped bool
	TenantColumn string

	// AuditChain is set on @auditChain and chained @accessLog tables (#925).
	AuditChain *AuditChainModel

	// AppendOnlyAudit is true on @auditChain, chained @accessLog, and
	// decision receipt tables (#925): repositories omit mutating writes.
	AppendOnlyAudit bool

	// Materialized is true on a materialized projection view (#664), whose
	// repository exposes Refresh / refresh.
	Materialized bool

	// Moderation names what the table is to the composable moderation
	// runtime (#931): reports, restrictions, audit or escalations.
	Moderation string

	// TableOrder is the order a person sets the rows of a table that
	// composes Ordered in (#1316): within's column, when the use names
	// one, then the position's. A page that names no sort reads the rows
	// in it, then by the key (TableOrderSQL). Nil for every other table,
	// whose pages read in key order.
	TableOrder []OrderTerm
}

// AuditChainModel describes a hash-chained audit table for repository
// generators (ormgen, tsgen, rustgen) (#925).
type AuditChainModel struct {
	ScopeField    string
	ScopeColumn   string
	SigningKeyEnv string
	RetentionDays int
	IsAccessLog   bool
}

// ColumnModel is a column of a table.
type ColumnModel struct {
	// Field is the schema field the column stores, or "id" or "_version"
	// for a column the generator adds. For a relation it is the relation
	// field, "customer", whose column is customer_id.
	Field string
	// Name is the column, unquoted, Quoted as a statement names it and
	// Qualified with its table, as a condition names it.
	Name      string
	Quoted    string
	Qualified string

	// Def is the field, nil for an added column. Scalar is its scalar
	// definition when present, used to interpret the field's default.
	Def    *ir.FieldDef
	Scalar *ir.ScalarDef

	// Relation is the target type of a to-one relation, whose key the
	// column holds, and "" for any other column.
	Relation string
	// Link is the foreign key over the column, a to-one relation's or a plain
	// ID's (ForeignKey), whose Relation is ""; nil for a column with none.
	Link *Link

	Key           bool
	AutoGenerated bool
	// UUIDVersion is 7 for a column whose new values are version 7 UUIDs
	// (AutoGenerate<T, { version: 7 }>), 0 for any other.
	UUIDVersion int
	Required    bool
	Internal    bool
	Secret      bool
	// Encrypted is an Encrypted<T> field's column (D85, #661): its text is the
	// ciphertext's envelope, which the ORMs seal on write and open on read
	// under the row's key. EncryptedTypeTag is the v2 type tag (empty for v1
	// plain strings). BlindIndex names the companion `<col>_bidx` column when
	// @blindIndex is declared, enabling eq/in/isNull filters.
	Encrypted           bool
	EncryptedTypeTag    string
	BlindIndex          string
	BlindIndexQuoted    string
	BlindIndexQualified string
	// Audit is the audit field the column is (AuditCreatedAt, ...), or "".
	Audit string
	// Default is the schema's default of the field, nil without one.
	Default *string
	// EnumDefault is the schema default of a required, single enum field,
	// which an insert writes when the input leaves the field unset.
	EnumDefault string

	Class ColumnClass
	// Type is the column's type as the DDL writes it (ColumnType): JSONB
	// for a list of lists, a map and a @jsonField value (D83), a list its
	// element's type with []. Empty for a column the generator adds.
	Type string
	// JSONKind is the one kind of JSON value the column holds, "" for a
	// column of no or of any JSON value (JSONKindOf). JSON's null is no value
	// of a column that has one.
	JSONKind JSONKind
	// Filter is the kind of the column's filter: FilterNone for a column
	// the filter holds no condition on, deletedBy among them.
	Filter FilterKind
	// Sortable is a column FindPage orders by (D60, amended).
	Sortable bool
}

// EncryptedColumns are the table's Encrypted<T> columns, in column order
// (D85); none for most tables.
func (t *TableModel) EncryptedColumns() []ColumnModel {
	var out []ColumnModel
	for _, c := range t.Columns {
		if c.Encrypted {
			out = append(out, c)
		}
	}
	return out
}

// GeneratesKey reports whether the ORMs generate the key of a row a create
// leaves unset, rather than leave it to the database's default: a table
// with an Encrypted<T> column, whose ciphertext is bound to the row's key
// before the insert, and a UUID key (D85). Verification refuses any other
// key the database generates on such a table.
func (t *TableModel) GeneratesKey() bool {
	key := t.KeyColumn()
	return key != nil && key.Class.UUIDLike && len(t.EncryptedColumns()) > 0
}

// IsArray reports whether the column's field is a list.
func (c ColumnModel) IsArray() bool {
	return c.Def != nil && c.Def.TypeRef.IsArray
}

// IgnoresCase reports whether the column compares texts without their case:
// a CITEXT column, which is NOCASE on SQLite.
func (c ColumnModel) IgnoresCase() bool {
	return sqlTypeBase(c.SQLType()) == "CITEXT"
}

// IsIDList reports whether the column holds a list of ids: a list of a
// UUID-like scalar in a native array, which a row rule may name and holds
// the caller in where the list holds its id (#735).
func (c ColumnModel) IsIDList() bool {
	return c.IsArray() && c.Class.UUIDLike && c.Class.List && !c.Class.JSON && !c.Def.TypeRef.IsArrayOfArrays
}

// RelationModel is a one-to-many relation of a table.
type RelationModel struct {
	Field  string
	Target string
}

// UniqueKey is a key an upsert may be keyed by: Fields are its schema
// fields, Name them joined by ",", Columns its columns, and Conflict the
// conflict target of an upsert on it, "(sku)", or with the predicate of a
// partial index, "(product_id, author_id) WHERE deleted_at IS NULL", or
// over an expression index's expression, "((lower(email)))". Keep
// is the assignment of the update an upsert that sets nothing names, which
// its WHERE FALSE never runs: its first column set to itself, "email =
// account.email", never to the input's value, which a key over an
// expression may hold in another form.
type UniqueKey struct {
	Name     string
	Fields   []string
	Columns  []string
	Conflict string
	Keep     string

	// Expression is a unique @index with an expression among its keys, whose
	// rows an upsert cannot match to its inputs by their columns (D89).
	Expression bool
	// Several is a key of an expression and more: fields, or another
	// expression. Its statements over a batch are ExpressionSQL, ExprEval and
	// ExprRows, which Held does not hold, as it does those of a key over one
	// expression.
	Several bool
	// Rows reads the rows that hold the keys of the tuples %s, each of the
	// key's columns in order, among the rows the key's index holds: the
	// rows an upsert left as they were, which RETURNING leaves out: one
	// with OnlyIfChanged (D89) or whose update sets no field (D105). Empty
	// for an expression key.
	Rows string
	// Held reads the row that holds an expression key's value of one
	// input, among the rows the key's index holds: the index's keys over the
	// input's values of the columns they read, $1 on in their order, each
	// cast to its column's type, as the index evaluates them over the row's. It
	// is the row an upsert that sets no field leaves as it was and reads
	// back (D105). Empty for a key over columns, whose Rows reads it.
	Held string

	// SQLiteRows and SQLiteHeld are Rows and Held on SQLite (D116), where a
	// repository also reads by them, before an upsert, whether a row holds
	// the key, since its statement cannot say which rows it inserted.
	// SQLite reads a list of row values after IN as VALUES, and names the
	// columns of a row of parameters in a SELECT, with no cast: a value
	// there keeps the type it was bound with.
	SQLiteRows string
	SQLiteHeld string

	// ExpressionSQL is the unique @index's SQL expression (e.g. "lower(label)"),
	// or "" for a key over columns. An expression-key UpsertMany returns
	// CAST((ExpressionSQL) AS TEXT) beside UpsertInserted so returned rows
	// match inputs by evaluated key. Of a key of several parts it is a text
	// that holds each, and null when one of them is.
	ExpressionSQL string
	// ColumnTypes are the Postgres SQL types of Columns, in order, used to
	// cast parameters in batched VALUES tuples for expression-key lookups.
	ColumnTypes []string
	// ExprEval evaluates ExpressionSQL over a batch of VALUES tuples %s,
	// each "(ord, CAST($i AS T1), ...)", returning (_ss_ord, _upsert_key).
	// Empty for a key over columns.
	ExprEval string
	// ExprRows reads the rows holding an expression key's values of a batch of
	// VALUES tuples %s among the rows the key's index holds, returning the
	// table's columns followed by _ss_ord. Empty for a key over columns.
	ExprRows string

	// SQLiteExpressionSQL, SQLiteExprEval and SQLiteExprRows are
	// ExpressionSQL, ExprEval and ExprRows on SQLite, where %s holds
	// "(ord, ?i, ...)" tuples without Postgres casts.
	SQLiteExpressionSQL string
	SQLiteExprEval      string
	SQLiteExprRows      string
}

// SQLite is the key as a repository on SQLite reads it: Rows, Held,
// ExpressionSQL, ExprEval and ExprRows are their SQLite forms.
func (k UniqueKey) SQLite() UniqueKey {
	k.Rows, k.Held = k.SQLiteRows, k.SQLiteHeld
	k.ExpressionSQL, k.ExprEval, k.ExprRows = k.SQLiteExpressionSQL, k.SQLiteExprEval, k.SQLiteExprRows
	k.ColumnTypes = nil
	return k
}

// UniqueKeyBatch is what an upsert of many rows asks about a batch of them on
// a key of several parts (UniqueKey.Several), whose parts no runtime could
// take from Held: ExpressionSQL, ExprEval and ExprRows, and the types its
// tuples cast each value to, none on SQLite.
type UniqueKeyBatch struct {
	Key   string   `json:"key"`
	Eval  string   `json:"eval"`
	Rows  string   `json:"rows"`
	Types []string `json:"types,omitempty"`
}

// Batch is the key's batch, nil for a key over columns or one expression.
func (k UniqueKey) Batch() *UniqueKeyBatch {
	if !k.Several {
		return nil
	}
	batch := &UniqueKeyBatch{Key: k.ExpressionSQL, Eval: k.ExprEval, Rows: k.ExprRows}
	if tenant := len(k.ColumnTypes) - len(k.Fields); tenant >= 0 {
		batch.Types = k.ColumnTypes[tenant:]
	}
	return batch
}

// Reference is a to-one relation of another table, Source, through its
// field Field, whose column is Column, that points at a table: a filter of
// the table finds the rows such a row does, or does not, point at.
type Reference struct {
	// Filter is the filter's field: ReferencedBy, then Source, then the
	// field in Pascal case.
	Filter       string
	Source       string
	Field        string
	SourceTable  string
	SourceColumn string
	// SourceSoftDelete is a source table with deletedAt: a probe counts its
	// live rows alone unless it asks for deleted ones too. SourceDeletedAt
	// is its deletedAt column, quoted where it must be.
	SourceSoftDelete bool
	SourceDeletedAt  string
}

// TableTypes are the types of schema the ORMs keep tables of, sorted by
// name: those of role DBTable, but a @jsonField type, a base class (whose
// fields arrive on each subclass) and a type with no field.
func TableTypes(schema *ir.Schema) []*ir.TypeDef {
	bases := codegen.BaseTypeNames(schema)
	var defs []*ir.TypeDef
	for _, td := range schema.Types {
		if td.Role != ir.RoleDBTable || td.JsonField || bases[td.Name] || len(td.Fields) == 0 {
			continue
		}
		defs = append(defs, td)
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	return defs
}

// relationalTarget reports whether typeName names a table type of schema.
func relationalTarget(schema *ir.Schema, typeName string) bool {
	td := schema.Types[typeName]
	return td != nil && td.Role == ir.RoleDBTable && !td.JsonField
}

// EnumNames are the enums of schema and the enums it imports from the
// dependencies it names.
func EnumNames(schema *ir.Schema, dependencies map[string]*ir.Schema) map[string]bool {
	enums := make(map[string]bool, len(schema.Enums))
	for name := range schema.Enums {
		enums[name] = true
	}
	for _, imported := range schema.Imports {
		dependency := dependencies[importedSchema(imported.Package)]
		if dependency == nil {
			continue
		}
		for _, name := range imported.Types {
			if dependency.Enums[name] != nil {
				enums[name] = true
			}
		}
	}
	return enums
}

// UnionNames are the unions of schema and the unions it imports from the
// dependencies it names.
func UnionNames(schema *ir.Schema, dependencies map[string]*ir.Schema) map[string]bool {
	unions := make(map[string]bool, len(schema.Unions))
	for name := range schema.Unions {
		unions[name] = true
	}
	for _, imported := range schema.Imports {
		dependency := dependencies[importedSchema(imported.Package)]
		if dependency == nil {
			continue
		}
		for _, name := range imported.Types {
			if unions[name] || schema.Types[name] != nil || schema.Enums[name] != nil || schema.Scalars[name] != nil {
				continue
			}
			if dependency.Unions[name] != nil {
				unions[name] = true
			}
		}
	}
	return unions
}

// importedSchema is the schema an import's package names, its last segment.
func importedSchema(pkg string) string {
	if slash := strings.LastIndex(pkg, "/"); slash >= 0 {
		return pkg[slash+1:]
	}
	return pkg
}

// TablesOf models every table of schema (TableTypes), in that order, its
// imported enums and unions read from dependencies.
func TablesOf(schema *ir.Schema, dependencies map[string]*ir.Schema) ([]TableModel, error) {
	tables, refused := tablesOf(schema, dependencies, true)
	// It stops at the first table it cannot model, so refused holds one.
	for _, name := range slices.Sorted(maps.Keys(refused)) {
		return nil, refused[name]
	}
	return tables, nil
}

// TablesModelled models each table of schema that can be modelled, as
// TablesOf does, and gives, by its type, why each other one cannot. A
// reference or relation to a table that cannot be modelled is left out of
// the models that hold one. It is for a reader of one table's columns in a
// schema another table of which is refused (an index that names no column
// of its own), which the build reports for that table alone: TablesOf
// models no table of such a schema.
func TablesModelled(schema *ir.Schema, dependencies map[string]*ir.Schema) ([]TableModel, map[string]error) {
	return tablesOf(schema, dependencies, false)
}

// tablesOf models schema's tables, and gives why each it cannot model
// cannot, stopping at the first when first is true.
func tablesOf(schema *ir.Schema, dependencies map[string]*ir.Schema, first bool) ([]TableModel, map[string]error) {
	scalars := ScalarClasses(schema)
	sqlTypes := ScalarSQLTypes(schema)
	enums := EnumNames(schema, dependencies)
	unions := UnionNames(schema, dependencies)
	var tables []TableModel
	refused := map[string]error{}
	for _, td := range TableTypes(schema) {
		table, err := tableOf(td, schema, sqlTypes, scalars, enums, unions)
		if err != nil {
			refused[td.Name] = fmt.Errorf("table %s: %w", td.Name, err)
			if first {
				return nil, refused
			}
			continue
		}
		tables = append(tables, table)
	}
	attachLiveRoots(schema, tables)
	attachReferences(tables)
	attachRelations(tables)
	grants := schema.AccessGrantsTable() != nil
	for i := range tables {
		td := schema.Types[tables[i].Type]
		switch {
		case td == nil:
		case td.Audience != nil:
			tables[i].Audience = AudienceOf(td)
			if err := audienceWrites(tables[i].Audience, &tables[i], td); err != nil {
				refused[td.Name] = fmt.Errorf("table %s: %w", td.Name, err)
				if first {
					return nil, refused
				}
				continue
			}
			if td.Audience.Queue != "" && td.Audience.InheritFrom != "" {
				var parent TableModel
				for _, fd := range td.Fields {
					if fd != nil && fd.Name == td.Audience.InheritFrom && fd.IsRelation() {
						for j := range tables {
							if tables[j].Type == fd.Relation.Type {
								parent = tables[j]
							}
						}
					}
				}
				resolve, err := AudienceResolveSQL(tables[i], parent, td.Audience.InheritFrom)
				if err == nil {
					tables[i].Audience.SQLiteResolve, err = AudienceResolveSQLiteSQL(tables[i], parent, td.Audience.InheritFrom)
				}
				if err != nil {
					refused[td.Name] = fmt.Errorf("table %s: %w", td.Name, err)
					if first {
						return nil, refused
					}
					continue
				}
				tables[i].Audience.Resolve = resolve
			}
		case td.AccessGrants != nil:
			tables[i].Access = AccessGrants
		case td.AccessLog != nil:
			tables[i].Access = AccessLog
		case td.TeamMembers != nil:
			tables[i].Access = AccessTeamMembers
		case td.UserRole != nil && grants:
			tables[i].Access = AccessRoles
		}
		if td != nil {
			tables[i].AppendOnlyAudit = td.IsAppendOnlyAudit()
			if cfg := td.EffectiveAuditChain(); cfg != nil {
				scopeCol := ""
				if cfg.ScopeField != "" {
					if td.TenantScoped && cfg.ScopeField == ir.TenantIDField {
						scopeCol = ir.TenantIDColumn
					} else {
						for _, col := range tables[i].Columns {
							if col.Field == cfg.ScopeField || (col.Relation != "" && col.Field+"Id" == cfg.ScopeField) {
								scopeCol = col.Name
								break
							}
						}
					}
				}
				tables[i].AuditChain = &AuditChainModel{
					ScopeField:    cfg.ScopeField,
					ScopeColumn:   scopeCol,
					SigningKeyEnv: cfg.SigningKeyEnv,
					RetentionDays: cfg.RetentionDays,
					IsAccessLog:   td.AccessLog != nil && td.AccessLog.Chained,
				}
			}
			if td.Moderation != nil {
				tables[i].Moderation = td.Moderation.Part
			}
		}
	}
	return tables, refused
}

// attachLiveRoots gives each table of a graph member's released rows
// (D139) whose graph's root is soft-deletable its LiveRoot: the root's
// live row, by the table's relation to the root, in a subquery that names
// the root by an alias of its own, so a filter through the relation, which
// names the root by its table, reads its own rows beside it. The rows of a
// soft-deleted root stay in the table: a read leaves them out, and a
// restore of the root sees them again.
func attachLiveRoots(schema *ir.Schema, tables []TableModel) {
	byType := make(map[string]*TableModel, len(tables))
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	for i := range tables {
		table := &tables[i]
		td := schema.Types[table.Type]
		if td == nil || td.ReleasedOf == "" {
			continue
		}
		member := schema.Types[td.ReleasedOf]
		if member == nil || member.GraphMember == nil {
			continue
		}
		root := byType[member.GraphMember.Graph]
		if root == nil || !root.SoftDelete {
			continue
		}
		for _, c := range table.Columns {
			if c.Relation != root.Type {
				continue
			}
			const alias = "live_root"
			table.LiveRoot = "EXISTS (SELECT 1 FROM " + root.Quoted + " AS " + alias +
				" WHERE " + alias + "." + QuoteIdentifier(root.Key) + " = " + c.Qualified +
				" AND " + alias + "." + root.AuditQuoted(AuditDeletedAt) + " IS NULL)"
			break
		}
	}
}

// What a table is to the runtime's per-record access (TableModel.Access,
// D156).
const (
	AccessGrants = "grants"
	AccessLog    = "log"
	AccessRoles  = "roles"
)

// AudienceModel is what a read of an @audience table compares its caller
// with (D156): the row's resolved audience and agent access, each a column
// qualified by its table, and on a projection of one, Probe, the view's key
// in the keys of its source's rows of the WHERE %s, which the audience's
// condition on the source's columns writes.
type AudienceModel struct {
	Effective string
	Agents    string
	Probe     string

	// Members is a table whose @audience says public: true or names the
	// share links (#1360, ir.AudienceDef.Members): ir.MembersPrincipal among
	// a resolved column's ids is there everyone, so a caller who is a member
	// reads it with that id among their own. Public is one whose rows may be
	// public, a null resolved column, and Links one whose rows a share link
	// may open. A view has its source's.
	Members, Public, Links bool

	// Resolve is the statement that resolves again a batch of the table's
	// rows that inherit from one parent, on a table whose @audience names
	// a queue (#734), on Postgres; empty for any other table and for a
	// view. Its parameters are the parent's key as text ($1), the last key
	// of the batch before as text, or null for the first ($2), and the
	// batch's size ($3). It updates each row of the batch with no change,
	// so the row's own trigger resolves it from the parent, in key order,
	// and answers one row: how many it resolved (resolved, a bigint) and
	// the batch's last key as text (last), null once none is left.
	Resolve string

	// SQLiteResolve is Resolve on SQLite (#734), whose parameters are ?1,
	// ?2 and ?3. SQLite has no UPDATE in a WITH, so it is the UPDATE of the
	// batch, whose RETURNING answers a row for each row it resolved, every
	// one the same: resolved and last of the whole batch, as Resolve's one
	// row; none once no row is left. A repository on SQLite carries it as
	// its Resolve.
	SQLiteResolve string

	// Parent is the to-one relation a table's audience is inherited
	// through, nil without one and on a view: a create under a row, and an
	// update that moves a row under another, needs the caller to be able to
	// write that row.
	Parent *AudienceParent

	// Levels are the levels of a table whose @audience lists some (#1324),
	// in order, read first, whose column is Effective; none on any other
	// table and on a view, which is only read.
	Levels []AudienceLevel

	// Sharing is who may change whom a row is shared with, on a table with
	// Levels; nil on any other.
	Sharing *AudienceSharing
}

// AudienceParent is the relation an @audience table inherits through: the
// relation's field, the member its key is written as (folderId), the
// quoted column that holds it, and the table it names, by type.
type AudienceParent struct {
	Field, Member, Column, Type string
}

// AudienceLevel is one level of an @audience table (#1324): its name, and
// the resolved column of the principals who hold it, qualified.
type AudienceLevel struct {
	Name, Effective string
}

// AudienceSharing is who may change whom a row of a table with levels is
// shared with (#1324): the owner, whose column Owner is, qualified, and a
// caller who holds Permission, if the @audience names one. Members are the
// members that say it, by their names in a write, the owner's among them
// when a write may set it: an editor who could name another owner could
// share the row.
type AudienceSharing struct {
	Owner, Permission string
	Members           []string
}

// audienceResolveColumns are the columns a Resolve statement of table,
// whose @audience inherits from the relation inheritFrom to parent, reads:
// table's key, its foreign key to parent, its audience, and parent's key.
func audienceResolveColumns(table, parent TableModel, inheritFrom string) (key, fk, audience, parentKey *ColumnModel, err error) {
	for i := range table.Columns {
		c := &table.Columns[i]
		switch {
		case c.Key && key == nil:
			key = c
		case c.Field == inheritFrom && c.Relation != "":
			fk = c
		case c.Field == ir.AudienceField:
			audience = c
		}
	}
	parentKey = parent.KeyColumn()
	if key == nil || fk == nil || audience == nil || parentKey == nil {
		return nil, nil, nil, nil, fmt.Errorf("@audience on %s: table %s has no key, no column of inheritFrom %s or no audience column, or %s has no key", table.Type, table.Name, inheritFrom, parent.Type)
	}
	return key, fk, audience, parentKey, nil
}

// AudienceResolveSQL is the Resolve statement of table, whose @audience
// inherits from the relation inheritFrom to parent.
func AudienceResolveSQL(table, parent TableModel, inheritFrom string) (string, error) {
	key, fk, audience, parentKey, err := audienceResolveColumns(table, parent, inheritFrom)
	if err != nil {
		return "", err
	}
	// The foreign key holds the parent's key, of its type.
	of := *fk
	of.Type = parentKey.Type
	// cast is the column and a text parameter compared with it: the
	// parameter as the column's type, or both as text where the column's
	// type is the generator's.
	cast := func(c *ColumnModel, param string) (string, string) {
		if c.Type == "" {
			return c.Quoted + "::text", param
		}
		return c.Quoted, param + "::" + strings.ToLower(c.Type)
	}
	k, after := cast(key, "$2::text")
	p, parentParam := cast(&of, "$1::text")
	return fmt.Sprintf("WITH next AS (SELECT %s AS k FROM %s WHERE %s = %s AND %s = 'inherit' AND ($2::text IS NULL OR %s > %s) ORDER BY 1 LIMIT $3), "+
		"resolved AS (UPDATE %s SET %s = %s WHERE %s IN (SELECT k FROM next) RETURNING %s AS k) "+
		"SELECT (SELECT count(*) FROM resolved) AS resolved, (SELECT k::text FROM resolved ORDER BY k DESC LIMIT 1) AS last",
		k, table.Quoted, p, parentParam, audience.Quoted, k, after,
		table.Quoted, audience.Quoted, audience.Quoted, k, k), nil
}

// AudienceResolveSQLiteSQL is the SQLiteResolve statement of table, whose
// @audience inherits from the relation inheritFrom to parent. A parameter
// compared with a column takes the column's affinity, so a key SQLite
// holds as its text or as a number compares as the column holds it, and
// the batch's last key is the key's text (CAST ... AS TEXT), as the
// cascade's enqueue writes the parent's. RETURNING's subqueries read the
// batch the UPDATE resolves, which it leaves as it was: it changes no
// audience.
func AudienceResolveSQLiteSQL(table, parent TableModel, inheritFrom string) (string, error) {
	key, fk, audience, _, err := audienceResolveColumns(table, parent, inheritFrom)
	if err != nil {
		return "", err
	}
	k := key.Quoted
	return fmt.Sprintf("WITH next AS (SELECT %s AS k FROM %s WHERE %s = ?1 AND %s = 'inherit' AND (?2 IS NULL OR %s > ?2) ORDER BY 1 LIMIT ?3) "+
		"UPDATE %s SET %s = %s WHERE %s IN (SELECT k FROM next) "+
		"RETURNING (SELECT count(*) FROM next) AS resolved, (SELECT CAST(k AS TEXT) FROM next ORDER BY k DESC LIMIT 1) AS last",
		k, table.Quoted, fk.Quoted, audience.Quoted, k,
		table.Quoted, audience.Quoted, audience.Quoted, k), nil
}

// AudienceOf is the audience model of td, an @audience table.
func AudienceOf(td *ir.TypeDef) *AudienceModel {
	table := TableName(td)
	return &AudienceModel{
		Effective: Qualify(table, codegen.ToSnakeCase(ir.EffectiveAudienceField)),
		Agents:    Qualify(table, codegen.ToSnakeCase(ir.EffectiveAgentsField)),
		Members:   td.Audience != nil && td.Audience.Members(),
		Public:    td.Audience != nil && td.Audience.Public,
		Links:     td.Audience != nil && td.Audience.Links != "",
	}
}

// audienceWrites fills model, the audience of the table td, with what holds
// a write of it: its parent, and its levels and who shares a row (#1324).
func audienceWrites(model *AudienceModel, table *TableModel, td *ir.TypeDef) error {
	member := func(c *ColumnModel) string {
		if c.Relation != "" {
			return c.Field + "Id"
		}
		return c.Field
	}
	column := func(field string) (*ColumnModel, error) {
		for i := range table.Columns {
			if c := &table.Columns[i]; c.Field == field || member(c) == field {
				return c, nil
			}
		}
		return nil, fmt.Errorf("@audience names %s, which has no column", field)
	}
	if from := td.Audience.InheritFrom; from != "" {
		c, err := column(from)
		if err != nil {
			return err
		}
		model.Parent = &AudienceParent{Field: c.Field, Member: member(c), Column: c.Quoted, Type: c.Relation}
	}
	if len(td.Audience.Levels) == 0 {
		return nil
	}
	for _, name := range td.Audience.Levels {
		c, err := column(ir.EffectiveField(name))
		if err != nil {
			return err
		}
		model.Levels = append(model.Levels, AudienceLevel{Name: name, Effective: c.Qualified})
	}
	model.Sharing = &AudienceSharing{Permission: td.Audience.SharePermission, Members: td.Audience.SharingFields()}
	owner := td.Audience.Owner
	if owner == "" {
		owner = AuditCreatedBy
	}
	c, err := column(owner)
	if err != nil {
		return err
	}
	model.Sharing.Owner = c.Qualified
	if c.Audit == "" {
		model.Sharing.Members = append(model.Sharing.Members, member(c))
	}
	return nil
}

func tableOf(td *ir.TypeDef, schema *ir.Schema, sqlTypes map[string]string, scalars map[string]ScalarClass, enums, unions map[string]bool) (TableModel, error) {
	name := TableName(td)
	table := TableModel{
		Type:         td.Name,
		Name:         name,
		Quoted:       QuoteIdentifier(name),
		Versioned:    td.Versioned,
		HasVersion:   td.Versioned || td.Optimistic,
		TenantScoped: td.TenantScoped,
	}
	if td.TenantScoped {
		table.TenantColumn = ir.TenantIDColumn
	}
	for _, f := range td.Fields {
		switch f.Name {
		case AuditDeletedAt:
			table.SoftDelete = true
		case AuditDeletedBy:
			table.DeletedBy = true
		}
	}
	for _, f := range td.Fields {
		ref := f.TypeRef
		if !f.JsonField && !ref.IsMap && relationalTarget(schema, ref.Name) {
			if ref.IsArrayOfArrays {
				return table, fmt.Errorf("field %s.%s is an array of arrays of table type %s, which cannot be a relation; store a list of lists of its keys or of a @jsonField type", td.Name, f.Name, ref.Name)
			}
			if ref.IsArray && f.ManyToMany {
				table.ManyToMany = append(table.ManyToMany, RelationModel{Field: f.Name, Target: ref.Name})
				continue
			}
			if ref.IsArray && !f.HasMany {
				return table, fmt.Errorf("field %s.%s is a list of table type %s but lacks @hasMany or @manyToMany", td.Name, f.Name, ref.Name)
			}
			if ref.IsArray {
				table.HasMany = append(table.HasMany, RelationModel{Field: f.Name, Target: ref.Name})
				continue
			}
			column := ForeignKeyColumn(f)
			fkClass := ColumnClass{UUIDLike: true, SQLType: "UUID"}
			fkFilter := FilterUUID
			if targetTD := schema.Types[ref.Name]; targetTD != nil {
				for _, tf := range targetTD.Fields {
					if tf != nil && tf.Key {
						kScalar, isKScalar := scalars[tf.TypeRef.Name]
						_, kLocalEnum := schema.Enums[tf.TypeRef.Name]
						classified := ClassifyColumn(tf, schema, kScalar, isKScalar, kLocalEnum || enums[tf.TypeRef.Name], unions[tf.TypeRef.Name])
						classified.SQLType = ElementType(tf.TypeRef.Name, sqlTypes)
						if fk := classified.FilterKind(false); fk != FilterNone {
							fkClass = classified
							fkFilter = fk
						}
						break
					}
				}
			}
			table.Columns = append(table.Columns, ColumnModel{
				Field:     f.Name,
				Name:      column,
				Quoted:    QuoteIdentifier(column),
				Qualified: Qualify(name, column),
				Def:       f,
				Relation:  ref.Name,
				Link:      linkOf(f),
				Required:  f.Required,
				Class:     fkClass,
				Filter:    fkFilter,
			})
			continue
		}
		scalar, isScalar := scalars[ref.Name]
		_, localEnum := schema.Enums[ref.Name]
		class := ClassifyColumn(f, schema, scalar, isScalar, localEnum || enums[ref.Name], unions[ref.Name])
		class.SQLType = ElementType(ref.Name, sqlTypes)
		column := ColumnName(f)
		c := ColumnModel{
			Field:         f.Name,
			Name:          column,
			Quoted:        QuoteIdentifier(column),
			Qualified:     Qualify(name, column),
			Def:           f,
			Scalar:        schema.Scalars[ref.Name],
			Link:          linkOf(f),
			Key:           f.Key,
			AutoGenerated: f.AutoGenerated,
			UUIDVersion:   f.UUIDVersion,
			Required:      f.Required,
			Internal:      f.InternalMetadata,
			Secret:        f.Secret || f.EncryptedAtRest,
			Encrypted:     f.EncryptedAtRest,
			Default:       f.Default,
			Class:         class,
			Type:          ColumnType(schema, f, sqlTypes),
		}
		c.JSONKind = JSONKindOf(f, c.Type, scalar.Traits.StructuredJSON, isScalar, class.Enum || class.Union)
		if AuditField(f.Name) {
			c.Audit = f.Name
		}
		if class.Enum && f.Required && !ref.IsArray && f.Default != nil {
			c.EnumDefault = *f.Default
		}
		// deletedAt is filtered by as any time that may be null is (#1049):
		// a read leaves deleted rows out unless includeDeleted says
		// otherwise, and with it the filter tells the deleted rows from the
		// live ones, or keeps those deleted in a range. deletedBy keeps no
		// filter. Who created a row and who last wrote it are filtered by as
		// any id is (D108).
		if c.Encrypted {
			c.EncryptedTypeTag = EncryptedTypeTag(ref)
			if f.BlindIndex {
				bidx := BlindIndexColumn(column)
				c.BlindIndex = bidx
				c.BlindIndexQuoted = QuoteIdentifier(bidx)
				c.BlindIndexQualified = Qualify(name, bidx)
				c.Filter = FilterBlindIndex
			}
		} else if c.Audit != AuditDeletedBy {
			c.Filter = class.FilterKind(ref.IsArray)
		}
		c.Sortable = c.Key || sortableColumn(c, ir.SortValue(schema, ref))
		if f.SearchField {
			table.Search, table.SearchColumn = true, Qualify(name, SearchTextColumn)
		}
		if f.Key {
			table.Key, table.KeyField = column, f.Name
		}
		table.Columns = append(table.Columns, c)
	}
	if table.Key == "" {
		id := ColumnModel{
			Field:         "id",
			Name:          "id",
			Quoted:        QuoteIdentifier("id"),
			Qualified:     Qualify(name, "id"),
			Key:           true,
			AutoGenerated: true,
			Required:      true,
			Class:         ColumnClass{UUIDLike: true, Scalar: true, SQLType: "UUID"},
			Filter:        FilterUUID,
			Sortable:      true,
		}
		table.Columns = append([]ColumnModel{id}, table.Columns...)
		table.Key, table.KeyField = "id", "id"
	}
	if table.HasVersion && table.Column(VersionColumn) == nil {
		table.Columns = append(table.Columns, ColumnModel{
			Field:         VersionColumn,
			Name:          VersionColumn,
			Quoted:        QuoteIdentifier(VersionColumn),
			Qualified:     Qualify(name, VersionColumn),
			AutoGenerated: true,
			Required:      true,
			Internal:      true,
			Class:         ColumnClass{IntLike: true, SQLType: "BIGINT"},
			Filter:        FilterInt,
		})
	}
	if table.Versioned {
		table.HistoryActor = VersionedHistory(td, func(column string) bool { return table.Column(column) != nil }).Actor
	}
	keys, err := uniqueKeys(td, &table)
	if err != nil {
		return table, err
	}
	table.UniqueKeys = keys
	if table.Checks, err = checksOf(td, &table); err != nil {
		return table, err
	}
	if table.Fences, err = fencesOf(td, &table); err != nil {
		return table, err
	}
	table.TableOrder = tableOrderOf(td, &table)
	return table, nil
}

// sortableColumn reports whether FindPage orders a table's rows by a
// column other than the key (D60, amended): sortValue is ir.SortValue of
// its type, one value of text, a time or a number. The column must also
// hold it alone, be no enum, boolean, JSON or point, and be the table's own
// data: no internal metadata, no audit field but createdAt and updatedAt,
// and no @secret, whose values an order would reveal. A column that may be
// null is one (D112): its nulls come last in either direction
// (TableStatements.PageAfterNulls).
func sortableColumn(c ColumnModel, sortValue bool) bool {
	cl := c.Class
	if c.Relation != "" || !sortValue || c.IsArray() || (c.Def != nil && c.Def.TypeRef.IsMap) || cl.Union || cl.JSON || cl.JSONLike {
		return false
	}
	return !cl.Enum && !cl.BoolLike && !cl.Point && !c.Secret && !c.Internal &&
		(c.Audit == "" || c.Audit == AuditCreatedAt || c.Audit == AuditUpdatedAt)
}

// VectorColumns are the table's single vector(n) columns (ColumnClass.Vector
// without List), in column order: the fields nearest finds neighbours by (D84).
func (t *TableModel) VectorColumns() []ColumnModel {
	var out []ColumnModel
	for _, c := range t.Columns {
		if c.Class.Vector && !c.IsArray() {
			out = append(out, c)
		}
	}
	return out
}

// Column returns the column named name, or nil.
func (t *TableModel) Column(name string) *ColumnModel {
	for i := range t.Columns {
		if t.Columns[i].Name == name {
			return &t.Columns[i]
		}
	}
	return nil
}

// AuditQuoted is the column of the audit field name as a statement names
// it: the table's, as @column names it (D85), else the field's name in
// snake case.
func (t *TableModel) AuditQuoted(name string) string {
	if c := t.AuditColumn(name); c != nil {
		return c.Quoted
	}
	return QuoteIdentifier(ColumnNameOf(name))
}

// KeyColumn returns the primary key's column.
func (t *TableModel) KeyColumn() *ColumnModel {
	return t.Column(t.Key)
}

// AuditColumn returns the column of the audit field name, or nil.
func (t *TableModel) AuditColumn(name string) *ColumnModel {
	for i := range t.Columns {
		if t.Columns[i].Audit == name {
			return &t.Columns[i]
		}
	}
	return nil
}

// SortColumns are the columns FindPage orders by: the key first, then each
// sortable column in order.
func (t *TableModel) SortColumns() []ColumnModel {
	var out []ColumnModel
	for _, c := range t.Columns {
		if c.Key {
			out = append([]ColumnModel{c}, out...)
		} else if c.Sortable {
			out = append(out, c)
		}
	}
	return out
}

// columnOfKey is the column an @index key names: its field's column, or the
// foreign key of a to-one relation field (IndexKeyMatches).
func (t *TableModel) columnOfKey(key string) *ColumnModel {
	for i := range t.Columns {
		if t.Columns[i].Field == key || IndexKeyMatches(key, t.Columns[i].Name) {
			return &t.Columns[i]
		}
	}
	return nil
}

// uniqueKeys are the table's unique keys: its primary key, each @unique
// field and each unique @index, in that order, a set of fields once.
func uniqueKeys(td *ir.TypeDef, table *TableModel) ([]UniqueKey, error) {
	var keys []UniqueKey
	seen := map[string]bool{}
	// idx is the unique @index a key is, nil for the primary key and a
	// @unique field.
	add := func(fields []string, idx *ir.IndexDef) error {
		key := UniqueKey{Name: strings.Join(fields, ","), Fields: fields}
		if seen[key.Name] {
			return nil
		}
		seen[key.Name] = true
		deletedAt := false
		var casts, named []string
		var exprQuoted []string
		for _, field := range fields {
			column := table.columnOfKey(field)
			if column == nil {
				return fmt.Errorf("unique key %q names no column of table %s", key.Name, table.Name)
			}
			key.Columns = append(key.Columns, column.Name)
			key.ColumnTypes = append(key.ColumnTypes, column.SQLType())
			exprQuoted = append(exprQuoted, QuoteIdentifier(column.Name))
			deletedAt = deletedAt || column.Audit == AuditDeletedAt
			casts = append(casts, fmt.Sprintf("CAST($%d AS %s)", len(casts)+1, column.SQLType()))
			named = append(named, fmt.Sprintf("?%d AS %s", len(named)+1, QuoteIdentifier(column.Name)))
		}
		if table.TenantScoped && (len(key.Columns) == 0 || key.Columns[0] != ir.TenantIDColumn) {
			key.Columns = append([]string{ir.TenantIDColumn}, key.Columns...)
			key.ColumnTypes = append([]string{"UUID"}, key.ColumnTypes...)
		}
		quoted := make([]string, len(key.Columns))
		for i, column := range key.Columns {
			quoted[i] = QuoteIdentifier(column)
		}
		// The conflict target infers the index sqlgen writes: over its
		// expression, when it has one (D83), and naming its predicate, the
		// @index's where and, on a soft-deletable table, the live rows
		// alone (IndexPredicate). On a @tenantScoped table (#923), tenant_id
		// leads the conflict target so ON CONFLICT matches the tenant-scoped
		// unique constraint or index.
		key.Conflict = "(" + strings.Join(quoted, ", ") + ")"
		key.Rows = "SELECT " + table.columnList() + " FROM " + table.Quoted + " WHERE " + key.Conflict + " IN (%s)"
		key.SQLiteRows = "SELECT " + table.columnList() + " FROM " + table.Quoted + " WHERE " + key.Conflict + " IN (VALUES %s)"
		if idx != nil {
			if _, all := idx.FieldKeys(); !all {
				table.expressionKey(&key, idx, casts, named, exprQuoted)
			}
			live := ""
			if table.SoftDelete && !deletedAt && !idx.IncludeDeleted {
				live = table.AuditQuoted(AuditDeletedAt) + " IS NULL"
			}
			if predicate := IndexPredicate(idx.Where, live); predicate != "" {
				key.Conflict += " WHERE " + predicate
				if key.Rows != "" {
					key.Rows += " AND (" + predicate + ")"
				}
				if key.Held != "" {
					key.Held += " AND (" + predicate + ")"
				}
				if key.SQLiteRows != "" {
					key.SQLiteRows += " AND (" + predicate + ")"
				}
				if key.SQLiteHeld != "" {
					key.SQLiteHeld += " AND (" + predicate + ")"
				}
				if key.ExprRows != "" {
					key.ExprRows += " AND (" + predicate + ")"
				}
				if key.SQLiteExprRows != "" {
					key.SQLiteExprRows += " AND (" + predicate + ")"
				}
			}
		}
		// keep sets the held row's first column to its own value, not the
		// input's: over an expression the two may differ, as 'K1' conflicts
		// with 'k1' under lower(code). An upsert's WHERE FALSE never runs
		// it, but ON CONFLICT DO UPDATE, which locks the row, needs a SET.
		firstCol := table.columnOfKey(fields[0])
		key.Keep = firstCol.Quoted + " = " + firstCol.Qualified
		keys = append(keys, key)
		return nil
	}
	if err := add([]string{table.KeyField}, nil); err != nil {
		return nil, err
	}
	for _, f := range td.Fields {
		if f.Unique && !f.Key {
			if err := add([]string{f.Name}, nil); err != nil {
				return nil, err
			}
		}
	}
	for i := range td.Indexes {
		// An index whose keys read no field has none an upsert could name.
		if idx := &td.Indexes[i]; idx.Unique && len(idx.Reads()) > 0 {
			if err := add(idx.Reads(), idx); err != nil {
				return nil, err
			}
		}
	}
	return keys, nil
}

// indexElements are the keys of an index of the table as its CREATE INDEX
// and a conflict target name them, without an operator class or a direction:
// a field's column, and an expression in parentheses.
func (t *TableModel) indexElements(idx *ir.IndexDef) []string {
	elements := make([]string, len(idx.Keys))
	for i, key := range idx.Keys {
		if key.Expression != "" {
			elements[i] = "(" + key.Expression + ")"
		} else if column := t.columnOfKey(key.Field); column != nil {
			elements[i] = QuoteIdentifier(column.Name)
		}
	}
	return elements
}

// expressionKey writes the statements of the unique key of an index that has
// an expression among its keys. Each evaluates the keys over a row of an
// input's values, under the table's name and theirs: casts are its
// parameters on Postgres, named those on SQLite, and quoted the columns.
func (t *TableModel) expressionKey(key *UniqueKey, idx *ir.IndexDef, casts, named, quoted []string) {
	elements := t.indexElements(idx)
	target := elements
	if t.TenantScoped && elements[0] != QuoteIdentifier(ir.TenantIDColumn) {
		target = append([]string{QuoteIdentifier(ir.TenantIDColumn)}, elements...)
	}
	key.Conflict = "(" + strings.Join(target, ", ") + ")"
	key.Expression, key.Several = true, len(elements) > 1 || idx.NullsNotDistinct
	key.Rows, key.SQLiteRows = "", ""
	key.ExpressionSQL, key.SQLiteExpressionSQL = idx.Keys[0].Expression, idx.Keys[0].Expression
	parts, names := elements[0], []string{"_ss_key"}
	if key.Several {
		key.ExpressionSQL, key.SQLiteExpressionSQL = t.keyTexts(idx, elements)
		parts, names = "("+strings.Join(elements, ", ")+")", make([]string, len(elements))
		for i := range elements {
			names[i] = fmt.Sprintf("_ss_key%d", i+1)
		}
	}

	evaluated := make([]string, len(elements))
	for i, element := range elements {
		evaluated[i] = element + " AS " + names[i]
	}
	// same holds a row's keys to those of an input's row, _ss_eval.
	same := func(equal string) string {
		terms := make([]string, len(elements))
		for i, element := range elements {
			terms[i] = element + equal + "_ss_eval." + names[i]
		}
		return strings.Join(terms, " AND ")
	}
	equal, sqliteEqual := " = ", " = "
	held := "SELECT " + t.columnList() + " FROM " + t.Quoted + " WHERE "
	input := "(VALUES (" + strings.Join(casts, ", ") + ")) AS " + t.Quoted + " (" + strings.Join(quoted, ", ") + ")"
	sqliteInput := "(SELECT " + strings.Join(named, ", ") + ") AS " + t.Quoted
	if idx.NullsNotDistinct {
		// Two empty values are one key here, and = says nothing of them.
		equal, sqliteEqual = " IS NOT DISTINCT FROM ", " IS "
		of := "EXISTS (SELECT 1 FROM (SELECT " + strings.Join(evaluated, ", ") + " FROM "
		key.Held = held + of + input + ") AS _ss_eval WHERE " + same(equal) + ")"
		key.SQLiteHeld = held + of + sqliteInput + ") AS _ss_eval WHERE " + same(sqliteEqual) + ")"
	} else {
		of := parts + " = (SELECT " + strings.Join(elements, ", ") + " FROM "
		key.Held, key.SQLiteHeld = held+of+input+")", held+of+sqliteInput+")"
	}

	// Batched expression evaluation and lookup by ordinality for UpsertMany
	// on an expression key (D105).
	batch := func(text, from, equal string) (eval, rows string) {
		return "SELECT _ss_ord, CAST((" + text + ") AS TEXT) AS _upsert_key FROM " + from,
			"WITH _ss_eval AS (SELECT _ss_ord, " + strings.Join(evaluated, ", ") + " FROM " + from + ") SELECT " + t.qualifiedColumnList() +
				", _ss_eval._ss_ord FROM _ss_eval JOIN " + t.Quoted + " ON " + same(equal)
	}
	key.ExprEval, key.ExprRows = batch(key.ExpressionSQL, "(VALUES %s) AS "+t.Quoted+" (_ss_ord, "+strings.Join(quoted, ", ")+")", equal)
	columns := []string{"column1 AS _ss_ord"}
	for i, column := range quoted {
		columns = append(columns, fmt.Sprintf("column%d AS %s", i+2, column))
	}
	key.SQLiteExprEval, key.SQLiteExprRows = batch(key.SQLiteExpressionSQL, "(SELECT "+strings.Join(columns, ", ")+" FROM (VALUES %s)) AS "+t.Quoted, sqliteEqual)
}

// keyTexts are the expressions, on Postgres and on SQLite, of a text that
// holds a row's value of every key of an index, whatever the values hold,
// and is null when one of them is: such a row conflicts with none, but for an
// index that holds two nulls for one value. A column that ignores case is held
// in lower case.
func (t *TableModel) keyTexts(idx *ir.IndexDef, elements []string) (postgres, sqlite string) {
	values, present, quoted := slices.Clone(elements), make([]string, len(elements)), make([]string, len(elements))
	for i, key := range idx.Keys {
		if column := t.columnOfKey(key.Field); key.Expression == "" && column != nil && column.IgnoresCase() {
			values[i] = "lower(CAST(" + values[i] + " AS text))"
		}
		present[i] = elements[i] + " IS NOT NULL"
		quoted[i] = "quote(" + values[i] + ")"
	}
	postgres, sqlite = "CAST(ROW("+strings.Join(values, ", ")+") AS text)", strings.Join(quoted, " || ',' || ")
	if idx.NullsNotDistinct {
		return postgres, sqlite
	}
	when := "CASE WHEN " + strings.Join(present, " AND ") + " THEN "
	return when + postgres + " END", when + sqlite + " END"
}

// IndexPredicate is the predicate of a partial index, as sqlgen writes it
// after WHERE and an upsert's conflict target names it to infer the index
// (D83): an @index's where, and live, the predicate of a unique index over
// a soft-deletable table's live rows, ANDed with it; "" for a full index.
func IndexPredicate(where, live string) string {
	switch {
	case where == "":
		return live
	case live == "":
		return where
	}
	return "(" + where + ") AND " + live
}

// UniqueKeyNamed returns the unique key named name (its fields joined by
// ","), or nil.
func (t *TableModel) UniqueKeyNamed(name string) *UniqueKey {
	for i := range t.UniqueKeys {
		if t.UniqueKeys[i].Name == name {
			return &t.UniqueKeys[i]
		}
	}
	return nil
}

// qualifiedColumnList is every column of the table, qualified by its table,
// joined by ", ", in column order.
func (t *TableModel) qualifiedColumnList() string {
	cols := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		cols[i] = c.Qualified
	}
	return strings.Join(cols, ", ")
}

// attachReferences gives each table the to-one relations that point at it.
func attachReferences(tables []TableModel) {
	byType := make(map[string]int, len(tables))
	for i := range tables {
		byType[tables[i].Type] = i
	}
	for i := range tables {
		source := &tables[i]
		for _, c := range source.Columns {
			if c.Relation == "" {
				continue
			}
			target, ok := byType[c.Relation]
			if !ok {
				continue
			}
			tables[target].ReferencedBy = append(tables[target].ReferencedBy, Reference{
				Filter:           "ReferencedBy" + source.Type + codegen.ToPascalCase(c.Field),
				Source:           source.Type,
				Field:            c.Field,
				SourceTable:      source.Quoted,
				SourceColumn:     c.Quoted,
				SourceSoftDelete: source.SoftDelete,
				SourceDeletedAt:  source.AuditQuoted(AuditDeletedAt),
			})
		}
	}
	for i := range tables {
		refs := tables[i].ReferencedBy
		sort.Slice(refs, func(a, b int) bool { return refs[a].Filter < refs[b].Filter })
	}
}
