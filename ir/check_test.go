package ir

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// checkVectors is testdata/check_vectors.json at the repository's root: the
// answers every evaluator of a check gives, in every language and database.
type checkVectors struct {
	Kinds map[string]CheckKind `json:"kinds"`
	Cases []struct {
		Say   string          `json:"say"`
		Check json.RawMessage `json:"check"`
		Value json.RawMessage `json:"value"`
		Holds bool            `json:"holds"`
	} `json:"cases"`
	Refused []struct {
		Say   string         `json:"say"`
		Check map[string]any `json:"check"`
	} `json:"refused"`
	Asks []struct {
		Say   string          `json:"say"`
		Check json.RawMessage `json:"check"`
		About []string        `json:"about"`
	} `json:"asks"`
}

func readCheckVectors(t *testing.T) checkVectors {
	t.Helper()
	raw, err := os.ReadFile("../testdata/check_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors checkVectors
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Cases) < 50 || len(vectors.Refused) == 0 || len(vectors.Asks) == 0 {
		t.Fatalf("the vectors hold %d cases, %d refused and %d asks", len(vectors.Cases), len(vectors.Refused), len(vectors.Asks))
	}
	return vectors
}

// decodeValue is a JSON object as a decoder that keeps a number's digits
// holds it.
func decodeValue(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	value, err := decodeCheckJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	object, _ := value.(map[string]any)
	return object
}

func TestCheckHoldsAsTheVectorsSay(t *testing.T) {
	vectors := readCheckVectors(t)
	for _, c := range vectors.Cases {
		var check CheckDef
		if err := json.Unmarshal(c.Check, &check); err != nil {
			t.Fatalf("%s: %v", c.Say, err)
		}
		check.Kinds = vectors.Kinds
		value := decodeValue(t, c.Value)
		values := func(field string) (any, bool) { v, there := value[field]; return v, there }
		if got := check.Holds(values); got != c.Holds {
			t.Errorf("%s: holds is %v, want %v", c.Say, got, c.Holds)
		}
	}
}

func TestCheckAsksWhatAnEmptyFieldMeans(t *testing.T) {
	vectors := readCheckVectors(t)
	nullable := map[string]bool{}
	for name := range vectors.Kinds {
		nullable[name] = true
	}
	for _, c := range vectors.Asks {
		var check CheckDef
		if err := json.Unmarshal(c.Check, &check); err != nil {
			t.Fatalf("%s: %v", c.Say, err)
		}
		check.Kinds = vectors.Kinds
		if got, sure := check.AsksAbout(nullable); !sure || !slices.Equal(got, c.About) {
			t.Errorf("%s: asks about %v, want %v", c.Say, got, c.About)
		}
		if got, _ := check.AsksAbout(nil); len(got) != 0 {
			t.Errorf("%s: asks about %v when no field can be empty", c.Say, got)
		}
	}
}

// The build finds the one case among 16,384 in which an empty field decides,
// and says so when a check has too many cases to go through.
func TestCheckAsksInEveryCase(t *testing.T) {
	check := CheckDef{Name: "rare", Message: "It has to be more.", Kinds: map[string]CheckKind{"size": CheckWhole}}
	check.When = &CheckCondition{Fields: map[string]*CheckTest{}}
	check.Require = &CheckCondition{Fields: map[string]*CheckTest{"size": {Gt: &CheckOperand{Literal: json.Number("5")}}}}
	nullable := map[string]bool{"size": true}
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		check.Kinds[name] = CheckText
		check.When.Fields[name] = &CheckTest{In: []any{"one", "two"}}
		nullable[name] = true
	}
	if got, sure := check.AsksAbout(nullable); !sure || !slices.Equal(got, []string{"size"}) {
		t.Errorf("asks about %v (sure: %v), want size", got, sure)
	}
	for _, name := range []string{"g", "h", "i", "j"} {
		check.Kinds[name] = CheckText
		check.When.Fields[name] = &CheckTest{In: []any{"one", "two"}}
		nullable[name] = true
	}
	if _, sure := check.AsksAbout(nullable); sure {
		t.Error("a check of four million cases was gone through")
	}
	check.Require.Fields["size"].IsNull = new(bool)
	if got, sure := check.AsksAbout(map[string]bool{}); !sure || len(got) != 0 {
		t.Errorf("asks about %v (sure: %v) when no field can be empty", got, sure)
	}
}

