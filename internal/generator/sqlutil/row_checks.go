package sqlutil

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// RowCheck is the CHECK of a @check declaration (ir.CheckDef): what must be
// true of one row, across its columns. Its conditions name the columns. The
// predicate is written so that it is true or false for every row and never
// unknown, which a CHECK would let pass: a comparison with a column that
// may be null is held to IS TRUE.
type RowCheck struct {
	// Name is the declaration's name, which ends the constraint's:
	// ck_<table>_<name>.
	Name string `json:"name"`
	// When and Require are the declaration's conditions over the columns.
	When    *ir.CheckCondition `json:"when,omitempty"`
	Require *ir.CheckCondition `json:"require"`
	// Columns say how each column the conditions read compares, by its
	// name.
	Columns map[string]RowCheckColumn `json:"columns"`
}

// RowCheckColumn is a column a RowCheck reads.
type RowCheckColumn struct {
	Kind ir.CheckKind `json:"kind"`
	// Nullable is a column that may hold null.
	Nullable bool `json:"nullable,omitempty"`
	// IgnoresCase is a CITEXT column, which is NOCASE on SQLite. A check
	// compares its canonical text letter by letter, as the validators do.
	IgnoresCase bool `json:"ignoresCase,omitempty"`
}

// ComparesAs reports whether a comparison of c's column reads one of other's
// the same way. Two kinds that compare with nothing are one to the database,
// which asks both only whether they have a value: a model written before a
// Generic.JSON column was of the kind presence names it json (#1260).
func (c RowCheckColumn) ComparesAs(other RowCheckColumn) bool {
	return c.Kind == other.Kind || !c.Kind.Compares() && !other.Kind.Compares()
}

// RowCheckOf returns the CHECK of a type's @check declaration over the
// columns of its table: column finds the one that stores a field.
func RowCheckOf(check *ir.CheckDef, column func(field string) (name, sqlType string, nullable, ok bool)) (*RowCheck, error) {
	names := map[string]string{}
	columns := map[string]RowCheckColumn{}
	for _, field := range check.Reads() {
		name, sqlType, nullable, ok := column(field)
		if !ok {
			return nil, fmt.Errorf("@check %s reads %s, which no column stores", check.Name, field)
		}
		names[field] = name
		columns[name] = RowCheckColumn{Kind: check.Kinds[field], Nullable: nullable, IgnoresCase: sqlTypeBase(sqlType) == "CITEXT"}
	}
	over := check.Rename(names)
	return &RowCheck{Name: check.Name, When: over.When, Require: over.Require, Columns: columns}, nil
}

// CheckModel is a @check of a table's type as a route answers the
// database's refusal of a row: with what the validators say of the same
// values.
type CheckModel struct {
	// Constraint is the name the server keeps the CHECK under, which its
	// refusal names.
	Constraint string
	// Name is the declaration's name, which an error gives as its
	// validator, and Message its sentence.
	Name    string
	Message string
	// Under are the members of a body the error stands under: the fields
	// the check requires something of, a relation by its key's.
	Under []string
}

// checksOf models the @check declarations of td over the columns of table.
func checksOf(td *ir.TypeDef, table *TableModel) ([]CheckModel, error) {
	var checks []CheckModel
	for _, check := range td.Checks {
		model := CheckModel{
			Constraint: ServerConstraintName(CheckName(table.Name, check.Name)),
			Name:       check.Name,
			Message:    check.Message,
		}
		for _, field := range check.Under() {
			column := table.columnOfField(field)
			if column == nil {
				return nil, fmt.Errorf("@check %s on %s requires something of %s, which no column of table %s stores", check.Name, td.Name, field, table.Name)
			}
			if column.Relation != "" {
				field += "Id"
			}
			model.Under = append(model.Under, field)
		}
		checks = append(checks, model)
	}
	return checks, nil
}

// Rename returns the check over the columns' new names.
func (r *RowCheck) Rename(name func(string) string) *RowCheck {
	if r == nil {
		return nil
	}
	names := map[string]string{}
	columns := make(map[string]RowCheckColumn, len(r.Columns))
	for column, how := range r.Columns {
		names[column] = name(column)
		columns[names[column]] = how
	}
	over := (&ir.CheckDef{When: r.When, Require: r.Require}).Rename(names)
	return &RowCheck{Name: r.Name, When: over.When, Require: over.Require, Columns: columns}
}

// ColumnNames returns the columns the check reads, sorted.
func (r *RowCheck) ColumnNames() []string {
	return slices.Sorted(maps.Keys(r.Columns))
}

