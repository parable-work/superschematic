package tsrestgen

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// EventSinksFile is the module of the API package that holds what its
// behavior workers' event sinks resolve to, as data (#1096), which index.ts
// exports. The package holds it only when the schema declares a sink.
const EventSinksFile = "event-sinks.ts"

// EventSinksFunc is the function the implementation exports that builds the
// host's dispatcher of the API's host sinks (#1096), which a behavior
// worker's entrypoint calls with the API's Deps.
const EventSinksFunc = "createEventSinks"

// checkEventSinksResolved refuses an API one of whose behavior workers
// declares a sink the loader did not resolve (#1096): a schema loaded
// without its database is held to none of the sinks' rules, and its worker
// would hand the event to a Workers method as if no sink were declared.
// The loader resolves every sink of a schema that verified.
func checkEventSinksResolved(schema *ir.Schema) error {
	for _, w := range schema.Workers {
		if !w.HasEventSinks() {
			continue
		}
		if declared, resolved := len(w.BehaviorWorker.Sinks), len(w.BoundSinks); declared != resolved {
			return fmt.Errorf("tsrestgen: worker %s of %s declares %d event sinks, and the loader resolved %d: load the API with its database, which holds each sink to the schema before a worker runs it (#1096)", w.Name, schema.Name, declared, resolved)
		}
	}
	return nil
}

// HasSinks reports whether the behavior worker dispatches any event by a
// sink the schema declares (#1096).
func (w WorkerInfo) HasSinks() bool { return w.Behavior != nil && w.Behavior.HasSinks() }

// HasHostSinks reports whether the behavior worker hands any event to a
// host sink, for which its queues function takes the host's dispatcher.
func (w WorkerInfo) HasHostSinks() bool { return w.Behavior != nil && w.Behavior.HasHostSinks() }

// TakesSignal reports whether the worker's event handler reads the
// worker's signal: a Workers method takes it, and so does a host sink.
func (w WorkerInfo) TakesSignal() bool { return w.NeedsWorkers() || w.HasSinks() }

// SinksConst is the constant event-sinks.ts declares a behavior worker's
// sinks as: problemWakeUpsEventSinks.
func (w WorkerInfo) SinksConst() string { return tsutil.ToCamelCase(w.Name) + "EventSinks" }

// SinkEvents are the events the behavior worker dispatches by its sinks
// (#1096), in the order the loader lists them.
func (w WorkerInfo) SinkEvents() []WorkerEvent {
	if w.Behavior == nil {
		return nil
	}
	var out []WorkerEvent
	for _, event := range w.Behavior.SinkEvents() {
		out = append(out, WorkerEvent{Worker: w.Name, Table: w.Behavior.Table, Queue: w.Behavior.EventQueue, Subject: w.Behavior.Subject, BehaviorWorkerEvent: event})
	}
	return out
}

// SinkBindings are the entries of the worker's descriptors, one per event
// it dispatches by sinks, each the lines of its sinks in the order they
// run: an event's operations, then its host sinks.
func (w WorkerInfo) SinkBindings() []SinkBinding {
	if w.Behavior == nil {
		return nil
	}
	var out []SinkBinding
	for _, event := range w.Behavior.SinkEvents() {
		binding := SinkBinding{Use: event.Use, Kind: event.Kind}
		for _, sink := range w.Behavior.SinksOf(event) {
			binding.Sinks = append(binding.Sinks, sinkLiteral(sink))
		}
		out = append(out, binding)
	}
	return out
}

// SinkBinding is one event's entry in a worker's descriptors: the use and
// the kind, and each sink as its object literal.
type SinkBinding struct {
	Use   string
	Kind  string
	Sinks []string
}

// sinkLiteral renders a resolved sink as the object literal the runtime's
// dispatcher reads (EventSinkTarget).
func sinkLiteral(sink *ir.EventSinkBinding) string {
	if host := sink.Host; host != nil {
		return fmt.Sprintf("{ target: 'host', sink: %s, payloadType: %s, payload: %s }", tsString(host.Name), tsString(host.Payload), sinkSources(host.Fields))
	}
	op := sink.Operation
	parts := []string{
		"target: 'operation'",
		"name: " + tsString(op.Set+"."+op.Name),
		"repository: " + tsString(codegen.LowerFirst(op.Type)),
		"member: " + tsString(op.Member),
		"operation: " + tsString(op.Operation),
	}
	if op.Key != nil {
		parts = append(parts, "key: "+sinkSource(*op.Key))
	}
	parts = append(parts, "params: "+sinkSources(op.Params))
	return "{ " + strings.Join(parts, ", ") + " }"
}

