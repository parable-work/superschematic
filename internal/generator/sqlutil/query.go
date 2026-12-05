package sqlutil

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// A declared query (@query, D86) as both ORMs run it. The SQL names each
// parameter :field; ScanQuery finds them outside strings, quoted
// identifiers, dollar-quoted bodies and comments, and past a :: cast, and
// QueryOf rewrites each to a positional one, numbered by first use, so the
// Go ORM and the TypeScript runtime send the same statement. The statements
// are format strings, as a table's are (TableStatementsOf): %% is a literal
// %, the %s of a query with an orderBy its order's fragment, and the %d of
// a paged query's statements the rows it reads.

// QueryParamUse is one :name in a query's SQL and the bytes it spans.
type QueryParamUse struct {
	Name       string
	Start, End int
}

// QueryJoinRef is one table or view reference in a query's FROM/JOIN clauses,
// with its alias, subquery nesting depth (0 for the top-level query), and
// whether an outer join may leave its rows null.
type QueryJoinRef struct {
	Table string
	Alias string
	Depth int
	Outer bool
}

// QueryScan is what ScanQuery finds in a query's SQL.
type QueryScan struct {
	// Params are the :name uses, in order.
	Params []QueryParamUse
	// NotNull are the fields a `@notNull a, b` comment names.
	NotNull []string
	// OuterTables are the top-level (depth 0) tables an outer join may
	// leave null, as Postgres names them (an unquoted name in lower case).
	// AllOuter is a conservative fallback when a top-level RIGHT/FULL JOIN
	// appears without a tracked FROM scope.
	OuterTables []string
	AllOuter    bool
	// JoinRefs are all table references across FROM/JOIN clauses with their
	// alias, subquery depth, and outer-join nullability.
	JoinRefs []QueryJoinRef
	// SelectAliases maps top-level SELECT output column names that come
	// straight from a qualified column reference (e.g. `a.name AS label`)
	// to their qualifier alias (`"a"`). Empty string marks an ambiguous name.
	SelectAliases map[string]string
	// WildcardAliases lists qualifiers selected as `alias.*` at top level,
	// and BareWildcard is true when the top-level SELECT includes bare `*`.
	WildcardAliases map[string]bool
	BareWildcard    bool
	// Identifiers are the names the SQL writes outside strings and
	// comments, as Postgres reads them: an unquoted one in lower case, a
	// quoted one as it is.
	Identifiers []string
	// End is where the statement ends: the length of the SQL, or the offset
	// of its trailing semicolon.
	End int
	// ManyRows says why the statement may return more than one row, as
	// far as its text tells (queryManyRows, D95), or is empty.
	ManyRows string
	// Audience are the :audience(alias) marks, in order, Tenant are the
	// :tenant(alias) marks, in order (#923), and TableRefs the tables and
	// views the statement reads, each by the alias it is read through (#735).
	Audience  []QueryAudienceUse
	Tenant    []QueryTenantUse
	TableRefs []QueryTableRef
}

// notNullHint matches a comment's `@notNull a, b` hint.
var notNullHint = regexp.MustCompile(`@notNull\s+([A-Za-z_][A-Za-z0-9_]*(?:\s*,\s*[A-Za-z_][A-Za-z0-9_]*)*)`)

// queryWord is a word of a query outside strings and comments, as join
// detection and queryManyRows read it: an identifier in upper case with its
// raw text, a quoted identifier, ".", "(", ")", ",", a literal or a
// parameter, and how many parentheses enclose it.
type queryWord struct {
	upper string
	raw   string
	depth int
}