// Or is the check that a row passes when it passes r or after, a later version
// of it, in a table whose columns may hold no value where nullable says so. It
// has the conditions of after when they show that it takes all that r takes,
// those of r when it is the other way around, and else both. Nil when a column
// that both read compares another way in after.
func (r *RowCheck) Or(after *RowCheck, nullable func(column string) bool) *RowCheck {
	columns := map[string]RowCheckColumn{}
	for _, check := range []*RowCheck{r, after} {
		for _, name := range check.ColumnNames() {
			how := check.Columns[name]
			how.Nullable = nullable(name)
			if other, both := columns[name]; both && (!how.ComparesAs(other) || how.IgnoresCase != other.IgnoresCase) {
				return nil
			}
			columns[name] = how
		}
	}
	either := &RowCheck{Name: after.Name, Columns: columns}
	w := rowCheckWriter{check: either, dialect: postgresRowCheck, quote: QuoteIdentifier}
	switch {
	case w.takesAll(after, r):
		either.When, either.Require = after.When, after.Require
	case w.takesAll(r, after):
		either.When, either.Require = r.When, r.Require
	default:
		// A row that the when of one leaves out passes that one.
		either.When = cmp.Or(r.When, after.When)
		if r.When != nil && after.When != nil {
			either.When = &ir.CheckCondition{AllOf: []*ir.CheckCondition{r.When, after.When}}
		}
		either.Require = &ir.CheckCondition{AnyOf: slices.Concat(waysOf(r.Require), waysOf(after.Require))}
	}
	reads := (&ir.CheckDef{When: either.When, Require: either.Require}).Reads()
	maps.DeleteFunc(columns, func(name string, _ RowCheckColumn) bool { return !slices.Contains(reads, name) })
	return either
}

// takesAll reports whether the conditions of wide show that it takes every row
// that narrow takes: it asks no row that narrow doesn't, and each way to pass
// narrow is one to pass it.
func (w rowCheckWriter) takesAll(wide, narrow *RowCheck) bool {
	// A condition holds where another does when it has none but the other's terms.
	holds := func(c, where *ir.CheckCondition) bool {
		terms := w.condition(where)
		return !slices.ContainsFunc(w.condition(c), func(term string) bool { return !slices.Contains(terms, term) })
	}
	if narrow.When != nil && (wide.When == nil || !holds(narrow.When, wide.When)) {
		return false
	}
	return !slices.ContainsFunc(waysOf(narrow.Require), func(way *ir.CheckCondition) bool {
		return !slices.ContainsFunc(waysOf(wide.Require), func(c *ir.CheckCondition) bool { return holds(c, way) })
	})
}

// waysOf are the conditions of which one is enough for c: those of an anyOf, and
// of an anyOf inside it, else c itself.
func waysOf(c *ir.CheckCondition) []*ir.CheckCondition {
	if len(c.AnyOf) == 0 || len(c.Fields) > 0 || len(c.AllOf) > 0 || c.HasValue != nil {
		return []*ir.CheckCondition{c}
	}
	var ways []*ir.CheckCondition
	for _, part := range c.AnyOf {
		ways = append(ways, waysOf(part)...)
	}
	return ways
}

// rowCheckDialect is how a database asks what a RowCheck asks.
type rowCheckDialect struct {
	// value is a column as a comparison reads it.
	value func(column string, how RowCheckColumn) string
	// timeMayBeNone says that value answers null for a time column that
	// holds no time.
	timeMayBeNone bool
	// distinct is IS DISTINCT FROM.
	distinct string
	// count is how many of the columns hold a value.
	count func(columns []string) string
	truth map[bool]string
}

var postgresRowCheck = rowCheckDialect{
	value: func(column string, how RowCheckColumn) string {
		switch {
		case how.Kind == ir.CheckTime:
			// The database keeps microseconds, and no other target does.
			return "date_trunc('milliseconds', " + column + ")"
		case how.IgnoresCase:
			return column + "::text"
		}
		return column
	},
	distinct: "IS DISTINCT FROM",
	count:    func(columns []string) string { return "num_nonnulls(" + strings.Join(columns, ", ") + ")" },
	truth:    map[bool]string{true: "TRUE", false: "FALSE"},
}

// SQLite holds a time as text, and true and false as 1 and 0. The generated
// writes store a time in one form, to the millisecond, and strftime brings
// what another write stored into it, so the texts sort as the times do. It
// rounds what is finer, so those digits are cut off before. A text that is no
// time, which only another write can store, compares as no value does.
var sqliteRowCheck = rowCheckDialect{
	value: func(column string, how RowCheckColumn) string {
		switch {
		case how.Kind == ir.CheckTime:
			cut := "CASE WHEN substr(" + column + ", 20, 5) GLOB '.[0-9][0-9][0-9][0-9]' THEN substr(" + column + ", 1, 23) || ltrim(substr(" + column + ", 24), '0123456789') ELSE " + column + " END"
			return "strftime('%Y-%m-%dT%H:%M:%fZ', " + cut + ")"
		case how.IgnoresCase:
			return column + " COLLATE BINARY"
		}
		return column
	},
	timeMayBeNone: true,
	distinct:      "IS NOT",
	count: func(columns []string) string {
		terms := make([]string, len(columns))
		for i, column := range columns {
			terms[i] = "(" + column + " IS NOT NULL)"
		}
		return strings.Join(terms, " + ")
	},
	truth: map[bool]string{true: "1", false: "0"},
}

