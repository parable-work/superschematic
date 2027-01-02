package verify

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// eventIDType is the type of event.id, a sink's source: the id of the
// event's message, as text.
const eventIDType = "string"

// CheckEventSinks runs the checks of the API's event sinks alone
// (checkEventSinks), which Run runs among the rest.
func CheckEventSinks(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkEventSinks(schema, in, r)
	return r
}

// checkEventSinks holds each sink of each @behaviorWorker of the API to
// the schema (#1096). A sink is data, and everything it names is checked
// here, before a build writes it into a worker:
//
//   - its worker's table emits events, and the sink's use and kind name
//     one of them, which the database's notifier does not already take;
//   - an operation sink names, as Set.operation, an operation of the
//     schema's own that a @behaviorOperations set serves and that writes:
//     the generated repositories run it through the behaviors' core with
//     no method of the project's, and the core holds it to its caller.
//     Any other operation is refused: one the project's implementation
//     runs is code, and a @tableOperation's handler reads a route's
//     request;
//   - the worker may call it: the worker is the principal (its subject,
//     holding the permissions @behaviorWorker lists), so a route that
//     requires a permission none of them covers, admits only a calling
//     service, or requires ownership is refused. The permissions the
//     behavior's own config names are the core's to check as it runs, and
//     one the worker does not hold is a warning here;
//   - a host sink names its payload's type, a type the schema declares,
//     and one name has one payload type;
//   - the mapping sets each required parameter, or each required field of
//     the payload's type, and nothing the target does not have; each
//     source is a member of the event or a field of the kind's payload
//     that exists; a field the event may leave out feeds no required
//     parameter; and each value fits its parameter as a @source view's
//     field fits its source's (typeRefsCompatible), an enum's value also
//     fitting a string;
//   - no two sinks give one event the same target.
//
// It runs after the loader's expansions, which add the operations a
// @behaviorOperations set serves and the type of each event's payload.
// Without the database, or before them, it checks what it can read.
func checkEventSinks(schema *ir.Schema, in Input, r *Result) {
	if schema.Kind != ir.SchemaKindAPI || in.Database == nil {
		return
	}
	reg := in.registry()
	// A host sink's name has one payload type across the API's workers.
	hosts := map[string]string{}
	for _, worker := range schema.Workers {
		if !worker.HasEventSinks() {
			continue
		}
		sinks := worker.BehaviorWorker.Sinks
		// checkWorkers reports a sink that is not formed (CheckWorker).
		if registry.CheckEventSinks(sinks) != nil {
			continue
		}
		td := in.Database.Types[worker.BehaviorWorker.Type]
		if td == nil || td.Role != ir.RoleDBTable || td.JsonField {
			continue
		}
		at := fmt.Sprintf("%s: @behaviorWorker(%s)", worker.Name, td.Name)
		var events []ir.BehaviorWorkerEvent
		if in.Database.BehaviorQueueOf(td.Name, ir.BehaviorQueueEvents) != nil {
			events = behaviorops.WorkerEvents(worker.Name, td, reg)
		}
		if len(events) == 0 {
			r.errorOn(worker.Name, "", "%s declares sinks, and %s's behaviors emit no events: a sink takes an event of the table's event queue (#1096)", at, td.Name)
			continue
		}
		notifier := in.Database.UsesNotifications() && in.Database.NotifierTable(ir.NotifierDispatch) != nil
		emitted := make([]string, 0, len(events))
		for _, event := range events {
			emitted = append(emitted, event.Use+"."+event.Kind)
		}
		targets := map[string]int{}
		for i, sink := range sinks {
			where := at + " " + registry.EventSinkLabel(i, sink)
			var event *ir.BehaviorWorkerEvent
			useEmits := false
			for j := range events {
				if events[j].Use != sink.Use {
					continue
				}
				useEmits = true
				if events[j].Kind == sink.Kind {
					event = &events[j]
				}
			}
			switch {
			case !useEmits:
				r.errorOn(worker.Name, "", "%s names the use %s, which emits no events on %s; its events are %s (#1096)", where, sink.Use, td.Name, strings.Join(emitted, ", "))
				continue
			case event == nil:
				r.errorOn(worker.Name, "", "%s names the event kind %s, which %s's %s does not emit; its events are %s (#1096)", where, sink.Kind, td.Name, sink.Use, strings.Join(emitted, ", "))
				continue
			}
			if notifier && apigen.NotifierBehaviorEvent(event.Behavior) {
				r.errorOn(worker.Name, "", "%s takes an event of %s, which %s's notifier takes (D153): an event has one way out of its queue, so drop the sink or raise it through the notifier (#1096)", where, event.Behavior, in.Database.Name)
				continue
			}
			target := "operation " + sink.Operation
			if sink.Host != "" {
				target = "host sink " + sink.Host
			}
			key := sink.Use + "\x00" + sink.Kind + "\x00" + target
			if first, taken := targets[key]; taken {
				r.errorOn(worker.Name, "", "%s binds the event to %s, as sinks[%d] does: the event would reach it twice; declare it once (#1096)", where, target, first)
				continue
			}
			targets[key] = i
			sources := eventSinkSources(schema, event)
			if sources == nil {
				// Before the expansion that adds the event's types.
				continue
			}
			if sink.Operation != "" {
				checkOperationSink(schema, in, worker, sink, sources, where, r)
				continue
			}
			checkHostSink(schema, in, worker, sink, sources, hosts, where, r)
		}
	}
}

