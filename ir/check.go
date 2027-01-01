package ir

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// CheckDef is a `@check` declaration of a type: what must be true of one
// whole value of the type, across its fields. The generated validators
// judge a value they hold whole, and the table of a DB service holds each
// row to it as a CHECK constraint, so a write that reaches the database
// another way is refused too.
//
// A check sees the one value alone: no other row, not the row as it was,
// not who writes it and not the time. A unique index, a @stateMachine and
// a behavior's guard state those.
//
// In TypeScript: @check<T>({ name, when?, require, message })
type CheckDef struct {
	// Name is the check's own name, in snake_case: "second_person". It is
	// the validator an error names, the key of a translation of Message,
	// and the end of the constraint's name, ck_<table>_<name>. No other
	// check of the type, or of a class it extends, has it.
	Name string `json:"name" yaml:"name"`

	// When says which values the check speaks about. Without it the check
	// speaks about each one.
	When *CheckCondition `json:"when,omitempty" yaml:"when,omitempty"`

	// Require is what must be true of those values.
	Require *CheckCondition `json:"require" yaml:"require"`

	// Message is the sentence a person reads when it is not.
	Message string `json:"message" yaml:"message"`

	// From names the class the loader took the check from: the table of a
	// @source view or input that holds every field the check reads. Empty
	// for a check the type declares, or takes from a class it extends. A
	// value of such a view may leave out what a write does not change, so
	// a validator judges the check only when each field it reads is there,
	// and the table's constraint judges the row.
	From string `json:"from,omitempty" yaml:"from,omitempty" jsonschema:"-"`

	// InheritedFrom names the class the loader took the check from because
	// the type extends or implements it, as FieldDef.InheritedFrom does for
	// a field. An authoring form writes such a check on that class alone.
	InheritedFrom string `json:"inheritedFrom,omitempty" yaml:"inheritedFrom,omitempty" jsonschema:"-"`

	// Kinds says how the values of each field the check reads compare, by
	// the field's name. The loader fills it from the fields' types.
	Kinds map[string]CheckKind `json:"kinds,omitempty" yaml:"kinds,omitempty" jsonschema:"-"`
}

// CheckCondition is a condition over the fields of one value: each field's
// tests, by the field's name, and the groups. All of them must hold.
//
// In the data forms and in TypeScript it is one object: a field's name maps
// to its tests, or to a value alone, which it must equal, and allOf, anyOf
// and hasValue are the groups. No field a check reads may have the name of
// a group.
type CheckCondition struct {
	// Fields are the tests of single fields, by the field's name.
	Fields map[string]*CheckTest

	// AllOf are conditions that must all hold.
	AllOf []*CheckCondition

	// AnyOf are conditions of which one or more must hold.
	AnyOf []*CheckCondition

	// HasValue says which of several fields have a value.
	HasValue *CheckHas
}

// CheckHas says which of several fields have a value, whatever it is.
// Each list that is set must hold.
type CheckHas struct {
	// ExactlyOne names fields of which one has a value and no other has.
	ExactlyOne []string `json:"exactlyOne,omitempty" yaml:"exactlyOne,omitempty"`

	// AllOrNone names fields that all have a value, or none has.
	AllOrNone []string `json:"allOrNone,omitempty" yaml:"allOrNone,omitempty"`
}

// CheckHasList is one list of a CheckHas, by its word.
type CheckHasList struct {
	Word   string
	Fields []string
}

// Lists are the lists that are set, in a fixed order.
func (h *CheckHas) Lists() []CheckHasList {
	if h == nil {
		return nil
	}
	return slices.DeleteFunc([]CheckHasList{{CheckExactlyOne, h.ExactlyOne}, {CheckAllOrNone, h.AllOrNone}},
		func(list CheckHasList) bool { return list.Fields == nil })
}

