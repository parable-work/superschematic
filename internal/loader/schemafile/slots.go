package schemafile

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// checkSlotNames rejects, by name, an "extensions" key that is not a
// registered extension or a "documents" key that is not a registered
// document, anywhere the decoded form carries such a slot, and a type's
// behavior entry that names no registered behavior or has a config its
// declaration rejects, and an index's expression beside its keys. The JSON
// Schema would reject the same payloads, but its message names a JSON
// pointer; this one names the key or behavior and where it sits.
func checkSlotNames(payload map[string]any, f form, reg *registry.Registry) error {
	switch f {
	case formDocument:
		if err := checkExtensionNames(payload, "the document", reg); err != nil {
			return err
		}
		if err := checkDocumentNames(payload, reg); err != nil {
			return err
		}
		if types, ok := payload["types"].(map[string]any); ok {
			for _, name := range slices.Sorted(maps.Keys(types)) {
				td, ok := types[name].(map[string]any)
				if !ok {
					continue
				}
				if err := checkTypeExtensionNames(td, fmt.Sprintf("type %q", name), reg); err != nil {
					return err
				}
				if err := checkBehaviorRefs(td, fmt.Sprintf("type %q", name), reg); err != nil {
					return err
				}
				if err := checkIndexExpressions(td, fmt.Sprintf("type %q", name)); err != nil {
					return err
				}
			}
		}
		if sets, ok := payload["operationSets"].([]any); ok {
			for _, raw := range sets {
				set, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if err := checkOperationSetExtensionNames(set, reg); err != nil {
					return err
				}
			}
		}
	case formType:
		name, _ := payload["name"].(string)
		if err := checkTypeExtensionNames(payload, fmt.Sprintf("type %q", name), reg); err != nil {
			return err
		}
		if err := checkBehaviorRefs(payload, fmt.Sprintf("type %q", name), reg); err != nil {
			return err
		}
		return checkIndexExpressions(payload, fmt.Sprintf("type %q", name))
	case formOperationSet:
		return checkOperationSetExtensionNames(payload, reg)
	}
	return nil
}

func checkTypeExtensionNames(td map[string]any, where string, reg *registry.Registry) error {
	if err := checkExtensionNames(td, where, reg); err != nil {
		return err
	}
	fields, _ := td["fields"].([]any)
	for _, raw := range fields {
		fd, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fname, _ := fd["name"].(string)
		if err := checkExtensionNames(fd, fmt.Sprintf("%s field %q", where, fname), reg); err != nil {
			return err
		}
	}
	return nil
}

func checkOperationSetExtensionNames(set map[string]any, reg *registry.Registry) error {
	name, _ := set["name"].(string)
	where := fmt.Sprintf("operation set %q", name)
	if err := checkExtensionNames(set, where, reg); err != nil {
		return err
	}
	ops, _ := set["operations"].([]any)
	for _, raw := range ops {
		op, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		oname, _ := op["name"].(string)
		if err := checkExtensionNames(op, fmt.Sprintf("%s operation %q", where, oname), reg); err != nil {
			return err
		}
	}
	return nil
}

func checkExtensionNames(node map[string]any, where string, reg *registry.Registry) error {
	exts, ok := node["extensions"].(map[string]any)
	if !ok {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(exts)) {
		if !slices.Contains(reg.Extensions(), name) {
			return unknownSlotName("extensions", name, where, reg.Extensions())
		}
	}
	return nil
}

