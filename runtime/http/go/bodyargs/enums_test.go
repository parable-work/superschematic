package bodyargs

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/validate"
)

// stage is an enum as the generated types write one since D31's amendment:
// its decoder refuses a string it lacks.
type stage string

func (s stage) IsValid() bool { return s == "draft" || s == "done" }

func (stage) Values() []stage { return []stage{"draft", "done"} }

func (s stage) Validate() (bool, []validate.ValidationError) {
	if s.IsValid() {
		return true, nil
	}
	return false, []validate.ValidationError{enumError}
}

func (s *stage) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	if !stage(text).IsValid() {
		return &json.UnmarshalTypeError{Value: "string " + strconv.Quote(text), Type: reflect.TypeFor[stage]()}
	}
	*s = stage(text)
	return nil
}

// task is an object type as the generated types write one: it lists its
// JSON keys and nests its fields' errors, an InputField among them.
type task struct {
	Name   string               `json:"name"`
	Stage  stage                `json:"stage"`
	Steps  []stage              `json:"steps,omitempty"`
	Parts  []task               `json:"parts,omitempty"`
	ByName map[string]stage     `json:"byName,omitempty"`
	Next   InputField[*stage]   `json:"next,omitzero"`
	Owner  *taskOwner           `json:"owner,omitempty"`
	Extra  map[string]taskOwner `json:"extra,omitempty"`
}

type taskOwner struct {
	Stage stage `json:"stage"`
}

// InputField is the generated tri-state wrapper of an optional input field.
type InputField[T any] struct {
	Set   bool `json:"-"`
	Null  bool `json:"-"`
	Value T    `json:"-"`
}

func (f *InputField[T]) UnmarshalJSON(data []byte) error {
	f.Set = true
	if string(data) == "null" {
		f.Null = true
		return nil
	}
	return json.Unmarshal(data, &f.Value)
}

func (f InputField[T]) IsZero() bool { return !f.Set }

func (*task) JSONFieldNames() []string {
	return []string{"name", "stage", "steps", "parts", "byName", "next", "owner", "extra"}
}

func (*taskOwner) JSONFieldNames() []string { return []string{"stage"} }

func (t *task) Validate() validate.ValidationErrors {
	errs := validate.NewValidationErrors()
	if len(t.Name) > 3 {
		errs.AddFieldError("name", "maxLength", "must be at most 3 characters")
	}
	for i := range t.Parts {
		if nested := t.Parts[i].Validate(); nested.HasErrors() {
			errs.AddNestedError("parts["+strconv.Itoa(i)+"]", nested)
		}
	}
	return errs
}

func (*taskOwner) Validate() validate.ValidationErrors { return validate.NewValidationErrors() }

// TestAnEnumStringArgumentItsDecoderRefusesIsEnum: a string the enum lacks
// is "enum" at its path, alone and in a list, where any other string its
// type's decoder refuses is "pattern".
func TestAnEnumStringArgumentItsDecoderRefusesIsEnum(t *testing.T) {
	arg := NewArg("stage", String)
	list := NewArg("stages", String)
	got := errorsOf(t, `{"stage": "purple", "stages": ["done", "nope"]}`, func(errs validate.ValidationErrors, body Body) {
		Value[stage](errs, body, arg)
		List[stage](errs, body, list)
	})
	want := map[string]string{"stage": "enum: invalid enum value", "stages[1]": "enum: invalid enum value"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("errors = %v, want %v", got, want)
	}
	query := validate.NewValidationErrors()
	QueryList[stage](query, map[string][]string{"stages": {"draft,purple"}}, list)
	if got := flatten("", query); !reflect.DeepEqual(got, map[string]string{"stages[1]": "enum: invalid enum value"}) {
		t.Fatalf("query errors = %v", got)
	}
}

