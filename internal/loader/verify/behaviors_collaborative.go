package verify

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

const collaborativeBehavior = "Collaborative"

// checkCollaborativeConfig holds a table's Collaborative config to the rules
// of #697: every named field must be an eligible collaborative own field
// (text, a @jsonField object, a map, Generic.JSON, or a list), and never a
// field governed by rules about moves or identity (@stateMachine, @fenced
// counter, behavior-owned field, key, relation, Constants field, or
// secret/encrypted field).
func checkCollaborativeConfig(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, r *Result) {
	var config struct {
		Fields []string `json:"fields"`
	}
	if len(ref.Config) == 0 || json.Unmarshal(ref.Config, &config) != nil {
		return
	}
	if why := collaborativeProblem(schema, td, config.Fields); why != "" {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, why)
	}
}

func collaborativeProblem(schema *ir.Schema, td *ir.TypeDef, fields []string) string {
	kept := constantsFields(td)
	secret := secretFields(td)
	relKeyColumns := map[string]string{}
	for _, fd := range td.Fields {
		if fd != nil && !fd.Owned() && sqlutil.IsTableRelation(schema, fd) && !fd.TypeRef.IsArray {
			relKeyColumns[fd.Name+"Id"] = fd.Name
		}
	}
	for _, name := range fields {
		if relName, ok := relKeyColumns[name]; ok {
			return fmt.Sprintf("fields: %s is the foreign key of relation %s, which cannot be collaborative", name, relName)
		}
		fd := sqlutil.FieldNamed(td, name)
		if fd == nil {
			return fmt.Sprintf("fields: %s has no field %s", td.Name, name)
		}
		if fd.Key {
			return fmt.Sprintf("fields: %s is a primary key, which cannot be collaborative", name)
		}
		if fd.Owned() {
			return fmt.Sprintf("fields: %s is owned by a behavior, which cannot be collaborative", name)
		}
		if sqlutil.IsTableRelation(schema, fd) {
			return fmt.Sprintf("fields: %s is a relation, which cannot be collaborative", name)
		}
		if td.StateMachineOf(name) != nil {
			return fmt.Sprintf("fields: %s is governed by @stateMachine, which cannot be collaborative", name)
		}
		if td.FenceOf(name) != nil {
			return fmt.Sprintf("fields: %s is a @fenced counter, which cannot be collaborative", name)
		}
		if slices.Contains(kept, name) {
			return fmt.Sprintf("fields: %s is kept by Constants, which cannot be collaborative", name)
		}
		if secret[name] {
			return fmt.Sprintf("fields: %s is secret, which cannot be collaborative", name)
		}
		if fd.Encrypted {
			return fmt.Sprintf("fields: %s is encrypted, which cannot be collaborative", name)
		}
		if behaviorlayout.CollaborativeFieldKind(schema, fd) == "" {
			return fmt.Sprintf("fields: %s (type %s) is not an eligible collaborative field; collaborative fields must be text, a @jsonField object, a map, Generic.JSON, or a list", name, fd.TypeRef.Name)
		}
		if pattern := unrunPattern(behaviorlayout.CollaborativeOutput(schema, td, name)); pattern != "" {
			return fmt.Sprintf("fields: %s (type %s) has the pattern %q, which the behaviors' core cannot run, so a merged draft of it would never commit; the core runs %s", name, fd.TypeRef.Name, pattern, corePatternSubset)
		}
	}
	return ""
}

// unrunPattern is the first pattern of a Collaborative field's JSON Schema,
// the one the core holds a merged draft to (behaviorlayout.CollaborativeOutput:
// its scalar's pattern or its Validate one, and those of a @jsonField's
// fields), that the core does not run (#1168); "" when it runs every one.
func unrunPattern(raw json.RawMessage) string {
	var node any
	if len(raw) == 0 || json.Unmarshal(raw, &node) != nil {
		return ""
	}
	return unrunPatternIn(node)
}

func unrunPatternIn(node any) string {
	switch node := node.(type) {
	case map[string]any:
		if pattern, ok := node["pattern"].(string); ok && !corePatternRuns(pattern) {
			return pattern
		}
		keys := make([]string, 0, len(node))
		for key := range node {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			if found := unrunPatternIn(node[key]); found != "" {
				return found
			}
		}
	case []any:
		for _, item := range node {
			if found := unrunPatternIn(item); found != "" {
				return found
			}
		}
	}
	return ""
}
