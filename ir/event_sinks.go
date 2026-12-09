package ir

import (
	"regexp"
	"strings"
)

// A behavior worker's event sinks (#1096). A table whose behaviors emit
// events keeps them in an event queue, and its @behaviorWorker hands each to
// a method of the API's Workers, which the project writes (D104). A sink
// binds an event kind to a target with no code of the project's:
//
//	@behaviorWorker(Problem, {
//	  permissions: ["problems.schedule"],
//	  sinks: [
//	    { use: "Schedules", kind: "run", operation: "ProblemActions.statusTransition",
//	      map: { id: "event.key" }, constants: { to: "working" } },
//	    { use: "Schedules", kind: "run", host: "wake", payload: ProblemWoke,
//	      map: { problem: "event.key", schedule: "payload.name" } },
//	  ],
//	})
//	export abstract class ProblemWakeUps {}
//
// A sink is data in every form: the event's use and kind, one target, and a
// mapping from the event to the target's parameters. The verification pass
// holds each to the schema (verify.checkEventSinks), and the loader then
// writes what each resolves to on the worker (Worker.BoundSinks), which the
// generators read.

// EventSink is one sink of a behavior worker: the event it takes, by its
// use and kind, its target, either an operation of the schema or a named
// host sink, and the mapping from the event to the target's parameters.
type EventSink struct {
	// Use is the id of the use that emits the event (BehaviorRef.UseID):
	// the behavior's name for a use the table implements (Schedules), the
	// field's for a use on a field.
	Use string `json:"use" yaml:"use"`

	// Kind is the event's kind in the behavior's declaration (run).
	Kind string `json:"kind" yaml:"kind"`

	// Operation names the operation the event runs, as its set and its
	// name joined by a dot (ProblemActions.statusTransition): an operation
	// of the schema's own that a @behaviorOperations set serves and that
	// writes. Empty for a host sink.
	Operation string `json:"operation,omitempty" yaml:"operation,omitempty"`

	// Host names the host sink the event is handed to (wake): a name the
	// host registers a handler for. Empty for an operation sink.
	Host string `json:"host,omitempty" yaml:"host,omitempty"`

	// Payload is the type of what a host sink is handed, a type the
	// schema declares. Empty for an operation sink.
	Payload string `json:"payload,omitempty" yaml:"payload,omitempty"`

	// Map gives each parameter of the operation, or each field of the
	// host sink's payload, its source in the event: event.key, the row's
	// key; event.at, when the command that emitted it ran, in epoch
	// milliseconds; event.id, the event's id, the same on every delivery;
	// or payload.<field>, a field of the kind's payload.
	Map map[string]string `json:"map,omitempty" yaml:"map,omitempty"`

	// Constants gives a parameter or a payload field a value the schema
	// writes: a string, a number or a boolean. A name is in Map or in
	// Constants, never both.
	Constants map[string]any `json:"constants,omitempty" yaml:"constants,omitempty"`
}

// The sources a sink's Map may name beside a payload field.
const (
	EventSinkSourceKey = "event.key"
	EventSinkSourceAt  = "event.at"
	EventSinkSourceID  = "event.id"

	// EventSinkPayloadPrefix starts a source that names a field of the
	// event's payload.
	EventSinkPayloadPrefix = "payload."
)

// EventSinkSourcePattern is what a source of a sink's Map matches: one of
// the event's own members, or one field of its payload by name. Nothing
// else is a source: no path, call, operator or template.
const EventSinkSourcePattern = `^(event\.(key|at|id)|payload\.[A-Za-z_][A-Za-z0-9_]*)$`

var eventSinkSource = regexp.MustCompile(EventSinkSourcePattern)

// EventSinkHostPattern is what a host sink's name matches: lower-case
// words joined by dots or hyphens (wake, audit.problem-woke).
const EventSinkHostPattern = `^[a-z][a-z0-9]*([.-][a-z0-9]+)*$`

var eventSinkHost = regexp.MustCompile(EventSinkHostPattern)

// IsEventSinkSource reports whether source is a source of a sink's Map.
func IsEventSinkSource(source string) bool { return eventSinkSource.MatchString(source) }

// IsEventSinkHost reports whether name is a host sink's name.
func IsEventSinkHost(name string) bool { return len(name) <= 63 && eventSinkHost.MatchString(name) }

// EventSinkPayloadField is the payload field source names, and whether it
// names one.
func EventSinkPayloadField(source string) (string, bool) {
	if !IsEventSinkSource(source) || !strings.HasPrefix(source, EventSinkPayloadPrefix) {
		return "", false
	}
	return strings.TrimPrefix(source, EventSinkPayloadPrefix), true
}

