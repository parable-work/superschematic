package rules

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// A sub-table read's condition as SQL (#588): the tests of a ReadRequest's
// Where the adapter maps onto a sub-table's columns, each an SQL clause the
// read and its check under a lock add to the row's key. The core applies
// the whole condition to the rows it is answered, so a test this cannot
// map is left out: the read answers more rows, never fewer. The Rust and
// TypeScript adapters map the same tests the same way.
//
// A test maps when its column holds a string, a number, a timestamp, a
// UUID or a boolean and its operand is a value of that kind: eq, ne and in
// on each, and gt, gte, lt and lte on a string (in code point order:
// COLLATE "C" on Postgres, SQLite's binary order), a number and a
// timestamp (SQLite's text of one normalized by strftime, so a row another
// writer stamped in another form compares by its instant). isNull maps on
// any column. A list, a JSON value, a wall date-time and a whole-number
// column's operand that is no whole number map nothing.

// Condition is a sub-table read's condition (#588): by field, each test's
// operand, the ORM's filter grammar (eq, ne, gt, gte, lt, lte, in,
// isNull), every test of every field holding. A field may be the table's
// key.
type Condition map[string]map[string]json.RawMessage

// conditionKind is what a column's tests compare as.
type conditionKind int

const (
	kindOther conditionKind = iota
	kindText
	kindInteger
	kindNumber
	kindMoment
	kindUUID
	kindBoolean
)

func conditionKindOf(column Column) conditionKind {
	if column.List || jsonTypes[column.Type] {
		return kindOther
	}
	switch column.Convert {
	case ConvertEpochMillis:
		return kindMoment
	case ConvertLocalDateTime:
		return kindOther
	}
	if uuidTypes[column.Type] {
		return kindUUID
	}
	switch column.Type {
	case "string":
		return kindText
	case "boolean":
		return kindBoolean
	case "Generic.Int64", "Generic.Int32":
		return kindInteger
	case "number", "Generic.Float64", "Generic.Float32":
		return kindNumber
	}
	return kindOther
}

// fitsKind reports whether an operand is a value of the kind a column
// compares as.
func fitsKind(kind conditionKind, operand json.RawMessage) bool {
	trimmed := bytes.TrimSpace(operand)
	if len(trimmed) == 0 {
		return false
	}
	switch kind {
	case kindText, kindUUID:
		return trimmed[0] == '"'
	case kindBoolean:
		return string(trimmed) == "true" || string(trimmed) == "false"
	case kindInteger:
		var n json.Number
		if json.Unmarshal(trimmed, &n) != nil {
			return false
		}
		_, err := n.Int64()
		return err == nil
	case kindNumber, kindMoment:
		var n json.Number
		return json.Unmarshal(trimmed, &n) == nil
	}
	return false
}

// conditionClauses is the SQL clauses of a condition on a sub-table's
// rows, ANDed after the row's own, their placeholders numbered from first,
// and their binds in order. A field the layout's sub-table does not hold
// is the adapter's own failure. whole says every test of the condition
// mapped.
func conditionClauses(dialect Dialect, table *Table, sub *SubTable, condition Condition, first int) (clauses []string, binds []any, whole bool, err error) {
	return clausesOf(dialect, table, sub, condition, first, false)
}

// countClauses is conditionClauses for a count of a sub-table's rows
// (#587), which the core cannot apply the condition to after: a test the
// adapter cannot map would count more rows than meet it, so it is the
// adapter's own failure.
func countClauses(dialect Dialect, table *Table, sub *SubTable, condition Condition, first int) ([]string, []any, error) {
	clauses, binds, _, err := clausesOf(dialect, table, sub, condition, first, true)
	return clauses, binds, err
}

// clausesOf maps a condition's tests, leaving out one it cannot map, or,
// when exact, refusing it.
func clausesOf(dialect Dialect, table *Table, sub *SubTable, condition Condition, first int, exact bool) ([]string, []any, bool, error) {
	var clauses []string
	var binds []any
	whole := true
	fields := slices.Sorted(maps.Keys(condition))
	for _, field := range fields {
		var column *Column
		if sub.Key.Name == field {
			column = &sub.Key.Column
		} else {
			for i := range sub.Fields {
				if sub.Fields[i].Name == field {
					column = &sub.Fields[i].Column
					break
				}
			}
		}
		if column == nil {
			return nil, nil, false, Internal("%s's sub-table %s has no field %s in the behaviors' layout", table.Type, sub.Name, field)
		}
		kind := conditionKindOf(*column)
		name := quote(column.Column)
		expression := func(ordered bool) string {
			switch {
			case kind == kindMoment && dialect == DialectSQLite:
				return fmt.Sprintf("strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', %s)", name)
			case kind == kindText && dialect == DialectPostgres && ordered:
				return name + ` COLLATE "C"`
			}
			return name
		}
		bind := func(operand json.RawMessage) (string, bool) {
			if !fitsKind(kind, operand) {
				return "", false
			}
			value, err := toColumn(operand, *column, table, dialect)
			if err != nil {
				return "", false
			}
			binds = append(binds, value)
			return placeholder(dialect, first+len(binds)-1), true
		}
		tests := condition[field]
		names := slices.Sorted(maps.Keys(tests))
		mapTest := func(test string, operand json.RawMessage) {
			if test == "isNull" {
				switch string(bytes.TrimSpace(operand)) {
				case "true":
					clauses = append(clauses, name+" IS NULL")
				case "false":
					clauses = append(clauses, name+" IS NOT NULL")
				}
				return
			}
			ordered := test == "gt" || test == "gte" || test == "lt" || test == "lte"
			if ordered && (kind == kindUUID || kind == kindBoolean) {
				return
			}
			var op string
			switch test {
			case "eq":
				op = "="
			case "ne":
				op = "IS NOT"
				if dialect == DialectPostgres {
					op = "IS DISTINCT FROM"
				}
			case "gt":
				op = ">"
			case "gte":
				op = ">="
			case "lt":
				op = "<"
			case "lte":
				op = "<="
			case "in":
				var items []json.RawMessage
				if json.Unmarshal(operand, &items) != nil || len(items) == 0 {
					return
				}
				fits := true
				for _, item := range items {
					fits = fits && fitsKind(kind, item)
				}
				if !fits {
					return
				}
				mark := len(binds)
				held := make([]string, 0, len(items))
				for _, item := range items {
					placeholder, ok := bind(item)
					if !ok {
						break
					}
					held = append(held, placeholder)
				}
				if len(held) != len(items) {
					binds = binds[:mark]
					return
				}
				clauses = append(clauses, fmt.Sprintf("%s IN (%s)", expression(false), strings.Join(held, ", ")))
				return
			default:
				return
			}
			if placeholder, ok := bind(operand); ok {
				clauses = append(clauses, fmt.Sprintf("%s %s %s", expression(ordered), op, placeholder))
			}
		}
		for _, test := range names {
			mapped := len(clauses)
			mapTest(test, tests[test])
			if len(clauses) > mapped {
				continue
			}
			whole = false
			if exact {
				return nil, nil, false, Internal("a count of %s's sub-table %s tests %s %s %s, which the adapter cannot apply in SQL, and a count holds no rows for the core to apply it to (#587)", table.Type, sub.Name, field, test, compactText(tests[test]))
			}
		}
	}
	return clauses, binds, whole, nil
}

// andClauses is the clauses of a condition as an SQL suffix: " AND
// <clause>" each.
func andClauses(clauses []string) string {
	var out strings.Builder
	for _, clause := range clauses {
		out.WriteString(" AND ")
		out.WriteString(clause)
	}
	return out.String()
}
