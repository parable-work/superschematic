package ormgen

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The declared queries of a DB schema in Go (D86): queries.go gives each
// @query a method of Queries, db.Queries.<Name>(ctx, params) and the same on
// a transaction, which runs the statement sqlutil writes for it, the one
// the TypeScript runtime runs too (sqlutil.QueriesOf). A parameter binds as
// its column would (a UUID through ToUUID, a time as a time.Time); a row is
// read by its columns' names, each field scanned as a table's would be. A
// query that returns one row answers it, and one that returns one or none
// a pointer to it (D95). A query's :audience marks (#735) are filled for
// the context's caller by queryAudience before the order's and the page's
// fill, their parameters after every other.

// Query is a declared query as queries.go writes it.
type Query struct {
	// Name is the query's name, Method its method of Queries, and
	// MethodDoc the method's doc comment: what it runs and its class's
	// comment, wrapped, so a comment of several lines stays a comment.
	Name      string
	Method    string
	MethodDoc string
	// Params and Row are the Go types of its params and of a row.
	Params string
	Row    string
	// RunsPostgres and RunsSQLite report which dialects the query runs on.
	RunsPostgres bool
	RunsSQLite   bool
	// Const names the statement's constant and SQL is its Go literal: the
	// statement as it runs, or, with an order, its format string.
	Const       string
	SQL         string
	SQLiteConst string
	SQLiteSQL   string
	// Args are the statements that append each parameter, in positional
	// order, to args (Postgres), and SQLiteArgs for SQLite.
	Args       []string
	SQLiteArgs []string
	// RowFields read the row's fields on Postgres, and SQLiteColumns holds
	// the sqliteColumn definitions for SQLite row decoding.
	RowFields        []QueryRowField
	SQLiteColumns    []QuerySQLiteColumn
	SQLiteColumnsVar string
	// Order is the query's dynamic sort, Page its keyset paging.
	Order *QueryOrder
	Page  *QueryPage
	// Returns is what a call answers: "many", "one" or "optional" (D95).
	Returns string
	// Audience are the statement's :audience marks (#735), by the n of
	// their %A{n}, and AudienceVar the variable that holds them; the
	// statement of a query with marks stays a format string.
	Audience    []sqlutil.QueryAudienceMark
	AudienceVar string
	// Tenant are the statement's :tenant(alias) marks (#923), by the n of
	// their %T{n}, and TenantVar the variable that holds them; the
	// statement of a query with marks stays a format string.
	Tenant    []sqlutil.QueryTenantMark
	TenantVar string
	// UsesPoint is true when any parameter, row field or page key has SQL
	// type POINT or POINT[], requiring pgtype in queries.go.
	UsesPoint bool
}

// QuerySQLiteColumn describes one row column for SQLite query decoding.
type QuerySQLiteColumn struct {
	Column    string
	Member    string
	UUID      bool
	Timestamp bool
	Boolean   bool
	Interval  bool
	Numeric   bool
	JSON      bool
	JSONNull  bool
	List      bool
}

// Result is the Go type a call of the query that is not paged returns
// beside its error: the rows, the one row, or a pointer to the row, nil
// when there is none (D95).
func (q Query) Result() string {
	switch q.Returns {
	case ir.QueryReturnsOne:
		return q.Row
	case ir.QueryReturnsOptional:
		return "*" + q.Row
	}
	return "[]" + q.Row
}

// Zero is the value of Result a call returns beside an error.
func (q Query) Zero() string {
	if q.Returns == ir.QueryReturnsOne {
		return q.Row + "{}"
	}
	return "nil"
}

// Answer names the function that makes a call's rows its Result, or ""
// for the rows themselves.
func (q Query) Answer() string {
	switch q.Returns {
	case ir.QueryReturnsOne:
		return "queryOne"
	case ir.QueryReturnsOptional:
		return "queryOptional"
	}
	return ""
}

// QueryRowField is a field of a query's row: its column, the variable a
// scan reads it into when that is not the field itself (Temp, a
// declaration), what the scan is given (Dest), and what moves Temp into the
// field after the scan (After).
type QueryRowField struct {
	Column string
	Temp   string
	Dest   string
	After  string
}

// QueryOrder is a query's dynamic sort: the map of its fragments by value,
// the Go expression of the value its parameter picks, and the values for
// an error.
type QueryOrder struct {
	Const   string
	Options []sqlutil.QueryOrderOption
	Value   string
	Values  string
}