// A check from the class a view is made of says nothing of a value that
// leaves out a field it reads: the write does not change that field.
func TestCheckFromAnotherClassWaitsForEachField(t *testing.T) {
	check := CheckDef{
		Name: "second_person", Message: "Nobody approves their own access.",
		Require: &CheckCondition{Fields: map[string]*CheckTest{"approver": {Ne: &CheckOperand{Field: "requester"}}}},
		Kinds:   map[string]CheckKind{"approver": CheckID, "requester": CheckID},
	}
	for _, tc := range []struct {
		say       string
		value     map[string]any
		own, from bool
	}{
		{"both, two people", map[string]any{"approver": "a", "requester": "b"}, true, true},
		{"both, one person", map[string]any{"approver": "a", "requester": "a"}, false, false},
		{"one left out", map[string]any{"approver": "a"}, true, true},
		{"both left out", map[string]any{}, false, true},
		{"both null", map[string]any{"approver": nil, "requester": nil}, false, false},
	} {
		values := func(field string) (any, bool) { v, there := tc.value[field]; return v, there }
		own, from := check, check
		from.From = "grants-db.Grant"
		if got := own.Holds(values); got != tc.own {
			t.Errorf("%s: a check of its own holds %v, want %v", tc.say, got, tc.own)
		}
		if got := from.Holds(values); got != tc.from {
			t.Errorf("%s: a check from the table holds %v, want %v", tc.say, got, tc.from)
		}
	}
}

// jsonBytes are bytes that write themselves as the JSON they hold, as the
// type a generated module gives a field of any JSON value does.
type jsonBytes []byte

func (b jsonBytes) MarshalJSON() ([]byte, error) { return b, nil }

// A null a decoder keeps as the value of a field of any JSON value is a value
// of CheckJSON, and none of CheckPresence, which a column that may be null is
// of (#1260).
func TestCheckReadsAKeptNullByItsKind(t *testing.T) {
	check := CheckDef{Require: &CheckCondition{Fields: map[string]*CheckTest{"data": {IsNull: new(bool)}}}}
	for _, tc := range []struct {
		say      string
		value    any
		presence bool
	}{
		{"nil", nil, false},
		{"a kept null", jsonBytes("null"), false},
		{"a json.RawMessage of null", json.RawMessage("null"), false},
		{"a kept object", jsonBytes(`{}`), true},
		{"bytes that are no JSON", []byte("null"), true},
	} {
		values := func(string) (any, bool) { return tc.value, true }
		check.Kinds = map[string]CheckKind{"data": CheckPresence}
		if got := check.Holds(values); got != tc.presence {
			t.Errorf("%s has a value: %v, want %v", tc.say, got, tc.presence)
		}
		check.Kinds = map[string]CheckKind{"data": CheckJSON}
		if !check.Holds(values) {
			t.Errorf("%s has no value in a field whose null is one", tc.say)
		}
	}
}

const windowCheck = `{
  "name": "window",
  "when": { "endsAt": { "isNull": false }, "kind": "planned" },
  "require": {
    "endsAt": { "gt": { "field": "startsAt" } },
    "anyOf": [{ "days": { "between": [1, 1e2] } }, { "hasValue": { "exactlyOne": ["team", "person"] }, "rate": { "in": [0.50, 1] } }, { "share": { "lt": 0.1234567890123456789 } }]
  },
  "message": "It has to end after it starts."
}`

