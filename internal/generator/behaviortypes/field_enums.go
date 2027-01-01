package behaviortypes

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// FieldEnums are the owned fields of schema's tables that their use's
// narrowing types as an enum of strings, by type and then field (D104): a
// Workflow's state, a Reconcile's observed state, a Pool member's
// availability, Payments' and Holds' state. TypeScript's repositories type
// such a field as the enum's literals; the Go and Rust types and
// repositories type it as the enum, named as the use's operations name it
// (OrderStatusState, SandboxObservedState, AccountPoolAvailability). An
// enum the narrowing writes in place, which no operation names, is named
// for the use's base and the field (OrderPaymentsState,
// CheckoutHoldsState). A list is left out. nil when no table composes
// behaviors; reg declares the behaviors.
func FieldEnums(schema *ir.Schema, reg *registry.Registry) (map[string]map[string]Enum, error) {
	if schema == nil || reg == nil {
		return nil, nil
	}
	layout, err := behaviorlayout.Of(schema, reg)
	if err != nil {
		return nil, err
	}
	return FieldEnumsOf(schema, reg, layout)
}

// FieldEnumsOf is [FieldEnums] using the layout of this generator pass.
func FieldEnumsOf(schema *ir.Schema, reg *registry.Registry, layout *behaviorlayout.Layout) (map[string]map[string]Enum, error) {
	if layout == nil {
		return nil, nil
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
					var err error
					if narrowed, err = Narrow(declaration, ref.Config, Target{Schema: schema.Name, Base: base, Document: schema, Instance: td, SpecFields: layout.SpecFields}); err != nil {
						return nil, fmt.Errorf("table %s: use %s: behavior %s: %w", name, use.ID, use.Behavior, err)
					}
					narrowedOnce = true
				}
				shape, ok := narrowed.Fields[field.Name]
				if !ok {
					continue
				}
				node, _ := shape.Schema.(map[string]any)
				var enum Enum
				if aliasName, _ := node[RefKey].(string); aliasName != "" {
					if enum, ok = aliasEnum(narrowed.Aliases, aliasName, base, name, member, use.Anchor != ""); !ok {
						continue
					}
				} else if enum, ok = inPlaceEnum(node, base+MemberName(field.Name), field.Name, name, member, use.Behavior, use.Anchor != ""); !ok {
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

// FieldEnumNames are the names of FieldEnums' enums, by type and then
// field.
func FieldEnumNames(schema *ir.Schema, reg *registry.Registry) (map[string]map[string]string, error) {
	enums, err := FieldEnums(schema, reg)
	if err != nil || len(enums) == 0 {
		return nil, err
	}
	names := make(map[string]map[string]string, len(enums))
	for typeName, fields := range enums {
		names[typeName] = make(map[string]string, len(fields))
		for field, enum := range fields {
			names[typeName][field] = enum.Name
		}
	}
	return names, nil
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
		enum := Enum{Name: name, Doc: name + " is " + codegen.LowerFirst(doc)}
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

// inPlaceEnum is the enum of strings node writes in place, named name: its
// doc names the field of the use (a state of Order's Payments, a state of
// Order's payment Payments for a use anchored on payment); false for a
// node that is no such enum.
func inPlaceEnum(node map[string]any, name, field, typeName, member, behavior string, anchored bool) (Enum, bool) {
	values, _ := node["enum"].([]any)
	strs, ok := stringValues(values)
	if !ok {
		return Enum{}, false
	}
	owner := typeName + "'s " + behavior
	if anchored {
		owner = typeName + "'s " + member + " " + behavior
	}
	enum := Enum{Name: name, Doc: fmt.Sprintf("%s is %s of %s.", name, An(field), owner)}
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
