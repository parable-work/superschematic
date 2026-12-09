package registry

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// EventSinkLabel names sink i of a behavior worker's sinks in a
// diagnostic: sinks[0] (Schedules.run). A sink that names no use or kind
// is named by its place alone.
func EventSinkLabel(i int, sink *ir.EventSink) string {
	if sink == nil || sink.Use == "" || sink.Kind == "" {
		return fmt.Sprintf("sinks[%d]", i)
	}
	return fmt.Sprintf("sinks[%d] (%s.%s)", i, sink.Use, sink.Kind)
}

// eventSinksOf reads the sinks option of @behaviorWorker (#1096): a list
// of object literals, each a sink as the data forms write one, its payload
// the class itself. Every member is data: a name, a source or a constant.
// The static walk that evaluated the argument has already refused a
// function, a call and an operator, so none reaches here.
func eventSinksOf(value any) ([]*ir.EventSink, error) {
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("sinks is a list of sinks, each { use, kind, operation | host, payload?, map?, constants? }")
	}
	sinks := make([]*ir.EventSink, 0, len(list))
	for i, entry := range list {
		obj, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("sinks[%d] is a sink, an object { use, kind, operation | host, payload?, map?, constants? }", i)
		}
		sink := &ir.EventSink{}
		for _, key := range slices.Sorted(maps.Keys(obj)) {
			member := obj[key]
			switch key {
			case "use", "kind", "operation", "host":
				text, ok := member.(string)
				if !ok || text == "" {
					return nil, fmt.Errorf("sinks[%d]: %s is a non-empty string", i, key)
				}
				switch key {
				case "use":
					sink.Use = text
				case "kind":
					sink.Kind = text
				case "operation":
					sink.Operation = text
				case "host":
					sink.Host = text
				}
			case "payload":
				class, err := DecodeClassRef(member)
				if err != nil {
					return nil, fmt.Errorf("sinks[%d]: payload is the class of what the host sink is handed, a type of the schema: %v", i, err)
				}
				sink.Payload = class
			case "map":
				sources, ok := member.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("sinks[%d]: map is an object, each member a parameter and its source in the event", i)
				}
				sink.Map = make(map[string]string, len(sources))
				for _, name := range slices.Sorted(maps.Keys(sources)) {
					source, ok := sources[name].(string)
					if !ok {
						return nil, fmt.Errorf("sinks[%d]: map.%s is a source, one of event.key, event.at, event.id and payload.<field>, written as a string; a value the schema writes goes in constants", i, name)
					}
					sink.Map[name] = source
				}
			case "constants":
				constants, ok := member.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("sinks[%d]: constants is an object, each member a parameter and the string, number or boolean it takes", i)
				}
				sink.Constants = make(map[string]any, len(constants))
				for _, name := range slices.Sorted(maps.Keys(constants)) {
					sink.Constants[name] = constants[name]
				}
			default:
				return nil, fmt.Errorf("sinks[%d] has no member %q; a sink takes use, kind, operation or host, payload, map and constants", i, key)
			}
		}
		sinks = append(sinks, sink)
	}
	if err := CheckEventSinks(sinks); err != nil {
		return nil, err
	}
	return sinks, nil
}

// CheckEventSinks holds a behavior worker's sinks to their form, in every
// authoring form (#1096): each names its use and kind and one target, an
// operation as Set.operation or a host sink by name with its payload's
// type; each source of its map is event.key, event.at, event.id or
// payload.<field>, and each constant a string, a finite number or a
// boolean; and no name is in both. What a sink names is held to the schema
// where its database is read (verify.checkEventSinks).
func CheckEventSinks(sinks []*ir.EventSink) error {
	for i, sink := range sinks {
		label := EventSinkLabel(i, sink)
		switch {
		case sink == nil:
			return fmt.Errorf("sinks[%d] is empty; a sink names use, kind and a target", i)
		case sink.Use == "":
			return fmt.Errorf("%s names no use: the use whose event it takes, such as Schedules", label)
		case sink.Kind == "":
			return fmt.Errorf("%s names no kind: the kind of the event it takes, such as run", label)
		case sink.Operation == "" && sink.Host == "":
			return fmt.Errorf("%s names no target: give it operation, an operation of the schema as Set.operation, or host, a host sink's name", label)
		case sink.Operation != "" && sink.Host != "":
			return fmt.Errorf("%s names both operation %s and host %s: a sink has one target; declare two sinks to reach both", label, sink.Operation, sink.Host)
		}
		if sink.Operation != "" {
			if _, _, ok := ir.SplitEventSinkOperation(sink.Operation); !ok {
				// A name qualified by a service: another schema's.
				if strings.ContainsAny(sink.Operation, "/:@") || strings.Count(sink.Operation, ".") > 1 {
					return fmt.Errorf("%s: operation %q names an operation of another schema: a sink runs an operation of its own schema, written as its set and its name joined by a dot", label, sink.Operation)
				}
				return fmt.Errorf("%s: operation %q is not an operation's name: write its set and its name joined by a dot, such as ProblemActions.statusTransition", label, sink.Operation)
			}
			if sink.Payload != "" {
				return fmt.Errorf("%s: payload %s is a host sink's; an operation sink maps to the operation's parameters", label, sink.Payload)
			}
		}
		if sink.Host != "" {
			if !ir.IsEventSinkHost(sink.Host) {
				return fmt.Errorf("%s: host %q is not a host sink's name: lower-case words joined by dots or hyphens, such as wake or audit.problem-woke", label, sink.Host)
			}
			if sink.Payload == "" {
				return fmt.Errorf("%s: host sink %s names no payload: the type of what it is handed, a type of the schema", label, sink.Host)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(sink.Map)) {
			if name == "" {
				return fmt.Errorf("%s: map has a member with no name", label)
			}
			if source := sink.Map[name]; !ir.IsEventSinkSource(source) {
				return fmt.Errorf("%s: map.%s is %q, which is no source: a source is event.key, event.at, event.id or payload.<field>, one field by name; a sink holds no expression, path or code", label, name, source)
			}
			if _, both := sink.Constants[name]; both {
				return fmt.Errorf("%s: %s is in map and in constants; it takes its value from one", label, name)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(sink.Constants)) {
			if name == "" {
				return fmt.Errorf("%s: constants has a member with no name", label)
			}
			switch v := sink.Constants[name].(type) {
			case string, bool, int, int64, uint64:
			case float64:
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return fmt.Errorf("%s: constants.%s is not a finite number", label, name)
				}
			default:
				return fmt.Errorf("%s: constants.%s is %s; a constant is a string, a number or a boolean", label, name, describeConstant(v))
			}
		}
	}
	return nil
}

// describeConstant names what a value that is no constant is.
func describeConstant(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case []any:
		return "a list"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("a %T", v)
}
