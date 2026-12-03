package filterparse

import (
	"encoding/json"
	"net/url"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/bodyargs"
	"github.com/parable-work/superschematic/runtime/schema/go/validate"
)

type status string

func ptr[T any](v T) *T { return &v }

// A route decodes a field's filters into its typed member: each value as
// an item of a query list of the field's type, nil for a field the
// request does not filter by.
func TestDecodeReadsEachFieldTyped(t *testing.T) {
	spec := Spec{Fields: []FieldSpec{
		{Name: "status", Operators: []Operator{OperatorEq, OperatorNe, OperatorIn, OperatorNotIn}},
		{Name: "priority", Operators: []Operator{OperatorEq, OperatorNe, OperatorIn, OperatorNotIn, OperatorGT, OperatorGTE, OperatorLT, OperatorLTE, OperatorIsNull}},
		{Name: "title", Operators: []Operator{OperatorEq, OperatorNe, OperatorIn, OperatorNotIn, OperatorContains}},
		{Name: "done", Operators: []Operator{OperatorEq, OperatorIn}},
	}}
	query, err := url.ParseQuery("filter[status][in]=open,done&filter[status][ne]=done&filter[priority][gte]=2&filter[priority][lt]=5&filter[priority][notIn]=3,4&filter[priority][isNull]=false&filter[title][contains]=crash&filter[title]=a,b&filter[title][ne]=c,d&filter[done]=true")
	if err != nil {
		t.Fatal(err)
	}
	request, refusal := Parse(query, spec)
	if refusal != nil {
		t.Fatal(refusal)
	}
	errs := validate.NewValidationErrors()
	gotStatus := DecodeEquals[status](errs, request, "status", bodyargs.NewArg("filter[status]", bodyargs.String))
	gotPriority := DecodeOrdered[int64](errs, request, "priority", bodyargs.NewArg("filter[priority]", bodyargs.Integer))
	gotTitle := DecodeText[string](errs, request, "title", bodyargs.NewArg("filter[title]", bodyargs.String))
	gotDone := DecodeEquals[bool](errs, request, "done", bodyargs.NewArg("filter[done]", bodyargs.Boolean))
	gotOther := DecodeEquals[string](errs, request, "other", bodyargs.NewArg("filter[other]", bodyargs.String))
	if errs.HasErrors() {
		t.Fatalf("errors: %v", errs)
	}
	if want := (&Equals[status]{Ne: ptr(status("done")), In: []status{"open", "done"}}); !reflect.DeepEqual(gotStatus, want) {
		t.Errorf("status = %+v, want %+v", gotStatus, want)
	}
	if want := (&Ordered[int64]{NotIn: []int64{3, 4}, Gte: ptr(int64(2)), Lt: ptr(int64(5)), IsNull: ptr(false)}); !reflect.DeepEqual(gotPriority, want) {
		t.Errorf("priority = %+v, want %+v", gotPriority, want)
	}
	if want := (&Text[string]{Eq: ptr("a,b"), Ne: ptr("c,d"), Contains: ptr("crash")}); !reflect.DeepEqual(gotTitle, want) {
		t.Errorf("title = %+v, want %+v", gotTitle, want)
	}
	if want := (&Equals[bool]{Eq: ptr(true)}); !reflect.DeepEqual(gotDone, want) {
		t.Errorf("done = %+v, want %+v", gotDone, want)
	}
	if gotOther != nil {
		t.Errorf("a field the request does not filter by = %+v, want nil", gotOther)
	}
}

