package typegen

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// HasBehaviors reports whether the module writes behaviors.go: a type of
// the schema composes behaviors, or a DB table has a field-anchored Workflow
// whose states are typed as an enum on its struct.
func (o *ModuleOutput) HasBehaviors() bool {
	return len(o.Behaviors) > 0 || len(o.WorkflowStateEnums) > 0
}

// buildWorkflowStateEnums collects the state enum for every field-anchored
// Workflow column on a DB table of schema (D104), appends each enum to
// output.WorkflowStateEnums, and returns typeName -> fieldName -> enumName.
func buildWorkflowStateEnums(schema *ir.Schema, output *ModuleOutput) map[string]map[string]string {
	if schema == nil || len(schema.Types) == 0 {
		return nil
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
			if fd.Behavior == nil || fd.Behavior.Behavior != "Workflow" || !fd.Behavior.Value {
				continue
			}
			ref, ok := td.FieldBehavior(fd.Behavior.Use)
			if !ok || len(ref.Config) == 0 {
				continue
			}
			var cfg struct {
				States []string `json:"states"`
			}
			if err := json.Unmarshal(ref.Config, &cfg); err != nil || len(cfg.States) == 0 {
				continue
			}
			enumName := td.Name + codegen.ToPascalCase(fd.Name) + "State"
			if taken[enumName] {
				continue
			}
			taken[enumName] = true
			members := make([]behaviortypes.EnumMember, 0, len(cfg.States))
			for _, state := range cfg.States {
				members = append(members, behaviortypes.EnumMember{
					Name:  behaviortypes.MemberName(state),
					Value: state,
				})
			}
			output.WorkflowStateEnums = append(output.WorkflowStateEnums, behaviortypes.Enum{
				Name:    enumName,
				Doc:     fmt.Sprintf("%s is a state of %s's %s Workflow.", enumName, td.Name, fd.Name),
				Members: members,
			})
			if narrowed[td.Name] == nil {
				narrowed[td.Name] = map[string]string{}
			}
			narrowed[td.Name][fd.Name] = enumName
		}
	}
	return narrowed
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
