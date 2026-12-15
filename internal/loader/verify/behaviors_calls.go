package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	validator "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/parable-work/superschematic/internal/jsonschemas"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type callLabel struct {
	registry.BehaviorOperation
	acquiredLease bool
}

// Check references against the concrete uses of each type, including the
// default field anchor that development mode gives a value behavior.
// Rust checks the whole effect grammar and the actual values at execution.
func checkBehaviorCalls(td *ir.TypeDef, owner registry.Behavior, reg *registry.Registry, r *Result) {
	var rules struct {
		Operations map[string]struct {
			Result  json.RawMessage
			Effects []struct {
				Move json.RawMessage
				Call *struct {
					Use, Operation, As, LeaseFrom string
					Params                        map[string]json.RawMessage
				}
			}
		}
	}
	if err := json.Unmarshal(owner.BehaviorDeclaration.Rules, &rules); err != nil {
		r.errorf(td.Owner, "type %s: behavior %s operation rules: %v", td.Name, owner.Name, err)
		return
	}
	for _, name := range slices.Sorted(maps.Keys(rules.Operations)) {
		labels := map[string]callLabel{}
		calls, moves := 0, false
		for i, effect := range rules.Operations[name].Effects {
			moves = moves || len(effect.Move) > 0
			call := effect.Call
			if call == nil {
				continue
			}
			at := fmt.Sprintf("type %s: %s.%s.effects[%d].call", td.Name, owner.Name, name, i)
			calls++
			if calls > 16 {
				r.errorf(td.Owner, "%s: at most 16 calls per operation", at)
				break
			}
			target, op, ok := callTarget(td, reg, call.Use, call.Operation)
			if !ok || target.Name == owner.Name || !registry.RunsOnTheCore(target.Name) || registry.TableLeavesOut(target.Name, op.Name) != "" {
				r.errorf(td.Owner, "%s: %s.%s must name a built-in row operation on this type", at, call.Use, call.Operation)
				continue
			}
			if call.LeaseFrom != "" && !labels[call.LeaseFrom].acquiredLease {
				r.errorf(td.Owner, "%s: leaseFrom %q must name an earlier Lease.acquire", at, call.LeaseFrom)
			}
			if err := checkCallParams(target.Name, op, call.Params, labels, owner, name); err != nil {
				r.errorf(td.Owner, "%s: %s.%s: %v", at, call.Use, call.Operation, err)
			}
			if call.As != "" {
				if _, exists := labels[call.As]; exists {
					r.errorf(td.Owner, "%s: repeated label %q", at, call.As)
				}
				labels[call.As] = callLabel{op, target.Name == "Lease" && call.Use == "Lease" && op.Name == "acquire"}
			}
		}
		if calls == 0 {
			continue
		}
		if moves {
			r.errorf(td.Owner, "type %s: %s.%s mixes call and move, use call for Workflow.transition", td.Name, owner.Name, name)
		}
		if err := checkReturnedCalls(rules.Operations[name].Result, labels, owner, name); err != nil {
			r.errorf(td.Owner, "type %s: %s.%s.result: %v", td.Name, owner.Name, name, err)
		}
	}
}

// A return value can be one result operand or an object of operands.
// Literal objects under "literal" do not reference a call.
func checkReturnedCalls(raw json.RawMessage, labels map[string]callLabel, owner registry.Behavior, command string) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	if value := fields["result"]; len(value) > 0 && value[0] == '"' {
		_, err := callSource(fields, labels, owner, command)
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		var operand map[string]json.RawMessage
		if name == "literal" || json.Unmarshal(fields[name], &operand) != nil || operand["result"] == nil {
			continue
		}
		if _, err := callSource(operand, labels, owner, command); err != nil {
			return fmt.Errorf("member %q: %w", name, err)
		}
	}
	return nil
}

func callTarget(td *ir.TypeDef, reg *registry.Registry, id, operation string) (registry.Behavior, registry.BehaviorOperation, bool) {
	for _, ref := range td.Behaviors {
		b, ok := reg.Behavior(ref.Name)
		if !ok {
			continue
		}
		use := ref.UseID()
		if !ref.FieldAnchored() && b.Value != "" {
			use = b.Value
		}
		if use == id {
			for _, op := range b.Operations {
				if op.Name == operation && !op.Beside && (op.Scope == "" || op.Scope == registry.OperationScopeInstance) {
					return b, op, true
				}
			}
		}
	}
	return registry.Behavior{}, registry.BehaviorOperation{}, false
}