// TestAnObjectArgumentWithAnUnknownEnum: an object whose decoder refuses a
// string an enum lacks has "enum" at that string's path, nested at every
// level, beside the object's other errors.
func TestAnObjectArgumentWithAnUnknownEnum(t *testing.T) {
	arg := NewArg("task", Object)
	got := errorsOf(t, `{"task": {"name": "long", "stage": "nope", "parts": [{"name": "ok", "stage": "done", "steps": ["draft", "x"]}]}}`,
		func(errs validate.ValidationErrors, body Body) { Value[task](errs, body, arg) })
	want := map[string]string{
		"task.name":              "maxLength: must be at most 3 characters",
		"task.stage":             "enum: invalid enum value",
		"task.parts[0].steps[1]": "enum: invalid enum value",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("errors = %v, want %v", got, want)
	}
	if got := errorsOf(t, `{"task": {"stage": 3}}`, func(errs validate.ValidationErrors, body Body) { Value[task](errs, body, arg) }); !reflect.DeepEqual(got, map[string]string{"task": "type: does not match the declared type"}) {
		t.Fatalf("an enum of another JSON type = %v", got)
	}
}

// TestDecodeRefusal: an input body whose decoder refused only strings its
// enums lack is "validation failed", each at its path, in a list, a map, an
// InputField, a nested object and a map of objects, beside the other rules
// Validate finds; any other refusal is "does not match the declared type".
func TestDecodeRefusal(t *testing.T) {
	body := `{"name": "long", "stage": "nope", "steps": ["done", "x"], "byName": {"a": "y"}, "next": "z",
		"owner": {"stage": "q"}, "extra": {"k": {"stage": "w"}}, "parts": [{"name": "toolong", "stage": "draft"}]}`
	var input task
	decodeErr := json.Unmarshal([]byte(body), &input)
	if decodeErr == nil {
		t.Fatal("the test's decoder took an unknown stage")
	}
	refusal := DecodeRefusal(json.RawMessage(body), &input, decodeErr)
	if refusal.Detail != BodyMismatch || refusal.Reason != "validation failed" {
		t.Fatalf("refusal = %+v", refusal)
	}
	want := map[string]string{
		"name":           "maxLength: must be at most 3 characters",
		"stage":          "enum: invalid enum value",
		"steps[1]":       "enum: invalid enum value",
		"byName[a]":      "enum: invalid enum value",
		"next":           "enum: invalid enum value",
		"owner.stage":    "enum: invalid enum value",
		"extra[k].stage": "enum: invalid enum value",
		"parts[0].name":  "maxLength: must be at most 3 characters",
	}
	if got := flatten("", refusal.Errors); !reflect.DeepEqual(got, want) {
		t.Fatalf("errors = %v, want %v", got, want)
	}
	for _, other := range []string{`{"stage": 3}`, `{"stage": "nope", "name": 5}`, `{"name": "ok"`, `{"name": 5, "stage": "nope"}`} {
		refusal := DecodeRefusal(json.RawMessage(other), &input, json.Unmarshal([]byte(other), new(task)))
		if refusal.Reason != "does not match the declared type" || refusal.Errors != nil {
			t.Errorf("%s: refusal = %+v", other, refusal)
		}
	}
	if !strings.HasPrefix(DecodeRefusal(json.RawMessage(`{}`), nil, decodeErr).Reason, "does not match") {
		t.Fatal("a nil target is a mismatch")
	}
	// A closed type's decoder owns its refusal of a string an enum lacks.
	strict := DecodeRefusal(json.RawMessage(body), &input, decodeErr, StrictType("Task"))
	if strict.Reason != "does not match the declared type" || strict.Errors != nil {
		t.Errorf("a strict type: refusal = %+v", strict)
	}
}

type stepKind string

func (k stepKind) IsValid() bool { return k == "verify" || k == "review" || k == "note" }

func (stepKind) Values() []stepKind { return []stepKind{"verify", "review", "note"} }

