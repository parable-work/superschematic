package ir

import (
	"slices"
	"strings"
)

// A list's filters (D106). An operation takes them as one argument,
// FilterBy<Item, Fields> from @superschematic/api:
//
//	listIssues(filter: FilterBy<IssueView, ["assigneeId", "priority"]>): IssueView[]
//
// The reader records the argument as FieldDef.Filter, its name and its
// fields, and leaves it out of FieldDef.Arguments: it is no query
// parameter of one value. The loader holds each field to the operation's
// item and fills its kind, its type and its operators, so a generator
// never classifies a field itself. On the wire a filter is the bracket
// form, filter[field]=value for equality and filter[field][op]=value for
// an operator, whatever the argument is called; members are ANDed. ne and
// notIn negate eq and in (D112): each keeps the items the other leaves
// out, an item whose field is null among them.
//
// A third argument names fields of related rows (#811), each under a name
// of its own, by a path through the table's relations:
//
//	listIssues(filter: FilterBy<IssueView, ["status"], { teamKey: "team.key" }>): IssueView[]
//
// Only a list of a @source view takes one, since the path is its table's.
// The path is a row rule's (D156): to-one and one-to-many relations, then
// a field a filter compares, whose kind and operators the name takes. An
// item matches when some related row matches; ne and notIn keep the items
// no related row matches eq and in on, and isNull asks whether a related
// row holds a value at all.
//
// A fourth argument opts the list into groups (#816):
//
//	listIssues(filter: FilterBy<IssueView, ["status", "assigneeId", "createdBy"], {}, { or: true }>): IssueView[]
//
// The filter then takes or, a list of at most [FilterMaxGroups] groups,
// each a filter of the same fields whose members all hold. One group must
// hold, beside every filter outside the list. On the wire a group's filter
// is filter[or][n][field]=value and filter[or][n][field][op]=value, n its
// place from 0; a group holds no or of its own. Its filters count toward
// [FilterMaxFilters]. A path may be a group's member as it is the filter's.

// FilterParam is the query parameter every filter travels under:
// filter[field] and filter[field][op].
const FilterParam = "filter"

// The limits of a request's filters (D106).
const (
	// FilterMaxFilters is the most filter parameters a request may hold.
	FilterMaxFilters = 50
	// FilterMaxInValues is the most values an in may list.
	FilterMaxInValues = 100
	// FilterMaxGroups is the most groups a filter's or may list (#816).
	FilterMaxGroups = 5
)

// FilterOr is the member a filter's groups travel under (#816):
// filter[or][n][field]. A filter that takes groups has no field of this
// name.
const FilterOr = "or"

// The kinds of a filter's field, which decide its operators
// ([FilterOperators]) and how a server reads its values.
const (
	FilterKindUUID     = "uuid"
	FilterKindString   = "string"
	FilterKindEnum     = "enum"
	FilterKindInt      = "int"
	FilterKindFloat    = "float"
	FilterKindDecimal  = "decimal"
	FilterKindBool     = "bool"
	FilterKindDateTime = "datetime"
	FilterKindDate     = "date"
)

// FilterKinds are the kinds of a filter's field, in the order the
// documentation lists them.
var FilterKinds = []string{
	FilterKindUUID, FilterKindString, FilterKindEnum, FilterKindInt, FilterKindFloat,
	FilterKindDecimal, FilterKindBool, FilterKindDateTime, FilterKindDate,
}

// The operators of a filter, as the wire names them.
const (
	FilterOpEq       = "eq"
	FilterOpNe       = "ne"
	FilterOpIn       = "in"
	FilterOpNotIn    = "notIn"
	FilterOpGt       = "gt"
	FilterOpGte      = "gte"
	FilterOpLt       = "lt"
	FilterOpLte      = "lte"
	FilterOpContains = "contains"
	FilterOpIsNull   = "isNull"
)

// FilterOperatorOrder is every operator, in the order a field lists its
// own and a reader answers them.
var FilterOperatorOrder = []string{
	FilterOpEq, FilterOpNe, FilterOpIn, FilterOpNotIn, FilterOpGt, FilterOpGte, FilterOpLt, FilterOpLte, FilterOpContains, FilterOpIsNull,
}

// FilterListOperator reports whether an operator takes a list of values,
// separated by commas on the wire: in and notIn.
func FilterListOperator(op string) bool {
	return op == FilterOpIn || op == FilterOpNotIn
}