// A value its type refuses is one error at filter[field], named as a
// query list's item's is.
func TestDecodeRefusesAValueItsTypeRefuses(t *testing.T) {
	spec := Spec{Fields: []FieldSpec{{Name: "priority", Operators: []Operator{OperatorEq, OperatorIn, OperatorGT}}}}
	for _, test := range []struct{ query, validator, message string }{
		{"filter[priority]=high", "type", "expected an integer"},
		{"filter[priority][in]=1,two", "type", "expected an integer"},
		{"filter[priority][gt]=1.5", "type", "expected an integer"},
		{"filter[priority]=11", "max", "must be at most 10"},
	} {
		query, err := url.ParseQuery(test.query)
		if err != nil {
			t.Fatal(err)
		}
		request, refusal := Parse(query, spec)
		if refusal != nil {
			t.Fatalf("%s: %v", test.query, refusal)
		}
		errs := validate.NewValidationErrors()
		DecodeOrdered[int64](errs, request, "priority", bodyargs.NewArg("filter[priority]", bodyargs.Integer, bodyargs.Max(10)))
		data, err := json.Marshal(errs)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string][]validate.ValidationError
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("%s: errors %s: %v", test.query, data, err)
		}
		at := got["filter[priority]"]
		if len(got) != 1 || len(at) != 1 || at[0].Validator != test.validator || at[0].Message != test.message {
			t.Errorf("%s: errors %s, want %s %q at filter[priority]", test.query, data, test.validator, test.message)
		}
	}
}

// A typed filter writes the filters its members set, in the operators'
// order, each value as the query carries it, and Query writes them as the
// bracket form.
func TestTypedFiltersWriteTheBracketForm(t *testing.T) {
	var none *Equals[string]
	if got := none.Filters("status"); got != nil {
		t.Errorf("a nil filter = %v, want none", got)
	}
	var filters []Filter
	filters = append(filters, (&Equals[status]{Eq: ptr(status("open")), Ne: ptr(status("lost")), In: []status{"open", "done"}, NotIn: []status{"lost", "dropped"}, IsNull: ptr(true)}).Filters("status")...)
	filters = append(filters, (&Ordered[int64]{Ne: ptr(int64(5)), NotIn: []int64{6, 7}, Gt: ptr(int64(1)), Gte: ptr(int64(2)), Lt: ptr(int64(8)), Lte: ptr(int64(9))}).Filters("priority")...)
	filters = append(filters, (&Ordered[float64]{Eq: ptr(1.5)}).Filters("score")...)
	filters = append(filters, (&Text[string]{Ne: ptr("a, b"), NotIn: []string{"x"}, Contains: ptr("crash on save")}).Filters("title")...)
	filters = append(filters, (&Equals[bool]{Eq: ptr(false)}).Filters("done")...)
	got := Query(filters)
	want := url.Values{
		"filter[status]":          {"open"},
		"filter[status][ne]":      {"lost"},
		"filter[status][in]":      {"open,done"},
		"filter[status][notIn]":   {"lost,dropped"},
		"filter[status][isNull]":  {"true"},
		"filter[priority][ne]":    {"5"},
		"filter[priority][notIn]": {"6,7"},
		"filter[priority][gt]":    {"1"},
		"filter[priority][gte]":   {"2"},
		"filter[priority][lt]":    {"8"},
		"filter[priority][lte]":   {"9"},
		"filter[score]":           {"1.5"},
		"filter[title][ne]":       {"a, b"},
		"filter[title][notIn]":    {"x"},
		"filter[title][contains]": {"crash on save"},
		"filter[done]":            {"false"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("query = %v, want %v", got, want)
	}
	if len(Query(nil)) != 0 || len(Query([]Filter{{Field: "status", Operator: OperatorIn}})) != 0 {
		t.Error("a filter of no value wrote a parameter")
	}
}

// A route decodes each group (#816) as it decodes the filter: Of reads
// the filters outside the groups alone, each of Groups reads its own, and
// a value its type refuses is an error at the group's place.
func TestDecodeReadsEachGroupTyped(t *testing.T) {
	spec := Spec{Or: true, Fields: []FieldSpec{
		{Name: "status", Operators: []Operator{OperatorEq, OperatorNe, OperatorIn, OperatorNotIn}},
		{Name: "priority", Operators: []Operator{OperatorEq, OperatorGT}},
	}}
	query, err := url.ParseQuery("filter[status][ne]=done&filter[or][3][priority][gt]=2&filter[or][1][status]=open&filter[or][1][priority]=1")
	if err != nil {
		t.Fatal(err)
	}
	request, refusal := Parse(query, spec)
	if refusal != nil {
		t.Fatal(refusal)
	}
	errs := validate.NewValidationErrors()
	statusArg, priorityArg := bodyargs.NewArg("filter[status]", bodyargs.String), bodyargs.NewArg("filter[priority]", bodyargs.Integer)
	if got, want := DecodeEquals[status](errs, request, "status", statusArg), (&Equals[status]{Ne: ptr(status("done"))}); !reflect.DeepEqual(got, want) {
		t.Errorf("status outside the groups = %+v, want %+v", got, want)
	}
	if got := DecodeOrdered[int64](errs, request, "priority", priorityArg); got != nil {
		t.Errorf("priority outside the groups = %+v, want nil", got)
	}
	groups := request.Groups()
	if len(groups) != 2 {
		t.Fatalf("groups = %v, want two", groups)
	}
	if got, want := DecodeEquals[status](errs, groups[0], "status", statusArg), (&Equals[status]{Eq: ptr(status("open"))}); !reflect.DeepEqual(got, want) {
		t.Errorf("the first group's status = %+v, want %+v", got, want)
	}
	if got, want := DecodeOrdered[int64](errs, groups[0], "priority", priorityArg), (&Ordered[int64]{Eq: ptr(int64(1))}); !reflect.DeepEqual(got, want) {
		t.Errorf("the first group's priority = %+v, want %+v", got, want)
	}
	if got, want := DecodeOrdered[int64](errs, groups[1], "priority", priorityArg), (&Ordered[int64]{Gt: ptr(int64(2))}); !reflect.DeepEqual(got, want) {
		t.Errorf("the second group's priority = %+v, want %+v", got, want)
	}
	if errs.HasErrors() {
		t.Fatalf("errors: %v", errs)
	}

	query, err = url.ParseQuery("filter[priority]=1&filter[or][2][priority][gt]=high")
	if err != nil {
		t.Fatal(err)
	}
	request, refusal = Parse(query, spec)
	if refusal != nil {
		t.Fatal(refusal)
	}
	DecodeOrdered[int64](errs, request, "priority", priorityArg)
	for _, group := range request.Groups() {
		DecodeOrdered[int64](errs, group, "priority", priorityArg)
	}
	data, err := json.Marshal(errs)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string][]validate.ValidationError
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if at := got["filter[or][2][priority]"]; len(got) != 1 || len(at) != 1 || at[0].Validator != "type" {
		t.Errorf("errors %s, want one at filter[or][2][priority]", data)
	}
}

