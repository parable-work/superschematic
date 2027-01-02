package sqlutil

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// What a column says beyond its type (D83): the DEFAULT a field's
// Default<T, V> gives it, and the CHECK its enum or its Validate rules
// give it. sqlgen writes both into create.sql, the migration planner
// diffs them, and verification refuses a required user column whose
// default the DDL cannot carry.

// sqlTypeBase is a column type's name without its modifiers or array
// brackets, upper-cased: "VARCHAR(80)" is VARCHAR.
func sqlTypeBase(columnType string) string {
	t := strings.TrimSuffix(strings.TrimSpace(columnType), "[]")
	if i := strings.IndexByte(t, '('); i >= 0 {
		t = t[:i]
	}
	return strings.ToUpper(strings.Join(strings.Fields(t), " "))
}

// IsTextType reports whether a column type holds text: TEXT, VARCHAR,
// CHAR or CITEXT.
func IsTextType(columnType string) bool {
	switch sqlTypeBase(columnType) {
	case "TEXT", "VARCHAR", "CHAR", "CHARACTER", "CHARACTER VARYING", "CITEXT":
		return true
	}
	return false
}

// isIntegerType reports whether a column type holds integers.
func isIntegerType(columnType string) bool {
	switch sqlTypeBase(columnType) {
	case "SMALLINT", "INTEGER", "INT", "BIGINT":
		return true
	}
	return false
}

// IsNumberType reports whether a column type holds numbers.
func IsNumberType(columnType string) bool {
	switch sqlTypeBase(columnType) {
	case "REAL", "DOUBLE PRECISION", "NUMERIC", "DECIMAL":
		return true
	}
	return isIntegerType(columnType)
}

// scalarColumn reports whether field's column holds one value of its own,
// as the database sees it: not a list, a map or a JSON value, and not an
// Encrypted<T> field's ciphertext (D85), whose Validate rules bound the
// plaintext, which the decoders check, and never the text stored.
func scalarColumn(field *ir.FieldDef, columnType string) bool {
	return !field.EncryptedAtRest && !field.JsonField && !field.TypeRef.IsArray && !field.TypeRef.IsMap &&
		!strings.HasSuffix(columnType, "[]") && sqlTypeBase(columnType) != "JSONB"
}

// ColumnDefault returns the DEFAULT the column of field, of type
// columnType, takes from the field's Default<T, V>: V as a SQL literal.
// ok is false for a field with no default and for one whose default stays
// the decoders' alone:
//
//   - an optional field: its column defaults to NULL, which the ORMs write
//     for a value left unset, and the Go ORM leaves an optional zero out of
//     an insert;
//   - a key, a native list, one JSON value of a class or an Encrypted<T>
//     field;
//   - a column whose type is not text, a boolean or a number, such as a
//     UUID, a time or a duration, whose stored form is not the form V is
//     written in.
//
// An enum is text, so its member's value is a quoted literal. V "now" on
// a date, time or timestamp (codegen.DefaultNow, D88) is the time of the
// insert, NowDefault. A relation with onDelete "SET DEFAULT" carries its
// Default even when nullable, and a relation targeting a UUID key accepts
// a canonical hyphenated UUID literal. When the scalar holds any JSON
// value (ir.ScalarDef.IsAnyJSON), a single
// required one's V is JSON text, and its JSONB column's DEFAULT the value
// it parses to, '[]'::jsonb (#1055). A list or a map that a JSON column holds
// (kind, JSONKindOf) has its default the same way, its keys sorted.
func ColumnDefault(field *ir.FieldDef, columnType string, scalar *ir.ScalarDef, kind JSONKind) (string, bool) {
	isSetDefaultRel := field.Relation != nil && field.Relation.OnDelete == "SET DEFAULT"
	if kind != "" && (field.TypeRef.IsArray || field.TypeRef.IsMap) {
		if field.Default == nil || !field.Required {
			return "", false
		}
		value, err := JSONKindDefault(*field.Default, kind, field.ValidateListMin, field.ValidateListMax)
		if err != nil {
			return "", false
		}
		return QuoteLiteral(value) + jsonCast(columnType), true
	}
	if scalar.IsAnyJSON() && field.Default != nil && field.Required && !field.Key && !field.EncryptedAtRest &&
		!field.TypeRef.IsArray && !field.TypeRef.IsMap {
		if cast := jsonCast(columnType); cast != "" {
			if value, ok := codegen.JSONDefault(*field.Default); ok {
				return QuoteLiteral(value) + cast, true
			}
		}
		return "", false
	}
	if field.Default == nil || (!field.Required && !isSetDefaultRel) || field.Key || !scalarColumn(field, columnType) {
		return "", false
	}
	v := *field.Default
	if codegen.IsDefaultNow(field.TypeRef.Name, field.Default, scalar) {
		now := NowDefault(columnType, field.TypeRef.Name, scalar)
		return now, now != ""
	}
	switch {
	case IsTextType(columnType):
		return QuoteLiteral(v), true
	case field.Relation != nil && sqlTypeBase(columnType) == "UUID":
		if uuidLiteral.MatchString(v) {
			return QuoteLiteral(strings.ToLower(v)), true
		}
	case sqlTypeBase(columnType) == "BOOLEAN":
		if v == "true" || v == "false" {
			return v, true
		}
	case isIntegerType(columnType):
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return strconv.FormatInt(n, 10), true
		}
	case IsNumberType(columnType):
		// As written, so a NUMERIC keeps every digit.
		if numberLiteral.MatchString(v) {
			return v, true
		}
	}
	return "", false
}