// sinkSources is what a sink's map may read of one event: the type of its
// key, and the fields of its payload by name.
type sinkSources struct {
	key     ir.TypeRef
	payload map[string]*ir.FieldDef
	names   []string
}

// eventSinkSources reads what a sink may map of event from the types the
// loader added for it: the event's type, whose key is the row's, and its
// payload's fields. Nil before they are there.
func eventSinkSources(schema *ir.Schema, event *ir.BehaviorWorkerEvent) *sinkSources {
	eventType, payload := schema.Types[event.Event], schema.Types[event.Payload]
	if eventType == nil || payload == nil {
		return nil
	}
	out := &sinkSources{payload: map[string]*ir.FieldDef{}}
	for _, fd := range eventType.Fields {
		if fd != nil && fd.Name == "key" {
			out.key = fd.TypeRef
		}
	}
	for _, fd := range payload.Fields {
		if fd == nil {
			continue
		}
		out.payload[fd.Name] = fd
		out.names = append(out.names, fd.Name)
	}
	slices.Sort(out.names)
	return out
}

// of is the type a source gives, whether the event always holds it, and
// whether the event has it at all.
func (s *sinkSources) of(source string) (ref ir.TypeRef, always, ok bool) {
	switch source {
	case ir.EventSinkSourceKey:
		return s.key, true, s.key.Name != ""
	case ir.EventSinkSourceAt:
		return ir.TypeRef{Name: "Generic.Int64"}, true, true
	case ir.EventSinkSourceID:
		return ir.TypeRef{Name: eventIDType}, true, true
	}
	field, _ := ir.EventSinkPayloadField(source)
	fd := s.payload[field]
	if fd == nil {
		return ir.TypeRef{}, false, false
	}
	return fd.TypeRef, fd.Required, true
}

// sinkTarget is a parameter of a sink's target: its type, and whether the
// target needs it.
type sinkTarget struct {
	ref      ir.TypeRef
	required bool
}

