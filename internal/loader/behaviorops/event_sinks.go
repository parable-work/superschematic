package behaviorops

import (
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	ir "github.com/parable-work/superschematic/ir"
)

// BindEventSinks writes, on each @behaviorWorker of api, what its sinks
// resolve to (#1096, ir.Worker.BoundSinks), in the order of its events: an
// event's operation sinks in the order declared, then its host sinks in
// the order declared, so a host hears of an event only after every
// operation of it ran. An operation sink becomes the table, the use and the
// member of the repository that holds its operation, and where its key and
// each parameter come from, by name; a host sink its name, its payload's
// type and where each field comes from, by name. The generators read these
// and resolve nothing themselves.
//
// It assumes the sinks passed the verification pass (verify.checkEventSinks)
// and runs after ExpandWorkers and Expand, which add the events and the
// operations it reads. It may run again on its own output.
func BindEventSinks(api, db *ir.Schema) error {
	if api == nil || db == nil {
		return nil
	}
	for _, worker := range api.Workers {
		if !worker.HasEventSinks() {
			continue
		}
		var bound []*ir.EventSinkBinding
		for _, event := range worker.Events {
			var operations, hosts []*ir.EventSinkBinding
			for _, sink := range worker.BehaviorWorker.Sinks {
				if sink == nil || sink.Use != event.Use || sink.Kind != event.Kind {
					continue
				}
				payload := api.Types[event.Payload]
				if sink.Host != "" {
					hosts = append(hosts, &ir.EventSinkBinding{Use: event.Use, Kind: event.Kind, Host: &ir.EventSinkHostTarget{
						Name:    sink.Host,
						Payload: sink.Payload,
						Fields:  sinkValues(sink, payload),
					}})
					continue
				}
				target, err := operationTarget(api, db, worker, sink, payload)
				if err != nil {
					return err
				}
				operations = append(operations, &ir.EventSinkBinding{Use: event.Use, Kind: event.Kind, Operation: target})
			}
			bound = append(append(bound, operations...), hosts...)
		}
		worker.BoundSinks = bound
	}
	return nil
}

// operationTarget resolves an operation sink of worker: its operation in
// api, the use of its table in db, and its key and parameters.
func operationTarget(api, db *ir.Schema, worker *ir.Worker, sink *ir.EventSink, payload *ir.TypeDef) (*ir.EventSinkOperationTarget, error) {
	setName, opName, _ := ir.SplitEventSinkOperation(sink.Operation)
	var op *ir.FieldDef
	for _, set := range api.OperationSets {
		if set == nil || set.Name != setName {
			continue
		}
		for _, candidate := range set.Operations {
			if candidate != nil && candidate.Name == opName {
				op = candidate
			}
		}
	}
	if op == nil || op.BehaviorOperation == nil {
		return nil, fmt.Errorf("behaviorops: @behaviorWorker %s: the sink of %s.%s names %s, which is no behavior operation of %s (#1096)", worker.Name, sink.Use, sink.Kind, sink.Operation, api.Name)
	}
	bo := op.BehaviorOperation
	td := db.Types[bo.Type]
	if td == nil {
		return nil, fmt.Errorf("behaviorops: @behaviorWorker %s: the sink of %s.%s runs %s on %s, which %s does not declare (#1096)", worker.Name, sink.Use, sink.Kind, sink.Operation, bo.Type, db.Name)
	}
	ref, ok := useOf(td, bo.Use)
	if !ok {
		return nil, fmt.Errorf("behaviorops: @behaviorWorker %s: the sink of %s.%s runs %s, and %s has no use %s (#1096)", worker.Name, sink.Use, sink.Kind, sink.Operation, td.Name, bo.Use)
	}
	target := &ir.EventSinkOperationTarget{
		Set:       setName,
		Name:      opName,
		Type:      td.Name,
		Use:       bo.Use,
		Member:    behaviorlayout.UseMember(ref),
		Operation: bo.Operation,
	}
	key := ""
	if !bo.Table {
		key = bo.Key
	}
	for _, value := range sinkValues(sink, payload) {
		if key != "" && value.Name == key {
			v := value
			target.Key = &v
			continue
		}
		target.Params = append(target.Params, value)
	}
	return target, nil
}

// sinkValues are where each name a sink sets takes its value from, in name
// order: a source of its map, a payload field marked optional when the
// event may leave it out, or a constant.
func sinkValues(sink *ir.EventSink, payload *ir.TypeDef) []ir.EventSinkValue {
	names := slices.Sorted(maps.Keys(sink.Map))
	for name := range sink.Constants {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]ir.EventSinkValue, 0, len(names))
	for _, name := range slices.Compact(names) {
		source, mapped := sink.Map[name]
		if !mapped {
			out = append(out, ir.EventSinkValue{Name: name, Constant: sink.Constants[name]})
			continue
		}
		value := ir.EventSinkValue{Name: name}
		switch source {
		case ir.EventSinkSourceKey:
			value.From = ir.EventSinkFromKey
		case ir.EventSinkSourceAt:
			value.From = ir.EventSinkFromAt
		case ir.EventSinkSourceID:
			value.From = ir.EventSinkFromID
		default:
			field, _ := ir.EventSinkPayloadField(source)
			value.From, value.Field = ir.EventSinkFromPayload, field
			value.Optional = !payloadRequires(payload, field)
		}
		out = append(out, value)
	}
	return out
}

// payloadRequires reports whether the event always holds field of payload.
func payloadRequires(payload *ir.TypeDef, field string) bool {
	if payload == nil {
		return false
	}
	for _, fd := range payload.Fields {
		if fd != nil && fd.Name == field {
			return fd.Required
		}
	}
	return false
}
