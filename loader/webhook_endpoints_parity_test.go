package loader

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// webhookEndpointsParity is what this test reads of the parity file the three
// runtimes run (its comment says how).
type webhookEndpointsParity struct {
	Patterns   map[string]string
	Principals map[string]any
	Scenarios  []struct {
		Name  string
		Steps []webhookEndpointsStep
	}
	Deliveries []struct {
		Name     string
		Endpoint map[string]any
		Others   []map[string]any
		Delivery map[string]any
		Want     struct{ Delivery, Endpoint map[string]any }
	}
}

type webhookEndpointsStep struct {
	Op, Publish, Subscribe, Unsubscribe, Row string

	At      string
	As      *string
	To      []string
	Rows    []map[string]any
	Input   map[string]any
	Want    any
	Refused *struct {
		Status       int
		Code, Detail string
	}
}

var webhookEndpointsCodes = map[int]string{400: "bad_request", 401: "unauthorized", 403: "forbidden", 404: "not_found", 409: "conflict"}

// TestWebhookEndpointsParityFile holds the file the Go, TypeScript and Rust
// runtimes run (#821) to the declarations they serve: its operations, inputs
// and answers are what the loader adds, each row of the operations table is
// asked by an owner, a manager, a stranger and a caller without the set's
// permission, and no step names a value none before it gave.
func TestWebhookEndpointsParityFile(t *testing.T) {
	source, err := os.ReadFile(filepath.FromSlash("../runtime/http/testdata/webhook_endpoints_parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file webhookEndpointsParity
	if err := json.Unmarshal(source, &file); err != nil {
		t.Fatal(err)
	}
	api, db := webhookEndpointsAPI(t)
	operations := map[string]*ir.FieldDef{}
	for _, op := range api.WebhookEndpointSet().Operations {
		operations[op.Name] = op
	}
	columns := map[string]bool{}
	for _, fd := range db.Types["McpEventSubscription"].Fields {
		columns[fd.Name] = true
	}
	states := []any{ir.QueueStateReady, ir.QueueStateClaimed, ir.QueueStateDone, ir.QueueStateDead}

	asked := map[string][]string{}
	for _, scenario := range file.Scenarios {
		values := webhookEndpointsValues{patterns: file.Patterns, given: map[string]bool{}}
		for i, step := range scenario.Steps {
			fail := func(format string, args ...any) {
				t.Helper()
				t.Errorf("%s, step %d: "+format, append([]any{scenario.Name, i}, args...)...)
			}
			if step.As != nil && file.Principals[*step.As] == nil {
				fail("no principal %s", *step.As)
			}
			switch {
			case step.Op != "":
				op := operations[step.Op]
				if op == nil {
					fail("no operation %s", step.Op)
					continue
				}
				for _, problem := range append(values.used(step.Input), webhookEndpointsInput(api, op, step.Input)...) {
					fail("%s's input: %s", step.Op, problem)
				}
				outcome := 200
				if step.Refused != nil {
					outcome = step.Refused.Status
					if webhookEndpointsCodes[outcome] != step.Refused.Code || step.Refused.Detail == "" {
						fail("%s is refused with %+v", step.Op, *step.Refused)
					}
				} else {
					for _, problem := range append(webhookEndpointsAnswer(api, op, step.Want), values.answered(step.Want)...) {
						fail("%s's answer: %s", step.Op, problem)
					}
				}
				if step.As != nil {
					asked[step.Op] = append(asked[step.Op], *step.As+" "+webhookEndpointsOutcome(outcome))
				}
			case step.Subscribe != "":
				values.given["id:"+step.Subscribe] = true
			case step.Unsubscribe != "" || step.Row != "" || step.Publish != "":
				for _, problem := range values.used(append([]string{step.Unsubscribe, step.Row}, step.To...)) {
					fail("%s", problem)
				}
				if want, ok := step.Want.(map[string]any); ok && step.Row != "" {
					for name := range want {
						if !columns[name] {
							fail("the subscriptions have no %s", name)
						}
					}
				}
			case len(step.Rows) > 0:
				for _, row := range step.Rows {
					if !slices.Contains(states, row["state"]) {
						fail("a message has the state %v", row["state"])
					}
				}
			default:
				fail("a step of no kind")
			}
		}
	}

	for name, op := range operations {
		want := []string{"ada answered", "nia forbidden"}
		if slices.ContainsFunc(op.Arguments, func(arg *ir.ArgumentDef) bool { return arg.Name == ir.WebhookEndpointParam }) {
			want = append(want, "sam not_found")
			if ir.WebhookEndpointManaged(name) {
				want = append(want, "mel answered")
			} else {
				want = append(want, "mel forbidden")
			}
		}
		for _, who := range want {
			if !slices.Contains(asked[name], who) {
				t.Errorf("no step has %s %s", name, who)
			}
		}
	}

	for _, delivery := range file.Deliveries {
		for _, row := range []map[string]any{delivery.Endpoint, delivery.Want.Endpoint} {
			for name := range row {
				if !columns[name] && name != "callbackPath" {
					t.Errorf("%s: the subscriptions have no %s", delivery.Name, name)
				}
			}
		}
		for _, message := range append([]map[string]any{delivery.Delivery, delivery.Want.Delivery}, delivery.Others...) {
			if !slices.Contains(states, message["state"]) {
				t.Errorf("%s: a message has the state %v", delivery.Name, message["state"])
			}
		}
	}
}

func webhookEndpointsOutcome(status int) string {
	if code, refused := webhookEndpointsCodes[status]; refused {
		return code
	}
	return "answered"
}

// webhookEndpointsInput lists the members of input that op does not take, and
// the path parameters it lacks. A member's value may be one op refuses.
func webhookEndpointsInput(api *ir.Schema, op *ir.FieldDef, input map[string]any) []string {
	takes := map[string]bool{}
	var problems []string
	for _, arg := range op.Arguments {
		if arg.Name == ir.WebhookEndpointInputArgument {
			for _, fd := range api.Types[arg.TypeRef.Name].Fields {
				takes[fd.Name] = true
			}
			continue
		}
		takes[arg.Name] = true
		if _, given := input[arg.Name]; arg.Required && !given {
			problems = append(problems, "no "+arg.Name)
		}
	}
	if op.Page != nil {
		takes["cursor"], takes["limit"] = true, true
	}
	for name := range input {
		if !takes[name] {
			problems = append(problems, "takes no "+name)
		}
	}
	return problems
}

// webhookEndpointsAnswer lists what of answer is not op's result.
func webhookEndpointsAnswer(api *ir.Schema, op *ir.FieldDef, answer any) []string {
	if op.Page != nil {
		page, ok := answer.(map[string]any)
		if !ok || !slices.Equal(slices.Sorted(maps.Keys(page)), []string{"items", "next"}) {
			return []string{"no page of items and next"}
		}
		answer = page["items"]
	}
	return webhookEndpointsValue(api, op.Name, op.TypeRef, answer)
}

func webhookEndpointsValue(api *ir.Schema, at string, ref ir.TypeRef, value any) []string {
	if ref.IsArray {
		items, ok := value.([]any)
		if !ok {
			return []string{at + " is no list"}
		}
		var problems []string
		ref.IsArray = false
		for _, item := range items {
			problems = append(problems, webhookEndpointsValue(api, at, ref, item)...)
		}
		return problems
	}
	if enum := api.Enums[ref.Name]; enum != nil {
		if !slices.ContainsFunc(enum.Values, func(each ir.EnumValueDef) bool { return each.SerializedAs == value }) {
			return []string{at + " is no " + ref.Name}
		}
		return nil
	}
	td := api.Types[ref.Name]
	if td == nil {
		_, isBool := value.(bool)
		_, isNumber := value.(float64)
		_, isText := value.(string)
		if isBool != (ref.Name == "boolean") || isNumber != (ref.Name == "Generic.Int64") || isText != !slices.Contains([]string{"boolean", "Generic.Int64", "Generic.JSON"}, ref.Name) {
			return []string{at + " is no " + ref.Name}
		}
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return []string{at + " is no " + ref.Name}
	}
	left := maps.Clone(object)
	var problems []string
	for _, fd := range td.Fields {
		member, given := object[fd.Name]
		delete(left, fd.Name)
		if given {
			problems = append(problems, webhookEndpointsValue(api, at+"."+fd.Name, fd.TypeRef, member)...)
		} else if fd.Required {
			problems = append(problems, at+" has no "+fd.Name)
		}
	}
	for name := range left {
		problems = append(problems, at+" has "+name+", which "+ref.Name+" has not")
	}
	return problems
}

// webhookEndpointsValues are the "$kind:name" values a scenario has given.
type webhookEndpointsValues struct {
	patterns map[string]string
	given    map[string]bool
}

var webhookEndpointsPlaceholder = regexp.MustCompile(`^\$([a-z]+)(?::([a-z]+))?$`)

// used lists the placeholders of value that nothing before gave.
func (v webhookEndpointsValues) used(value any) []string {
	return v.walk(value, func(kind, name string) string {
		if name == "" || !v.given[kind+":"+name] {
			return "is not given yet"
		}
		return ""
	})
}

// answered lists the placeholders of value that are of no kind, and keeps the
// others as given.
func (v webhookEndpointsValues) answered(value any) []string {
	return v.walk(value, func(kind, name string) string {
		if v.patterns[kind] == "" {
			return "is of no kind of patterns"
		}
		v.given[kind+":"+name] = true
		return ""
	})
}

func (v webhookEndpointsValues) walk(value any, visit func(kind, name string) string) []string {
	var problems []string
	switch value := value.(type) {
	case map[string]any:
		for _, name := range slices.Sorted(maps.Keys(value)) {
			problems = append(problems, v.walk(value[name], visit)...)
		}
	case []any:
		for _, each := range value {
			problems = append(problems, v.walk(each, visit)...)
		}
	case []string:
		for _, each := range value {
			problems = append(problems, v.walk(each, visit)...)
		}
	case string:
		if !strings.HasPrefix(value, "$") {
			return nil
		}
		match := webhookEndpointsPlaceholder.FindStringSubmatch(value)
		if match == nil {
			return []string{value + " is no placeholder"}
		}
		kind, name := match[1], match[2]
		if kind == "sub" {
			// Computed from the id of that name.
			if !v.given["id:"+name] {
				return []string{value + " is of an id not given yet"}
			}
			return nil
		}
		if problem := visit(kind, name); problem != "" {
			return []string{value + " " + problem}
		}
	}
	return problems
}