// checkOperationSink holds an operation sink to its operation: that it is
// one a sink may run, that the worker may call it, and that the mapping
// fits its parameters.
func checkOperationSink(schema *ir.Schema, in Input, worker *ir.Worker, sink *ir.EventSink, sources *sinkSources, where string, r *Result) {
	setName, opName, _ := ir.SplitEventSinkOperation(sink.Operation)
	var set *ir.OperationSet
	var sets []string
	for _, candidate := range schema.OperationSets {
		if candidate == nil {
			continue
		}
		sets = append(sets, candidate.Name)
		if candidate.Name == setName {
			set = candidate
		}
	}
	if set == nil {
		if from := importedFromService(schema, setName, ""); from != "" {
			r.errorOn(worker.Name, "", "%s names the operation %s, and %s imports %s from %s: a sink runs an operation of its own schema, not another's (#1096)", where, sink.Operation, schema.Name, setName, from)
			return
		}
		r.errorOn(worker.Name, "", "%s names the operation %s, and %s declares no operation set %s; its sets are %s (#1096)", where, sink.Operation, schema.Name, setName, listOrNone(sets))
		return
	}
	var op *ir.FieldDef
	var writing []string
	for _, candidate := range set.Operations {
		if candidate == nil {
			continue
		}
		if candidate.Name == opName {
			op = candidate
		}
		if bo := candidate.BehaviorOperation; bo != nil && bo.Writes && !bo.View {
			writing = append(writing, candidate.Name)
		}
	}
	if op == nil {
		r.errorOn(worker.Name, "", "%s names the operation %s, and %s has no operation %s; the operations of it a sink may run are %s (#1096)", where, sink.Operation, setName, opName, listOrNone(writing))
		return
	}
	bo := op.BehaviorOperation
	switch {
	case bo == nil && op.TableOperation != nil:
		r.errorOn(worker.Name, "", "%s names %s, a @tableOperation: its handler runs a route's request, as the caller a row's rule and audit fields name, and a worker is no such caller; a sink runs an operation a @behaviorOperations set serves (#1096)", where, sink.Operation)
		return
	case bo == nil:
		r.errorOn(worker.Name, "", "%s names %s, which the project's implementation runs: a sink runs no code of the project's; it runs an operation a @behaviorOperations set serves, through the behaviors' core (#1096)", where, sink.Operation)
		return
	case bo.View || !bo.Writes:
		r.errorOn(worker.Name, "", "%s names %s, which reads and writes nothing: a sink runs an operation that writes (#1096)", where, sink.Operation)
		return
	}
	// Who the worker is to the route: itself, holding its permissions.
	held := worker.BehaviorWorker.Permissions
	if callers := ir.EffectiveServiceCallers(set, op); callers != nil && callers.Mode == ir.ServiceCallersRequire {
		r.errorOn(worker.Name, "", "%s names %s, which admits only a calling service (@requireService): the worker calls it as itself, %s, and is none (#1096)", where, sink.Operation, ir.BehaviorWorkerSubject(schema.Name, worker.Name))
		return
	}
	if op.RequireOwnership {
		r.errorOn(worker.Name, "", "%s names %s, which requires ownership: the worker owns no row (#1096)", where, sink.Operation)
		return
	}
	required := op.Permissions
	if len(required) == 0 {
		required = set.Permissions
	}
	if len(required) > 0 && !slices.ContainsFunc(required, func(permission string) bool { return coveredBy(permission, held) }) {
		r.errorOn(worker.Name, "", "%s names %s, which requires %s, and the worker holds %s: the worker runs it as itself, so list one in @behaviorWorker's permissions (#1096)", where, sink.Operation, strings.Join(required, " or "), listOrNone(held))
		return
	}
	for _, permission := range bo.Permissions {
		if !coveredBy(permission, held) {
			r.warnOn(where, "", "%s runs %s, whose behavior's config names the permission %s, and the worker holds %s: where the behaviors' core checks it, it refuses the worker and the event fails; list it in @behaviorWorker's permissions (#1096)", where, sink.Operation, permission, listOrNone(held))
		}
	}

	targets := map[string]sinkTarget{}
	for _, arg := range op.Arguments {
		if arg == nil {
			continue
		}
		if arg.Name != ir.BehaviorInputArgument {
			// The row's key, which the route takes in its path.
			targets[arg.Name] = sinkTarget{ref: arg.TypeRef, required: true}
			continue
		}
		input := schema.Types[arg.TypeRef.Name]
		if input == nil {
			input = schema.Inputs[arg.TypeRef.Name]
		}
		if input == nil {
			continue
		}
		for _, fd := range input.Fields {
			// The preconditions a caller presents are no parameter.
			if fd == nil || fd.Name == "preconditions" {
				continue
			}
			if _, taken := targets[fd.Name]; taken {
				r.errorOn(worker.Name, "", "%s names %s, whose key and whose parameter are both %s: a sink's map could not tell them apart (#1096)", where, sink.Operation, fd.Name)
				return
			}
			targets[fd.Name] = sinkTarget{ref: fd.TypeRef, required: fd.Required}
		}
	}
	checkSinkMapping(schema, in, worker, sink, sources, targets, where, "the operation "+sink.Operation, "parameter", r)
}

