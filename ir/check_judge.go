package ir

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// CheckKind is how a check compares two values of a field. The field's
// declared type decides it, never how a value looks: "007" and "7" are two
// codes when the field holds text, and one number when it holds a number.
type CheckKind string

const (
	// CheckWhole and CheckDecimal compare by value, every digit.
	CheckWhole   CheckKind = "whole"
	CheckDecimal CheckKind = "decimal"
	// CheckFloat compares as the floating-point number the value is.
	CheckFloat CheckKind = "float"
	// CheckTime compares two moments by their millisecond. Finer digits are
	// cut off, not rounded: it is the precision every target holds.
	CheckTime CheckKind = "time"
	// CheckDay compares two days of the calendar.
	CheckDay CheckKind = "day"
	// CheckBool compares true and false.
	CheckBool CheckKind = "bool"
	// CheckText compares the canonical form, letter by letter: a text, an
	// email, an enum's member. It has no order.
	CheckText CheckKind = "text"
	// CheckID compares ids by the UUID that either written form stands for. It
	// has no order.
	CheckID CheckKind = "id"
	// CheckPresence only asks whether there is a value: a list, a map, an
	// object, a vector, an Encrypted<T> or a Secret<T>.
	CheckPresence CheckKind = "presence"
	// CheckJSON is CheckPresence for a field that holds any JSON value, of
	// which null is one. A document, and a column that may be null, which
	// stores a null as SQL NULL, are of CheckPresence.
	CheckJSON CheckKind = "json"
)

// Ordered reports whether two values of the kind have an order. Text has
// none: languages and databases disagree about it.
func (k CheckKind) Ordered() bool {
	switch k {
	case CheckWhole, CheckDecimal, CheckFloat, CheckTime, CheckDay:
		return true
	}
	return false
}

// Compares reports whether two values of the kind compare at all.
func (k CheckKind) Compares() bool {
	return k != CheckPresence && k != CheckJSON && k != ""
}

// CheckValues gives a check the value of a field by its name, and whether
// the field is there: false for a key that a JSON object leaves out.
type CheckValues func(field string) (value any, there bool)

// Holds reports whether the check allows a value: When does not hold for
// it, or Require does. Kinds must name each field the check reads, which
// the loader sees to. A check From another class allows a value that leaves
// out a field it reads: what a write leaves out is unchanged, not empty.
func (c *CheckDef) Holds(values CheckValues) (holds bool) {
	if c == nil || c.Require == nil {
		return true
	}
	if c.From != "" {
		for _, name := range c.Reads() {
			if _, there := values(name); !there {
				return true
			}
		}
	}
	judge := checkJudge{facts: checkValueFacts{c.Kinds, values}}
	return (c.When != nil && !judge.condition(c.When)) || judge.condition(c.Require)
}

// checkFacts are what a check asks of a value: whether a field has one, and
// how it stands to a literal and to another field's, below 0, 0 for the
// same, and above. Both sides have a value when it is asked how they stand.
type checkFacts interface {
	has(field string) bool
	toLiteral(field string, literal any) int
	toField(field, other string) int
}

// checkValueFacts are the facts of a real value.
type checkValueFacts struct {
	kinds  map[string]CheckKind
	values CheckValues
}

// has reports whether the field has a value. A nil pointer and a JSON null
// are none, but in a field that holds any JSON, whose null is a value.
func (f checkValueFacts) has(field string) bool {
	value, there := f.values(field)
	if !there {
		return false
	}
	return f.kinds[field] == CheckJSON || !checkNil(value)
}

func (f checkValueFacts) toLiteral(field string, literal any) int {
	value, _ := f.values(field)
	return compareCheckValues(f.kinds[field], value, literal)
}

func (f checkValueFacts) toField(field, other string) int {
	value, _ := f.values(other)
	return f.toLiteral(field, value)
}

// checkJudge judges one value by its facts.
type checkJudge struct {
	facts checkFacts
	// answer, when set, may replace the answer of a comparison where one
	// side has no value (CheckDef.AsksAbout).
	answer func(operand *CheckOperand) (holds, replaced bool)
}