// One check reads the same from JSON, from YAML and from what it writes.
func TestCheckReadsTheSameInEachForm(t *testing.T) {
	var fromJSON, fromYAML CheckDef
	if err := json.Unmarshal([]byte(windowCheck), &fromJSON); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(`
name: window
when: { endsAt: { isNull: false }, kind: planned }
require:
  endsAt: { gt: { field: startsAt } }
  anyOf:
    - days: { between: [1, 100] }
    - { hasValue: { exactlyOne: [team, person] }, rate: { in: [0.5, 1] } }
    - { share: { lt: 0.1234567890123456789 } }
message: It has to end after it starts.
`), &fromYAML); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromJSON, fromYAML) {
		t.Errorf("JSON reads %+v and YAML %+v", fromJSON, fromYAML)
	}
	if got := fromJSON.Require.AnyOf[0].Fields["days"].Between[1].Literal; got != json.Number("100") {
		t.Errorf("1e2 reads as %v", got)
	}
	if got := fromJSON.When.Fields["kind"].Eq.Literal; got != "planned" {
		t.Errorf("a value alone reads as %v", got)
	}
	written, err := json.Marshal(fromJSON)
	if err != nil {
		t.Fatal(err)
	}
	var again CheckDef
	if err := json.Unmarshal(written, &again); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromJSON, again) {
		t.Errorf("written as %s it reads as %+v", written, again)
	}
	inYAML, err := yaml.Marshal(fromJSON)
	if err != nil {
		t.Fatal(err)
	}
	var againYAML CheckDef
	if err := yaml.Unmarshal(inYAML, &againYAML); err != nil {
		t.Fatalf("%v in\n%s", err, inYAML)
	}
	// A number that no float64 holds is written as its text.
	if share := againYAML.Require.AnyOf[2].Fields["share"].Lt; share.Literal != "0.1234567890123456789" {
		t.Errorf("share is below %v in\n%s", share.Literal, inYAML)
	} else {
		share.Literal = json.Number("0.1234567890123456789")
	}
	if !reflect.DeepEqual(fromJSON, againYAML) {
		t.Errorf("written as\n%s\nit reads as %+v", inYAML, againYAML)
	}
	if got, want := fromJSON.Reads(), []string{"days", "endsAt", "kind", "person", "rate", "share", "startsAt", "team"}; !slices.Equal(got, want) {
		t.Errorf("reads %v, want %v", got, want)
	}
	if got, want := fromJSON.Under(), []string{"days", "endsAt", "person", "rate", "share", "team"}; !slices.Equal(got, want) {
		t.Errorf("a refusal stands under %v, want %v", got, want)
	}
}

func TestValidateChecks(t *testing.T) {
	ok := func() *CheckDef {
		return &CheckDef{Name: "window", Message: "It has to end after it starts.", Require: &CheckCondition{
			Fields: map[string]*CheckTest{"endsAt": {Gt: &CheckOperand{Field: "startsAt"}}},
		}}
	}
	yes := true
	for _, tc := range []struct {
		say    string
		change func(*CheckDef)
		want   string // "" for a check that stands
	}{
		{"a check", func(*CheckDef) {}, ""},
		{"no name", func(c *CheckDef) { c.Name = "" }, "has no name"},
		{"a name in camel case", func(c *CheckDef) { c.Name = "secondPerson" }, "snake_case"},
		{"a validator's name", func(c *CheckDef) { c.Name = "required" }, "a validator's own rule"},
		{"the name of Validate's in", func(c *CheckDef) { c.Name = "in" }, "a validator's own rule"},
		{"no message", func(c *CheckDef) { c.Message = " " }, "has no message"},
		{"a brace in the message", func(c *CheckDef) { c.Message = "Before {startsAt}." }, "kept for values"},
		{"no require", func(c *CheckDef) { c.Require = nil }, "has no require"},
		{"a when that says nothing", func(c *CheckDef) { c.When = &CheckCondition{} }, "when says nothing"},
		{"a field with no test", func(c *CheckDef) { c.Require.Fields["note"] = &CheckTest{} }, "has no test"},
		{"a field against itself", func(c *CheckDef) { c.Require.Fields["endsAt"].Gt.Field = "endsAt" }, "compared with itself"},
		{"a group's name", func(c *CheckDef) { c.Require.Fields["anyOf"] = &CheckTest{IsNull: &yes} }, "the name of a group"},
		{"one field in a list", func(c *CheckDef) { c.Require.HasValue = &CheckHas{ExactlyOne: []string{"a"}} }, "needs two fields or more"},
		{"a field twice in a list", func(c *CheckDef) { c.Require.HasValue = &CheckHas{AllOrNone: []string{"a", "b", "a"}} }, "names a twice"},
		{"hasValue without a list", func(c *CheckDef) { c.Require.HasValue = &CheckHas{} }, "require.hasValue says nothing"},
		{"between beside gte", func(c *CheckDef) {
			c.Require.Fields["n"] = &CheckTest{Gte: &CheckOperand{Literal: json.Number("1")}, Between: []*CheckOperand{{Literal: json.Number("1")}, {Literal: json.Number("2")}}}
		}, "leave the other two out"},
		{"a value twice in a list", func(c *CheckDef) { c.Require.Fields["s"] = &CheckTest{In: []any{"a", "a"}} }, "twice"},
		{"no value, and one of its own", func(c *CheckDef) { c.Require.Fields["s"] = &CheckTest{IsNull: &yes, In: []any{"a"}} }, "ask for isNull alone"},
	} {
		check := ok()
		tc.change(check)
		errs := (&Schema{}).validateChecks(&TypeDef{Name: "Rule", Checks: []*CheckDef{check}})
		switch {
		case tc.want == "" && len(errs) > 0:
			t.Errorf("%s: refused: %v", tc.say, errs)
		case tc.want != "" && (len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want)):
			t.Errorf("%s: got %v, want one error with %q", tc.say, errs, tc.want)
		}
	}
	if errs := (&Schema{}).validateChecks(&TypeDef{Name: "Rule", Checks: []*CheckDef{ok(), ok()}}); len(errs) != 1 || !strings.Contains(errs[0].Error(), "two checks of that name") {
		t.Errorf("one name twice: got %v", errs)
	}
}