// QueryPage is a paged query's statements, as format strings whose %d is
// the rows to read, and its key: the struct of a row's position, its
// fields, and the statements that append each to args. When the query also
// declares orderBy, Options holds one (First, After) pair per sort option.
type QueryPage struct {
	FirstConst, AfterConst             string
	SQLiteFirstConst, SQLiteAfterConst string
	First, After                       string
	SQLiteFirst, SQLiteAfter           string
	KeyType                            string
	Key                                []QueryKeyField
	Options                            []QueryPageOrder
}

// QueryPageOrder is one sort option of a paged query's orderBy.
type QueryPageOrder struct {
	Value                              string
	FirstConst, AfterConst             string
	SQLiteFirstConst, SQLiteAfterConst string
	First, After                       string
	SQLiteFirst, SQLiteAfter           string
	Key                                []QueryKeyField
}

// QueryKeyField is a field of a paged query's key.
type QueryKeyField struct {
	Name       string
	GoName     string
	GoType     string
	Optional   bool
	NeedsCheck bool
	TakeAddr   bool
	Bind       string
	SQLiteBind string
}

// HasQueries reports whether the database declares queries, which
// queries.go runs.
func (o *ORMOutput) HasQueries() bool {
	return len(o.Queries) > 0
}

// HasPointQueries reports whether any declared query binds or scans a POINT
// or POINT[] value, requiring github.com/jackc/pgx/v5/pgtype in queries.go.
func (o *ORMOutput) HasPointQueries() bool {
	for _, q := range o.Queries {
		if q.UsesPoint {
			return true
		}
	}
	return false
}

// HasSQLiteQueries reports whether the database targets SQLite and has at
// least one query that runs on SQLite.
func (o *ORMOutput) HasSQLiteQueries() bool {
	if !o.SQLite {
		return false
	}
	for _, q := range o.Queries {
		if q.RunsSQLite {
			return true
		}
	}
	return false
}

// HasAudienceQueries reports whether a declared query marks an audience
// (#735), which queries.go fills through queryAudience.
func (o *ORMOutput) HasAudienceQueries() bool {
	for _, q := range o.Queries {
		if len(q.Audience) > 0 {
			return true
		}
	}
	return false
}

// HasTenantQueries reports whether a declared query marks a tenant scope
// (#923), which queries.go fills through queryTenant.
func (o *ORMOutput) HasTenantQueries() bool {
	for _, q := range o.Queries {
		if len(q.Tenant) > 0 {
			return true
		}
	}
	return false
}

// querySQLiteColumn builds the sqliteColumn flags for a query parameter or
// row field, matching sqlite.tmpl's column codecs.
func querySQLiteColumn(column, member string, f Field, class sqlutil.ColumnClass) QuerySQLiteColumn {
	return QuerySQLiteColumn{
		Column:    column,
		Member:    member,
		UUID:      class.UUIDLike,
		Timestamp: class.DateTimeLike,
		Boolean:   class.BoolLike,
		Interval:  class.Interval,
		Numeric:   class.Decimal,
		JSON:      class.JSON || class.AnyJSON || class.Point || class.Vector,
		JSONNull:  !f.IsRequired && class.AnyJSON && !f.IsArray,
		List:      class.List,
	}
}

func querySQLiteColumnLiteral(c QuerySQLiteColumn) string {
	var parts []string
	if c.UUID {
		parts = append(parts, "uuid: true")
	}
	if c.Timestamp {
		parts = append(parts, "timestamp: true")
	}
	if c.Boolean {
		parts = append(parts, "boolean: true")
	}
	if c.Interval {
		parts = append(parts, "interval: true")
	}
	if c.Numeric {
		parts = append(parts, "numeric: true")
	}
	if c.JSON {
		parts = append(parts, "json: true")
	}
	if c.JSONNull {
		parts = append(parts, "jsonNull: true")
	}
	if c.List {
		parts = append(parts, "list: true")
	}
	return "sqliteColumn{" + strings.Join(parts, ", ") + "}"
}

func querySQLiteBind(f Field, class sqlutil.ColumnClass, expr string) string {
	if !f.IsRequired && !f.GoPointer() && f.GoType == "string" {
		return fmt.Sprintf("querySQLiteText(%s)", expr)
	}
	col := querySQLiteColumn("", "", f, class)
	return fmt.Sprintf("querySQLiteValue(%s, %s)", expr, querySQLiteColumnLiteral(col))
}