func (j checkJudge) condition(c *CheckCondition) bool {
	for _, name := range c.CheckFieldNames() {
		if !j.test(name, c.Fields[name]) {
			return false
		}
	}
	for _, part := range c.AllOf {
		if !j.condition(part) {
			return false
		}
	}
	if len(c.AnyOf) > 0 {
		some := false
		for _, part := range c.AnyOf {
			some = some || j.condition(part)
		}
		if !some {
			return false
		}
	}
	for _, list := range c.HasValue.Lists() {
		n := j.count(list.Fields)
		if held := n == 1; list.Word == CheckExactlyOne && !held {
			return false
		}
		if held := n == 0 || n == len(list.Fields); list.Word == CheckAllOrNone && !held {
			return false
		}
	}
	return true
}

func (j checkJudge) count(names []string) int {
	n := 0
	for _, name := range names {
		if j.facts.has(name) {
			n++
		}
	}
	return n
}

// CheckComparison is one comparison of a test: its word, one of eq, ne, gt,
// gte, lt and lte, and what the field is compared with.
type CheckComparison struct {
	Word    string
	Operand *CheckOperand
}

// Comparisons are the test's comparisons with one operand, in a fixed
// order. between is gte and lte.
func (t *CheckTest) Comparisons() []CheckComparison {
	comparisons := []CheckComparison{
		{"eq", t.Eq}, {"ne", t.Ne}, {"gt", t.Gt}, {"gte", t.Gte}, {"lt", t.Lt}, {"lte", t.Lte},
	}
	if len(t.Between) == 2 {
		comparisons = append(comparisons, CheckComparison{"gte", t.Between[0]}, CheckComparison{"lte", t.Between[1]})
	}
	return slices.DeleteFunc(comparisons, func(c CheckComparison) bool { return c.Operand == nil })
}

func (j checkJudge) test(field string, t *CheckTest) bool {
	if t.IsNull != nil && j.facts.has(field) == *t.IsNull {
		return false
	}
	if len(t.In) > 0 && !j.among(field, t.In) {
		return false
	}
	if len(t.NotIn) > 0 && j.among(field, t.NotIn) {
		return false
	}
	for _, comparison := range t.Comparisons() {
		if !j.compares(field, comparison) {
			return false
		}
	}
	return true
}

func (j checkJudge) among(field string, literals []any) bool {
	return j.facts.has(field) && slices.ContainsFunc(literals, func(literal any) bool { return j.facts.toLiteral(field, literal) == 0 })
}

func (j checkJudge) compares(field string, c CheckComparison) bool {
	other := c.Operand.Field
	left, right := j.facts.has(field), other == "" || j.facts.has(other)
	if !left || !right {
		if j.answer != nil {
			if holds, replaced := j.answer(c.Operand); replaced {
				return holds
			}
		}
		return c.Word == "ne" && left != right
	}
	order := 0
	if other != "" {
		order = j.facts.toField(field, other)
	} else {
		order = j.facts.toLiteral(field, c.Operand.Literal)
	}
	switch c.Word {
	case "eq":
		return order == 0
	case "ne":
		return order != 0
	case "gt":
		return order > 0
	case "gte":
		return order >= 0
	case "lt":
		return order < 0
	default:
		return order <= 0
	}
}

// checkNil reports whether value is nil, a nil pointer, interface, slice or
// map, or bytes that write themselves as the JSON null: a json.RawMessage,
// and the type a generated module gives a field of any JSON value.
func checkNil(value any) bool {
	if value == nil {
		return true
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map:
		return rv.IsNil()
	case reflect.Slice:
		if rv.IsNil() {
			return true
		}
		if text, ok := value.(json.Marshaler); ok && rv.Type().Elem().Kind() == reflect.Uint8 {
			raw, err := text.MarshalJSON()
			return err == nil && string(raw) == "null"
		}
	}
	return false
}

// compareCheckValues compares two values of one kind: below, 0 for the
// same, and above. A value that is none of the kind, which the field's own
// rules have refused by then, compares as its text.
func compareCheckValues(kind CheckKind, a, b any) int {
	switch kind {
	case CheckWhole, CheckDecimal:
		x, okX := new(big.Rat).SetString(checkText(a))
		y, okY := new(big.Rat).SetString(checkText(b))
		if okX && okY {
			return x.Cmp(y)
		}
	case CheckFloat:
		x, okX := new(big.Float).SetString(checkText(a))
		y, okY := new(big.Float).SetString(checkText(b))
		if okX && okY {
			fx, _ := x.Float64()
			fy, _ := y.Float64()
			switch {
			case fx < fy:
				return -1
			case fx > fy:
				return 1
			}
			return 0
		}
	case CheckTime:
		x, okX := checkMoment(a)
		y, okY := checkMoment(b)
		if okX && okY {
			switch {
			case x < y:
				return -1
			case x > y:
				return 1
			}
			return 0
		}
	case CheckID:
		return strings.Compare(checkedID(checkText(a)), checkedID(checkText(b)))
	}
	return strings.Compare(checkText(a), checkText(b))
}