// ScanQuery reads a query's SQL: its parameters, its @notNull hints and its
// outer joins. It refuses a positional parameter ($1), an unclosed string,
// identifier, body or comment, and a second statement; one trailing
// semicolon is allowed and left out of End.
func ScanQuery(sql string) (QueryScan, error) {
	scan := QueryScan{End: len(sql)}
	var words []queryWord
	depth := 0
	semicolon := -1
	// statement refuses a token past the semicolon that ends the statement.
	statement := func() error {
		if semicolon >= 0 {
			return fmt.Errorf("the SQL holds more than one statement (a ; at byte %d); a query is one statement", semicolon)
		}
		return nil
	}
	for i := 0; i < len(sql); {
		ch := sql[i]
		switch {
		case ch == ':' && i+1 < len(sql) && sql[i+1] == ':':
			if err := statement(); err != nil {
				return scan, err
			}
			words = append(words, queryWord{upper: "::", depth: depth})
			i += 2
			continue
		case ch == ':' && i+1 < len(sql) && isQueryIdentStart(sql[i+1]):
			if err := statement(); err != nil {
				return scan, err
			}
			j := i + 1
			for j < len(sql) && isSQLIdentByte(sql[j]) {
				j++
			}
			if sql[i+1:j] == "audience" {
				alias, end, ok, err := scanAudienceMark(sql, j)
				if err != nil {
					return scan, err
				}
				if ok {
					if err := statement(); err != nil {
						return scan, err
					}
					scan.Audience = append(scan.Audience, QueryAudienceUse{Alias: alias, Start: i, End: end})
					words = append(words, queryWord{upper: ":", depth: depth})
					i = end
					continue
				}
			}
			if sql[i+1:j] == "tenant" {
				alias, end, ok, err := scanTenantMark(sql, j)
				if err != nil {
					return scan, err
				}
				if ok {
					if err := statement(); err != nil {
						return scan, err
					}
					scan.Tenant = append(scan.Tenant, QueryTenantUse{Alias: alias, Start: i, End: end})
					words = append(words, queryWord{upper: ":", depth: depth})
					i = end
					continue
				}
			}
			scan.Params = append(scan.Params, QueryParamUse{Name: sql[i+1 : j], Start: i, End: j})
			words = append(words, queryWord{upper: ":", depth: depth})
			i = j
			continue
		case ch == '$' && i+1 < len(sql) && sql[i+1] >= '0' && sql[i+1] <= '9' && (i == 0 || !isSQLIdentByte(sql[i-1])):
			j := i + 1
			for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
				j++
			}
			return scan, fmt.Errorf("the SQL holds the positional parameter %s; name each parameter :field, a field of the params type", sql[i:j])
		case isSQLIdentByte(ch):
			if err := statement(); err != nil {
				return scan, err
			}
			j := i
			for j < len(sql) && isSQLIdentByte(sql[j]) {
				j++
			}
			words = append(words, queryWord{upper: strings.ToUpper(sql[i:j]), raw: strings.ToLower(sql[i:j]), depth: depth})
			i = j
			continue
		case ch == ';':
			if semicolon < 0 {
				semicolon = i
				scan.End = i
			}
			i++
			continue
		case ch == '-' && i+1 < len(sql) && sql[i+1] == '-', ch == '/' && i+1 < len(sql) && sql[i+1] == '*':
			next, _, err := skipSQLToken(sql, i)
			if err != nil {
				return scan, err
			}
			for _, m := range notNullHint.FindAllStringSubmatch(sql[i:next], -1) {
				for _, name := range strings.Split(m[1], ",") {
					scan.NotNull = append(scan.NotNull, strings.TrimSpace(name))
				}
			}
			i = next
			continue
		case ch == '\'' || ch == '"' || ch == '$':
			next, _, err := skipSQLToken(sql, i)
			if err != nil {
				return scan, err
			}
			if next > i+1 {
				if err := statement(); err != nil {
					return scan, err
				}
				if ch == '"' {
					words = append(words, queryWord{upper: "IDENT", raw: strings.ReplaceAll(sql[i+1:next-1], `""`, `"`), depth: depth})
				} else {
					words = append(words, queryWord{upper: "LITERAL", depth: depth})
				}
				i = next
				continue
			}
		case ch == '.':
			words = append(words, queryWord{upper: ".", depth: depth})
		case ch == '(':
			words = append(words, queryWord{upper: "(", depth: depth})
			depth++
		case ch == ')' || ch == ',':
			if err := statement(); err != nil {
				return scan, err
			}
			if ch == ')' && depth > 0 {
				depth--
			}
			words = append(words, queryWord{upper: string(ch), depth: depth})
		case ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r':
			if err := statement(); err != nil {
				return scan, err
			}
			words = append(words, queryWord{upper: string(ch), depth: depth})
		}
		i++
	}
	scan.OuterTables, scan.AllOuter, scan.JoinRefs = outerJoins(words)
	scan.SelectAliases, scan.WildcardAliases, scan.BareWildcard = selectQualifiers(words)
	scan.ManyRows = queryManyRows(words)
	scan.TableRefs = tableRefs(words)
	for _, w := range words {
		if w.raw != "" && w.upper != "LITERAL" {
			scan.Identifiers = append(scan.Identifiers, w.raw)
		}
	}
	return scan, nil
}

// isQueryIdentStart reports whether ch may start a parameter's name.
func isQueryIdentStart(ch byte) bool {
	return ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}

// outerJoins tracks every FROM/JOIN table reference with its alias, subquery
// nesting depth and outer-join nullability. A LEFT JOIN marks its right-hand
// table (or parenthesized join group) outer; a RIGHT JOIN marks prior tables
// in the same FROM scope at that subquery depth outer without touching other
// depths or its right-hand table; a FULL JOIN marks both sides in that scope
// outer. OuterTables lists the depth-0 outer tables in order.
func outerJoins(words []queryWord) ([]string, bool, []QueryJoinRef) {
	type fromScope struct {
		start      int
		parenDepth int
		active     bool
	}
	var refs []QueryJoinRef
	allOuter := false
	scopes := map[int]*fromScope{}
	outerParens := map[int]bool{}
	var parenSubquery []bool
	subDepth := 0
	expectJoinTarget := false

	inOuterParen := func(d int) bool {
		for od := range outerParens {
			if od < d {
				return true
			}
		}
		return false
	}

	parseRef := func(j int, outer bool) bool {
		for j < len(words) && (words[j].upper == "ONLY" || words[j].upper == "LATERAL") {
			j++
		}
		if j >= len(words) {
			return false
		}
		if words[j].upper == "(" {
			expectJoinTarget = true
			return false
		}
		if words[j].raw == "" || words[j].upper == "LITERAL" {
			return false
		}
		name := words[j].raw
		for j+2 < len(words) && words[j+1].upper == "." && words[j+2].raw != "" {
			j += 2
			name = words[j].raw
		}
		j++
		if j < len(words) && words[j].upper == "(" {
			// Table-valued function call such as generate_series(...).
			return false
		}
		if j < len(words) && words[j].upper == "AS" {
			j++
		}
		alias := name
		if j < len(words) && words[j].raw != "" && words[j].upper != "LITERAL" && !queryAliasStops[words[j].upper] && !queryRefEnds[words[j].upper] {
			alias = words[j].raw
		}
		refs = append(refs, QueryJoinRef{Table: name, Alias: alias, Depth: subDepth, Outer: outer})
		return true
	}

	for i, w := range words {
		switch {
		case w.upper == "(":
			isSub := i+1 < len(words) && (words[i+1].upper == "SELECT" || words[i+1].upper == "WITH" || words[i+1].upper == "VALUES")
			parenSubquery = append(parenSubquery, isSub)
			if isSub {
				subDepth++
				expectJoinTarget = false
			} else if expectJoinTarget {
				expectJoinTarget = false
				parseRef(i+1, inOuterParen(w.depth+1))
			}
		case w.upper == ")":
			delete(outerParens, w.depth)
			if len(parenSubquery) > 0 {
				wasSub := parenSubquery[len(parenSubquery)-1]
				parenSubquery = parenSubquery[:len(parenSubquery)-1]
				if wasSub && subDepth > 0 {
					delete(scopes, subDepth)
					subDepth--
				}
			}
		case w.upper == "FROM":
			if i > 0 && words[i-1].upper == "DISTINCT" {
				continue
			}
			// Ignore FROM inside function calls (e.g. EXTRACT(EPOCH FROM ts))
			// nested inside an already-active FROM clause at a shallower paren depth.
			if sc := scopes[subDepth]; sc != nil && sc.active && w.depth > sc.parenDepth {
				continue
			}
			scopes[subDepth] = &fromScope{start: len(refs), parenDepth: w.depth, active: true}
			expectJoinTarget = false
			parseRef(i+1, inOuterParen(w.depth))
		case w.upper == "JOIN":
			kind := ""
			for j := i - 1; j >= 0 && j >= i-2; j-- {
				switch words[j].upper {
				case "OUTER":
					continue
				case "LEFT", "RIGHT", "FULL":
					kind = words[j].upper
				}
				break
			}
			if kind == "RIGHT" || kind == "FULL" {
				if sc := scopes[subDepth]; sc != nil {
					for k := sc.start; k < len(refs); k++ {
						if refs[k].Depth == subDepth {
							refs[k].Outer = true
						}
					}
				} else if subDepth == 0 {
					allOuter = true
				}
			}
			rhsOuter := inOuterParen(w.depth) || kind == "LEFT" || kind == "FULL"
			expectJoinTarget = false
			j := i + 1
			for j < len(words) && (words[j].upper == "ONLY" || words[j].upper == "LATERAL") {
				j++
			}
			if j < len(words) && words[j].upper == "(" {
				if rhsOuter {
					outerParens[w.depth] = true
				}
				expectJoinTarget = true
			} else {
				parseRef(i+1, rhsOuter)
			}
		case w.upper == ",":
			if sc := scopes[subDepth]; sc != nil && sc.active && w.depth == sc.parenDepth {
				expectJoinTarget = false
				parseRef(i+1, inOuterParen(w.depth))
			}
		case queryRefEnds[w.upper]:
			if sc := scopes[subDepth]; sc != nil && w.depth == sc.parenDepth {
				delete(scopes, subDepth)
			}
		}
	}

	var tables []string
	for _, r := range refs {
		if r.Depth == 0 && r.Outer {
			tables = append(tables, r.Table)
		}
	}
	return tables, allOuter, refs
}