// expression writes the check's predicate, with its columns quoted by
// quote.
func (r *RowCheck) expression(d rowCheckDialect, quote func(string) string) string {
	w := rowCheckWriter{check: r, dialect: d, quote: quote}
	require := strings.Join(w.condition(r.Require), " AND ")
	if r.When == nil {
		return require
	}
	return "NOT (" + strings.Join(w.condition(r.When), " AND ") + ") OR (" + require + ")"
}

// Decimals returns the columns of a decimal that the check compares, sorted.
// SQLite keeps fifteen digits of one, so sqlmigrate refuses such a check
// there: the database would answer otherwise than the validators.
func (r *RowCheck) Decimals() []string {
	columns := map[string]bool{}
	(&ir.CheckDef{When: r.When, Require: r.Require}).Tests(func(column string, test *ir.CheckTest) {
		if test.Compares() && r.Columns[column].Kind == ir.CheckDecimal {
			columns[column] = true
		}
	})
	return slices.Sorted(maps.Keys(columns))
}

type rowCheckWriter struct {
	check   *RowCheck
	dialect rowCheckDialect
	quote   func(string) string
}

// condition returns the condition's terms, all of which must hold: each
// stands beside AND without parentheses of its own.
func (w rowCheckWriter) condition(c *ir.CheckCondition) []string {
	var terms []string
	for _, column := range c.CheckFieldNames() {
		terms = append(terms, w.test(column, c.Fields[column])...)
	}
	for _, part := range c.AllOf {
		terms = append(terms, w.condition(part)...)
	}
	if len(c.AnyOf) > 0 {
		parts := make([]string, len(c.AnyOf))
		for i, part := range c.AnyOf {
			own := w.condition(part)
			parts[i] = strings.Join(own, " AND ")
			if len(own) > 1 {
				parts[i] = "(" + parts[i] + ")"
			}
		}
		terms = append(terms, "("+strings.Join(parts, " OR ")+")")
	}
	for _, list := range c.HasValue.Lists() {
		count := w.dialect.count(w.columns(list.Fields))
		if list.Word == ir.CheckExactlyOne {
			terms = append(terms, count+" = 1")
		} else {
			terms = append(terms, count+" IN (0, "+strconv.Itoa(len(list.Fields))+")")
		}
	}
	return terms
}

func (w rowCheckWriter) columns(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = w.quote(name)
	}
	return out
}

func (w rowCheckWriter) test(column string, t *ir.CheckTest) []string {
	how := w.check.Columns[column]
	value := w.dialect.value(w.quote(column), how)
	var terms []string
	if t.IsNull != nil {
		if *t.IsNull {
			terms = append(terms, w.quote(column)+" IS NULL")
		} else {
			terms = append(terms, w.quote(column)+" IS NOT NULL")
		}
	}
	// A column known to hold a value there answers every comparison with
	// true or false.
	nullable := how.Nullable && (t.IsNull == nil || *t.IsNull) || w.unsure(how)
	list := func(values []any) string {
		out := make([]string, len(values))
		for i, value := range values {
			out[i] = w.literal(how.Kind, value)
		}
		return strings.Join(out, ", ")
	}
	if len(t.In) > 0 {
		terms = append(terms, known(value+" IN ("+list(t.In)+")", nullable))
	}
	if len(t.NotIn) > 0 {
		if nullable {
			terms = append(terms, "("+value+" IN ("+list(t.NotIn)+")) IS NOT TRUE")
		} else {
			terms = append(terms, value+" NOT IN ("+list(t.NotIn)+")")
		}
	}
	for _, comparison := range t.Comparisons() {
		other, otherNullable := "", false
		if name := comparison.Operand.Field; name != "" {
			of := w.check.Columns[name]
			other, otherNullable = w.dialect.value(w.quote(name), of), of.Nullable || w.unsure(of)
		} else {
			other = w.literal(how.Kind, comparison.Operand.Literal)
		}
		if comparison.Word == "ne" {
			word := w.dialect.distinct
			if !nullable && !otherNullable {
				word = "<>"
			}
			terms = append(terms, value+" "+word+" "+other)
			continue
		}
		symbol := map[string]string{"eq": "=", "gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[comparison.Word]
		terms = append(terms, known(value+" "+symbol+" "+other, nullable || otherNullable))
	}
	return terms
}

// unsure reports whether a column that holds a value may still have none to
// compare.
func (w rowCheckWriter) unsure(how RowCheckColumn) bool {
	return w.dialect.timeMayBeNone && how.Kind == ir.CheckTime
}

// known makes a comparison false where it would be unknown.
func known(comparison string, mayBeUnknown bool) string {
	if mayBeUnknown {
		return "(" + comparison + ") IS TRUE"
	}
	return comparison
}

func (w rowCheckWriter) literal(kind ir.CheckKind, value any) string {
	switch value := value.(type) {
	case bool:
		return w.dialect.truth[value]
	case json.Number:
		return value.String()
	case string:
		return QuoteLiteral(value)
	}
	return QuoteLiteral(fmt.Sprint(value))
}
