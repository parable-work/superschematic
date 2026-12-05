package sqlutil

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// A projection read through the ORMs (D90): its view as a table the
// statements of TableStatementsOf read, and no write touches. Each of its
// fields is a column of the view, in the declaration's order, named as
// sqlgen names it, the field in snake case, and of the field's type, which
// keeps its source column's; a column filters and sorts as a table's
// column of that type does. The view's key is the column that reads its
// source's key, or the one column it collapses by: what getOne reads by
// and a page's keyset places a row by. A projection with neither has no
// repository. A view over a source or joined table with search fields
// searches across their search_text columns (D99): a source-keyed view
// without collapse or searchable joins probes its source directly, while a
// collapsed or joined searchable view probes a subquery with the view's
// joins, predicates and collapse winning row.

// ViewName is the view of a projection, as a statement names it: its
// pool-qualified name, quoted where it must be, or its name alone when it
// has no pool and is created beside the tables.
func ViewName(def *ir.ProjectionDef) string {
	if def.Pool == "" {
		return QuoteIdentifier(def.Name)
	}
	return QuoteIdentifier(def.Pool) + "." + QuoteIdentifier(def.Name)
}

// ViewsOf models each projection of schema with a key as the table the
// ORMs read, sorted by name: Name is the view's name, unqualified, which
// qualifies its columns, and Quoted the view as a FROM names it (ViewName).
// A projection without a key is left out.
func ViewsOf(schema *ir.Schema, dependencies map[string]*ir.Schema) ([]TableModel, error) {
	scalars := ScalarClasses(schema)
	sqlTypes := ScalarSQLTypes(schema)
	enums := EnumNames(schema, dependencies)
	unions := UnionNames(schema, dependencies)
	var views []TableModel
	for _, td := range schema.Projections() {
		def := td.Projection
		if def == nil {
			continue
		}
		key, ofSource := viewKey(schema, td)
		if key == "" {
			continue
		}
		view := TableModel{Type: td.Name, Name: def.Name, Quoted: ViewName(def), Materialized: def.Materialized}
		source := schema.Types[def.Source]
		for _, f := range td.Fields {
			ref := f.TypeRef
			scalar, isScalar := scalars[ref.Name]
			_, localEnum := schema.Enums[ref.Name]
			class := ClassifyColumn(f, schema, scalar, isScalar, localEnum || enums[ref.Name], unions[ref.Name])
			class.SQLType = ElementType(ref.Name, sqlTypes)
			column := codegen.ToSnakeCase(f.Name)
			c := ColumnModel{
				Field:     f.Name,
				Name:      column,
				Quoted:    QuoteIdentifier(column),
				Qualified: Qualify(def.Name, column),
				Def:       f,
				Key:       f.Name == key,
				Required:  f.Required,
				Class:     class,
				Type:      ColumnType(schema, f, sqlTypes),
				Filter:    class.FilterKind(ref.IsArray),
			}
			c.Sortable = c.Key || sortableColumn(c, ir.SortValue(schema, ref))
			if c.Key {
				if !f.Required {
					return nil, fmt.Errorf("projection %s: its key %s may be null, which no row's key is", td.Name, f.Name)
				}
				view.Key, view.KeyField = column, f.Name
			}
			view.Columns = append(view.Columns, c)
		}
		searchCol, searchProbe, searchable, err := viewSearch(schema, td, view.KeyField, view.Key, ofSource, sqlTypes)
		if err != nil {
			return nil, err
		}
		if searchable {
			view.Search = true
			view.SearchColumn = searchCol
			view.SearchProbe = searchProbe
		}
		if ofSource && source != nil && source.Audience != nil {
			table := TableName(source)
			view.Audience = AudienceOf(source)
			view.Audience.Probe = Qualify(def.Name, view.Key) + " IN (SELECT " + Qualify(table, KeyColumnOf(source)) + " FROM " + QuoteIdentifier(table) + "%s)"
		}
		views = append(views, view)
	}
	return views, nil
}

var (
	viewFunctionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)
	viewSettingPattern      = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
)