// checkHostSink holds a host sink to its payload's type: a type the schema
// declares, one per name, whose fields the mapping fits.
func checkHostSink(schema *ir.Schema, in Input, worker *ir.Worker, sink *ir.EventSink, sources *sinkSources, hosts map[string]string, where string, r *Result) {
	payload := schema.Types[sink.Payload]
	if payload == nil {
		if from := importedFromService(schema, sink.Payload, ""); from != "" {
			r.errorOn(worker.Name, "", "%s hands the host sink %s the type %s, which %s imports from %s: a host sink's payload is a type the schema declares (#1096)", where, sink.Host, sink.Payload, schema.Name, from)
			return
		}
		r.errorOn(worker.Name, "", "%s hands the host sink %s the type %s, which %s does not declare (#1096)", where, sink.Host, sink.Payload, schema.Name)
		return
	}
	if other, named := hosts[sink.Host]; named && other != sink.Payload {
		r.errorOn(worker.Name, "", "%s hands the host sink %s the type %s, and another sink hands it %s: a host registers one handler for a name, of one payload type (#1096)", where, sink.Host, sink.Payload, other)
		return
	}
	hosts[sink.Host] = sink.Payload
	targets := map[string]sinkTarget{}
	for _, fd := range payload.Fields {
		if fd != nil {
			targets[fd.Name] = sinkTarget{ref: fd.TypeRef, required: fd.Required}
		}
	}
	checkSinkMapping(schema, in, worker, sink, sources, targets, where, "the payload type "+sink.Payload, "field", r)
}