// selectQualifiers reads the top-level SELECT list (depth 0) and maps each
// unambiguously qualified column reference (e.g. `a.name AS account_name` or
// `a.id`) to its qualifier alias (`"a"`), plus `alias.*` and bare `*` wildcards.
func selectQualifiers(words []queryWord) (map[string]string, map[string]bool, bool) {
	selectIdx := -1
	selectCount := 0
	for i, w := range words {
		if w.depth == 0 && w.upper == "SELECT" {
			selectCount++
			if selectIdx < 0 {
				selectIdx = i
			}
		}
	}
	// Multiple top-level SELECTs (e.g. UNION) merge columns across branches.
	if selectIdx < 0 || selectCount > 1 {
		return nil, nil, false
	}
	start := selectIdx + 1
	if start < len(words) && words[start].depth == 0 {
		switch words[start].upper {
		case "ALL":
			start++
		case "DISTINCT":
			start++
			if start+1 < len(words) && words[start].depth == 0 && words[start].upper == "ON" && words[start+1].upper == "(" {
				start += 2
				for start < len(words) && (words[start].depth != 0 || words[start].upper != ")") {
					start++
				}
				if start < len(words) {
					start++
				}
			}
		}
	}
	end := len(words)
	for i := start; i < len(words); i++ {
		if words[i].depth == 0 && (words[i].upper == "FROM" || words[i].upper == "INTO" || queryRefEnds[words[i].upper]) {
			end = i
			break
		}
	}
	var aliases map[string]string
	var wildcards map[string]bool
	bareWildcard := false

	recordItem := func(seg []queryWord) {
		if len(seg) == 0 {
			return
		}
		if len(seg) == 1 && seg[0].upper == "*" {
			bareWildcard = true
			return
		}
		if len(seg) == 3 && seg[0].raw != "" && seg[0].upper != "LITERAL" && seg[1].upper == "." && seg[2].upper == "*" {
			if wildcards == nil {
				wildcards = map[string]bool{}
			}
			wildcards[seg[0].raw] = true
			return
		}
		if len(seg) == 5 && seg[0].raw != "" && seg[0].upper != "LITERAL" && seg[1].upper == "." &&
			seg[2].raw != "" && seg[2].upper != "LITERAL" && seg[3].upper == "." && seg[4].upper == "*" {
			if wildcards == nil {
				wildcards = map[string]bool{}
			}
			wildcards[seg[2].raw] = true
			return
		}
		// Match `[schema.]qual.col [[AS] out]`.
		ident := func(w queryWord) bool {
			return w.raw != "" && w.upper != "LITERAL" && w.depth == 0
		}
		var qual, col, out string
		switch {
		case len(seg) >= 3 && ident(seg[0]) && seg[1].upper == "." && ident(seg[2]):
			// Either `qual.col ...` or `schema.qual.col ...`.
			rest := seg[3:]
			if len(rest) >= 2 && rest[0].upper == "." && ident(rest[1]) {
				qual, col = seg[2].raw, rest[1].raw
				rest = rest[2:]
			} else {
				qual, col = seg[0].raw, seg[2].raw
			}
			switch len(rest) {
			case 0:
				out = col
			case 1:
				if ident(rest[0]) {
					out = rest[0].raw
				}
			case 2:
				if rest[0].upper == "AS" && ident(rest[1]) {
					out = rest[1].raw
				}
			}
		}
		if out == "" {
			return
		}
		if aliases == nil {
			aliases = map[string]string{}
		}
		if prev, exists := aliases[out]; exists && prev != qual {
			aliases[out] = ""
		} else {
			aliases[out] = qual
		}
	}

	segStart := start
	for i := start; i < end; i++ {
		if words[i].depth == 0 && words[i].upper == "," {
			recordItem(words[segStart:i])
			segStart = i + 1
		}
	}
	recordItem(words[segStart:end])
	return aliases, wildcards, bareWildcard
}

