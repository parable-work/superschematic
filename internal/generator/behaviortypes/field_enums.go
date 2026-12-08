package behaviortypes

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// FieldEnums are the owned fields of schema's tables that their use's
// narrowing types as a named enum of strings, by type and then field (D104):
// a Workflow's state, a Reconcile's observed state, a Pool member's
// availability. TypeScript's repositories type such a field as the enum's
// literals; the Go and Rust types and repositories type it as the enum,
// named as the use's operations name it (OrderStatusState,
// SandboxObservedState, AccountPoolAvailability). A field whose narrowing
// is an enum written in place (Payments' state) has no name and is left
// out, as is a list. nil when no table composes behaviors; reg declares the
// behaviors.
func FieldEnums(schema *ir.Schema, reg *registry.Registry) (map[string]map[string]Enum, error) {
	if schema == nil || reg == nil {
		return nil, nil
	}
	layout, err := behaviorlayout.Of(schema, reg)
	if err != nil || layout == nil {
		return nil, err
	}
	out := map[string]map[string]Enum{}
	for _, name := range SortedKeys(layout.Types) {
		table := layout.Types[name]
		td := schema.Types[name]
		if td == nil {
			continue
		}
		for _, use := range table.Uses {
			var ref ir.BehaviorRef
			for _, each := range td.TableBehaviors() {
				if each.UseID() == use.ID {
					ref = each
				}
			}
			declaration, ok := reg.Behavior(use.Behavior)
			if !ok {
				return nil, fmt.Errorf("table %s: use %s: behavior %s is not registered", name, use.ID, use.Behavior)
			}
			member := use.Member
			if member == "" {
				member = use.ID
			}
			base := name + MemberName(member)
			var narrowed Narrowing
			narrowedOnce := false
			for _, field := range use.Fields {
				if field.Type != "string" || field.List {
					continue
				}
				if !narrowedOnce {
					if narrowed, err = Narrow(declaration, ref.Config, Target{Schema: schema.Name, Base: base, Document: schema, Instance: td}); err != nil {
						return nil, fmt.Errorf("table %s: use %s: behavior %s: %w", name, use.ID, use.Behavior, err)
					}
					narrowedOnce = true
				}
				shape, ok := narrowed.Fields[field.Name]
				if !ok {
					continue
				}
				node, _ := shape.Schema.(map[string]any)
				aliasName, _ := node[RefKey].(string)
				if aliasName == "" {
					continue
				}
				enum, ok := aliasEnum(narrowed.Aliases, aliasName, base, name, member, use.Anchor != "")
				if !ok {
					continue
				}
				if out[name] == nil {
					out[name] = map[string]Enum{}
				}
				out[name][field.Field] = enum
			}
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// aliasEnum is the enum of strings the alias name of a use's narrowing is,
// its doc naming the field (Order's status) or the table (Account's) as
// the use's operations' types do; false for an alias that is no such enum.
func aliasEnum(aliases []Alias, name, base, typeName, member string, anchored bool) (Enum, bool) {
	for _, alias := range aliases {
		if alias.Name != name {
			continue
		}
		node, _ := alias.Schema.(map[string]any)
		values, _ := node["enum"].([]any)
		strs, ok := stringValues(values)
		if !ok || len(strs) == 0 {
			return Enum{}, false
		}
		named := typeName + "'s " + member
		if !anchored {
			named = typeName + "'s"
		}
		doc := strings.ReplaceAll(alias.Doc, An(base)+"'s", named)
		enum := Enum{Name: name, Doc: name + " is " + lowerFirst(doc)}
		seen := map[string]bool{}
		for _, value := range strs {
			member := MemberName(value)
			if seen[member] {
				return Enum{}, false
			}
			seen[member] = true
			enum.Members = append(enum.Members, EnumMember{Name: member, Value: value})
		}
		return enum, true
	}
	return Enum{}, false
}
