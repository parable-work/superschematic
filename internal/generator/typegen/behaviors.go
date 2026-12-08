package typegen

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// HasBehaviors reports whether the module writes behaviors.go: a type of
// the schema composes behaviors, or a DB table has an owned field a
// behavior narrows to an enum of states, typed as that enum on its struct.
func (o *ModuleOutput) HasBehaviors() bool {
	return len(o.Behaviors) > 0 || len(o.StateEnums) > 0
}

// buildStateEnums collects the enum of every owned field of a DB table of
// schema that its behavior narrows to an enum of strings (D104): a
// field-anchored Workflow's state, a Reconcile's observed state, a Pool
// member's availability, Payments' and Holds' state, as
// behaviortypes.FieldEnums finds and names them with reg.
// A Workflow's states are read from its config without reg. It appends
// each enum to output.StateEnums and returns typeName -> fieldName ->
// enumName.
func buildStateEnums(schema *ir.Schema, reg *registry.Registry, output *ModuleOutput) (map[string]map[string]string, error) {
	if schema == nil || len(schema.Types) == 0 {
		return nil, nil
	}
	fieldEnums, err := behaviortypes.FieldEnums(schema, reg)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for _, s := range output.Scalars {
		taken[s.Name] = true
		taken[s.GoType] = true
	}
	for _, e := range output.Enums {
		taken[e.Name] = true
	}
	for _, e := range output.ImportedEnums {
		taken[e.Name] = true
	}
	for _, t := range output.Types {
		taken[t.Name] = true
	}
	for _, t := range output.ImportedTypes {
		taken[t.Name] = true
	}
	for _, u := range output.Unions {
		taken[u.Name] = true
	}
	for _, u := range output.ImportedUnions {
		taken[u.Name] = true
	}
	for _, b := range output.Behaviors {
		for _, e := range b.Enums {
			taken[e.Name] = true
		}
		for _, s := range b.Structs {
			taken[s.Name] = true
		}
	}

	typeNames := make([]string, 0, len(schema.Types))
	for name := range schema.Types {
		typeNames = append(typeNames, name)
	}
	sort.Strings(typeNames)

	narrowed := map[string]map[string]string{}
	for _, name := range typeNames {
		td := schema.Types[name]
		if td == nil || td.Role != ir.RoleDBTable {
			continue
		}
		for _, fd := range td.Fields {
			enum, ok := fieldEnums[td.Name][fd.Name]
			if !ok {
				if enum, ok = workflowStateEnum(td, fd); !ok {
					continue
				}
			}
			if taken[enum.Name] {
				continue
			}
			taken[enum.Name] = true
			output.StateEnums = append(output.StateEnums, enum)
			if narrowed[td.Name] == nil {
				narrowed[td.Name] = map[string]string{}
			}
			narrowed[td.Name][fd.Name] = enum.Name
		}
	}
	return narrowed, nil
}

// workflowStateEnum is the enum of the states of fd, a field-anchored
// Workflow of td, as its config lists them; false for any other field.
func workflowStateEnum(td *ir.TypeDef, fd *ir.FieldDef) (behaviortypes.Enum, bool) {
	if fd.Behavior == nil || fd.Behavior.Behavior != "Workflow" || !fd.Behavior.Value {
		return behaviortypes.Enum{}, false
	}
	ref, ok := td.FieldBehavior(fd.Behavior.Use)
	if !ok || len(ref.Config) == 0 {
		return behaviortypes.Enum{}, false
	}
	var cfg struct {
		States []string `json:"states"`
	}
	if err := json.Unmarshal(ref.Config, &cfg); err != nil || len(cfg.States) == 0 {
		return behaviortypes.Enum{}, false
	}
	enumName := td.Name + codegen.ToPascalCase(fd.Name) + "State"
	members := make([]behaviortypes.EnumMember, 0, len(cfg.States))
	for _, state := range cfg.States {
		members = append(members, behaviortypes.EnumMember{
			Name:  behaviortypes.MemberName(state),
			Value: state,
		})
	}
	return behaviortypes.Enum{
		Name:    enumName,
		Doc:     fmt.Sprintf("%s is a state of %s's %s Workflow.", enumName, td.Name, fd.Name),
		Members: members,
	}, true
}

// BehaviorsUseJSON reports whether behaviors.go holds a field of any JSON,
// a json.RawMessage, and so imports encoding/json.
func (o *ModuleOutput) BehaviorsUseJSON() bool {
	return behaviortypes.UsesKind(o.Behaviors, behaviortypes.KindJSON)
}

// behaviorGoType is a behavior member's Go type: a pointer for a value a
// read may leave out or hold null for, except a slice, a map and a
// json.RawMessage, which are nil then.
func behaviorGoType(shape behaviortypes.Shape, required bool) string {
	if (!required || shape.Nullable) && !nilable(shape) {
		return "*" + behaviorGoValueType(shape)
	}
	return behaviorGoValueType(shape)
}

// behaviorGoValueType is the Go type of one value of a shape: an element
// or a map value that takes null is a pointer.
func behaviorGoValueType(shape behaviortypes.Shape) string {
	if shape.Scalar != "" {
		return codegen.BuildScalarTokens(shape.Scalar).Symbol
	}
	switch shape.Kind {
	case behaviortypes.KindString:
		return "string"
	case behaviortypes.KindInteger:
		return "int64"
	case behaviortypes.KindNumber:
		return "float64"
	case behaviortypes.KindBoolean:
		return "bool"
	case behaviortypes.KindArray:
		return "[]" + behaviorGoType(*shape.Elem, !shape.Elem.Nullable)
	case behaviortypes.KindMap:
		return "map[string]" + behaviorGoType(*shape.Elem, !shape.Elem.Nullable)
	case behaviortypes.KindStruct, behaviortypes.KindEnum:
		return shape.Ref
	}
	return "json.RawMessage"
}

// nilable reports whether a shape's Go type has nil for no value.
func nilable(shape behaviortypes.Shape) bool {
	switch shape.Kind {
	case behaviortypes.KindArray, behaviortypes.KindMap, behaviortypes.KindJSON:
		return true
	}
	return false
}

// behaviorGoTag is a behavior member's struct tag: its exact JSON key, and
// omitempty for one a read may leave out.
func behaviorGoTag(member behaviortypes.Member) string {
	tag := member.JSON
	if !member.Required {
		tag += ",omitempty"
	}
	return "`json:\"" + tag + "\"`"
}

// goComment writes text as a // comment at an indent, "" for no text.
func goComment(indent, text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	return indent + "// " + text
}