func (k *stepKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	if !stepKind(text).IsValid() {
		return &json.UnmarshalTypeError{Value: "string " + strconv.Quote(text), Type: reflect.TypeFor[stepKind]()}
	}
	*k = stepKind(text)
	return nil
}

type verifyPayload struct {
	Passed bool `json:"passed"`
}

type reviewPayload struct {
	Verdict string `json:"verdict"`
}

type stepPayload interface{ isStepPayload() }

func (verifyPayload) isStepPayload() {}
func (reviewPayload) isStepPayload() {}

type strayPayload json.RawMessage

func (strayPayload) isStepPayload() {}

type stepInput struct {
	Title        string      `json:"title"`
	Stage        *stage      `json:"stage,omitempty"`
	Kind         stepKind    `json:"kind"`
	Result       stepPayload `json:"result,omitempty"`
	SubSteps     []stepInput `json:"subSteps,omitempty"`
	requireValue bool
}

func (*stepInput) JSONFieldNames() []string {
	return []string{"title", "stage", "kind", "result", "subSteps"}
}

func (*stepInput) VariantFields() map[string]string {
	return map[string]string{"result": "kind"}
}

func (s *stepInput) UnmarshalJSON(data []byte) error {
	type Alias stepInput
	aux := &struct {
		Result json.RawMessage `json:"result,omitempty"`
		*Alias
	}{Alias: (*Alias)(s)}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if len(aux.Result) > 0 && string(aux.Result) != "null" {
		switch s.Kind {
		case "verify":
			var p verifyPayload
			if err := json.Unmarshal(aux.Result, &p); err != nil {
				return err
			}
			s.Result = p
		case "review":
			var p reviewPayload
			if err := json.Unmarshal(aux.Result, &p); err != nil {
				return err
			}
			s.Result = p
		default:
			s.Result = strayPayload(aux.Result)
		}
	}
	return nil
}

func (s *stepInput) Validate() validate.ValidationErrors {
	errs := validate.NewValidationErrors()
	if len(s.Title) > 5 {
		errs.AddFieldError("title", "maxLength", "must be at most 5 characters")
	}
	if s.Result == nil {
		if s.requireValue {
			errs.AddFieldError("result", "required", "required field")
		}
	} else {
		switch v := s.Result.(type) {
		case verifyPayload:
			if s.Kind != "verify" {
				errs.AddFieldError("result", "variant", "holds a value its kind names no member for")
			}
		case reviewPayload:
			if s.Kind != "review" {
				errs.AddFieldError("result", "variant", "holds a value its kind names no member for")
			} else if v.Verdict == "" {
				nested := validate.NewValidationErrors()
				nested.AddFieldError("verdict", "required", "required field")
				errs.AddNestedError("result", nested)
			}
		default:
			errs.AddFieldError("result", "variant", "holds a value its kind names no member for")
		}
	}
	for i := range s.SubSteps {
		if nested := s.SubSteps[i].Validate(); nested.HasErrors() {
			errs.AddNestedError("subSteps["+strconv.Itoa(i)+"]", nested)
		}
	}
	return errs
}

type requiredStepInput struct {
	Title  string      `json:"title"`
	Kind   stepKind    `json:"kind"`
	Result stepPayload `json:"result"`
}

func (*requiredStepInput) JSONFieldNames() []string {
	return []string{"title", "kind", "result"}
}

func (*requiredStepInput) VariantFields() map[string]string {
	return map[string]string{"result": "kind"}
}

func (s *requiredStepInput) UnmarshalJSON(data []byte) error {
	var inner stepInput
	if err := json.Unmarshal(data, &inner); err != nil {
		return err
	}
	s.Title, s.Kind, s.Result = inner.Title, inner.Kind, inner.Result
	return nil
}

func (s *requiredStepInput) Validate() validate.ValidationErrors {
	inner := stepInput{Title: s.Title, Kind: s.Kind, Result: s.Result, requireValue: true}
	return inner.Validate()
}