// QueryField is a field of a query's params or row type as both ORMs bind
// or read it.
type QueryField struct {
	// Name is the field, the member of the params or the row.
	Name string
	// Column is the result column a row field reads, unquoted: its
	// @column, else its name in snake case. Empty for a parameter.
	Column string
	// Def is the field.
	Def *ir.FieldDef
	// Class is what the value holds, as a column of its type would.
	Class ColumnClass
	// SQLType is the SQL type a column of the field has, as the DDL maps
	// it (ColumnType): what verification holds the type Postgres describes
	// to.
	SQLType string
	// Nullable is a field that may be null: Nullable<T> in the schema. A
	// row field that is not nullable is one the query must show is never
	// null.
	Nullable bool
	// Position is a parameter's $n, by first use; 0 for a row field and for
	// the order's parameter.
	Position int
}

// QueryModel is a query as both ORMs run it.
type QueryModel struct {
	// Name is the query's function, Type its class, Params and Row the
	// names of its types.
	Name   string
	Type   string
	Params string
	Row    string

	// Args are the params' fields the statement binds, in positional order;
	// the order's parameter is not one of them.
	Args []QueryField
	// RowFields are the row's fields, in declaration order.
	RowFields []QueryField

	// Text is the Postgres statement: a format string whose %s is the order's
	// fragment when the query has an unpaged OrderBy. SQLiteText is the same
	// statement with SQLite positional parameters (?1, ?2, ...).
	Text       string
	SQLiteText string

	// Dialects lists the dialects the query declares (empty means all).
	Dialects []string

	// NotNull are the row fields the query vouches are never null, by
	// name: the notNull option's and the SQL's @notNull hints.
	NotNull map[string]bool
	// OuterTables, AllOuter, JoinRefs, SelectAliases, WildcardAliases and
	// BareWildcard are ScanQuery's.
	OuterTables     []string
	AllOuter        bool
	JoinRefs        []QueryJoinRef
	SelectAliases   map[string]string
	WildcardAliases map[string]bool
	BareWildcard    bool

	// Tables are the shapes of the tables of the schema the SQL names,
	// sorted: each table's name and its columns' names, types and
	// nullability, which a lock's hash covers, so a change to a column the
	// query may read is a query to verify again. A projection's view the
	// SQL names is its model (ViewShape), and the shapes of the tables the
	// view reads join them (D95).
	Tables []string

	// TableTypes are the sorted, deduplicated DB schema table type names
	// (e.g. "LineItem", "Order") read by the query's FROM/JOIN clauses,
	// expanding any referenced projection views to their underlying DB
	// tables. Recorded in queries.lock so @subscribable operations backed
	// by a declared @query derive their watched tables automatically (#696).
	TableTypes []string

	// ViewNotNull are the columns of the projections' views the SQL names
	// that are never null, as view.column: each a required field of its
	// projection, whether it reads a source column or a projection
	// function (D95, #672). Postgres describes no view column as NOT NULL.
	ViewNotNull map[string]bool

	// Returns is what a call answers: ir.QueryReturnsMany, ir.QueryReturnsOne
	// or ir.QueryReturnsOptional (D95).
	Returns string

	// Audience are the query's :audience marks (#735), in the order of
	// their directives in Text, %A{0} the first; Unmarked the references
	// to an @audience table or a view of one that no mark holds, which
	// verification refuses.
	Audience []QueryAudienceMark
	Unmarked []string

	// Tenant are the query's :tenant marks (#923), in the order of their
	// directives in Text, %T{0} the first; TenantUnmarked the references
	// to a @tenantScoped table or a view of one that no mark holds, which
	// verification refuses.
	Tenant         []QueryTenantMark
	TenantUnmarked []string

	OrderBy *QueryOrderModel
	Page    *QueryPageModel
}

// QueryOrderModel is a query's dynamic sort: the parameter and its options,
// sorted by value.
type QueryOrderModel struct {
	Param   QueryField
	Options []QueryOrderOption
	Default string
}

// QueryOrderOption is a value of the order's enum and its fragment.
type QueryOrderOption struct {
	Value string
	SQL   string
}

// QueryPageModel is a paged query's statements: First reads the first page
// and After the page after a key, each the query's statement in a subquery
// ordered by Key, whose %d is the rows to read (a page and one more, to
// tell whether another follows). After binds the key's values after the
// query's own parameters. When the query also declares orderBy, Options holds
// one (First, After) pair per enum value, AllKey is the union of key fields
// across all options, and SharedKey marks fields present in every option.
type QueryPageModel struct {
	Key         []QueryField
	Desc        bool
	First       string
	After       string
	SQLiteFirst string
	SQLiteAfter string
	Options     []QueryPageOrderModel
	AllKey      []QueryField
	SharedKey   map[string]bool
}

// QueryPageOrderModel is one sort option of a paged query's orderBy: the
// enum value that picks it, its keyset fields and direction, and the Postgres
// and SQLite (First, After) statements built over that key.
type QueryPageOrderModel struct {
	Value       string
	Key         []QueryField
	Desc        bool
	First       string
	After       string
	SQLiteFirst string
	SQLiteAfter string
}

// QueryPageAlias is the alias a paged query's subquery is read through.
const QueryPageAlias = "q"

// QueryStatement is one statement verification prepares for a query: the
// query's text, with an order's option filled in, or a page's statement.
type QueryStatement struct {
	// Label says which, for an error: "", "order date", "first page",
	// "order date, first page", "order date, page after a key".
	Label string
	SQL   string
	// AfterKey is the key fields bound after the query's own args for a
	// page-after statement; empty for every other statement.
	AfterKey []QueryField
}