// viewSearch computes the SearchColumn and SearchProbe for a keyed projection
// when its source table or any joined table has @searchField columns (D99).
// A plain source-keyed view without collapse or searchable joins probes the
// source table directly so Postgres uses its trigram index and existing SQL
// stays unchanged. A collapsed view or one with searchable joined tables
// probes a subquery that mirrors the view's joins, predicates and collapse
// order (via ROW_NUMBER so it runs on both Postgres and SQLite) and combines
// each searchable table's search_text with COALESCE.
func viewSearch(schema *ir.Schema, td *ir.TypeDef, keyFieldName, viewKeyCol string, ofSource bool, sqlTypes map[string]string) (string, string, bool, error) {
	def := td.Projection
	if def == nil {
		return "", "", false, nil
	}
	source := schema.Types[def.Source]
	if source == nil {
		return "", "", false, nil
	}
	var searchParts []string
	if searches(source) {
		searchParts = append(searchParts, Qualify(ir.ProjectionBaseAlias, SearchTextColumn))
	}
	hasJoinSearch := false
	for _, j := range def.Joins {
		if j == nil {
			continue
		}
		if joined := schema.Types[j.Type]; joined != nil && searches(joined) {
			hasJoinSearch = true
			searchParts = append(searchParts, Qualify(j.Alias, SearchTextColumn))
		}
	}
	if len(searchParts) == 0 {
		return "", "", false, nil
	}
	if ofSource && def.Collapse == nil && !hasJoinSearch {
		table := TableName(source)
		probe := Qualify(def.Name, viewKeyCol) + " IN (SELECT " + Qualify(table, KeyColumnOf(source)) + " FROM " + viewTableRef(def, source) + "%s)"
		return Qualify(table, SearchTextColumn), probe, true, nil
	}

	scope := &viewScope{
		schema:   schema,
		sqlTypes: sqlTypes,
		aliases: map[string]*ir.TypeDef{
			ir.ProjectionBaseAlias: source,
		},
	}
	var from strings.Builder
	fmt.Fprintf(&from, "FROM %s AS %s", viewTableRef(def, source), QuoteIdentifier(ir.ProjectionBaseAlias))
	for _, j := range def.Joins {
		if j == nil {
			continue
		}
		joined := schema.Types[j.Type]
		if joined == nil {
			return "", "", false, fmt.Errorf("projection %s: join %s: %q is not a table of schema %s", td.Name, j.Alias, j.Type, schema.Name)
		}
		kind := "INNER"
		switch j.Kind {
		case "", "inner":
		case "left":
			kind = "LEFT"
		default:
			return "", "", false, fmt.Errorf("projection %s: join %s: kind %q is not inner or left", td.Name, j.Alias, j.Kind)
		}
		scope.aliases[j.Alias] = joined
		var conds []string
		for _, on := range j.On {
			if on == nil {
				continue
			}
			left, _, err := scope.column(on.Left)
			if err != nil {
				return "", "", false, fmt.Errorf("projection %s: join %s: %w", td.Name, j.Alias, err)
			}
			right, _, err := scope.column(on.Right)
			if err != nil {
				return "", "", false, fmt.Errorf("projection %s: join %s: %w", td.Name, j.Alias, err)
			}
			if leftAlias, _, _ := strings.Cut(on.Left, "."); leftAlias == j.Alias {
				left, right = right, left
			}
			conds = append(conds, left+" = "+right)
		}
		if len(conds) == 0 {
			conds = append(conds, "true")
		}
		fmt.Fprintf(&from, " %s JOIN %s AS %s ON %s", kind, viewTableRef(def, joined), QuoteIdentifier(j.Alias), strings.Join(conds, " AND "))
	}

	var predicates []string
	for i, pred := range def.Predicates {
		if pred == nil {
			continue
		}
		rendered, err := renderViewPredicate(scope, pred)
		if err != nil {
			return "", "", false, fmt.Errorf("projection %s: where[%d]: %w", td.Name, i, err)
		}
		predicates = append(predicates, rendered)
	}
	whereSQL := ""
	if len(predicates) > 0 {
		whereSQL = " WHERE " + strings.Join(predicates, " AND ")
	}

	keyField := FieldNamed(td, keyFieldName)
	if keyField == nil {
		return "", "", false, fmt.Errorf("projection %s: key field %q not found", td.Name, keyFieldName)
	}
	keyExpr, _, err := scope.column(keyField.ProjectionSource())
	if err != nil {
		return "", "", false, fmt.Errorf("projection %s: key %s: %w", td.Name, keyFieldName, err)
	}

	coalesced := make([]string, len(searchParts))
	for i, part := range searchParts {
		coalesced[i] = "COALESCE(" + part + ", '')"
	}
	searchExpr := strings.Join(coalesced, " || ' ' || ")

	var innerSQL string
	if def.Collapse == nil {
		innerSQL = fmt.Sprintf("SELECT %s AS _key, %s AS %s %s%s", keyExpr, searchExpr, SearchTextColumn, from.String(), whereSQL)
	} else {
		if len(def.Collapse.By) == 0 {
			return "", "", false, fmt.Errorf("projection %s: collapse.by must name at least one column", td.Name)
		}
		partitionBy := make([]string, 0, len(def.Collapse.By))
		for _, ref := range def.Collapse.By {
			expr, _, err := scope.column(ref)
			if err != nil {
				return "", "", false, fmt.Errorf("projection %s: collapse.by: %w", td.Name, err)
			}
			partitionBy = append(partitionBy, expr)
		}
		orderBy := make([]string, 0, len(def.Collapse.Order))
		for i, term := range def.Collapse.Order {
			if term == nil {
				continue
			}
			rendered, err := renderViewOrderTerm(scope, term)
			if err != nil {
				return "", "", false, fmt.Errorf("projection %s: collapse.order[%d]: %w", td.Name, i, err)
			}
			orderBy = append(orderBy, rendered)
		}
		over := "PARTITION BY " + strings.Join(partitionBy, ", ")
		if len(orderBy) > 0 {
			over += " ORDER BY " + strings.Join(orderBy, ", ")
		}
		ranked := fmt.Sprintf("SELECT %s AS _key, %s AS %s, ROW_NUMBER() OVER (%s) AS _rn %s%s",
			keyExpr, searchExpr, SearchTextColumn, over, from.String(), whereSQL)
		innerSQL = fmt.Sprintf("SELECT _collapsed._key, _collapsed.%s FROM (%s) AS _collapsed WHERE _collapsed._rn = 1",
			SearchTextColumn, ranked)
	}

	escapedInner := strings.ReplaceAll(innerSQL, "%", "%%")
	searchCol := "_search." + SearchTextColumn
	probe := Qualify(def.Name, viewKeyCol) + " IN (SELECT _search._key FROM (" + escapedInner + ") AS _search%s)"
	return searchCol, probe, true, nil
}