var eventSinkName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// SplitEventSinkOperation splits a sink's Operation into its set and its
// operation; ok is false unless it is two names joined by one dot.
func SplitEventSinkOperation(operation string) (set, name string, ok bool) {
	set, name, found := strings.Cut(operation, ".")
	if !found || !eventSinkName.MatchString(set) || !eventSinkName.MatchString(name) {
		return "", "", false
	}
	return set, name, true
}

// EventSinkValue is where one parameter of a sink's target takes its value
// from, as the loader resolved it: a member of the event (From key, at or
// id), a field of its payload (From payload, and Field), or a constant.
type EventSinkValue struct {
	// Name is the operation's parameter or the payload type's field.
	Name string `json:"name" yaml:"name"`

	// From is key, at, id or payload; empty for a constant.
	From string `json:"from,omitempty" yaml:"from,omitempty"`

	// Field is the payload's field when From is payload.
	Field string `json:"field,omitempty" yaml:"field,omitempty"`

	// Optional is true for a payload field the event may leave out, which
	// then leaves the parameter out.
	Optional bool `json:"optional,omitempty" yaml:"optional,omitempty"`

	// Constant is the value the schema writes, when From is empty.
	Constant any `json:"constant,omitempty" yaml:"constant,omitempty"`
}

// The values of EventSinkValue.From.
const (
	EventSinkFromKey     = "key"
	EventSinkFromAt      = "at"
	EventSinkFromID      = "id"
	EventSinkFromPayload = "payload"
)

// EventSinkOperationTarget is an operation sink as the loader resolved it:
// the operation, the table and the use whose behavior runs it, the member
// of the table's repository that holds it, and where its key and each of
// its parameters come from.
type EventSinkOperationTarget struct {
	// Set and Name are the operation's set and its name in the schema.
	Set  string `json:"set" yaml:"set"`
	Name string `json:"name" yaml:"name"`

	// Type is the table the operation runs on, Use the id of its use and
	// Member the repository's member that holds the use's operations
	// (behaviorlayout.UseMember); Operation is the operation's name in
	// the behavior's declaration.
	Type      string `json:"type" yaml:"type"`
	Use       string `json:"use" yaml:"use"`
	Member    string `json:"member" yaml:"member"`
	Operation string `json:"operation" yaml:"operation"`

	// Key is where the row's key comes from; nil for an operation of the
	// table as a whole.
	Key *EventSinkValue `json:"key,omitempty" yaml:"key,omitempty"`

	// Params are the operation's parameters the sink sets, by name.
	Params []EventSinkValue `json:"params,omitempty" yaml:"params,omitempty"`
}

// EventSinkHostTarget is a host sink as the loader resolved it: its name,
// the type of its payload and where each field comes from, by name.
type EventSinkHostTarget struct {
	Name    string           `json:"name" yaml:"name"`
	Payload string           `json:"payload" yaml:"payload"`
	Fields  []EventSinkValue `json:"fields,omitempty" yaml:"fields,omitempty"`
}

// EventSinkBinding is one sink of an event as the loader resolved it: the
// event's use and kind, and exactly one of Operation and Host.
type EventSinkBinding struct {
	Use  string `json:"use" yaml:"use"`
	Kind string `json:"kind" yaml:"kind"`

	Operation *EventSinkOperationTarget `json:"operation,omitempty" yaml:"operation,omitempty"`
	Host      *EventSinkHostTarget      `json:"host,omitempty" yaml:"host,omitempty"`
}

// SinksOf are the worker's resolved sinks of the event kind of use, in the
// order they run; none for an event the worker hands to its Workers method.
func (w *Worker) SinksOf(use, kind string) []*EventSinkBinding {
	if w == nil {
		return nil
	}
	var out []*EventSinkBinding
	for _, sink := range w.BoundSinks {
		if sink != nil && sink.Use == use && sink.Kind == kind {
			out = append(out, sink)
		}
	}
	return out
}

// HasEventSinks reports whether the worker declares a sink.
func (w *Worker) HasEventSinks() bool {
	return w != nil && w.BehaviorWorker != nil && len(w.BehaviorWorker.Sinks) > 0
}

// HasEventSinks reports whether a worker of the schema declares a sink.
func (s *Schema) HasEventSinks() bool {
	if s == nil {
		return false
	}
	for _, worker := range s.Workers {
		if worker.HasEventSinks() {
			return true
		}
	}
	return false
}