// A typed filter's groups (#816) write under filter[or][n], and a group
// that sets nothing is a marker Query leaves out and Check refuses.
func TestTypedGroupsWriteTheBracketForm(t *testing.T) {
	filters := (&Equals[status]{Ne: ptr(status("done"))}).Filters("status")
	filters = append(filters, InGroup(0, (&Equals[status]{Eq: ptr(status("open"))}).Filters("status"))...)
	filters = append(filters, InGroup(1, (&Ordered[int64]{In: []int64{1, 2}}).Filters("priority"))...)
	want := url.Values{
		"filter[status][ne]":          {"done"},
		"filter[or][0][status]":       {"open"},
		"filter[or][1][priority][in]": {"1,2"},
	}
	if got := Query(filters); !reflect.DeepEqual(got, want) {
		t.Errorf("query = %v, want %v", got, want)
	}
	if err := Check(filters); err != nil {
		t.Errorf("Check = %v", err)
	}
	empty := InGroup(2, (*Equals[status])(nil).Filters("status"))
	if len(empty) != 1 || empty[0].Field != "" || len(Query(empty)) != 0 {
		t.Errorf("an empty group = %v, want one marker Query leaves out", empty)
	}
	if err := Check(append(filters, empty...)); err == nil || err.Error() != "filter[or][2] must hold at least one filter" {
		t.Errorf("Check of an empty group = %v", err)
	}
}