// CheckTest is what a condition asks of one field. Every test that is set
// must hold. The words are the ORM filters' (D90, D99).
//
// A field with no value answers no to eq, gt, gte, lt, lte, between and in,
// and yes to notIn. ne is yes when one side has a value and the other has
// none, and no when neither has one: IS DISTINCT FROM.
type CheckTest struct {
	Eq      *CheckOperand   `json:"eq,omitempty" yaml:"eq,omitempty"`
	Ne      *CheckOperand   `json:"ne,omitempty" yaml:"ne,omitempty"`
	Gt      *CheckOperand   `json:"gt,omitempty" yaml:"gt,omitempty"`
	Gte     *CheckOperand   `json:"gte,omitempty" yaml:"gte,omitempty"`
	Lt      *CheckOperand   `json:"lt,omitempty" yaml:"lt,omitempty"`
	Lte     *CheckOperand   `json:"lte,omitempty" yaml:"lte,omitempty"`
	Between []*CheckOperand `json:"between,omitempty" yaml:"between,omitempty" jsonschema:"minItems=2,maxItems=2"`
	In      []any           `json:"in,omitempty" yaml:"in,omitempty" jsonschema:"minItems=1"`
	NotIn   []any           `json:"notIn,omitempty" yaml:"notIn,omitempty" jsonschema:"minItems=1"`
	IsNull  *bool           `json:"isNull,omitempty" yaml:"isNull,omitempty"`
}

// CheckOperand is what a test compares a field with: another field of the
// value, written { "field": name }, or a literal, written as itself: a
// text, a number or a boolean. One of the two is set. A literal number is a
// json.Number that holds the number's digits, without an exponent.
type CheckOperand struct {
	Field   string
	Literal any
}

// The groups of a CheckCondition, which stand beside the fields' names.
const (
	CheckAllOf    = "allOf"
	CheckAnyOf    = "anyOf"
	CheckHasValue = "hasValue"
)

// The words of hasValue, each with a list of fields.
const (
	CheckExactlyOne = "exactlyOne"
	CheckAllOrNone  = "allOrNone"
)

// CheckGroups are the names a condition gives its groups, which no field a
// check reads may have.
var CheckGroups = []string{CheckAllOf, CheckAnyOf, CheckHasValue}

// CheckFieldNames returns the names of the condition's fields, sorted, the
// order in which every generator writes their tests.
func (c *CheckCondition) CheckFieldNames() []string {
	if c == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(c.Fields))
}

// Reads adds to into each field the condition reads: the ones it tests and
// the ones it compares them with.
func (c *CheckCondition) Reads(into map[string]bool) {
	c.names(into, true)
}

// names adds the names of the fields the condition tests, and with operands
// the ones it compares them with.
func (c *CheckCondition) names(into map[string]bool, operands bool) {
	if c == nil {
		return
	}
	for name, test := range c.Fields {
		into[name] = true
		if !operands {
			continue
		}
		for _, other := range test.Operands() {
			if other.Field != "" {
				into[other.Field] = true
			}
		}
	}
	for _, list := range c.HasValue.Lists() {
		for _, name := range list.Fields {
			into[name] = true
		}
	}
	for _, part := range slices.Concat(c.AllOf, c.AnyOf) {
		part.names(into, operands)
	}
}

// Reads returns the names of the fields the check reads, sorted: those
// When and Require test, and those they are compared with.
func (c *CheckDef) Reads() []string {
	names := map[string]bool{}
	if c != nil {
		c.When.names(names, true)
		c.Require.names(names, true)
	}
	return slices.Sorted(maps.Keys(names))
}

// Under returns the names of the fields a refusal stands under, sorted:
// those Require tests. A field that one is only compared with has none.
func (c *CheckDef) Under() []string {
	names := map[string]bool{}
	if c != nil {
		c.Require.names(names, false)
	}
	return slices.Sorted(maps.Keys(names))
}