// TestDecodeRefusalVariantSiblingEnum: when an invalid enum sibling of a
// variant field is replaced during DecodeRefusal, any non-null variant payload
// is reported as "variant" instead of decoding against the substituted first
// enum arm; null/absent payloads keep their normal optional/required outcome.
func TestDecodeRefusalVariantSiblingEnum(t *testing.T) {
	cases := []struct {
		name string
		body string
		want map[string]string
	}{
		{
			name: "matches first arm shape still reports variant",
			body: `{"title": "ok", "kind": "bogus", "result": {"passed": true}}`,
			want: map[string]string{
				"kind":   "enum: invalid enum value",
				"result": "variant: holds a value its kind names no member for",
			},
		},
		{
			name: "wrong type for first arm does not turn into decode mismatch",
			body: `{"title": "ok", "kind": "bogus", "result": {"passed": "not-a-bool"}}`,
			want: map[string]string{
				"kind":   "enum: invalid enum value",
				"result": "variant: holds a value its kind names no member for",
			},
		},
		{
			name: "non-object variant value with unknown enum reports variant",
			body: `{"title": "ok", "kind": "bogus", "result": 123}`,
			want: map[string]string{
				"kind":   "enum: invalid enum value",
				"result": "variant: holds a value its kind names no member for",
			},
		},
		{
			name: "null optional variant with unknown enum reports enum only",
			body: `{"title": "ok", "kind": "bogus", "result": null}`,
			want: map[string]string{
				"kind": "enum: invalid enum value",
			},
		},
		{
			name: "absent optional variant with unknown enum reports enum only",
			body: `{"title": "ok", "kind": "bogus"}`,
			want: map[string]string{
				"kind": "enum: invalid enum value",
			},
		},
		{
			name: "nested object and sibling validation errors preserved",
			body: `{"title": "toolong", "kind": "verify", "result": {"passed": true}, "subSteps": [{"title": "a", "kind": "bogus", "result": {"passed": "bad"}}]}`,
			want: map[string]string{
				"title":              "maxLength: must be at most 5 characters",
				"subSteps[0].kind":   "enum: invalid enum value",
				"subSteps[0].result": "variant: holds a value its kind names no member for",
			},
		},
		{
			name: "valid sibling enum with another invalid enum still validates real arm",
			body: `{"title": "ok", "stage": "nope", "kind": "review", "result": {}}`,
			want: map[string]string{
				"stage":          "enum: invalid enum value",
				"result.verdict": "required: required field",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var input stepInput
			decodeErr := json.Unmarshal([]byte(tc.body), &input)
			if decodeErr == nil {
				t.Fatalf("expected decode error for %s", tc.body)
			}
			refusal := DecodeRefusal(json.RawMessage(tc.body), &input, decodeErr)
			if refusal.Detail != BodyMismatch || refusal.Reason != "validation failed" {
				t.Fatalf("refusal = %+v, want validation failed", refusal)
			}
			if got := flatten("", refusal.Errors); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("errors = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("required variant field with unknown enum", func(t *testing.T) {
		for _, tc := range []struct {
			body string
			want map[string]string
		}{
			{
				body: `{"title": "ok", "kind": "bogus", "result": {"passed": true}}`,
				want: map[string]string{
					"kind":   "enum: invalid enum value",
					"result": "variant: holds a value its kind names no member for",
				},
			},
			{
				body: `{"title": "ok", "kind": "bogus", "result": null}`,
				want: map[string]string{
					"kind":   "enum: invalid enum value",
					"result": "required: required field",
				},
			},
		} {
			var input requiredStepInput
			decodeErr := json.Unmarshal([]byte(tc.body), &input)
			refusal := DecodeRefusal(json.RawMessage(tc.body), &input, decodeErr)
			if refusal.Reason != "validation failed" {
				t.Fatalf("%s: refusal = %+v", tc.body, refusal)
			}
			if got := flatten("", refusal.Errors); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s: errors = %v, want %v", tc.body, got, tc.want)
			}
		}
	})
}