// checkSinkMapping holds a sink's map and constants to its target's
// parameters: each name is one of them, each required one is set, each
// source is in the event and always there for a required one, and each
// value fits.
func checkSinkMapping(schema *ir.Schema, in Input, worker *ir.Worker, sink *ir.EventSink, sources *sinkSources, targets map[string]sinkTarget, where, target, noun string, r *Result) {
	names := slices.Sorted(maps.Keys(targets))
	for _, name := range slices.Sorted(maps.Keys(sink.Map)) {
		t, ok := targets[name]
		if !ok {
			r.errorOn(worker.Name, "", "%s maps %s, and %s has no %s %s; it has %s (#1096)", where, name, target, noun, name, listOrNone(names))
			continue
		}
		source := sink.Map[name]
		ref, always, ok := sources.of(source)
		if !ok {
			field, _ := ir.EventSinkPayloadField(source)
			r.errorOn(worker.Name, "", "%s maps %s from %s, and the payload of %s.%s has no field %s; it has %s (#1096)", where, name, source, sink.Use, sink.Kind, field, listOrNone(sources.names))
			continue
		}
		if t.required && !always {
			r.errorOn(worker.Name, "", "%s maps %s from %s, which the event may leave out, and %s requires %s: map it from a field the event always has, or give it a constant (#1096)", where, name, source, target, name)
			continue
		}
		if !sinkAssignable(schema, in, t.ref, ref) {
			r.errorOn(worker.Name, "", "%s maps %s from %s: %s is %s, and %s is %s, which is not assignable to it (#1096)", where, name, source, name, typeRefString(t.ref), source, typeRefString(ref))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(sink.Constants)) {
		t, ok := targets[name]
		if !ok {
			r.errorOn(worker.Name, "", "%s sets the constant %s, and %s has no %s %s; it has %s (#1096)", where, name, target, noun, name, listOrNone(names))
			continue
		}
		if why := constantMisfit(schema, in, t.ref, sink.Constants[name]); why != "" {
			r.errorOn(worker.Name, "", "%s sets the constant %s to %v: %s is %s, and %s (#1096)", where, name, sink.Constants[name], name, typeRefString(t.ref), why)
		}
	}
	for _, name := range names {
		if !targets[name].required {
			continue
		}
		_, mapped := sink.Map[name]
		_, constant := sink.Constants[name]
		if !mapped && !constant {
			r.errorOn(worker.Name, "", "%s sets no %s, which %s requires: map it from the event, or give it a constant (#1096)", where, name, target)
		}
	}
}

// sinkAssignable reports whether a value of source fits target, as a
// @source view's field fits its source's (typeRefsCompatible); an enum's
// value, which is text on the wire, also fits a string.
func sinkAssignable(schema *ir.Schema, in Input, target, source ir.TypeRef) bool {
	if typeRefsCompatible(schema, in, target, source) {
		return true
	}
	if target.IsArray != source.IsArray || target.IsArrayOfArrays != source.IsArrayOfArrays || target.IsMap != source.IsMap {
		return false
	}
	return target.Name == "string" && sinkEnum(schema, in, source.Name) != nil
}

// sinkEnum is the enum name names, the schema's or a dependency's; nil for
// any other type.
func sinkEnum(schema *ir.Schema, in Input, name string) *ir.EnumDef {
	if ed := schema.Enums[name]; ed != nil {
		return ed
	}
	return in.ExternalEnums[name]
}

// constantMisfit says why value, a sink's constant, does not fit ref; ""
// when it does. A string fits a string scalar and an enum that has it as a
// value; a number a number scalar, whole for an integer; a boolean a
// boolean. A list, a map and an object type take no constant.
func constantMisfit(schema *ir.Schema, in Input, ref ir.TypeRef, value any) string {
	if ref.IsArray || ref.IsMap {
		return "a constant is one string, number or boolean"
	}
	if ed := sinkEnum(schema, in, ref.Name); ed != nil {
		text, ok := value.(string)
		var values []string
		for _, v := range ed.Values {
			values = append(values, v.SerializedAs)
		}
		if !ok || !slices.Contains(values, text) {
			return "its values are " + strings.Join(values, ", ")
		}
		return ""
	}
	primitive, integer := ir.LanguagePrimitive(ref.Name), false
	if def := schema.Scalars[ref.Name]; def != nil {
		primitive = def.LanguagePrimitive
		integer = def.TypeMappings["json_schema"] == "integer"
	}
	switch primitive {
	case ir.LanguageString:
		if _, ok := value.(string); !ok {
			return "the constant is no string"
		}
	case ir.LanguageBoolean:
		if _, ok := value.(bool); !ok {
			return "the constant is no boolean"
		}
	case ir.LanguageNumber:
		number, ok := constantNumber(value)
		if !ok {
			return "the constant is no number"
		}
		if integer && number != math.Trunc(number) {
			return "the constant is no whole number"
		}
	default:
		return "a constant is a string, a number or a boolean, which it takes none of"
	}
	return ""
}

// constantNumber is a constant's value as a number, in whichever form its
// reader decoded it.
func constantNumber(value any) (float64, bool) {
	switch n := value.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	}
	return 0, false
}

// listOrNone joins names for a message, or says there are none.
func listOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}
