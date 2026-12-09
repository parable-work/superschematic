package registry

import (
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestBehaviorWorkerSinks (#1096): @behaviorWorker's sinks option records
// each sink as the data forms hold one, a host sink's payload by the name
// of the class it is given, and refuses, in these words, what is no sink:
// a value that is no list of objects, a member a sink does not have, a
// source or a payload of the wrong form.
func TestBehaviorWorkerSinks(t *testing.T) {
	reg := New(naming.Naming{})
	spec, _ := reg.Decorator("behaviorWorker", TargetType)
	apply := func(sinks any) (*ir.Schema, error) {
		schema := ir.NewSchema("problems-api", ir.SchemaKindAPI)
		return schema, spec.Apply(Node{Schema: schema, Type: &ir.TypeDef{Name: "ProblemWakeUps"}}, []any{map[string]any{"class": "Problem"}, map[string]any{"sinks": sinks}}, Site{})
	}
	schema, err := apply([]any{
		map[string]any{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": map[string]any{"id": "event.key", "run": "payload.run"}, "constants": map[string]any{"outcome": "told", "attempt": float64(1), "late": false}},
		map[string]any{"use": "Schedules", "kind": "run", "host": "audit.problem-woke", "payload": map[string]any{"class": "ProblemWoke"}, "map": map[string]any{"at": "event.at", "event": "event.id"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []*ir.EventSink{
		{Use: "Schedules", Kind: "run", Operation: "ProblemActions.schedulesReportRun", Map: map[string]string{"id": "event.key", "run": "payload.run"}, Constants: map[string]any{"outcome": "told", "attempt": float64(1), "late": false}},
		{Use: "Schedules", Kind: "run", Host: "audit.problem-woke", Payload: "ProblemWoke", Map: map[string]string{"at": "event.at", "event": "event.id"}},
	}
	if got := schema.Workers[0].BehaviorWorker.Sinks; !reflect.DeepEqual(got, want) {
		t.Errorf("sinks = %+v %+v", got[0], got[1])
	}

	for _, tc := range []struct {
		name  string
		sinks any
		want  string
	}{
		{"no list", map[string]any{}, "@behaviorWorker sinks is a list of sinks, each { use, kind, operation | host, payload?, map?, constants? }"},
		{"a sink that is no object", []any{"Schedules.run"}, "@behaviorWorker sinks[0] is a sink, an object { use, kind, operation | host, payload?, map?, constants? }"},
		{"a use that is no string", []any{map[string]any{"use": float64(1)}}, "@behaviorWorker sinks[0]: use is a non-empty string"},
		{"a payload that is a name", []any{map[string]any{"use": "Schedules", "kind": "run", "host": "wake", "payload": "ProblemWoke"}}, "@behaviorWorker sinks[0]: payload is the class of what the host sink is handed, a type of the schema: "},
		{"a map that is a list", []any{map[string]any{"use": "Schedules", "kind": "run", "host": "wake", "map": []any{}}}, "@behaviorWorker sinks[0]: map is an object, each member a parameter and its source in the event"},
		{"constants that are a string", []any{map[string]any{"use": "Schedules", "kind": "run", "host": "wake", "constants": "told"}}, "@behaviorWorker sinks[0]: constants is an object, each member a parameter and the string, number or boolean it takes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := apply(tc.sinks)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Apply = %v, want an error holding %q", err, tc.want)
			}
			if arg, ok := err.(*ArgError); !ok || arg.Index != 1 {
				t.Errorf("the error = %#v, want one at the options argument", err)
			}
		})
	}
}

// TestCheckEventSinks (#1096): a sink's form is held in every authoring
// form, by CheckWorker: its use, its kind and one target; an operation as
// Set.operation, of the schema's own; a host sink's name and its payload;
// each source one of the four; each constant a string, a finite number or
// a boolean; and no name in both map and constants.
func TestCheckEventSinks(t *testing.T) {
	operation := func(edit func(*ir.EventSink)) []*ir.EventSink {
		sink := &ir.EventSink{Use: "Schedules", Kind: "run", Operation: "ProblemActions.schedulesReportRun"}
		edit(sink)
		return []*ir.EventSink{sink}
	}
	host := func(edit func(*ir.EventSink)) []*ir.EventSink {
		sink := &ir.EventSink{Use: "Schedules", Kind: "run", Host: "wake", Payload: "ProblemWoke"}
		edit(sink)
		return []*ir.EventSink{sink}
	}
	for _, sinks := range [][]*ir.EventSink{
		nil,
		operation(func(s *ir.EventSink) {
			s.Map = map[string]string{"id": "event.key", "at": "event.at", "event": "event.id", "name": "payload.name", "next": "payload.next_at"}
			s.Constants = map[string]any{"outcome": "told", "attempt": 1, "ratio": 0.5, "late": true}
		}),
		host(func(s *ir.EventSink) { s.Host = "audit.problem-woke" }),
	} {
		if err := CheckEventSinks(sinks); err != nil {
			t.Errorf("CheckEventSinks(%+v) = %v", sinks, err)
		}
	}
	for _, tc := range []struct {
		name  string
		sinks []*ir.EventSink
		want  string
	}{
		{"an empty sink", []*ir.EventSink{nil}, "sinks[0] is empty; a sink names use, kind and a target"},
		{"no use", operation(func(s *ir.EventSink) { s.Use = "" }), "sinks[0] names no use: the use whose event it takes, such as Schedules"},
		{"no kind", operation(func(s *ir.EventSink) { s.Kind = "" }), "sinks[0] names no kind: the kind of the event it takes, such as run"},
		{"no target", operation(func(s *ir.EventSink) { s.Operation = "" }), "sinks[0] (Schedules.run) names no target: give it operation, an operation of the schema as Set.operation, or host, a host sink's name"},
		{"both targets", operation(func(s *ir.EventSink) { s.Host = "wake" }), "sinks[0] (Schedules.run) names both operation ProblemActions.schedulesReportRun and host wake: a sink has one target; declare two sinks to reach both"},
		{"an operation with no set", operation(func(s *ir.EventSink) { s.Operation = "schedulesReportRun" }), `sinks[0] (Schedules.run): operation "schedulesReportRun" is not an operation's name: write its set and its name joined by a dot, such as ProblemActions.statusTransition`},
		{"an operation that is an expression", operation(func(s *ir.EventSink) { s.Operation = "ProblemActions.schedulesReportRun()" }), `sinks[0] (Schedules.run): operation "ProblemActions.schedulesReportRun()" is not an operation's name`},
		{"an operation of another service", operation(func(s *ir.EventSink) { s.Operation = "other-api/TaskActions.statusTransition" }), `sinks[0] (Schedules.run): operation "other-api/TaskActions.statusTransition" names an operation of another schema: a sink runs an operation of its own schema, written as its set and its name joined by a dot`},
		{"an operation of another package", operation(func(s *ir.EventSink) { s.Operation = "@schemas/other-api.TaskActions.statusTransition" }), "names an operation of another schema"},
		{"an operation with a payload", operation(func(s *ir.EventSink) { s.Payload = "ProblemWoke" }), "sinks[0] (Schedules.run): payload ProblemWoke is a host sink's; an operation sink maps to the operation's parameters"},
		{"a host name that is no name", host(func(s *ir.EventSink) { s.Host = "Wake Up" }), `sinks[0] (Schedules.run): host "Wake Up" is not a host sink's name: lower-case words joined by dots or hyphens, such as wake or audit.problem-woke`},
		{"a host with no payload", host(func(s *ir.EventSink) { s.Payload = "" }), "sinks[0] (Schedules.run): host sink wake names no payload: the type of what it is handed, a type of the schema"},
		{"a source that is a path", host(func(s *ir.EventSink) { s.Map = map[string]string{"city": "payload.address.city"} }), `sinks[0] (Schedules.run): map.city is "payload.address.city", which is no source: a source is event.key, event.at, event.id or payload.<field>, one field by name; a sink holds no expression, path or code`},
		{"a source that is a function", host(func(s *ir.EventSink) { s.Map = map[string]string{"problem": "(event) => event.key"} }), `sinks[0] (Schedules.run): map.problem is "(event) => event.key", which is no source`},
		{"a source that is a template", host(func(s *ir.EventSink) { s.Map = map[string]string{"problem": "${event.key}"} }), "which is no source"},
		{"a source of another member of the event", host(func(s *ir.EventSink) { s.Map = map[string]string{"problem": "event.payload"} }), "which is no source"},
		{"a name in map and in constants", host(func(s *ir.EventSink) {
			s.Map, s.Constants = map[string]string{"source": "payload.name"}, map[string]any{"source": "schedules"}
		}), "sinks[0] (Schedules.run): source is in map and in constants; it takes its value from one"},
		{"a constant that is null", host(func(s *ir.EventSink) { s.Constants = map[string]any{"source": nil} }), "sinks[0] (Schedules.run): constants.source is null; a constant is a string, a number or a boolean"},
		{"a constant that is an object", host(func(s *ir.EventSink) { s.Constants = map[string]any{"source": map[string]any{"from": "x"}} }), "sinks[0] (Schedules.run): constants.source is an object; a constant is a string, a number or a boolean"},
		{"a constant that is no finite number", host(func(s *ir.EventSink) { s.Constants = map[string]any{"ratio": math.Inf(1)} }), "sinks[0] (Schedules.run): constants.ratio is not a finite number"},
		{"the second sink", append(host(func(*ir.EventSink) {}), operation(func(s *ir.EventSink) { s.Kind = "" })...), "sinks[1] names no kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckEventSinks(tc.sinks)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckEventSinks = %v, want an error holding %q", err, tc.want)
			}
			// CheckWorker holds a behavior worker's sinks to the same.
			worker := &ir.Worker{Name: "ProblemWakeUps", BehaviorWorker: &ir.BehaviorWorkerConfig{Type: "Problem", Sinks: tc.sinks}}
			if got := CheckWorker(worker); got == nil || got.Error() != err.Error() {
				t.Errorf("CheckWorker = %v, want %v", got, err)
			}
		})
	}
}