// Validate a literal argument list as a whole. For mixed lists check
// required names and literal members, and reject disjoint declared types
// where a parameter or previous result supplies the value.
func checkCallParams(target string, op registry.BehaviorOperation, params map[string]json.RawMessage, labels map[string]callLabel, owner registry.Behavior, command string) error {
	schema, err := jsonschemas.Compile("superschematic://behaviors/"+target+"/operations/"+op.Name+"/paramsSchema.json", op.ParamsSchema)
	if err != nil {
		return err
	}
	for _, key := range schema.Required {
		if _, ok := params[key]; !ok {
			return fmt.Errorf("missing parameter %q", key)
		}
	}
	literals := map[string]json.RawMessage{}
	for _, key := range slices.Sorted(maps.Keys(params)) {
		dest := schema.Properties[key]
		if dest == nil {
			return fmt.Errorf("unknown parameter %q", key)
		}
		raw := params[key]
		var operand map[string]json.RawMessage
		if json.Unmarshal(raw, &operand) == nil && operand != nil {
			if literal, ok := operand["literal"]; ok {
				raw = literal
			} else {
				src, err := callSource(operand, labels, owner, command)
				if err != nil {
					return fmt.Errorf("parameter %q: %w", key, err)
				}
				if src != nil && src.Types != nil && dest.Types != nil && !compatibleCallTypes(*src.Types, *dest.Types) {
					return fmt.Errorf("parameter %q expects %s, got %s", key, dest.Types, src.Types)
				}
				continue
			}
		}
		if err := jsonschemas.Validate(dest, raw); err != nil {
			return fmt.Errorf("parameter %q: %w", key, err)
		}
		literals[key] = raw
	}
	if len(literals) == len(params) {
		raw, _ := json.Marshal(literals)
		return jsonschemas.Validate(schema, raw)
	}
	return nil
}

func compatibleCallTypes(src, dest validator.Types) bool {
	allowed := dest.ToStrings()
	for _, t := range src.ToStrings() {
		if slices.Contains(allowed, t) || t == "integer" && slices.Contains(allowed, "number") {
			return true
		}
	}
	return false
}

func callSource(arg map[string]json.RawMessage, labels map[string]callLabel, owner registry.Behavior, command string) (*validator.Schema, error) {
	var label, path string
	if raw, ok := arg["param"]; ok {
		if err := json.Unmarshal(raw, &label); err != nil {
			return nil, err
		}
		for _, op := range owner.Operations {
			if op.Name == command {
				s, err := jsonschemas.Compile("superschematic://command/params.json", op.ParamsSchema)
				if err != nil {
					return nil, err
				}
				if prop := s.Properties[label]; prop != nil {
					return prop, nil
				}
			}
		}
		return nil, fmt.Errorf("unknown command parameter %q", label)
	}
	raw, ok := arg["result"]
	if !ok {
		return nil, nil // A field, config, clock or caller operand.
	}
	if err := json.Unmarshal(raw, &label); err != nil {
		return nil, err
	}
	op, ok := labels[label]
	if !ok {
		return nil, fmt.Errorf("no earlier call labeled %q", label)
	}
	s, err := jsonschemas.Compile("superschematic://command/result.json", op.ResultSchema)
	if err != nil {
		return nil, err
	}
	if raw, ok := arg["path"]; ok {
		if err := json.Unmarshal(raw, &path); err != nil {
			return nil, err
		}
	}
	if path == "" {
		return s, nil
	}
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("expected a JSON pointer for result %q", label)
	}
	for _, part := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		key := strings.NewReplacer("~1", "/", "~0", "~").Replace(part)
		prop := s.Properties[key]
		if prop == nil {
			if s.AdditionalProperties == false {
				return nil, fmt.Errorf("result of %q has no member at %q", label, path)
			}
			return nil, nil // Dynamic keys, arrays and unions resolve at runtime.
		}
		s = prop
	}
	return s, nil
}