// FilterOperators are the operators of a field of kind (D106): eq and in,
// and ne and notIn, which negate them (D112), on every kind; gt, gte, lt
// and lte on a number, a date and a time; contains on text; and isNull on
// a field that may be null. Nil for a kind that is none of [FilterKinds].
func FilterOperators(kind string, nullable bool) []string {
	var ops []string
	switch kind {
	case FilterKindUUID, FilterKindEnum, FilterKindBool:
		ops = []string{FilterOpEq, FilterOpNe, FilterOpIn, FilterOpNotIn}
	case FilterKindString:
		ops = []string{FilterOpEq, FilterOpNe, FilterOpIn, FilterOpNotIn, FilterOpContains}
	case FilterKindInt, FilterKindFloat, FilterKindDecimal, FilterKindDateTime, FilterKindDate:
		ops = []string{FilterOpEq, FilterOpNe, FilterOpIn, FilterOpNotIn, FilterOpGt, FilterOpGte, FilterOpLt, FilterOpLte}
	default:
		return nil
	}
	if nullable {
		ops = append(ops, FilterOpIsNull)
	}
	return ops
}

// OperationFilter is FilterBy (D106): the filters a list takes.
type OperationFilter struct {
	// Argument is the argument's name, which an implementation takes the
	// filter under. The wire's parameter is [FilterParam] whatever it is.
	Argument string `json:"argument" yaml:"argument"`

	// Fields are the fields a caller may filter by, each a field of the
	// operation's item, in the order FilterBy names them.
	Fields []*FilterField `json:"fields" yaml:"fields"`

	// Or, set by FilterBy's fourth argument, { or: true } (#816), lets a
	// request send groups under [FilterOr], at most [FilterMaxGroups]: one
	// of them must hold, beside every filter outside them. A group is a
	// filter of the same Fields, its members all holding, and holds no
	// group of its own.
	Or bool `json:"or,omitempty" yaml:"or,omitempty"`
}

// FilterField is one field of an [OperationFilter].
type FilterField struct {
	// Name is the item's field, by its JSON name, or with Path the name a
	// caller filters a related row's field by.
	Name string `json:"name" yaml:"name"`

	// Path, when set, is the related row's field the name filters by
	// (#811): dot-separated steps through the to-one and one-to-many
	// relations of the item's table, then a field of the table the last
	// step reaches (team.key, comments.body). Empty for the item's own
	// field.
	Path string `json:"path,omitempty" yaml:"path,omitempty"`

	// Kind is the field's kind, one of [FilterKinds]. The loader fills it
	// from the item's field, or the path's last; a data form may leave it
	// out, and one that writes another is refused.
	Kind string `json:"kind,omitempty" yaml:"kind,omitempty"`

	// Operators are the operators the field takes ([FilterOperators]), in
	// [FilterOperatorOrder]. The loader fills them as it fills Kind; a
	// path takes isNull when it may reach no value: through a one-to-many
	// relation or one that may be null, or to a field that may be.
	Operators []string `json:"operators,omitempty" yaml:"operators,omitempty"`

	// TypeRef is the type of one value of the field, the item's field's
	// or the path's last, which the loader fills as it fills Kind.
	TypeRef *TypeRef `json:"typeRef,omitempty" yaml:"typeRef,omitempty"`
}

// Takes reports whether the field takes the operator.
func (f *FilterField) Takes(op string) bool {
	return f != nil && slices.Contains(f.Operators, op)
}

// Nullable reports whether the field may be null: it takes isNull.
func (f *FilterField) Nullable() bool {
	return f.Takes(FilterOpIsNull)
}

// PathSteps splits the field's path into the relations it steps through
// and the field it ends at; nil and "" for an item's own field.
func (f *FilterField) PathSteps() (steps []string, last string) {
	if f == nil || f.Path == "" {
		return nil, ""
	}
	parts := strings.Split(f.Path, ".")
	return parts[:len(parts)-1], parts[len(parts)-1]
}

// Field finds a filter's field by its name, or nil.
func (o *OperationFilter) Field(name string) *FilterField {
	if o == nil {
		return nil
	}
	for _, f := range o.Fields {
		if f != nil && f.Name == name {
			return f
		}
	}
	return nil
}

// FilterValueArgument is the argument one value of a filter's field is
// read as: a query parameter of the field's type under filter[field], so a
// generator reads a filter's value exactly as it reads an item of a query
// list of that type.
// The field's TypeRef is set: the loader's.
func FilterValueArgument(field *FilterField) *ArgumentDef {
	return &ArgumentDef{
		Name:     FilterParam + "[" + field.Name + "]",
		TypeRef:  *field.TypeRef,
		Required: true,
		IsQuery:  true,
	}
}