// Compared adds to into each field the check compares, on either side: the
// ones it asks more of than whether they have a value.
func (c *CheckDef) Compared(into map[string]bool) {
	c.Tests(func(name string, test *CheckTest) {
		if test.Compares() {
			into[name] = true
		}
		for _, operand := range test.Operands() {
			if operand.Field != "" {
				into[operand.Field] = true
			}
		}
	})
}

// Tests calls each with every test of the check, those of When first, each
// condition's in the order of its fields' names.
func (c *CheckDef) Tests(each func(field string, test *CheckTest)) {
	if c != nil {
		c.When.tests(each)
		c.Require.tests(each)
	}
}

func (c *CheckCondition) tests(each func(field string, test *CheckTest)) {
	if c == nil {
		return
	}
	for _, name := range c.CheckFieldNames() {
		if test := c.Fields[name]; test != nil {
			each(name, test)
		}
	}
	for _, part := range slices.Concat(c.AllOf, c.AnyOf) {
		part.tests(each)
	}
}

// Rename returns a copy of the check that shares nothing with it, in which
// each field names holds has the name it gives.
func (c *CheckDef) Rename(names map[string]string) *CheckDef {
	if c == nil {
		return nil
	}
	name := func(field string) string {
		if other, renamed := names[field]; renamed {
			return other
		}
		return field
	}
	out := &CheckDef{Name: c.Name, Message: c.Message, From: c.From, InheritedFrom: c.InheritedFrom, When: c.When.rename(name), Require: c.Require.rename(name)}
	if c.Kinds != nil {
		out.Kinds = make(map[string]CheckKind, len(c.Kinds))
		for field, kind := range c.Kinds {
			out.Kinds[name(field)] = kind
		}
	}
	return out
}

func (c *CheckCondition) rename(name func(string) string) *CheckCondition {
	if c == nil {
		return nil
	}
	out := &CheckCondition{}
	if c.Fields != nil {
		out.Fields = make(map[string]*CheckTest, len(c.Fields))
		for field, test := range c.Fields {
			out.Fields[name(field)] = test.rename(name)
		}
	}
	rename := func(fields []string) []string {
		var renamed []string
		for _, field := range fields {
			renamed = append(renamed, name(field))
		}
		return renamed
	}
	if c.HasValue != nil {
		out.HasValue = &CheckHas{ExactlyOne: rename(c.HasValue.ExactlyOne), AllOrNone: rename(c.HasValue.AllOrNone)}
	}
	for _, part := range c.AllOf {
		out.AllOf = append(out.AllOf, part.rename(name))
	}
	for _, part := range c.AnyOf {
		out.AnyOf = append(out.AnyOf, part.rename(name))
	}
	return out
}

func (t *CheckTest) rename(name func(string) string) *CheckTest {
	if t == nil {
		return nil
	}
	operand := func(o *CheckOperand) *CheckOperand {
		if o == nil {
			return nil
		}
		renamed := *o
		if renamed.Field != "" {
			renamed.Field = name(renamed.Field)
		}
		return &renamed
	}
	out := &CheckTest{
		Eq: operand(t.Eq), Ne: operand(t.Ne), Gt: operand(t.Gt), Gte: operand(t.Gte), Lt: operand(t.Lt), Lte: operand(t.Lte),
		In: slices.Clone(t.In), NotIn: slices.Clone(t.NotIn),
	}
	for _, o := range t.Between {
		out.Between = append(out.Between, operand(o))
	}
	if t.IsNull != nil {
		isNull := *t.IsNull
		out.IsNull = &isNull
	}
	return out
}

// Operands returns the operands of the test, in a fixed order.
func (t *CheckTest) Operands() []*CheckOperand {
	if t == nil {
		return nil
	}
	var out []*CheckOperand
	for _, operand := range slices.Concat([]*CheckOperand{t.Eq, t.Ne, t.Gt, t.Gte, t.Lt, t.Lte}, t.Between) {
		if operand != nil {
			out = append(out, operand)
		}
	}
	return out
}