// queriesOf is what queries.go writes for schema's queries.
func queriesOf(schema *ir.Schema, scalars map[string]scalarLookup, unionNames map[string]bool, dependencies map[string]*ir.Schema, shapes codegen.GoOptionalShapes) ([]Query, error) {
	models, err := sqlutil.QueriesOf(schema, dependencies)
	if err != nil {
		return nil, err
	}
	var out []Query
	for _, q := range models {
		method := codegen.ToPascalCase(q.Name)
		query := Query{
			Name:             q.Name,
			Method:           method,
			Params:           "types." + q.Params,
			Row:              "types." + q.Row,
			RunsPostgres:     q.RunsOn("postgres"),
			RunsSQLite:       q.RunsOn("sqlite"),
			Const:            lowerFirstRune(q.Name) + "Query",
			SQLiteConst:      lowerFirstRune(q.Name) + "SQLiteQuery",
			SQLiteColumnsVar: lowerFirstRune(q.Name) + "SQLiteColumns",
			Returns:          q.Returns,
		}
		doc := ""
		if td := schema.Types[q.Type]; td != nil {
			doc = strings.TrimSpace(codegen.DocText(td.Description, td.Comment))
		}
		query.MethodDoc = "// " + method + " runs the query " + q.Name + "."
		if doc != "" {
			query.MethodDoc = docComment("", method+" runs the query "+q.Name+": "+doc)
		}
		text := q.Text
		sqliteText := q.SQLiteText
		if (q.OrderBy == nil || q.Page != nil) && len(q.Audience) == 0 && len(q.Tenant) == 0 {
			text = strings.ReplaceAll(text, "%%", "%")
			sqliteText = strings.ReplaceAll(sqliteText, "%%", "%")
		}
		query.SQL = strconv.Quote(text)
		query.SQLiteSQL = strconv.Quote(sqliteText)
		if len(q.Audience) > 0 {
			query.Audience = q.Audience
			query.AudienceVar = lowerFirstRune(q.Name) + "Audience"
		}
		if len(q.Tenant) > 0 {
			query.Tenant = q.Tenant
			query.TenantVar = lowerFirstRune(q.Name) + "Tenant"
		}
		for _, a := range q.Args {
			if a.Class.Point {
				query.UsesPoint = true
			}
			f := extractField(a.Def, schema, scalars, unionNames, shapes)
			expr := "params." + codegen.ToPascalCase(a.Name)
			bind, err := queryBind(f, a.Class, expr)
			if err != nil {
				return nil, fmt.Errorf("ormgen: query %s: parameter %s: %w", q.Name, a.Name, err)
			}
			query.Args = append(query.Args, "args = append(args, "+bind+")")
			query.SQLiteArgs = append(query.SQLiteArgs, "args = append(args, "+querySQLiteBind(f, a.Class, expr)+")")
		}
		for _, rf := range q.RowFields {
			if rf.Class.Point {
				query.UsesPoint = true
			}
			f := extractField(rf.Def, schema, scalars, unionNames, shapes)
			field, err := queryRowField(q.Name, f, rf)
			if err != nil {
				return nil, fmt.Errorf("ormgen: query %s: row field %s: %w", q.Name, rf.Name, err)
			}
			query.RowFields = append(query.RowFields, field)
			query.SQLiteColumns = append(query.SQLiteColumns, querySQLiteColumn(rf.Column, rf.Name, f, rf.Class))
		}
		if o := q.OrderBy; o != nil {
			f := extractField(o.Param.Def, schema, scalars, unionNames, shapes)
			value := "string(params." + codegen.ToPascalCase(o.Param.Name) + ")"
			if f.GoPointer() {
				value = "queryOrder(params." + codegen.ToPascalCase(o.Param.Name) + ", " + strconv.Quote(o.Default) + ")"
			}
			values := make([]string, len(o.Options))
			for i, option := range o.Options {
				values[i] = option.Value
			}
			sort.Strings(values)
			query.Order = &QueryOrder{Const: lowerFirstRune(q.Name) + "Orders", Options: o.Options, Value: value, Values: strings.Join(values, ", ")}
		}
		if p := q.Page; p != nil {
			page := &QueryPage{
				FirstConst:       lowerFirstRune(q.Name) + "FirstPage",
				AfterConst:       lowerFirstRune(q.Name) + "PageAfter",
				SQLiteFirstConst: lowerFirstRune(q.Name) + "SQLiteFirstPage",
				SQLiteAfterConst: lowerFirstRune(q.Name) + "SQLitePageAfter",
				First:            strconv.Quote(p.First),
				After:            strconv.Quote(p.After),
				SQLiteFirst:      strconv.Quote(p.SQLiteFirst),
				SQLiteAfter:      strconv.Quote(p.SQLiteAfter),
				KeyType:          method + "PageKey",
			}
			buildKeyField := func(k sqlutil.QueryField, optional bool) (QueryKeyField, error) {
				if k.Class.Point {
					query.UsesPoint = true
				}
				f := extractField(k.Def, schema, scalars, unionNames, shapes)
				goName := codegen.ToPascalCase(k.Name)
				goPtr := f.GoPointer()
				goType := f.ValueGoType()
				if goPtr || optional {
					goType = "*" + goType
				}
				needsCheck := optional && !k.Nullable
				takeAddr := optional && !goPtr
				var bindStmt, sqliteBindStmt string
				if optional && !goPtr && k.Nullable {
					// A Nullable<string> with non-pointer Go shape in an optional
					// orderBy key: nil pointer or empty string both bind SQL NULL.
					bindStmt = fmt.Sprintf("if after.%s == nil { args = append(args, nil) } else { args = append(args, queryText(*after.%s)) }", goName, goName)
					sqliteBindStmt = fmt.Sprintf("if after.%s == nil { args = append(args, nil) } else { args = append(args, querySQLiteText(*after.%s)) }", goName, goName)
				} else {
					expr := "after." + goName
					if optional && !goPtr {
						expr = "*after." + goName
					}
					bind, err := queryBind(f, k.Class, expr)
					if err != nil {
						return QueryKeyField{}, fmt.Errorf("ormgen: query %s: page key %s: %w", q.Name, k.Name, err)
					}
					bindStmt = "args = append(args, " + bind + ")"
					sqliteBindStmt = "args = append(args, " + querySQLiteBind(f, k.Class, expr) + ")"
				}
				return QueryKeyField{
					Name:       k.Name,
					GoName:     goName,
					GoType:     goType,
					Optional:   optional,
					NeedsCheck: needsCheck,
					TakeAddr:   takeAddr,
					Bind:       bindStmt,
					SQLiteBind: sqliteBindStmt,
				}, nil
			}
			allKey := p.AllKey
			if len(allKey) == 0 {
				allKey = p.Key
			}
			for _, k := range allKey {
				optional := len(p.Options) > 0 && !p.SharedKey[k.Name]
				kf, err := buildKeyField(k, optional)
				if err != nil {
					return nil, err
				}
				page.Key = append(page.Key, kf)
			}
			for _, opt := range p.Options {
				suffix := codegen.ToPascalCase(opt.Value)
				po := QueryPageOrder{
					Value:            opt.Value,
					FirstConst:       lowerFirstRune(q.Name) + suffix + "FirstPage",
					AfterConst:       lowerFirstRune(q.Name) + suffix + "PageAfter",
					SQLiteFirstConst: lowerFirstRune(q.Name) + suffix + "SQLiteFirstPage",
					SQLiteAfterConst: lowerFirstRune(q.Name) + suffix + "SQLitePageAfter",
					First:            strconv.Quote(opt.First),
					After:            strconv.Quote(opt.After),
					SQLiteFirst:      strconv.Quote(opt.SQLiteFirst),
					SQLiteAfter:      strconv.Quote(opt.SQLiteAfter),
				}
				for _, k := range opt.Key {
					kf, err := buildKeyField(k, !p.SharedKey[k.Name])
					if err != nil {
						return nil, err
					}
					po.Key = append(po.Key, kf)
				}
				page.Options = append(page.Options, po)
			}
			query.Page = page
		}
		out = append(out, query)
	}
	return out, nil
}