// RunsOn reports whether q runs on dialect.
func (q *QueryModel) RunsOn(dialect string) bool {
	if len(q.Dialects) == 0 {
		return true
	}
	return slices.Contains(q.Dialects, dialect)
}

// Statements are the statements of the query as Postgres runs them, each
// order option's and each page's, its format strings filled with a page
// of DefaultLimit rows.
// Each audience mark holds its PrepareCondition (#735).
func (q *QueryModel) Statements() []QueryStatement {
	return q.statements(false)
}

// SQLiteStatements are the statements of the query as SQLite runs them, with
// SQLite positional parameters (?1, ?2, ...).
func (q *QueryModel) SQLiteStatements() []QueryStatement {
	return q.statements(true)
}

func (q *QueryModel) statements(sqlite bool) []QueryStatement {
	marks := func(text string) string {
		if len(q.Audience) > 0 {
			text = FillAudienceMarks(text, func(i int) string { return q.Audience[i].PrepareCondition() })
		}
		if len(q.Tenant) > 0 {
			text = FillTenantMarks(text, func(i int) string { return q.Tenant[i].PrepareCondition() })
		}
		return text
	}
	base := q.Text
	if sqlite {
		base = q.SQLiteText
	}
	switch {
	case q.Page != nil && len(q.Page.Options) > 0:
		out := make([]QueryStatement, 0, len(q.Page.Options)*2)
		for _, opt := range q.Page.Options {
			first, after := opt.First, opt.After
			if sqlite {
				first, after = opt.SQLiteFirst, opt.SQLiteAfter
			}
			out = append(out,
				QueryStatement{Label: "order " + opt.Value + ", first page", SQL: fmt.Sprintf(marks(first), DefaultLimit+1)},
				QueryStatement{Label: "order " + opt.Value + ", page after a key", SQL: fmt.Sprintf(marks(after), DefaultLimit+1), AfterKey: opt.Key},
			)
		}
		return out
	case q.OrderBy != nil:
		out := make([]QueryStatement, 0, len(q.OrderBy.Options))
		for _, option := range q.OrderBy.Options {
			out = append(out, QueryStatement{Label: "order " + option.Value, SQL: fmt.Sprintf(marks(base), option.SQL)})
		}
		return out
	case q.Page != nil:
		first, after := q.Page.First, q.Page.After
		if sqlite {
			first, after = q.Page.SQLiteFirst, q.Page.SQLiteAfter
		}
		return []QueryStatement{
			{Label: "first page", SQL: fmt.Sprintf(marks(first), DefaultLimit+1)},
			{Label: "page after a key", SQL: fmt.Sprintf(marks(after), DefaultLimit+1), AfterKey: q.Page.Key},
		}
	}
	return []QueryStatement{{SQL: strings.ReplaceAll(marks(base), "%%", "%")}}
}

// QueriesOf models every query of schema (ir.Schema.Queries), in query
// name order, its types' imported enums and unions read from
// dependencies.
func QueriesOf(schema *ir.Schema, dependencies map[string]*ir.Schema) ([]QueryModel, error) {
	defs := schema.Queries()
	if len(defs) == 0 {
		return nil, nil
	}
	scalars := ScalarClasses(schema)
	sqlTypes := ScalarSQLTypes(schema)
	enums := EnumNames(schema, dependencies)
	unions := UnionNames(schema, dependencies)
	tables, err := TablesOf(schema, dependencies)
	if err != nil {
		return nil, err
	}
	shapes := map[string]string{}
	// reads are the tables each view reads, and notNull its columns that
	// are never null, by the view's name.
	reads := map[string][]string{}
	notNull := map[string][]string{}
	for _, t := range tables {
		columns := make([]string, len(t.Columns))
		for i, c := range t.Columns {
			nullability := "NULL"
			if c.Required || c.Key {
				nullability = "NOT NULL"
			}
			// A foreign key's column has no DDL type of its own in the
			// model; its class names the key's.
			typ := c.Type
			if typ == "" {
				typ = c.Class.SQLType
			}
			columns[i] = c.Name + " " + typ + " " + nullability
		}
		shapes[t.Name] = t.Name + "(" + strings.Join(columns, ", ") + ")"
	}
	tableNames := map[string]string{}
	sqlToType := map[string]string{}
	for _, t := range tables {
		tableNames[t.Type] = t.Name
		sqlToType[t.Name] = t.Type
	}
	for _, td := range schema.Projections() {
		def := td.Projection
		if def == nil {
			continue
		}
		if _, taken := shapes[def.Name]; taken {
			continue
		}
		shapes[def.Name] = ViewShape(schema, td, sqlTypes)
		for _, f := range td.Fields {
			if f != nil && f.Required {
				notNull[def.Name] = append(notNull[def.Name], def.Name+"."+ColumnNameOf(f.Name))
			}
		}
		for _, typ := range append([]string{def.Source}, joinTypes(def)...) {
			if name := tableNames[typ]; name != "" && !slices.Contains(reads[def.Name], name) {
				reads[def.Name] = append(reads[def.Name], name)
			}
		}
	}
	audience, err := audienceReadsOf(schema, dependencies, tables)
	if err != nil {
		return nil, err
	}
	tenantReads := tenantReadsOf(schema, tables)
	out := make([]QueryModel, 0, len(defs))
	for _, td := range defs {
		q, err := queryOf(schema, td, scalars, sqlTypes, enums, unions)
		if err != nil {
			return nil, fmt.Errorf("query %s: %w", td.Query.Name, err)
		}
		scan, err := ScanQuery(td.Query.SQL)
		if err != nil {
			return nil, fmt.Errorf("query %s: %w", td.Query.Name, err)
		}
		if q.Audience, q.Unmarked, err = audienceMarksOf(scan, audience); err != nil {
			return nil, fmt.Errorf("query %s: %w", td.Query.Name, err)
		}
		if q.Tenant, q.TenantUnmarked, err = tenantMarksOf(scan, tenantReads); err != nil {
			return nil, fmt.Errorf("query %s: %w", td.Query.Name, err)
		}
		named := map[string]bool{}
		var name func(string)
		name = func(table string) {
			if shape, ok := shapes[table]; ok && !named[table] {
				named[table] = true
				q.Tables = append(q.Tables, shape)
				for _, column := range notNull[table] {
					if q.ViewNotNull == nil {
						q.ViewNotNull = map[string]bool{}
					}
					q.ViewNotNull[column] = true
				}
				for _, read := range reads[table] {
					name(read)
				}
			}
		}
		for _, identifier := range scan.Identifiers {
			name(identifier)
		}
		sort.Strings(q.Tables)
		q.TableTypes = watchedTableTypesOf(scan, sqlToType, reads)
		out = append(out, q)
	}
	return out, nil
}