// viewTableRef formats td's SQL table name for a projection search subquery,
// qualifying it by def.SourceSchema when the projection sets one (D126).
func viewTableRef(def *ir.ProjectionDef, td *ir.TypeDef) string {
	table := QuoteIdentifier(TableName(td))
	if def.SourceSchema != "" {
		return QuoteIdentifier(def.SourceSchema) + "." + table
	}
	return table
}

type viewScope struct {
	schema   *ir.Schema
	sqlTypes map[string]string
	aliases  map[string]*ir.TypeDef
}

func (s *viewScope) column(ref string) (expr string, sqlType string, err error) {
	alias, fieldName, ok := strings.Cut(ref, ".")
	if !ok {
		return "", "", fmt.Errorf("%q is not an alias.field reference", ref)
	}
	td := s.aliases[alias]
	if td == nil {
		return "", "", fmt.Errorf("%q names unknown alias %q", ref, alias)
	}
	if fd := FieldNamed(td, fieldName); fd != nil {
		col, ok := ColumnOf(s.schema, fd, s.sqlTypes)
		if !ok {
			return "", "", fmt.Errorf("%q: %s.%s has no SQL column", ref, td.Name, fieldName)
		}
		return Qualify(alias, col.Name), col.Type, nil
	}
	if fieldName == "id" && HasIDColumn(td) {
		return Qualify(alias, "id"), "UUID", nil
	}
	return "", "", fmt.Errorf("%q: table %s has no field %q", ref, td.Name, fieldName)
}

func (s *viewScope) functionExpr(name string, refs []string) (string, error) {
	if !viewFunctionNamePattern.MatchString(name) || len(refs) == 0 {
		return "", fmt.Errorf("a function needs a schema.function name and alias.field args")
	}
	args := make([]string, 0, len(refs))
	for _, ref := range refs {
		expr, _, err := s.column(ref)
		if err != nil {
			return "", err
		}
		args = append(args, expr)
	}
	schemaName, fnName, _ := strings.Cut(name, ".")
	return fmt.Sprintf(`"%s"."%s"(%s)`, schemaName, fnName, strings.Join(args, ", ")), nil
}

func renderViewBinding(scope *viewScope, pred *ir.ProjectionPredicate) (string, error) {
	if !viewSettingPattern.MatchString(pred.Setting) {
		return "", fmt.Errorf("%s: setting %q is not a dotted custom setting name", pred.Column, pred.Setting)
	}
	expr, colType, err := scope.column(pred.Column)
	if err != nil {
		return "", err
	}
	cast, err := viewSettingCast(colType)
	if err != nil {
		return "", fmt.Errorf("%s: %w", pred.Column, err)
	}
	if pred.Optional {
		return fmt.Sprintf("%s = NULLIF(current_setting(%s, true), '')%s", expr, QuoteLiteral(pred.Setting), cast), nil
	}
	return fmt.Sprintf("%s = current_setting(%s)%s", expr, QuoteLiteral(pred.Setting), cast), nil
}