// lowerFirstRune is name with its first letter in lower case.
func lowerFirstRune(name string) string {
	if name == "" {
		return name
	}
	return strings.ToLower(name[:1]) + name[1:]
}

// queryValue is the Go expression that binds v, a value of the field's
// element type (not a pointer), as a column of its class takes it.
func queryValue(class sqlutil.ColumnClass, v string) (string, error) {
	switch {
	case class.Vector:
		return "queryVectorText(" + v + ")", nil
	case class.JSON || class.AnyJSON:
		return "", fmt.Errorf("a JSON value binds through queryJSON")
	case class.Point:
		return "pgtype.Point{P: pgtype.Vec2{X: " + v + ".Lon, Y: " + v + ".Lat}, Valid: true}", nil
	case class.Interval:
		return "time.Duration(" + v + ")", nil
	case class.UUIDLike:
		return "[16]byte(" + v + ".ToUUID())", nil
	case class.DateTimeLike:
		return "time.Time(" + v + ")", nil
	case class.DateLike:
		return "queryDate(string(" + v + "))", nil
	case class.Decimal:
		return v, nil
	case class.IntLike:
		return "int64(" + v + ")", nil
	case class.FloatLike:
		return "float64(" + v + ")", nil
	case class.BoolLike:
		return "bool(" + v + ")", nil
	}
	return "string(" + v + ")", nil
}