// Ordered reports whether the test asks which of two values comes first.
func (t *CheckTest) Ordered() bool {
	return t != nil && (t.Gt != nil || t.Gte != nil || t.Lt != nil || t.Lte != nil || len(t.Between) > 0)
}

// Compares reports whether the test compares the field's value with
// anything: every test but isNull.
func (t *CheckTest) Compares() bool {
	return t != nil && (t.Eq != nil || t.Ne != nil || t.Ordered() || len(t.In) > 0 || len(t.NotIn) > 0)
}

// MarshalYAML writes the test as its JSON, a listed number bare.
func (t CheckTest) MarshalYAML() (any, error) {
	type plain CheckTest
	out := plain(t)
	out.In, out.NotIn = checkYAMLLiterals(t.In), checkYAMLLiterals(t.NotIn)
	return out, nil
}

// MarshalJSON writes the operand as itself or as { "field": name }.
func (o CheckOperand) MarshalJSON() ([]byte, error) {
	if o.Field != "" {
		if o.Literal != nil {
			return nil, errors.New("a check compares with a field or a value, not with both")
		}
		return json.Marshal(map[string]string{"field": o.Field})
	}
	return json.Marshal(o.Literal)
}

// UnmarshalJSON reads a text, a number or a boolean, or { "field": name }.
func (o *CheckOperand) UnmarshalJSON(data []byte) error {
	value, err := decodeCheckJSON(data)
	if err != nil {
		return err
	}
	operand, err := CheckOperandOf(value)
	if err != nil {
		return err
	}
	*o = *operand
	return nil
}

// MarshalYAML writes the operand as MarshalJSON does.
func (o CheckOperand) MarshalYAML() (any, error) {
	if o.Field != "" {
		return map[string]string{"field": o.Field}, nil
	}
	return checkYAMLLiteral(o.Literal), nil
}

// UnmarshalYAML reads the operand as UnmarshalJSON does.
func (o *CheckOperand) UnmarshalYAML(unmarshal func(any) error) error {
	var value YAMLValue
	if err := unmarshal(&value); err != nil {
		return err
	}
	operand, err := CheckOperandOf(value.Value)
	if err != nil {
		return err
	}
	*o = *operand
	return nil
}

// MarshalJSON writes the condition as one object, its keys sorted.
func (c CheckCondition) MarshalJSON() ([]byte, error) {
	object, err := c.object()
	if err != nil {
		return nil, err
	}
	return json.Marshal(object)
}

// UnmarshalJSON reads the condition from one object.
func (c *CheckCondition) UnmarshalJSON(data []byte) error {
	value, err := decodeCheckJSON(data)
	if err != nil {
		return err
	}
	condition, err := CheckConditionOf(value)
	if err != nil {
		return err
	}
	*c = *condition
	return nil
}

// MarshalYAML writes the condition as MarshalJSON does.
func (c CheckCondition) MarshalYAML() (any, error) {
	return c.object()
}

// UnmarshalYAML reads the condition as UnmarshalJSON does.
func (c *CheckCondition) UnmarshalYAML(unmarshal func(any) error) error {
	var value YAMLValue
	if err := unmarshal(&value); err != nil {
		return err
	}
	condition, err := CheckConditionOf(value.Value)
	if err != nil {
		return err
	}
	*c = *condition
	return nil
}

// object is the condition's one object. An encoder sorts its keys.
func (c CheckCondition) object() (map[string]any, error) {
	object := map[string]any{}
	for _, name := range c.CheckFieldNames() {
		if slices.Contains(CheckGroups, name) {
			return nil, fmt.Errorf("a check cannot test the field %s, the name of a group", name)
		}
		object[name] = c.Fields[name]
	}
	if len(c.AllOf) > 0 {
		object[CheckAllOf] = c.AllOf
	}
	if len(c.AnyOf) > 0 {
		object[CheckAnyOf] = c.AnyOf
	}
	if c.HasValue != nil {
		object[CheckHasValue] = c.HasValue
	}
	return object, nil
}

func decodeCheckJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// YAMLValue is what a YAML decoder reads into any, but for a number that no
// float64 holds: that one is a json.Number with the digits it is written with.
type YAMLValue struct{ Value any }

// UnmarshalYAML reads the value, and each value that it holds, again when it
// may hold such a number.
func (v *YAMLValue) UnmarshalYAML(unmarshal func(any) error) error {
	if err := unmarshal(&v.Value); err != nil {
		return err
	}
	switch held := v.Value.(type) {
	case map[string]any:
		var members map[string]YAMLValue
		if err := unmarshal(&members); err != nil {
			return err
		}
		for name, member := range members {
			held[name] = member.Value
		}
	case []any:
		// Pointers, since a decoder leaves a null out of a list of structs.
		var items []*YAMLValue
		if err := unmarshal(&items); err != nil {
			return err
		}
		for i, item := range items {
			if item != nil {
				held[i] = item.Value
			}
		}
	case float64:
		var text string
		if err := unmarshal(&text); err != nil {
			return err
		}
		written, err := checkNumber(text)
		if rounded, _ := checkLiteral(held); err == nil && written != rounded {
			v.Value = written
		}
	}
	return nil
}

// checkYAMLLiteral is a literal as a YAML encoder writes it: a number bare,
// not as the text a json.Number is. An encoder writes no number that a float64
// doesn't hold, so that one stays a text, as a check of a decimal takes it too.
func checkYAMLLiteral(value any) any {
	number, ok := value.(json.Number)
	if !ok {
		return value
	}
	if whole, err := number.Int64(); err == nil {
		return whole
	}
	if float, err := number.Float64(); err == nil {
		held, _ := checkLiteral(float)
		if exact, err := checkNumber(number.String()); err == nil && held == exact {
			return float
		}
	}
	return number.String()
}

func checkYAMLLiterals(values []any) []any {
	var out []any
	for _, value := range values {
		out = append(out, checkYAMLLiteral(value))
	}
	return out
}