func renderViewPredicate(scope *viewScope, pred *ir.ProjectionPredicate) (string, error) {
	var sql string
	switch {
	case pred.IsLiteral():
		if pred.Setting != "" || pred.Optional || len(pred.AnyOf) > 0 || pred.Function != "" || pred.InFunction != "" || len(pred.Args) > 0 || len(pred.RequiredSettings) > 0 {
			return "", fmt.Errorf("a literal rule reads no setting")
		}
		expr, _, err := scope.column(pred.Column)
		if err != nil {
			return "", err
		}
		switch {
		case pred.IsNull && !pred.NotNull && pred.Equals == nil:
			sql = expr + " IS NULL"
		case pred.NotNull && !pred.IsNull && pred.Equals == nil:
			sql = expr + " IS NOT NULL"
		case pred.Equals != nil && !pred.IsNull && !pred.NotNull:
			lit, err := viewLiteralSQL(pred.Equals)
			if err != nil {
				return "", fmt.Errorf("%s: %w", pred.Column, err)
			}
			sql = expr + " = " + lit
		default:
			return "", fmt.Errorf("a literal rule carries exactly one of isNull, notNull and equals")
		}
	case pred.InFunction != "":
		if len(pred.RequiredSettings) == 0 || pred.Function != "" || len(pred.Args) > 0 || pred.Setting != "" || pred.Optional || len(pred.AnyOf) > 0 {
			return "", fmt.Errorf("a set rule takes column, inFunction and requiredSettings only")
		}
		if !viewFunctionNamePattern.MatchString(pred.InFunction) {
			return "", fmt.Errorf("a set rule needs a schema.function name")
		}
		expr, _, err := scope.column(pred.Column)
		if err != nil {
			return "", err
		}
		guards := make([]string, 0, len(pred.RequiredSettings)+1)
		for _, setting := range pred.RequiredSettings {
			if !viewSettingPattern.MatchString(setting) {
				return "", fmt.Errorf("required setting %q is not a dotted custom setting name", setting)
			}
			guards = append(guards, fmt.Sprintf("NULLIF(current_setting(%s), '') IS NOT NULL", QuoteLiteral(setting)))
		}
		schemaName, fnName, _ := strings.Cut(pred.InFunction, ".")
		guards = append(guards, fmt.Sprintf(`%s IN (SELECT "%s"."%s"())`, expr, schemaName, fnName))
		sql = "(" + strings.Join(guards, " AND ") + ")"
	case pred.Function != "":
		if len(pred.RequiredSettings) == 0 || pred.Column != "" || pred.Setting != "" || pred.Optional || len(pred.AnyOf) > 0 {
			return "", fmt.Errorf("a function rule takes function, args and requiredSettings only")
		}
		call, err := scope.functionExpr(pred.Function, pred.Args)
		if err != nil {
			return "", err
		}
		guards := make([]string, 0, len(pred.RequiredSettings)+1)
		for _, setting := range pred.RequiredSettings {
			if !viewSettingPattern.MatchString(setting) {
				return "", fmt.Errorf("required setting %q is not a dotted custom setting name", setting)
			}
			guards = append(guards, fmt.Sprintf("NULLIF(current_setting(%s), '') IS NOT NULL", QuoteLiteral(setting)))
		}
		guards = append(guards, "("+call+") IS TRUE")
		sql = "(" + strings.Join(guards, " AND ") + ")"
	case len(pred.AnyOf) > 0:
		if len(pred.AnyOf) < 2 {
			return "", fmt.Errorf("anyOf needs at least two alternatives")
		}
		alternatives := make([]string, 0, len(pred.AnyOf))
		for _, alt := range pred.AnyOf {
			if !alt.IsBinding() || alt.When != nil {
				return "", fmt.Errorf("an anyOf alternative carries only column, setting and optional")
			}
			rendered, err := renderViewBinding(scope, alt)
			if err != nil {
				return "", err
			}
			alternatives = append(alternatives, rendered)
		}
		sql = "(" + strings.Join(alternatives, " OR ") + ")"
	default:
		rendered, err := renderViewBinding(scope, pred)
		if err != nil {
			return "", err
		}
		sql = rendered
	}
	if pred.When != nil {
		guard, _, err := scope.column(pred.When.Column)
		if err != nil {
			return "", err
		}
		sql = fmt.Sprintf("(%s IS DISTINCT FROM %s OR %s)", guard, QuoteLiteral(pred.When.Equals), sql)
	}
	return sql, nil
}