// queryBind is the Go expression that binds the field, at expr, as its
// column would hold it: SQL NULL for a nil pointer, a nil list and the
// empty text of a Nullable<string>, whose Go type holds no null.
func queryBind(f Field, class sqlutil.ColumnClass, expr string) (string, error) {
	elem := strings.TrimPrefix(f.GoType, "*")
	switch {
	case class.JSON || class.AnyJSON:
		return "queryJSON(" + expr + ")", nil
	case class.Vector:
		return "queryVectorText(" + expr + ")", nil
	case f.IsArray:
		target, value := "string", ""
		switch {
		case class.Point:
			target = "pgtype.Point"
		case class.Interval:
			target = "time.Duration"
		case class.UUIDLike:
			target = "[16]byte"
		case class.DateTimeLike:
			target = "time.Time"
		case class.Decimal, class.DateLike, class.LocalDateTimeLike:
			target = "string"
			value = "string(v)"
		case class.IntLike:
			target = "int64"
		case class.FloatLike:
			target = "float64"
		case class.BoolLike:
			target = "bool"
		}
		if value == "" {
			var err error
			if value, err = queryValue(class, "v"); err != nil {
				return "", err
			}
		}
		return fmt.Sprintf("queryList(%s, func(v %s) %s { return %s })", expr, elem, target, value), nil
	case f.GoPointer():
		value, err := queryValue(class, "v")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("queryPointer(%s, func(v %s) any { return %s })", expr, elem, value), nil
	case !f.IsRequired && f.GoType == "string":
		return "queryText(" + expr + ")", nil
	}
	return queryValue(class, expr)
}