// watchedTableTypesOf resolves the DB table schema type names referenced by
// scan.TableRefs (FROM/JOIN/UPDATE targets), expanding projection view names
// to their underlying DB tables, sorted and deduplicated (#696).
func watchedTableTypesOf(scan QueryScan, sqlToType map[string]string, viewReads map[string][]string) []string {
	seen := map[string]bool{}
	var out []string
	addSQL := func(sqlName string) {
		if typ, ok := sqlToType[sqlName]; ok && !seen[typ] {
			seen[typ] = true
			out = append(out, typ)
		}
	}
	for _, ref := range scan.TableRefs {
		if _, ok := sqlToType[ref.Name]; ok {
			addSQL(ref.Name)
			continue
		}
		if underlying, ok := viewReads[ref.Name]; ok {
			for _, u := range underlying {
				addSQL(u)
			}
		}
	}
	sort.Strings(out)
	return out
}

// QueryTableTypes returns the sorted, deduplicated DB schema table type names
// read by the declared @query type td in schema (expanding referenced
// projection views to their underlying DB tables) (#696).
func QueryTableTypes(schema *ir.Schema, td *ir.TypeDef) ([]string, error) {
	if schema == nil || td == nil || td.Query == nil {
		return nil, nil
	}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		return nil, err
	}
	tableNames := make(map[string]string, len(tables))
	sqlToType := make(map[string]string, len(tables))
	for _, t := range tables {
		tableNames[t.Type] = t.Name
		sqlToType[t.Name] = t.Type
	}
	viewReads := map[string][]string{}
	for _, ptd := range schema.Projections() {
		def := ptd.Projection
		if def == nil {
			continue
		}
		for _, typ := range append([]string{def.Source}, joinTypes(def)...) {
			if name := tableNames[typ]; name != "" && !slices.Contains(viewReads[def.Name], name) {
				viewReads[def.Name] = append(viewReads[def.Name], name)
			}
		}
	}
	scan, err := ScanQuery(td.Query.SQL)
	if err != nil {
		return nil, err
	}
	return watchedTableTypesOf(scan, sqlToType, viewReads), nil
}