// CheckDefOf reads a check from the object a decorator or a data form
// writes. Its error says what is wrong in words that follow the check's
// place, "@check second_person on Grant: ".
func CheckDefOf(value any) (*CheckDef, error) {
	object, ok := checkObject(value)
	if !ok {
		return nil, errors.New("takes one object: { name, when?, require, message }")
	}
	check := &CheckDef{}
	for _, key := range slices.Sorted(maps.Keys(object)) {
		var err error
		switch key {
		case "name", "message":
			text, isText := object[key].(string)
			if !isText {
				return nil, fmt.Errorf("%s is a text", key)
			}
			if key == "name" {
				check.Name = text
			} else {
				check.Message = text
			}
		case "when":
			check.When, err = CheckConditionOf(object[key])
		case "require":
			check.Require, err = CheckConditionOf(object[key])
		default:
			return nil, fmt.Errorf("has no option %q; it takes name, when, require and message", key)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	return check, nil
}

// CheckConditionOf reads a condition from its one object.
func CheckConditionOf(value any) (*CheckCondition, error) {
	object, ok := checkObject(value)
	if !ok {
		return nil, fmt.Errorf("a condition is an object of tests by field, as { approver: { ne: { field: \"requester\" } } }; got %s", checkSaid(value))
	}
	condition := &CheckCondition{}
	for _, key := range slices.Sorted(maps.Keys(object)) {
		switch key {
		case CheckAllOf, CheckAnyOf:
			list, isList := object[key].([]any)
			if !isList {
				return nil, fmt.Errorf("%s is a list of conditions; got %s", key, checkSaid(object[key]))
			}
			if len(list) == 0 {
				return nil, fmt.Errorf("%s is empty; list one condition or more, or leave it out", key)
			}
			for i, entry := range list {
				part, err := CheckConditionOf(entry)
				if err != nil {
					return nil, fmt.Errorf("%s[%d]: %w", key, i, err)
				}
				if key == CheckAllOf {
					condition.AllOf = append(condition.AllOf, part)
				} else {
					condition.AnyOf = append(condition.AnyOf, part)
				}
			}
		case CheckHasValue:
			has, err := checkHasOf(object[key])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			condition.HasValue = has
		default:
			test, err := checkTestOf(object[key])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			if condition.Fields == nil {
				condition.Fields = map[string]*CheckTest{}
			}
			condition.Fields[key] = test
		}
	}
	return condition, nil
}

// checkHasOf reads the lists of hasValue.
func checkHasOf(value any) (*CheckHas, error) {
	object, ok := checkObject(value)
	if !ok {
		return nil, fmt.Errorf("say how many of the fields have one, as { exactlyOne: [\"connection\", \"group\"] }; got %s", checkSaid(value))
	}
	has := &CheckHas{}
	for _, word := range slices.Sorted(maps.Keys(object)) {
		if word != CheckExactlyOne && word != CheckAllOrNone {
			return nil, fmt.Errorf("has no word %q; it takes exactlyOne and allOrNone", word)
		}
		list, isList := object[word].([]any)
		if !isList {
			return nil, fmt.Errorf("%s is a list of field names; got %s", word, checkSaid(object[word]))
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("%s names no field; it takes two or more", word)
		}
		names := make([]string, 0, len(list))
		for _, entry := range list {
			name, isText := entry.(string)
			if !isText {
				return nil, fmt.Errorf("%s lists %s; it lists the names of fields", word, checkSaid(entry))
			}
			names = append(names, name)
		}
		if word == CheckExactlyOne {
			has.ExactlyOne = names
		} else {
			has.AllOrNone = names
		}
	}
	return has, nil
}

// checkTestOf reads the tests of one field, or a value alone, which means
// eq.
func checkTestOf(value any) (*CheckTest, error) {
	object, ok := checkObject(value)
	if !ok {
		operand, err := CheckOperandOf(value)
		if err != nil {
			return nil, err
		}
		return &CheckTest{Eq: operand}, nil
	}
	if _, isField := object["field"]; isField {
		return nil, errors.New("say how it compares with that field, as { eq: { field: \"...\" } }")
	}
	test := &CheckTest{}
	for _, key := range slices.Sorted(maps.Keys(object)) {
		one := func(into **CheckOperand) error {
			operand, err := CheckOperandOf(object[key])
			*into = operand
			return err
		}
		var err error
		switch key {
		case "eq":
			err = one(&test.Eq)
		case "ne":
			err = one(&test.Ne)
		case "gt":
			err = one(&test.Gt)
		case "gte":
			err = one(&test.Gte)
		case "lt":
			err = one(&test.Lt)
		case "lte":
			err = one(&test.Lte)
		case "between":
			list, isList := object[key].([]any)
			if !isList || len(list) != 2 {
				return nil, errors.New("between takes two values, the lowest and the highest, and both count")
			}
			for _, entry := range list {
				operand, err := CheckOperandOf(entry)
				if err != nil {
					return nil, fmt.Errorf("between: %w", err)
				}
				test.Between = append(test.Between, operand)
			}
		case "in", "notIn":
			list, isList := object[key].([]any)
			if !isList {
				return nil, fmt.Errorf("%s is a list of values; got %s", key, checkSaid(object[key]))
			}
			if len(list) == 0 {
				return nil, fmt.Errorf("%s is empty, so there is nothing to choose from", key)
			}
			values := make([]any, 0, len(list))
			for _, entry := range list {
				literal, err := checkLiteral(entry)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", key, err)
				}
				values = append(values, literal)
			}
			if key == "in" {
				test.In = values
			} else {
				test.NotIn = values
			}
		case "isNull":
			truth, isBool := object[key].(bool)
			if !isBool {
				return nil, fmt.Errorf("isNull is true or false; got %s", checkSaid(object[key]))
			}
			test.IsNull = &truth
		default:
			return nil, fmt.Errorf("has no test %q; it takes eq, ne, gt, gte, lt, lte, between, in, notIn and isNull", key)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	return test, nil
}

// CheckOperandOf reads what a test compares with: a value, or { field }.
func CheckOperandOf(value any) (*CheckOperand, error) {
	object, ok := checkObject(value)
	if !ok {
		literal, err := checkLiteral(value)
		if err != nil {
			return nil, err
		}
		return &CheckOperand{Literal: literal}, nil
	}
	name, isText := object["field"].(string)
	if len(object) != 1 || !isText || name == "" {
		return nil, errors.New("another field is written { field: \"name\" }")
	}
	return &CheckOperand{Field: name}, nil
}

// checkLiteral is a value a test compares with, as the IR holds it.
func checkLiteral(value any) (any, error) {
	switch value := value.(type) {
	case nil:
		return nil, errors.New("no value is asked for with isNull, not with null")
	case string, bool:
		return value, nil
	case json.Number:
		return checkNumber(value.String())
	case float64:
		return checkNumber(strconv.FormatFloat(value, 'g', -1, 64))
	case float32:
		return checkNumber(strconv.FormatFloat(float64(value), 'g', -1, 32))
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return json.Number(fmt.Sprint(value)), nil
	}
	return nil, fmt.Errorf("compares with a text, a number or a boolean; got %s", checkSaid(value))
}

// checkNumber is a number's digits without an exponent, and without zeros
// that say nothing, so every form of one number is one literal.
func checkNumber(text string) (any, error) {
	number, ok := new(big.Rat).SetString(text)
	if !ok {
		return nil, fmt.Errorf("%q is no number", text)
	}
	if _, exact := number.FloatPrec(); !exact {
		return nil, fmt.Errorf("%q is no decimal number", text)
	}
	return json.Number(checkRational(number)), nil
}

// checkRational is the digits of a number that has an end.
func checkRational(number *big.Rat) string {
	digits, _ := number.FloatPrec()
	return number.FloatString(digits)
}

func checkObject(value any) (map[string]any, bool) {
	switch value := value.(type) {
	case map[string]any:
		return value, true
	case map[any]any:
		object := make(map[string]any, len(value))
		for key, entry := range value {
			if name, ok := key.(string); ok {
				object[name] = entry
			}
		}
		return object, len(object) == len(value)
	}
	return nil, false
}

// checkSaid is a value in an error, cut short.
func checkSaid(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%T", value)
	}
	if len(raw) > 60 {
		return string(raw[:57]) + "..."
	}
	return string(raw)
}

// checkName is the shape of a check's name: a word that the name of a
// constraint can end with and a translation can be found by.
var checkName = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// checkNamesTaken are the validators that a generated validator names in an
// error of its own. A check with such a name would read as that error.
var checkNamesTaken = []string{
	"array", "digits", "dimensions", "enum", "format", "in", "invalid", "max", "min", "null", "object",
	"pattern", "precision", "required", "scale", "type", "union", "unknown", "variant",
}

// validateChecks checks td's @check declarations for what the declarations
// alone decide, in every authoring form: a name of its own, a condition
// that says something, groups with members, and a message that a person can
// read. What needs the fields and their types (that the type has each one,
// that two may be compared, and that the check says what an empty field
// means) is the loader's verification pass's to check.
func (s *Schema) validateChecks(td *TypeDef) []error {
	var errs []error
	seen := map[string]bool{}
	for i, check := range td.Checks {
		if check == nil {
			errs = append(errs, fmt.Errorf("@check %d on %s is null; write { name, require, message }", i, td.Name))
			continue
		}
		where := fmt.Sprintf("@check %s on %s", check.Name, td.Name)
		if check.Name == "" {
			where = fmt.Sprintf("@check %d on %s", i, td.Name)
		}
		fail := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("%s: %s", where, fmt.Sprintf(format, args...)))
		}
		switch {
		case check.Name == "":
			fail("has no name; name what it asks for, as name: \"second_person\"")
		case !checkName.MatchString(check.Name):
			fail("the name is snake_case, as second_person: it ends the constraint's name and is the key of a translation")
		case slices.Contains(checkNamesTaken, check.Name):
			fail("the name is that of a validator's own rule, and an error could not say which one refused; give the check another")
		case seen[check.Name]:
			fail("%s has two checks of that name; give each its own", td.Name)
		}
		seen[check.Name] = true
		if check.Require == nil {
			fail("has no require; say what must be true, as require: { approver: { ne: { field: \"requester\" } } }")
		} else {
			check.Require.validate("require", fail)
		}
		if check.When != nil {
			check.When.validate("when", fail)
		}
		switch message := strings.TrimSpace(check.Message); {
		case message == "":
			fail("has no message; write the sentence a person reads when the check refuses")
		case message != check.Message:
			fail("the message starts or ends with a space; take it out")
		case strings.ContainsAny(message, "{}"):
			fail("the message holds a { or a }, which are kept for values a later version may write into it; use other signs")
		}
	}
	return errs
}

