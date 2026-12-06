package registry

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// ifcDecorators returns the information-flow control (IFC) classification
// decorators of @superschematic/db (#924): @classificationPolicy on an empty
// DB class declaring ordered confidentiality levels, and @classification on a
// DB table binding each row to a policy via a dynamic field or static level.
func ifcDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "classificationPolicy", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				policy, err := classificationPolicyOf(n.Type, args)
				if err != nil {
					return err
				}
				if existing := n.Schema.ClassificationPolicy(policy.Name); existing != nil {
					return fmt.Errorf("@classificationPolicy %q is already declared on %s", policy.Name, existing.ClassName)
				}
				if existing := n.Schema.ClassificationPolicy(policy.ClassName); existing != nil {
					return fmt.Errorf("@classificationPolicy class %s is declared twice", policy.ClassName)
				}
				n.Schema.ClassificationPolicies = append(n.Schema.ClassificationPolicies, policy)
				return nil
			},
		},
		{
			Name: "classification", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Classification != nil {
					return fmt.Errorf("a class takes one @classification")
				}
				def, err := classificationOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.Classification = def
				return nil
			},
		},
	}
}

// classificationPolicyOf reads @classificationPolicy({ name, levels }) on an
// empty abstract class.
func classificationPolicyOf(td *ir.TypeDef, args []any) (*ir.ClassificationPolicyDef, error) {
	const shape = "@classificationPolicy({ name, levels })"
	if len(td.Fields) > 0 {
		return nil, fmt.Errorf("@classificationPolicy class %s has fields; a policy class declares levels only and holds no columns", td.Name)
	}
	if td.Extends != "" || len(td.Implements) > 0 {
		return nil, fmt.Errorf("@classificationPolicy class %s extends or implements another class; leave the class empty", td.Name)
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@classificationPolicy on %s takes one options object: %s", td.Name, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@classificationPolicy on %s takes an options object: %s", td.Name, shape)
	}
	policy := &ir.ClassificationPolicyDef{
		ClassName: td.Name,
		Comment:   td.Comment,
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case "name":
			value, ok := obj[key].(string)
			if !ok || strings.TrimSpace(value) == "" {
				return nil, ArgErrorf(0, "@classificationPolicy on %s: name must be a non-empty string", td.Name)
			}
			policy.Name = value
		case "levels":
			list, ok := obj[key].([]any)
			if !ok || len(list) == 0 {
				return nil, ArgErrorf(0, "@classificationPolicy on %s: levels must be a non-empty list of strings", td.Name)
			}
			seen := map[string]bool{}
			for _, item := range list {
				lvl, ok := item.(string)
				if !ok || strings.TrimSpace(lvl) == "" {
					return nil, ArgErrorf(0, "@classificationPolicy on %s: every level must be a non-empty string", td.Name)
				}
				if seen[lvl] {
					return nil, ArgErrorf(0, "@classificationPolicy on %s: level %q is listed more than once", td.Name, lvl)
				}
				seen[lvl] = true
				policy.Levels = append(policy.Levels, lvl)
			}
		default:
			return nil, ArgErrorf(0, "@classificationPolicy on %s has no option %q; it takes name and levels", td.Name, key)
		}
	}
	if policy.Name == "" {
		return nil, ArgErrorf(0, "@classificationPolicy on %s requires name: %s", td.Name, shape)
	}
	if len(policy.Levels) == 0 {
		return nil, ArgErrorf(0, "@classificationPolicy on %s requires levels: %s", td.Name, shape)
	}
	return policy, nil
}

// classificationOf reads @classification<T>({ policy, field?, level?, monotonic?, overridePermission? }).
func classificationOf(typeName string, args []any) (*ir.ClassificationDef, error) {
	const shape = "@classification<T>({ policy, field? | level?, monotonic?, overridePermission? })"
	if len(args) != 1 {
		return nil, fmt.Errorf("@classification on %s takes one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@classification on %s takes an options object: %s", typeName, shape)
	}
	def := &ir.ClassificationDef{}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case "policy":
			policy, err := classOrName(obj[key])
			if err != nil {
				return nil, ArgErrorf(0, "@classification on %s: policy must be a @classificationPolicy class or policy name: %v", typeName, err)
			}
			def.Policy = policy
		case "field":
			value, ok := obj[key].(string)
			if !ok || strings.TrimSpace(value) == "" {
				return nil, ArgErrorf(0, "@classification on %s: field must be a non-empty string", typeName)
			}
			def.Field = value
		case "level":
			value, ok := obj[key].(string)
			if !ok || strings.TrimSpace(value) == "" {
				return nil, ArgErrorf(0, "@classification on %s: level must be a non-empty string", typeName)
			}
			def.Level = value
		case "monotonic":
			b, ok := obj[key].(bool)
			if !ok {
				return nil, ArgErrorf(0, "@classification on %s: monotonic must be true or false", typeName)
			}
			def.Monotonic = b
		case "overridePermission":
			value, ok := obj[key].(string)
			if !ok || strings.TrimSpace(value) == "" {
				return nil, ArgErrorf(0, "@classification on %s: overridePermission must be a non-empty string", typeName)
			}
			def.OverridePermission = value
		default:
			return nil, ArgErrorf(0, "@classification on %s has no option %q; it takes policy, field, level, monotonic and overridePermission", typeName, key)
		}
	}
	if def.Policy == "" {
		return nil, ArgErrorf(0, "@classification on %s requires policy: %s", typeName, shape)
	}
	if (def.Field == "") == (def.Level == "") {
		return nil, ArgErrorf(0, "@classification on %s requires exactly one of field or level: %s", typeName, shape)
	}
	if def.Monotonic && def.Field == "" {
		return nil, ArgErrorf(0, "@classification on %s: monotonic requires field (a static level cannot change at runtime)", typeName)
	}
	if def.OverridePermission != "" && !def.Monotonic {
		return nil, ArgErrorf(0, "@classification on %s: overridePermission requires monotonic: true", typeName)
	}
	return def, nil
}