// queryRowField is how a row reads the field rf, of Go field f.
func queryRowField(query string, f Field, rf sqlutil.QueryField) (QueryRowField, error) {
	goName := codegen.ToPascalCase(rf.Name)
	field := "row." + goName
	temp := "col" + goName
	class := rf.Class
	elem := strings.TrimPrefix(f.GoType, "*")
	fail := fmt.Sprintf("return nil, fmt.Errorf(\"query %s: column %s: %%w\", err)", query, rf.Column)
	out := QueryRowField{Column: rf.Column, Dest: "&" + field}
	assign := func(value string) string {
		if f.GoPointer() {
			return "v := " + value + "\n" + field + " = &v"
		}
		return field + " = " + value
	}
	switch {
	case class.JSON || class.AnyJSON:
		out.Temp, out.Dest = "var "+temp+" []byte", "&"+temp
		out.After = fmt.Sprintf("if %s != nil {\nif err := json.Unmarshal(%s, &%s); err != nil {\n%s\n}\n}", temp, temp, field, fail)
	case class.Vector:
		out.Temp, out.Dest = "var "+temp+" *string", "&"+temp
		out.After = fmt.Sprintf("if %s != nil {\nv, err := queryParseVector[%s](*%s)\nif err != nil {\n%s\n}\n%s = v\n}", temp, f.ValueGoType(), temp, fail, field)
	case f.IsArray:
		switch {
		case class.Point:
			out.Temp, out.Dest = "var "+temp+" []pgtype.Point", "&"+temp
			out.After = fmt.Sprintf("if %s != nil {\nlist := make([]%s, len(%s))\nfor i, pt := range %s {\nif !pt.Valid {\nreturn nil, fmt.Errorf(\"query %s: column %s[%%d]: null element\", i)\n}\nlist[i] = %s{Lat: pt.P.Y, Lon: pt.P.X}\n}\n%s = list\n}", temp, elem, temp, temp, query, rf.Column, elem, field)
		case class.Interval:
			out.Temp, out.Dest = "var "+temp+" []*time.Duration", "&"+temp
			out.After = fmt.Sprintf("if %s != nil {\nlist := make([]%s, len(%s))\nfor i, d := range %s {\nif d == nil {\nreturn nil, fmt.Errorf(\"query %s: column %s[%%d]: null element\", i)\n}\nlist[i] = %s(*d)\n}\n%s = list\n}", temp, elem, temp, temp, query, rf.Column, elem, field)
		case class.UUIDLike, class.Decimal:
			out.Temp, out.Dest = "var "+temp+" []string", "&"+temp
			out.After = fmt.Sprintf("if %s != nil {\nv, err := queryScanList[%s](%s)\nif err != nil {\n%s\n}\n%s = v\n}", temp, elem, temp, fail, field)
		case class.DateTimeLike:
			out.Temp, out.Dest = "var "+temp+" []time.Time", "&"+temp
			out.After = fmt.Sprintf("%s = queryConvert(%s, func(t time.Time) %s { return %s(t) })", field, temp, elem, elem)
		case class.DateLike:
			out.Temp, out.Dest = "var "+temp+" []time.Time", "&"+temp
			out.After = fmt.Sprintf("%s = queryConvert(%s, func(t time.Time) %s { return %s(t.Format(time.DateOnly)) })", field, temp, elem, elem)
		case class.LocalDateTimeLike:
			out.Temp, out.Dest = "var "+temp+" []time.Time", "&"+temp
			out.After = fmt.Sprintf("%s = queryConvert(%s, func(t time.Time) %s { return %s(t.Format(%q)) })", field, temp, elem, elem, localDateTimeLayout)
		case class.IntLike:
			out.Temp, out.Dest = "var "+temp+" []int64", "&"+temp
			out.After = fmt.Sprintf("%s = queryConvert(%s, func(n int64) %s { return %s(n) })", field, temp, elem, elem)
		case class.FloatLike:
			out.Temp, out.Dest = "var "+temp+" []float64", "&"+temp
			out.After = fmt.Sprintf("%s = queryConvert(%s, func(n float64) %s { return %s(n) })", field, temp, elem, elem)
		case class.BoolLike:
			out.Temp, out.Dest = "var "+temp+" []bool", "&"+temp
			out.After = fmt.Sprintf("%s = queryConvert(%s, func(b bool) %s { return %s(b) })", field, temp, elem, elem)
		default:
			out.Temp, out.Dest = "var "+temp+" []string", "&"+temp
			out.After = fmt.Sprintf("%s = queryConvert(%s, func(s string) %s { return %s(s) })", field, temp, elem, elem)
		}
	case class.Point:
		out.Temp, out.Dest = "var "+temp+" pgtype.Point", "&"+temp
		out.After = fmt.Sprintf("if %s.Valid {\n%s\n}", temp, assign(elem+"{Lat: "+temp+".P.Y, Lon: "+temp+".P.X}"))
	case class.Interval:
		out.Temp, out.Dest = "var "+temp+" *time.Duration", "&"+temp
		out.After = fmt.Sprintf("if %s != nil {\n%s\n}", temp, assign(elem+"(*"+temp+")"))
	case class.DateLike && !class.DateTimeLike:
		out.Temp, out.Dest = "var "+temp+" *time.Time", "&"+temp
		out.After = fmt.Sprintf("if %s != nil {\n%s\n}", temp, assign(elem+"("+temp+".Format(time.DateOnly))"))
	case class.LocalDateTimeLike:
		// A TIMESTAMP scans as a time.Time, which is the wall reading with
		// UTC beside it; its text is the reading alone.
		out.Temp, out.Dest = "var "+temp+" *time.Time", "&"+temp
		out.After = fmt.Sprintf("if %s != nil {\n%s\n}", temp, assign(elem+"("+temp+fmt.Sprintf(".Format(%q))", localDateTimeLayout)))
	case !f.IsRequired && !f.GoPointer() && f.GoType == "string":
		// A Nullable<string> is a Go string, whose null is the empty text.
		out.Temp, out.Dest = "var "+temp+" *string", "&"+temp
		out.After = fmt.Sprintf("if %s != nil {\n%s = *%s\n}", temp, field, temp)
	}
	return out, nil
}