// What min and max of Validate say of one field is found however it is
// written, and nothing else is taken for it.
func TestCheckOneRange(t *testing.T) {
	for _, tc := range []struct{ kind, check, want string }{
		{"whole", `{"require": {"n": {"between": [1, 500]}}}`, "n 1..500"},
		{"whole", `{"require": {"n": {"gt": 0}}}`, "n 1.."},
		{"whole", `{"require": {"n": {"in": [3, 1, 2]}}}`, "n 1..3"},
		{"whole", `{"require": {"n": {"notIn": [0], "gte": 0}}}`, "n 1.."},
		{"whole", `{"when": {"n": {"isNull": false}}, "require": {"n": {"lte": 9}}}`, "n ..9"},
		{"whole", `{"require": {"anyOf": [{"n": {"isNull": true}}, {"n": {"gte": 1, "lte": 9}}]}}`, "n 1..9"},
		{"whole", `{"when": {"n": {"lt": 0}}, "require": {"n": {"gte": 0}}}`, "n 0.."},
		{"whole", `{"require": {"n": {"in": [1, 24]}}}`, ""},
		{"whole", `{"require": {"n": {"between": [1, 500], "notIn": [13]}}}`, ""},
		{"whole", `{"require": {"n": {"isNull": false}}}`, ""},
		{"whole", `{"require": {"n": {"gt": {"field": "m"}}}}`, ""},
		{"whole", `{"require": {"n": {"gte": 1}, "m": {"isNull": false}}}`, ""},
		{"whole", `{"require": {"n": {"gte": 9007199254740993}}}`, ""},
		{"decimal", `{"require": {"n": {"between": [0.5, 100]}}}`, "n 0.5..100"},
		{"decimal", `{"require": {"n": {"gt": 0}}}`, ""},
		{"float", `{"require": {"n": {"gte": 0}}}`, "n 0.."},
		{"time", `{"require": {"n": {"gte": "2026-01-01T00:00:00Z"}}}`, ""},
	} {
		var check CheckDef
		if err := json.Unmarshal([]byte(tc.check), &check); err != nil {
			t.Fatal(err)
		}
		check.Kinds = map[string]CheckKind{"n": CheckKind(tc.kind), "m": CheckKind(tc.kind)}
		got := ""
		if field, low, high, alone := check.OneRange(nil); alone {
			got = field + " " + low + ".." + high
		}
		if got != tc.want {
			t.Errorf("%s of a %s: got %q, want %q", tc.check, tc.kind, got, tc.want)
		}
	}
	// Validate asks for no value, so a check that does says more.
	var asked CheckDef
	if err := json.Unmarshal([]byte(`{"require": {"n": {"isNull": false, "gte": 1}}}`), &asked); err != nil {
		t.Fatal(err)
	}
	asked.Kinds = map[string]CheckKind{"n": CheckWhole}
	if _, _, _, alone := asked.OneRange(map[string]bool{"n": true}); alone {
		t.Error("a value that must be there is no range")
	}
}