// validate reports what a condition alone gets wrong.
func (c *CheckCondition) validate(role string, fail func(string, ...any)) {
	if c == nil || len(c.Fields)+len(c.AllOf)+len(c.AnyOf) == 0 && c.HasValue == nil {
		fail("%s says nothing; test a field, or leave it out", role)
		return
	}
	for _, name := range c.CheckFieldNames() {
		test := c.Fields[name]
		where := role + "." + name
		switch {
		case name == "":
			fail("%s tests a field with no name", role)
		case slices.Contains(CheckGroups, name):
			fail("%s is the name of a group, and no check can read a field of that name", where)
		case test == nil || (!test.Compares() && test.IsNull == nil):
			fail("%s has no test; write one, as { isNull: false }", where)
			continue
		case len(test.Between) > 0 && (len(test.Between) != 2 || test.Between[0] == nil || test.Between[1] == nil):
			fail("%s: between takes two values, the lowest and the highest, and both count", where)
		case len(test.Between) > 0 && (test.Gte != nil || test.Lte != nil):
			fail("%s: between is gte and lte in one; leave the other two out", where)
		case test.IsNull != nil && *test.IsNull && test.Compares():
			fail("%s: a field with no value holds to no other test; ask for isNull alone", where)
		}
		for _, operand := range test.Operands() {
			switch {
			case operand.Field == "" && operand.Literal == nil:
				fail("%s compares with nothing; write a value or { field: \"name\" }", where)
			case operand.Field == name:
				fail("%s is compared with itself", where)
			}
		}
		for _, list := range []struct {
			word   string
			values []any
		}{{"in", test.In}, {"notIn", test.NotIn}} {
			for i, value := range list.values {
				if slices.Index(list.values, value) < i {
					fail("%s: %s lists %s twice", where, list.word, checkSaid(value))
				}
			}
		}
	}
	lists := c.HasValue.Lists()
	if c.HasValue != nil && len(lists) == 0 {
		fail("%s.%s says nothing; write exactlyOne or allOrNone, each with a list of fields", role, CheckHasValue)
	}
	for _, list := range lists {
		where := role + "." + CheckHasValue + "." + list.Word
		if len(list.Fields) < 2 {
			fail("%s needs two fields or more", where)
		}
		for i, name := range list.Fields {
			switch {
			case name == "":
				fail("%s names an empty field", where)
			case slices.Index(list.Fields, name) < i:
				fail("%s names %s twice", where, name)
			}
		}
	}
	for i, part := range c.AllOf {
		part.validate(fmt.Sprintf("%s.%s[%d]", role, CheckAllOf, i), fail)
	}
	for i, part := range c.AnyOf {
		part.validate(fmt.Sprintf("%s.%s[%d]", role, CheckAnyOf, i), fail)
	}
}