func checkDocumentNames(payload map[string]any, reg *registry.Registry) error {
	docs, ok := payload["documents"].(map[string]any)
	if !ok {
		return nil
	}
	registered := make([]string, 0, len(reg.Documents()))
	for _, spec := range reg.Documents() {
		registered = append(registered, spec.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		if !slices.Contains(registered, name) {
			return unknownSlotName("documents", name, "the document", registered)
		}
	}
	return nil
}

// checkBehaviorRefs checks each entry of a type's "behaviors" list against
// the registry: the name is a registered behavior and the config passes
// its declaration's config schema. Entries whose shape is wrong are left to
// the JSON Schema.
func checkBehaviorRefs(td map[string]any, where string, reg *registry.Registry) error {
	refs, _ := td["behaviors"].([]any)
	for _, raw := range refs {
		ref, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, ok := ref["name"].(string)
		if !ok {
			continue
		}
		behavior, ok := reg.Behavior(name)
		if replacement, folded := registry.FoldedBehavior(name); !ok && folded {
			// No registry declares a behavior D103 folds into a schema
			// feature (D103, #587): say what replaces it, as the
			// verification pass does.
			return fmt.Errorf("%s composes %s, which is no longer a behavior (D103): %s", where, name, replacement)
		}
		if !ok {
			known := "none are registered"
			if names := reg.BehaviorNames(); len(names) > 0 {
				known = "registered: " + strings.Join(names, ", ")
			}
			return fmt.Errorf("behavior %q on %s is not a registered behavior (%s)", name, where, known)
		}
		var config json.RawMessage
		if value, present := ref["config"]; present {
			encoded, err := json.Marshal(value)
			if err != nil {
				return fmt.Errorf("%s: behavior %s config: %w", where, name, err)
			}
			config = encoded
		}
		if name == ir.WorkflowBehavior && len(config) > 0 && workflowAllowsTransitionLists(ref) {
			expanded, err := ir.ExpandTransitionLists(config)
			if err != nil {
				return fmt.Errorf("%s: behavior %s config: %w", where, name, err)
			}
			config = expanded
		}
		if err := behavior.ValidateConfig(config); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
	}
	return nil
}

// checkIndexExpressions refuses an expression that is a member of one of a
// type's indexes, which it was before it became one of the keys, and says
// which key replaces it. Entries whose shape is wrong are left to the JSON
// Schema.
func checkIndexExpressions(td map[string]any, where string) error {
	indexes, _ := td["indexes"].([]any)
	for _, raw := range indexes {
		index, _ := raw.(map[string]any)
		expression, ok := index["expression"].(string)
		if !ok {
			continue
		}
		var fields []string
		keys, _ := index["keys"].([]any)
		for _, key := range keys {
			if field, ok := key.(string); ok {
				fields = append(fields, field)
			}
		}
		return fmt.Errorf("%s: an index has no member expression: %s", where, sqlutil.ExpressionKeyInstead(fields, expression, true))
	}
	return nil
}

// workflowAllowsTransitionLists reports whether ref names a field-anchored or
// table-implemented Workflow use (D103, D109), which may write transitions
// with from/to state lists. General @behavior uses stay on the plain schema.
func workflowAllowsTransitionLists(ref map[string]any) bool {
	if field, ok := ref["field"].(string); ok && field != "" {
		return true
	}
	if implements, ok := ref["implements"].(bool); ok && implements {
		return true
	}
	return false
}

func unknownSlotName(slot, name, where string, registered []string) error {
	known := "none are registered"
	if len(registered) > 0 {
		known = "registered: " + strings.Join(registered, ", ")
	}
	return fmt.Errorf("%s key %q on %s is not a registered %s (%s)", slot, name, where, strings.TrimSuffix(slot, "s"), known)
}

// applyExtensionDecorators runs each extension decorator named under a
// node's "extensions" through the registry, exactly as the TypeScript
// frontend does for @decorator syntax: the key is the decorator name, the
// value its single argument (or true for an argument-less decorator). The
// value is already in the IR slot; Apply validates it and may set derived
// data beside it.
func applyExtensionDecorators(node registry.Node, exts map[string]json.RawMessage, target registry.DecoratorTarget, kind ir.SchemaKind, where, owner string, reg *registry.Registry) []error {
	var errs []error
	for _, ext := range slices.Sorted(maps.Keys(exts)) {
		var decorators map[string]json.RawMessage
		if err := json.Unmarshal(exts[ext], &decorators); err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: extension %q: %w", owner, where, ext, err))
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(decorators)) {
			spec, ok := reg.Decorator(name, target)
			if !ok || spec.Extension != ext {
				errs = append(errs, fmt.Errorf("%s: %s: extension %q has no decorator %q for %s", owner, where, ext, name, target))
				continue
			}
			if !spec.AllowsKind(string(kind)) {
				errs = append(errs, fmt.Errorf("%s: %s: %s", owner, where, spec.KindError(string(kind))))
				continue
			}
			var args []any
			if spec.Args != nil {
				var value any
				if err := json.Unmarshal(decorators[name], &value); err != nil {
					errs = append(errs, fmt.Errorf("%s: %s: extension %q decorator %q: %w", owner, where, ext, name, err))
					continue
				}
				args = []any{value}
			}
			if err := spec.ValidateArgs(args); err != nil {
				errs = append(errs, fmt.Errorf("%s: %s: %w", owner, where, err))
				continue
			}
			if spec.Apply == nil {
				continue
			}
			if err := spec.Apply(node, args, registry.Site{File: owner}); err != nil {
				errs = append(errs, fmt.Errorf("%s: %s: @%s: %w", owner, where, name, err))
			}
		}
	}
	return errs
}