func renderViewOrderTerm(scope *viewScope, term *ir.ProjectionOrder) (string, error) {
	expr, _, err := scope.column(term.Column)
	if err != nil {
		return "", err
	}
	if len(term.Rank) > 0 {
		if term.Direction != "" || term.Nulls != "" {
			return "", fmt.Errorf("%s: rank and direction/nulls are exclusive", term.Column)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "CASE %s", expr)
		for i, value := range term.Rank {
			fmt.Fprintf(&b, " WHEN %s THEN %d", QuoteLiteral(value), i)
		}
		fmt.Fprintf(&b, " ELSE %d END ASC", len(term.Rank))
		return b.String(), nil
	}
	dir := "ASC"
	switch term.Direction {
	case "", "asc":
	case "desc":
		dir = "DESC"
	default:
		return "", fmt.Errorf("%s: direction must be asc or desc, got %q", term.Column, term.Direction)
	}
	// Make NULLS placement explicit to match Postgres's DISTINCT ON defaults
	// (ASC -> NULLS LAST, DESC -> NULLS FIRST) on SQLite as well.
	nulls := "NULLS LAST"
	if dir == "DESC" {
		nulls = "NULLS FIRST"
	}
	switch term.Nulls {
	case "":
	case "first":
		nulls = "NULLS FIRST"
	case "last":
		nulls = "NULLS LAST"
	default:
		return "", fmt.Errorf("%s: nulls must be first or last, got %q", term.Column, term.Nulls)
	}
	return expr + " " + dir + " " + nulls, nil
}

func viewSettingCast(sqlType string) (string, error) {
	upper := strings.ToUpper(sqlType)
	switch {
	case upper == "UUID":
		return "::uuid", nil
	case upper == "BIGINT":
		return "::bigint", nil
	case upper == "INTEGER" || upper == "INT":
		return "::integer", nil
	case upper == "BOOLEAN":
		return "::boolean", nil
	case upper == "TIMESTAMPTZ":
		return "::timestamptz", nil
	case upper == "DATE":
		return "::date", nil
	case upper == "TEXT" || upper == "CITEXT" || strings.HasPrefix(upper, "VARCHAR"):
		return "", nil
	}
	return "", fmt.Errorf("a %s column cannot be bound to a setting", sqlType)
}

func viewLiteralSQL(lit *ir.ProjectionLiteral) (string, error) {
	if lit == nil || lit.Set() != 1 {
		return "", fmt.Errorf("equals must be exactly one string, number or boolean literal")
	}
	switch {
	case lit.String != nil:
		return QuoteLiteral(*lit.String), nil
	case lit.Bool != nil:
		if *lit.Bool {
			return "true", nil
		}
		return "false", nil
	default:
		return strconv.FormatFloat(*lit.Number, 'f', -1, 64), nil
	}
}

// searches reports whether td, a table, has a search field, and so the
// search_text column.
func searches(td *ir.TypeDef) bool {
	for _, f := range td.Fields {
		if f != nil && f.SearchField {
			return true
		}
	}
	return false
}

// ViewKey is the field of a projection that is its key, or "": the column
// that reads its source table's key, else the one column it collapses by.
func ViewKey(schema *ir.Schema, td *ir.TypeDef) string {
	key, _ := viewKey(schema, td)
	return key
}

// viewKey is ViewKey, and whether the key reads the source's key, so each
// of the view's rows is one of the source's.
func viewKey(schema *ir.Schema, td *ir.TypeDef) (string, bool) {
	def := td.Projection
	if def == nil {
		return "", false
	}
	source := schema.Types[def.Source]
	if source == nil {
		return "", false
	}
	sourceKey := ""
	for _, f := range source.Fields {
		if f != nil && f.Key {
			sourceKey = f.Name
		}
	}
	if sourceKey == "" && FieldNamed(source, "id") != nil {
		sourceKey = "id"
	}
	reads := func(ref string) string {
		for _, f := range td.Fields {
			if f.ProjectedFunction == nil && f.ProjectionSource() == ref {
				return f.Name
			}
		}
		return ""
	}
	if sourceKey != "" {
		if key := reads(ir.ProjectionBaseAlias + "." + sourceKey); key != "" {
			return key, true
		}
	}
	if def.Collapse != nil && len(def.Collapse.By) == 1 {
		return reads(def.Collapse.By[0]), false
	}
	return "", false
}

// ViewKeyOfSource is ViewKey, and whether the key reads the source's key:
// a projection whose rows are each one row of its source, which a filter
// of the source (an audience's, D156) can hold the view to.
func ViewKeyOfSource(schema *ir.Schema, td *ir.TypeDef) (string, bool) {
	return viewKey(schema, td)
}