var (
	longID  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	shortID = regexp.MustCompile(`^[0-9A-Za-z]{1,22}$`)
)

// checkedID is an id as the hexadecimal digits of its UUID, whichever of its
// two forms text is: the one with hyphens, whose letters may be large or
// small, or the short one in base 62, which tells large letters from small.
func checkedID(text string) string {
	if digits := strings.ToLower(strings.ReplaceAll(text, "-", "")); longID.MatchString(digits) {
		return digits
	}
	if shortID.MatchString(text) {
		// Go counts the small letters first, and an id the large ones.
		swapped := strings.Map(func(letter rune) rune {
			switch {
			case unicode.IsUpper(letter):
				return unicode.ToLower(letter)
			case unicode.IsLower(letter):
				return unicode.ToUpper(letter)
			}
			return letter
		}, text)
		if number, ok := new(big.Int).SetString(swapped, 62); ok {
			return fmt.Sprintf("%032x", number)
		}
	}
	return text
}

// checkMoment is a moment in whole milliseconds since 1970. UnixMilli cuts
// what is finer, before 1970 too, since a time's nanoseconds never count
// down.
func checkMoment(value any) (int64, bool) {
	if at, ok := value.(time.Time); ok {
		return at.UnixMilli(), true
	}
	at, err := time.Parse(time.RFC3339Nano, checkText(value))
	if err != nil {
		return 0, false
	}
	return at.UnixMilli(), true
}

// CheckMoment is a moment, given in milliseconds since 1970, as a check
// writes it: UTC, to the millisecond.
func CheckMoment(milliseconds int64) string {
	return time.UnixMilli(milliseconds).UTC().Format("2006-01-02T15:04:05.000Z")
}

// checkText is a value's canonical text: what it is in JSON, without
// quotes. A generated type's scalar writes its canonical form there.
func checkText(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case json.Number:
		return value.String()
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(value)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}

// Checks are the @check declarations of one type, as a validator of its
// values holds them.
type Checks []*CheckDef

// MustChecks reads the declarations a generated validator carries, each in
// its JSON form. It panics on a text that is none, which no generator
// writes.
func MustChecks(declarations ...string) Checks {
	checks := make(Checks, len(declarations))
	for i, declaration := range declarations {
		if err := json.Unmarshal([]byte(declaration), &checks[i]); err != nil {
			panic(fmt.Sprintf("ir: a generated check does not read: %v: %s", err, declaration))
		}
	}
	return checks
}

// CheckRefusal is an error of a check: the field it stands under, the
// validator it names and its message.
type CheckRefusal struct {
	Field     string
	Validator string
	Message   string
}

// Refused judges a value by each check and returns the errors of those that
// refuse it, one under each field Require tests. errors are the errors of
// the value's own fields, by the field's name or a path into it (tags[0],
// labels.color): a check that reads such a field is not judged, since that
// field holds nothing to compare.
func (c Checks) Refused(values CheckValues, errors map[string]any) []CheckRefusal {
	failed := map[string]bool{}
	for path := range errors {
		field, _, _ := strings.Cut(path, "[")
		field, _, _ = strings.Cut(field, ".")
		failed[field] = true
	}
	var refusals []CheckRefusal
	for _, check := range c {
		if check.readsAny(failed) || check.Holds(values) {
			continue
		}
		for _, field := range check.Under() {
			refusals = append(refusals, CheckRefusal{Field: field, Validator: check.Name, Message: check.Message})
		}
	}
	return refusals
}

// readsAny reports whether the check reads one of the fields.
func (c *CheckDef) readsAny(fields map[string]bool) bool {
	if c == nil || len(fields) == 0 {
		return false
	}
	return slices.ContainsFunc(c.Reads(), func(name string) bool { return fields[name] })
}