// What in of Validate says of one enum field is found however it is written.
func TestCheckOnePart(t *testing.T) {
	members := []string{"read", "write", "own"}
	for _, tc := range []struct{ check, want string }{
		{`{"require": {"n": {"in": ["read", "own"]}}}`, "read own"},
		{`{"require": {"n": {"notIn": ["own"]}}}`, "read write"},
		{`{"require": {"n": {"ne": "own"}}}`, "read write"},
		{`{"require": {"n": "write"}}`, "write"},
		{`{"require": {"anyOf": [{"n": {"isNull": true}}, {"n": {"eq": "own"}}]}}`, "own"},
		{`{"when": {"n": "own"}, "require": {"n": {"ne": "own"}}}`, "read write"},
		{`{"require": {"n": {"isNull": false}}}`, ""},
		{`{"require": {"n": {"in": ["read", "write", "own"]}}}`, ""},
		{`{"when": {"m": "own"}, "require": {"n": {"ne": "own"}}}`, ""},
	} {
		var check CheckDef
		if err := json.Unmarshal([]byte(tc.check), &check); err != nil {
			t.Fatal(err)
		}
		check.Kinds = map[string]CheckKind{"n": CheckText, "m": CheckText}
		if allowed, alone := check.OnePart(nil, members); strings.Join(allowed, " ") != tc.want && (alone || tc.want != "") {
			t.Errorf("%s: got %q (%t), want %q", tc.check, allowed, alone, tc.want)
		}
	}
	// Validate asks for no value, so a check that does says more.
	var asked CheckDef
	if err := json.Unmarshal([]byte(`{"require": {"n": {"isNull": false, "ne": "own"}}}`), &asked); err != nil {
		t.Fatal(err)
	}
	asked.Kinds = map[string]CheckKind{"n": CheckText}
	if _, alone := asked.OnePart(map[string]bool{"n": true}, members); alone {
		t.Error("a value that must be there is no part")
	}
}

func TestCheckDefOfSaysWhatIsWrong(t *testing.T) {
	for _, tc := range []struct{ check, want string }{
		{`[]`, "takes one object"},
		{`{"name": "a", "requires": {}}`, `has no option "requires"`},
		{`{"require": {"a": null}}`, "asked for with isNull"},
		{`{"require": {"a": {"equals": 1}}}`, `has no test "equals"`},
		{`{"require": {"a": {"field": "b"}}}`, "say how it compares"},
		{`{"require": {"a": {"eq": {"field": "b", "plus": "P1D"}}}}`, `written { field: "name" }`},
		{`{"require": {"a": {"in": []}}}`, "nothing to choose from"},
		{`{"require": {"a": {"between": [1]}}}`, "between takes two values"},
		{`{"require": {"a": {"isNull": "no"}}}`, "isNull is true or false"},
		{`{"require": {"anyOf": []}}`, "anyOf is empty"},
		{`{"require": {"hasValue": ["a", "b"]}}`, "say how many of the fields have one"},
		{`{"require": {"hasValue": {"exactlyOne": "a"}}}`, "a list of field names"},
		{`{"require": {"hasValue": {"allOrNone": []}}}`, "names no field"},
		{`{"require": {"hasValue": {"atMostOne": ["a", "b"]}}}`, `has no word "atMostOne"`},
	} {
		value, err := decodeCheckJSON([]byte(tc.check))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := CheckDefOf(value); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.check, err, tc.want)
		}
	}
}