func queryOf(schema *ir.Schema, td *ir.TypeDef, scalars map[string]ScalarClass, sqlTypes map[string]string, enums, unions map[string]bool) (QueryModel, error) {
	def := td.Query
	q := QueryModel{
		Name:     def.Name,
		Type:     td.Name,
		Params:   def.Params,
		Row:      def.Row,
		Dialects: append([]string(nil), def.Dialects...),
		NotNull:  map[string]bool{},
		Returns:  def.Returning(),
	}
	params := schema.Types[def.Params]
	row := schema.Types[def.Row]
	if params == nil || row == nil {
		return q, fmt.Errorf("its params type %s or row type %s is not a type of the schema", def.Params, def.Row)
	}
	field := func(f *ir.FieldDef) QueryField {
		scalar, isScalar := scalars[f.TypeRef.Name]
		class := ClassifyColumn(f, schema, scalar, isScalar, enums[f.TypeRef.Name], unions[f.TypeRef.Name])
		class.SQLType = ElementType(f.TypeRef.Name, sqlTypes)
		return QueryField{Name: f.Name, Def: f, Class: class, SQLType: ColumnType(schema, f, sqlTypes), Nullable: !f.Required}
	}
	for _, f := range row.Fields {
		rf := field(f)
		rf.Column = ColumnName(f)
		q.RowFields = append(q.RowFields, rf)
	}

	scan, err := ScanQuery(def.SQL)
	if err != nil {
		return q, err
	}
	q.OuterTables, q.AllOuter, q.JoinRefs = scan.OuterTables, scan.AllOuter, scan.JoinRefs
	q.SelectAliases, q.WildcardAliases, q.BareWildcard = scan.SelectAliases, scan.WildcardAliases, scan.BareWildcard
	for _, name := range append(append([]string(nil), def.NotNull...), scan.NotNull...) {
		q.NotNull[name] = true
	}

	orderParam := ""
	if def.OrderBy != nil && def.Page == nil {
		orderParam = def.OrderBy.Param
	}
	positions := map[string]int{}
	var b, sb strings.Builder
	at := 0
	audienceMarks := 0
	tenantMarks := 0
	// writeMarks writes the text up to before and the directive of each
	// :audience (#735) and :tenant (#923) mark that comes before it, in
	// source order.
	writeMarks := func(before int) {
		for {
			hasAudience := audienceMarks < len(scan.Audience) && scan.Audience[audienceMarks].Start < before
			hasTenant := tenantMarks < len(scan.Tenant) && scan.Tenant[tenantMarks].Start < before
			if !hasAudience && !hasTenant {
				return
			}
			if hasAudience && (!hasTenant || scan.Audience[audienceMarks].Start < scan.Tenant[tenantMarks].Start) {
				use := scan.Audience[audienceMarks]
				chunk := strings.ReplaceAll(def.SQL[at:use.Start], "%", "%%")
				b.WriteString(chunk)
				sb.WriteString(chunk)
				dir := QueryAudienceMark{}.directive(audienceMarks)
				b.WriteString(dir)
				sb.WriteString(dir)
				at = use.End
				audienceMarks++
				continue
			}
			use := scan.Tenant[tenantMarks]
			chunk := strings.ReplaceAll(def.SQL[at:use.Start], "%", "%%")
			b.WriteString(chunk)
			sb.WriteString(chunk)
			dir := QueryTenantMark{}.Directive(tenantMarks)
			b.WriteString(dir)
			sb.WriteString(dir)
			at = use.End
			tenantMarks++
		}
	}
	for _, use := range scan.Params {
		if use.Start >= scan.End {
			break
		}
		writeMarks(use.Start)
		chunk := strings.ReplaceAll(def.SQL[at:use.Start], "%", "%%")
		b.WriteString(chunk)
		sb.WriteString(chunk)
		at = use.End
		pf := FieldNamed(params, use.Name)
		if pf == nil {
			return q, fmt.Errorf(":%s is no field of its params type %s", use.Name, def.Params)
		}
		if use.Name == orderParam {
			b.WriteString("%s")
			sb.WriteString("%s")
			continue
		}
		n, ok := positions[use.Name]
		if !ok {
			n = len(positions) + 1
			positions[use.Name] = n
			arg := field(pf)
			arg.Position = n
			q.Args = append(q.Args, arg)
		}
		fmt.Fprintf(&b, "$%d", n)
		fmt.Fprintf(&sb, "?%d", n)
	}
	writeMarks(scan.End)
	tail := strings.ReplaceAll(def.SQL[at:scan.End], "%", "%%")
	b.WriteString(tail)
	sb.WriteString(tail)
	q.Text = strings.TrimSpace(b.String())
	q.SQLiteText = strings.TrimSpace(sb.String())

	if def.OrderBy != nil {
		pf := FieldNamed(params, def.OrderBy.Param)
		if pf == nil {
			return q, fmt.Errorf("its orderBy param %s is no field of its params type %s", def.OrderBy.Param, def.Params)
		}
		order := &QueryOrderModel{Param: field(pf), Default: def.OrderBy.Default}
		for _, value := range def.OrderBy.OptionValues() {
			order.Options = append(order.Options, QueryOrderOption{Value: value, SQL: def.OrderBy.Options[value]})
		}
		q.OrderBy = order
	}
	resolveRowKey := func(names []string) ([]QueryField, error) {
		key := make([]QueryField, 0, len(names))
		for _, name := range names {
			found := false
			for _, rf := range q.RowFields {
				if rf.Name == name {
					key = append(key, rf)
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("its page key %s is no field of its row type %s", name, def.Row)
			}
		}
		return key, nil
	}
	pgPlaceholder := func(n int) string { return fmt.Sprintf("$%d", n) }
	sqlitePlaceholder := func(n int) string { return fmt.Sprintf("?%d", n) }
	if def.Page != nil {
		key, err := resolveRowKey(def.Page.Key)
		if err != nil {
			return q, err
		}
		page := &QueryPageModel{Key: key, Desc: def.Page.Desc, SharedKey: map[string]bool{}}
		if def.OrderBy != nil && len(def.OrderBy.PageOptions) > 0 {
			seenAll := map[string]bool{}
			for _, rf := range page.Key {
				page.AllKey = append(page.AllKey, rf)
				seenAll[rf.Name] = true
			}
			counts := map[string]int{}
			for _, value := range def.OrderBy.OptionValues() {
				po := def.OrderBy.PageOptions[value]
				optKey, err := resolveRowKey(po.Key)
				if err != nil {
					return q, err
				}
				first, after := queryPageStatements(q.Text, optKey, len(q.Args), po.Desc, pgPlaceholder)
				sqFirst, sqAfter := queryPageStatements(q.SQLiteText, optKey, len(q.Args), po.Desc, sqlitePlaceholder)
				page.Options = append(page.Options, QueryPageOrderModel{
					Value:       value,
					Key:         optKey,
					Desc:        po.Desc,
					First:       first,
					After:       after,
					SQLiteFirst: sqFirst,
					SQLiteAfter: sqAfter,
				})
				for _, rf := range optKey {
					counts[rf.Name]++
					if !seenAll[rf.Name] {
						seenAll[rf.Name] = true
						page.AllKey = append(page.AllKey, rf)
					}
				}
			}
			for _, rf := range page.AllKey {
				if counts[rf.Name] == len(page.Options) {
					page.SharedKey[rf.Name] = true
				}
			}
		} else {
			page.First, page.After = queryPageStatements(q.Text, page.Key, len(q.Args), page.Desc, pgPlaceholder)
			page.SQLiteFirst, page.SQLiteAfter = queryPageStatements(q.SQLiteText, page.Key, len(q.Args), page.Desc, sqlitePlaceholder)
			page.AllKey = append([]QueryField(nil), page.Key...)
			for _, rf := range page.Key {
				page.SharedKey[rf.Name] = true
			}
		}
		q.Page = page
	}
	return q, nil
}

// queryPageStatements are a paged query's statements over text, the
// query's statement, whose args parameters come first: the first page, and
// the page after a key, whose values bind next. Leading key fields may be
// nullable (D86, D112): their ORDER BY terms carry NULLS LAST in either
// direction, and After expands into a null-aware lexicographic predicate
// matching table paging semantics.
func queryPageStatements(text string, key []QueryField, args int, desc bool, placeholder func(int) string) (first, after string) {
	comparison, direction := ">", "ASC"
	if desc {
		comparison, direction = "<", "DESC"
	}
	columns := make([]string, len(key))
	order := make([]string, len(key))
	values := make([]string, len(key))
	hasNullable := false
	for i, f := range key {
		columns[i] = QueryPageAlias + "." + QuoteIdentifier(f.Column)
		if f.Nullable {
			hasNullable = true
			order[i] = columns[i] + " " + direction + " NULLS LAST"
		} else {
			order[i] = columns[i] + " " + direction
		}
		values[i] = placeholder(args + i + 1)
	}
	// The subquery ends on a line of its own, so a comment on the query's
	// last line ends before it.
	from := "SELECT * FROM (" + text + "\n) AS " + QueryPageAlias
	orderBy := " ORDER BY " + strings.Join(order, ", ") + " LIMIT %d"
	first = from + orderBy
	if !hasNullable {
		after = from + " WHERE (" + strings.Join(columns, ", ") + ") " + comparison + " (" + strings.Join(values, ", ") + ")" + orderBy
		return first, after
	}
	// Putting col <cmp> val and col = val before val IS NULL / IS NOT NULL lets
	// Postgres infer every key parameter's type on PREPARE without explicit casts.
	branches := make([]string, 0, len(key))
	prefixes := make([]string, 0, len(key))
	for i, f := range key {
		col, val := columns[i], values[i]
		var afterTerm, eqTerm string
		if f.Nullable {
			afterTerm = "((" + col + " " + comparison + " " + val + ") OR (" + col + " IS NULL AND " + val + " IS NOT NULL))"
			eqTerm = "((" + col + " = " + val + ") OR (" + col + " IS NULL AND " + val + " IS NULL))"
		} else {
			afterTerm = col + " " + comparison + " " + val
			eqTerm = col + " = " + val
		}
		if len(prefixes) == 0 {
			branches = append(branches, afterTerm)
		} else {
			branches = append(branches, "("+strings.Join(prefixes, " AND ")+" AND "+afterTerm+")")
		}
		if i+1 < len(key) {
			prefixes = append(prefixes, eqTerm)
		}
	}
	after = from + " WHERE (" + strings.Join(branches, " OR ") + ")" + orderBy
	return first, after
}

// QueryValueProblem is why a field of a query's params or row type cannot
// cross between a query and its language types, or "". The ORMs bind and
// read scalars (including POINT and INTERVAL), enums, lists of scalars or
// enums, JSON values (Generic.JSON, @jsonField types, JsonField<T>, maps,
// T[][], unions), and vectors; object types without @jsonField, lists of
// JSON values or vectors, relations, GEOGRAPHY/GEOMETRY, and Encrypted<T>
// fields are refused.
func QueryValueProblem(schema *ir.Schema, f *ir.FieldDef) string {
	ref := f.TypeRef
	target := schema.Types[ref.Name]
	sqlType := strings.ToUpper(ColumnType(schema, f, ScalarSQLTypes(schema)))
	json := f.JsonField || (target != nil && target.JsonField) || ref.Name == "Generic.JSON"
	switch {
	case f.EncryptedAtRest:
		return "an Encrypted<T> field; a query reads and binds a column's value, never a sealed one"
	case f.Relation != nil || f.HasMany || f.ManyToMany || (target != nil && target.Role == ir.RoleDBTable && !target.JsonField && !f.JsonField):
		return "a relation; a query's field holds the key's scalar, such as Identity.UUID"
	case target != nil && !target.JsonField && !f.JsonField && !ref.IsMap && !ref.IsArrayOfArrays:
		return "an object type; mark the type @jsonField to read and bind it as JSON"
	case ref.IsArray && !ref.IsArrayOfArrays && (json || ref.Name == ir.VectorScalarName):
		return "a list of JSON values or vectors, which no query codec reads yet; hold it as Generic.JSON"
	case ref.Name == ir.VectorScalarName && f.ValidateDimensions == nil:
		return "an Embedding.Vector without dimensions; give it Validate<Embedding.Vector, { dimensions: n }>"
	case strings.HasPrefix(sqlType, "GEOGRAPHY"), strings.HasPrefix(sqlType, "GEOMETRY"):
		return "a " + strings.TrimSuffix(sqlType, "[]") + " value, which no query codec reads yet"
	}
	return ""
}

// ViewShape is the model of a projection's view as a lock's hash covers it
// (D95): its relation, its source, its joins, its row rules and its
// collapse, and each column's name, SQL type, nullability and what it
// reads, so a change to the declaration, which sqlgen writes as a new view,
// is a query over the view to verify again. The migration stamp, which
// names the file the view is written to, is left out.
func ViewShape(schema *ir.Schema, td *ir.TypeDef, sqlTypes map[string]string) string {
	type column struct {
		Name     string                     `json:"name"`
		Type     string                     `json:"type"`
		Nullable bool                       `json:"nullable,omitempty"`
		From     string                     `json:"from,omitempty"`
		Function *ir.ProjectionFunctionCall `json:"function,omitempty"`
	}
	var in struct {
		Def     ir.ProjectionDef `json:"def"`
		Columns []column         `json:"columns"`
	}
	if td.Projection != nil {
		in.Def = *td.Projection
	}
	in.Def.Migration = ""
	for _, f := range td.Fields {
		if f == nil {
			continue
		}
		c := column{Name: ColumnNameOf(f.Name), Type: ColumnType(schema, f, sqlTypes), Nullable: !f.Required, Function: f.ProjectedFunction}
		if f.ProjectedFunction == nil {
			c.From = f.ProjectionSource()
		}
		in.Columns = append(in.Columns, c)
	}
	data, _ := json.Marshal(in)
	return "view " + in.Def.Relation() + " " + string(data)
}

// joinTypes are the types a projection joins, in declaration order.
func joinTypes(def *ir.ProjectionDef) []string {
	types := make([]string, 0, len(def.Joins))
	for _, j := range def.Joins {
		if j != nil {
			types = append(types, j.Type)
		}
	}
	return types
}