// jsonCast is the cast that makes a string literal a value of a JSON
// column of type columnType, or "" for a column that is none.
func jsonCast(columnType string) string {
	if strings.HasSuffix(strings.TrimSpace(columnType), "[]") {
		return ""
	}
	switch sqlTypeBase(columnType) {
	case "JSONB":
		return "::jsonb"
	case "JSON":
		return "::json"
	}
	return ""
}

// numberLiteral is a number as SQL and JSON both write it.
var numberLiteral = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]+)?$`)

// uuidLiteral is a canonical hyphenated UUID literal.
var uuidLiteral = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// CommentText is a description as a COMMENT ON literal or a -- comment can
// hold it: a NUL, which no PostgreSQL text holds and which ends a
// statement SQLite reads, and each invalid UTF-8 byte, which PostgreSQL
// refuses, are U+FFFD (#1223). Text without them comes back unchanged.
func CommentText(s string) string {
	if !strings.ContainsRune(s, 0) && utf8.ValidString(s) {
		return s
	}
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\ufffd"), "\x00", "\ufffd")
}

// QuoteLiteral renders s as a SQL string literal.
func QuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// Unquote is one quoted SQL string literal or identifier as what it holds:
// its quotes stripped and each quote inside, which quoting doubles, made
// one again, so the literal QuoteLiteral writes for it's unquotes to it's
// and the identifier "a""b" to a"b. s not wrapped in a pair of either
// quote is returned as it is, so an identifier QuoteIdentifier left bare
// unquotes to itself.
func Unquote(s string) string {
	if len(s) < 2 {
		return s
	}
	q := s[0]
	if (q != '\'' && q != '"') || s[len(s)-1] != q {
		return s
	}
	quote := string(q)
	return strings.ReplaceAll(s[1:len(s)-1], quote+quote, quote)
}

// isListColumn reports whether field's column holds a 1D non-JSONB, non-map,
// non-encrypted list (a native Postgres array and a SQLite JSON array).
func isListColumn(field *ir.FieldDef, columnType string) bool {
	return !field.EncryptedAtRest && !field.JsonField && !field.TypeRef.IsMap &&
		field.TypeRef.IsArray && !field.TypeRef.IsArrayOfArrays &&
		strings.HasSuffix(strings.TrimSpace(columnType), "[]") && sqlTypeBase(columnType) != "JSONB"
}

// Check is the CHECK constraint a field gives its column (D83): the values
// its enum allows, the bounds and pattern of its Validate rules and scalar,
// a 1D list's length and enum-element rules, or the kind of JSON its type
// says. A field has at most one; its rules are ANDed. NULL passes every
// check, so a nullable column stays nullable.
type Check struct {
	// Column is the column's name.
	Column string
	// In lists the serialized values of a scalar enum's members, in
	// declaration order: all of them, or the ones Validate's in names.
	In []string
	// ElementsIn lists the serialized values of a 1D enum list's members,
	// in declaration order (Postgres only: col <@ ARRAY[...]::text[]).
	ElementsIn []string
	// Min and Max bound a number column (Validate min/max intersected with
	// the scalar's Minimum/Maximum).
	Min, Max *float64
	// MinLength and MaxLength bound a text column's length in characters,
	// code points as every validator counts them (Validate minLength and
	// maxLength intersected with the scalar's MinLength/MaxLength).
	MinLength, MaxLength *int
	// Pattern holds a text column to a Postgres regular expression
	// (Validate pattern or the scalar's Pattern, when Postgres accepts it;
	// omitted on SQLite, which has no built-in REGEXP function).
	Pattern string
	// ListMin and ListMax bound a 1D list column's element count (Validate
	// listMin and listMax), a JSON list's too.
	ListMin, ListMax *int
	// JSON is the one kind of JSON value a JSON column holds (JSONKindOf).
	// JSON's null is another, which the check refuses. JSONAsText is a column
	// of Postgres's type JSON, which keeps the text, and none of JSONB.
	JSON       JSONKind
	JSONAsText bool
	// Variant holds a variant field's JSON column to the member its sibling
	// column names (D149); its predicate differs by dialect.
	Variant *VariantCheck
	// Row holds a row to a @check declaration, across its columns, and
	// Column is then empty.
	Row *RowCheck
}

// ColumnCheck returns the check of field's column, named column and of
// type columnType: a scalar enum column's members (enum is the field's
// enum, nil when its type is none), a scalar number column's bounds
// (Validate intersected with scalar.Minimum/Maximum), a scalar text
// column's length bounds and Postgres-safe pattern (Validate intersected
// with scalar.MinLength/MaxLength and scalar.Pattern), a 1D non-JSONB
// list column's listMin/listMax and enum-element membership, or the kind of
// JSON a JSON column holds (kind, JSONKindOf) with a list's listMin/listMax.
// ok is false when the column has none: a column of any JSON value, an
// Encrypted<T> field, or a column with no expressible rules.
func ColumnCheck(field *ir.FieldDef, column, columnType string, enum *ir.EnumDef, scalar *ir.ScalarDef, kind JSONKind) (Check, bool) {
	if kind != "" {
		c := Check{Column: column, JSON: kind, JSONAsText: jsonCast(columnType) == "::json"}
		if field.TypeRef.IsArray && !field.TypeRef.IsMap {
			c.ListMin, c.ListMax = copyIntPtr(field.ValidateListMin), copyIntPtr(field.ValidateListMax)
		}
		return c, true
	}
	if isListColumn(field, columnType) {
		c := Check{
			Column:  column,
			ListMin: copyIntPtr(field.ValidateListMin),
			ListMax: copyIntPtr(field.ValidateListMax),
		}
		if enum != nil && IsTextType(columnType) {
			c.ElementsIn = EnumValues(enum)
		}
		return c, c.ListMin != nil || c.ListMax != nil || len(c.ElementsIn) > 0
	}
	if !scalarColumn(field, columnType) {
		return Check{}, false
	}
	c := Check{Column: column}
	switch {
	case enum != nil && IsTextType(columnType):
		c.In = enumPart(enum, field.ValueRules)
		return c, len(c.In) > 0
	case IsNumberType(columnType):
		var sMin, sMax *int64
		if scalar != nil {
			sMin, sMax = scalar.Minimum, scalar.Maximum
		}
		c.Min = tighterMinFloat(field.ValidateMin, sMin)
		c.Max = tighterMaxFloat(field.ValidateMax, sMax)
		return c, c.Min != nil || c.Max != nil
	case IsTextType(columnType):
		var sMinL, sMaxL int
		if scalar != nil {
			sMinL, sMaxL = scalar.MinLength, scalar.MaxLength
		}
		c.MinLength = tighterMinInt(field.ValidateMinLength, sMinL)
		c.MaxLength = tighterMaxInt(field.ValidateMaxLength, sMaxL)
		c.Pattern = checkPattern(field, scalar)
		return c, c.MinLength != nil || c.MaxLength != nil || c.Pattern != ""
	}
	return Check{}, false
}

// enumPart returns the serialized values of the members a value of enum may
// hold under rules, in declaration order: all, or the ones its in names.
func enumPart(enum *ir.EnumDef, rules ir.ValueRules) []string {
	values := EnumValues(enum)
	if !rules.HasIn() {
		return values
	}
	return slices.DeleteFunc(slices.Clone(values), func(value string) bool { return !slices.Contains(rules.ValidateIn, value) })
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func tighterMinFloat(field *float64, scalar *int64) *float64 {
	switch {
	case field == nil && scalar == nil:
		return nil
	case field == nil:
		v := float64(*scalar)
		return &v
	case scalar == nil:
		v := *field
		return &v
	default:
		v := *field
		if s := float64(*scalar); s > v {
			v = s
		}
		return &v
	}
}

func tighterMaxFloat(field *float64, scalar *int64) *float64 {
	switch {
	case field == nil && scalar == nil:
		return nil
	case field == nil:
		v := float64(*scalar)
		return &v
	case scalar == nil:
		v := *field
		return &v
	default:
		v := *field
		if s := float64(*scalar); s < v {
			v = s
		}
		return &v
	}
}

func tighterMinInt(field *int, scalar int) *int {
	switch {
	case field == nil && scalar <= 0:
		return nil
	case field == nil:
		v := scalar
		return &v
	case scalar <= 0:
		v := *field
		return &v
	default:
		v := *field
		if scalar > v {
			v = scalar
		}
		return &v
	}
}

func tighterMaxInt(field *int, scalar int) *int {
	switch {
	case field == nil && scalar <= 0:
		return nil
	case field == nil:
		v := scalar
		return &v
	case scalar <= 0:
		v := *field
		return &v
	default:
		v := *field
		if scalar < v {
			v = scalar
		}
		return &v
	}
}

func checkPattern(field *ir.FieldDef, scalar *ir.ScalarDef) string {
	if field.ValidatePattern != "" && PostgresPatternOK(field.ValidatePattern) {
		return field.ValidatePattern
	}
	if scalar != nil && scalar.Pattern != "" && PostgresPatternOK(scalar.Pattern) {
		return scalar.Pattern
	}
	return ""
}

// PostgresPatternOK reports whether pattern is a regular expression that
// Postgres's ~ operator compiles and evaluates with the same meaning as
// RE2/ECMAScript validators. It rejects malformed patterns, lookarounds,
// backreferences, possessive quantifiers, atomic/named groups, inline flag
// modifiers, escapes Postgres rejects or interprets differently (such as
// \b/\B, \p/\P, \z/\Z, \Q/\E, \x{...}, \u{...}, octal/backref digits),
// and unescaped hyphens inside bracket expressions that Postgres refuses
// as invalid character ranges (such as [A-Za-z0-9-_]).
func PostgresPatternOK(pattern string) bool {
	if pattern == "" || strings.IndexByte(pattern, 0) >= 0 {
		return false
	}
	// Go's RE2 syntax parser rejects unbalanced delimiters, invalid
	// quantifiers, lookarounds, backreferences, atomic groups, possessive
	// quantifiers, and JS (?<name>...) groups.
	if _, err := syntax.Parse(pattern, syntax.Perl); err != nil {
		return false
	}

	const (
		classItemNone = iota
		classItemChar
		classItemRange
		classItemMulti
	)

	inClass := false
	classStart := false
	prevKind := classItemNone
	pendingRange := false

	for i := 0; i < len(pattern); {
		ch := pattern[i]
		if !inClass {
			switch ch {
			case '\\':
				next, _, ok := postgresEscapeOK(pattern, i, false)
				if !ok {
					return false
				}
				i = next
			case '(':
				if i+1 < len(pattern) && pattern[i+1] == '?' {
					// Allow non-capturing groups (?:...) only; reject
					// inline flags, named groups, lookarounds, etc.
					if i+2 >= len(pattern) || pattern[i+2] != ':' {
						return false
					}
					i += 3
				} else {
					i++
				}
			case '[':
				inClass = true
				classStart = true
				prevKind = classItemNone
				pendingRange = false
				i++
				if i < len(pattern) && pattern[i] == '^' {
					i++
				}
			case '{':
				next, ok := postgresRepetitionOK(pattern, i)
				if !ok {
					return false
				}
				i = next
			default:
				_, size := utf8.DecodeRuneInString(pattern[i:])
				i += size
			}
			continue
		}

		// Inside a bracket expression [...].
		switch {
		case ch == ']' && !classStart:
			if pendingRange {
				return false
			}
			inClass = false
			i++
		case ch == '[' && i+1 < len(pattern) && (pattern[i+1] == ':' || pattern[i+1] == '.' || pattern[i+1] == '='):
			if pendingRange {
				return false
			}
			delim := pattern[i+1]
			closeSeq := string([]byte{delim, ']'})
			end := strings.Index(pattern[i+2:], closeSeq)
			if end < 0 {
				return false
			}
			i += 2 + end + 2
			classStart = false
			prevKind = classItemMulti
		case ch == '\\':
			next, kind, ok := postgresEscapeOK(pattern, i, true)
			if !ok {
				return false
			}
			if pendingRange {
				if kind != classItemChar {
					return false
				}
				pendingRange = false
				prevKind = classItemRange
			} else {
				prevKind = kind
			}
			classStart = false
			i = next
		case ch == '-':
			if classStart || (i+1 < len(pattern) && pattern[i+1] == ']') {
				if pendingRange {
					return false
				}
				prevKind = classItemChar
				classStart = false
				i++
				continue
			}
			// Range operator: requires a single character before it, not a
			// completed range (e.g. [0-9-_]) or shorthand class (e.g. [\w-_]).
			if pendingRange || prevKind != classItemChar {
				return false
			}
			pendingRange = true
			i++
		default:
			_, size := utf8.DecodeRuneInString(pattern[i:])
			if pendingRange {
				pendingRange = false
				prevKind = classItemRange
			} else {
				prevKind = classItemChar
			}
			classStart = false
			i += size
		}
	}
	return !inClass
}

func postgresEscapeOK(pattern string, i int, inClass bool) (next int, kind int, ok bool) {
	const (
		classItemChar  = 1
		classItemMulti = 3
	)
	if i+1 >= len(pattern) {
		return 0, 0, false
	}
	c := pattern[i+1]
	switch c {
	case 'd', 'D', 'w', 'W', 's', 'S':
		return i + 2, classItemMulti, true
	case 't', 'n', 'r', 'f', 'v', 'a':
		return i + 2, classItemChar, true
	case 'A':
		if inClass {
			return 0, 0, false
		}
		return i + 2, classItemMulti, true
	case 'x':
		// Postgres \x consumes all following hex digits, unlike RE2/JS \xHH.
		if i+3 < len(pattern) && isHexByte(pattern[i+2]) && isHexByte(pattern[i+3]) &&
			(i+4 >= len(pattern) || !isHexByte(pattern[i+4])) {
			return i + 4, classItemChar, true
		}
		return 0, 0, false
	case 'u':
		if i+5 < len(pattern) && isHexByte(pattern[i+2]) && isHexByte(pattern[i+3]) && isHexByte(pattern[i+4]) && isHexByte(pattern[i+5]) {
			return i + 6, classItemChar, true
		}
		return 0, 0, false
	}
	if isASCIIPunct(c) {
		return i + 2, classItemChar, true
	}
	return 0, 0, false
}

// postgresRepetitionOK checks a '{' outside a bracket expression. If it
// opens a {m}, {m,} or {m,n} quantifier, Postgres rejects counts above 255
// (DUPMAX). A literal '{' that is not a quantifier advances by one byte.
func postgresRepetitionOK(pattern string, i int) (int, bool) {
	j := i + 1
	start1 := j
	for j < len(pattern) && pattern[j] >= '0' && pattern[j] <= '9' {
		j++
	}
	if j == start1 {
		return i + 1, true
	}
	if j < len(pattern) && pattern[j] == '}' {
		n, err := strconv.Atoi(pattern[start1:j])
		return j + 1, err == nil && n <= 255
	}
	if j >= len(pattern) || pattern[j] != ',' {
		return i + 1, true
	}
	n1, err := strconv.Atoi(pattern[start1:j])
	if err != nil || n1 > 255 {
		return 0, false
	}
	j++
	start2 := j
	for j < len(pattern) && pattern[j] >= '0' && pattern[j] <= '9' {
		j++
	}
	if j >= len(pattern) || pattern[j] != '}' {
		return i + 1, true
	}
	if j > start2 {
		n2, err := strconv.Atoi(pattern[start2:j])
		if err != nil || n2 > 255 {
			return 0, false
		}
	}
	return j + 1, true
}

func isHexByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

func isASCIIPunct(b byte) bool {
	return (b >= '!' && b <= '/') || (b >= ':' && b <= '@') || (b >= '[' && b <= '`') || (b >= '{' && b <= '~')
}