// sinkSources renders the values a sink sets, by name in name order.
func sinkSources(values []ir.EventSinkValue) string {
	if len(values) == 0 {
		return "{}"
	}
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, sinkProperty(value.Name)+": "+sinkSource(value))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

var sinkIdentifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// sinkProperty renders an object literal's key, quoted when it is no
// identifier.
func sinkProperty(name string) string {
	if sinkIdentifier.MatchString(name) {
		return name
	}
	return tsString(name)
}

// sinkSource renders where one value comes from (EventSinkSource).
func sinkSource(value ir.EventSinkValue) string {
	switch value.From {
	case ir.EventSinkFromKey, ir.EventSinkFromAt, ir.EventSinkFromID:
		return fmt.Sprintf("{ from: %s }", tsString(value.From))
	case ir.EventSinkFromPayload:
		if value.Optional {
			return fmt.Sprintf("{ from: 'payload', field: %s, optional: true }", tsString(value.Field))
		}
		return fmt.Sprintf("{ from: 'payload', field: %s }", tsString(value.Field))
	}
	return "{ constant: " + sinkConstant(value.Constant) + " }"
}

// sinkConstant renders a constant the schema writes: a string, a number or
// a boolean, which is all the verification pass lets through.
func sinkConstant(value any) string {
	switch v := value.(type) {
	case string:
		return tsString(v)
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	}
	return tsString(fmt.Sprint(value))
}

// SinkWorkers are the API's behavior workers that dispatch an event by a
// sink (#1096), by name: each has its descriptors in event-sinks.ts.
func (o *APIOutput) SinkWorkers() []WorkerInfo {
	var out []WorkerInfo
	for _, w := range o.BehaviorWorkers() {
		if w.HasSinks() {
			out = append(out, w)
		}
	}
	return out
}

// HasEventSinks reports whether the API declares an event sink (#1096):
// the package then holds event-sinks.ts.
func (o *APIOutput) HasEventSinks() bool { return len(o.SinkWorkers()) > 0 }

// HostSinks are the host sinks the API's behavior workers hand events to
// (#1096), by name and each once, with the API type of each one's payload:
// the members of event-sinks.ts's EventSinkPayloads.
func (o *APIOutput) HostSinks() []apigen.HostSinkInfo {
	var out []apigen.HostSinkInfo
	for _, w := range o.SinkWorkers() {
		for _, sink := range w.Behavior.HostSinks() {
			if !slices.ContainsFunc(out, func(held apigen.HostSinkInfo) bool { return held.Name == sink.Name }) {
				out = append(out, sink)
			}
		}
	}
	slices.SortFunc(out, func(a, b apigen.HostSinkInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// HasHostSinks reports whether the API hands any event to a host sink, for
// which deps.ts declares EventSinksConstructor and the implementation
// exports createEventSinks.
func (o *APIOutput) HasHostSinks() bool { return len(o.HostSinks()) > 0 }

// HostSinkPayloadTypes are the API types event-sinks.ts imports for its
// host sinks' payloads, sorted and each once.
func (o *APIOutput) HostSinkPayloadTypes() []string {
	var out []string
	for _, sink := range o.HostSinks() {
		if !slices.Contains(out, sink.Payload) {
			out = append(out, sink.Payload)
		}
	}
	slices.Sort(out)
	return out
}

// SinksConstOf is the descriptors constant of the behavior worker named
// worker, and WorkerHasHostSinks whether it hands an event to a host sink:
// what behavior-workers.ts's dispatcher of an event reads of its worker.
func (o *APIOutput) SinksConstOf(worker string) string {
	return WorkerInfo{Name: worker}.SinksConst()
}

func (o *APIOutput) WorkerHasHostSinks(worker string) bool {
	for _, w := range o.SinkWorkers() {
		if w.Name == worker {
			return w.HasHostSinks()
		}
	}
	return false
}

// SinkConsts are the descriptors behavior-workers.ts imports from
// event-sinks.ts, sorted and each once.
func (o *APIOutput) SinkConsts() []string {
	var out []string
	for _, w := range o.SinkWorkers() {
		out = append(out, w.SinksConst())
	}
	slices.Sort(out)
	return out
}