// EnumValues lists the serialized values of an enum's members, in
// declaration order: the values a column of the enum holds.
func EnumValues(enum *ir.EnumDef) []string {
	values := make([]string, 0, len(enum.Values))
	for _, v := range enum.Values {
		if v.SerializedAs != "" {
			values = append(values, v.SerializedAs)
		} else {
			values = append(values, v.Name)
		}
	}
	return values
}

// Expression renders the check's predicate for Postgres, without CHECK and
// its parentheses, with the column quoted by quote: `status IN ('a', 'b')`,
// `rating >= 1 AND rating <= 5`, `length(title) <= 100`, `code ~ '^[a-z]+$'`,
// `cardinality(tags) >= 1 AND tags <@ ARRAY['a', 'b']::text[]`,
// `jsonb_typeof(steps) = 'array'`. length() counts characters in Postgres
// and SQLite alike.
func (c Check) Expression(quote func(string) string) string {
	if c.Variant != nil {
		return c.Variant.expression(postgresVariant, c.Column, quote)
	}
	if c.Row != nil {
		return c.Row.expression(postgresRowCheck, quote)
	}
	col := quote(c.Column)
	if c.JSON != "" {
		return jsonKindCheck(col, c)
	}
	if len(c.In) > 0 {
		values := make([]string, len(c.In))
		for i, v := range c.In {
			values[i] = QuoteLiteral(v)
		}
		return col + " IN (" + strings.Join(values, ", ") + ")"
	}
	var terms []string
	number := func(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
	if c.Min != nil {
		terms = append(terms, col+" >= "+number(*c.Min))
	}
	if c.Max != nil {
		terms = append(terms, col+" <= "+number(*c.Max))
	}
	if c.MinLength != nil {
		terms = append(terms, "length("+col+") >= "+strconv.Itoa(*c.MinLength))
	}
	if c.MaxLength != nil {
		terms = append(terms, "length("+col+") <= "+strconv.Itoa(*c.MaxLength))
	}
	if c.Pattern != "" {
		terms = append(terms, col+" ~ "+QuoteLiteral(c.Pattern))
	}
	if c.ListMin != nil {
		terms = append(terms, "cardinality("+col+") >= "+strconv.Itoa(*c.ListMin))
	}
	if c.ListMax != nil {
		terms = append(terms, "cardinality("+col+") <= "+strconv.Itoa(*c.ListMax))
	}
	if len(c.ElementsIn) > 0 {
		values := make([]string, len(c.ElementsIn))
		for i, v := range c.ElementsIn {
			values[i] = QuoteLiteral(v)
		}
		terms = append(terms, col+" <@ ARRAY["+strings.Join(values, ", ")+"]::text[]")
	}
	return strings.Join(terms, " AND ")
}

// SQLiteExpression is Expression on SQLite: the same scalar bounds and enum
// predicate, json_array_length() for 1D list length bounds, and SQLite's
// json_type/json_extract for a variant (D149). Patterns and enum-list
// membership are omitted (SQLite has no built-in REGEXP function and forbids
// subqueries in CHECK), so SQLiteExpression returns "" when only those apply.
func (c Check) SQLiteExpression(quote func(string) string) string {
	if c.Variant != nil {
		return c.Variant.expression(sqliteVariant, c.Column, quote)
	}
	if c.Row != nil {
		return c.Row.expression(sqliteRowCheck, quote)
	}
	col := quote(c.Column)
	if c.JSON != "" {
		return sqliteJSONKindCheck(col, c.JSON, c.ListMin, c.ListMax)
	}
	if len(c.In) > 0 {
		values := make([]string, len(c.In))
		for i, v := range c.In {
			values[i] = QuoteLiteral(v)
		}
		return col + " IN (" + strings.Join(values, ", ") + ")"
	}
	var terms []string
	number := func(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
	if c.Min != nil {
		terms = append(terms, col+" >= "+number(*c.Min))
	}
	if c.Max != nil {
		terms = append(terms, col+" <= "+number(*c.Max))
	}
	if c.MinLength != nil {
		terms = append(terms, "length("+col+") >= "+strconv.Itoa(*c.MinLength))
	}
	if c.MaxLength != nil {
		terms = append(terms, "length("+col+") <= "+strconv.Itoa(*c.MaxLength))
	}
	if c.ListMin != nil {
		terms = append(terms, "json_array_length("+col+") >= "+strconv.Itoa(*c.ListMin))
	}
	if c.ListMax != nil {
		terms = append(terms, "json_array_length("+col+") <= "+strconv.Itoa(*c.ListMax))
	}
	return strings.Join(terms, " AND ")
}

// CheckName is the name of the check on table's column: ck_<table>_<column>,
// as a foreign key's is fk_<table>_<column>. sqlgen cuts it to the 63 bytes
// Postgres keeps, as it does a foreign key's.
func CheckName(table, column string) string {
	return "ck_" + table + "_" + column
}

var opclassName = regexp.MustCompile(`^[a-z_][a-z0-9_]*(\.[a-z_][a-z0-9_]*)?$`)

// ValidOpclass reports whether s can name an operator class in @index's
// ops: a lowercase identifier, optionally schema-qualified.
func ValidOpclass(s string) bool {
	return opclassName.MatchString(s)
}

// IndexWith is the WITH list of a vector index's storage parameters
// (@index's m, efConstruction and lists, D84), "m = 16, ef_construction =
// 64", in that order; empty when it sets none.
func IndexWith(idx ir.IndexDef) string {
	var params []string
	if idx.M != nil {
		params = append(params, fmt.Sprintf("m = %d", *idx.M))
	}
	if idx.EFConstruction != nil {
		params = append(params, fmt.Sprintf("ef_construction = %d", *idx.EFConstruction))
	}
	if idx.Lists != nil {
		params = append(params, fmt.Sprintf("lists = %d", *idx.Lists))
	}
	return strings.Join(params, ", ")
}
