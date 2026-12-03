package verify

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// workflowNamed is a Workflow config's named (#817): the table of named
// states it binds to its states.
type workflowNamed struct {
	Field    string `json:"field"`
	Category string `json:"category"`
	Within   string `json:"within"`
	Order    string `json:"order"`
}

// workflowNamedProblem is why a Workflow config's named (#817) does not
// bind a table of named states to td, or "" when it does or names none,
// the first problem only: field is a to-one relation of td to a table of
// the schema, which is not required, since a transition to a category with
// no named state clears it, and restricts a delete (RESTRICT or NO ACTION),
// so a named state in use is not removed; category is a field of that
// table whose type is an enum, each of whose values is one of the
// Workflow's states, and which the table's Constants lists in fields, so a
// named state in use does not move to another category; within, when
// given, is a to-one relation of td and of the named table to one table,
// apart from field; and order, when given, is a field of the named table.
// The core's define holds field and within to td's relations too, in its
// words; the rest only the IR shows.
func workflowNamedProblem(schema *ir.Schema, td *ir.TypeDef, raw json.RawMessage) string {
	var config struct {
		States []string       `json:"states"`
		Named  *workflowNamed `json:"named"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &config) != nil || config.Named == nil {
		return ""
	}
	named := config.Named
	relation, problem := workflowNamedRelation(schema, td, "field", named.Field)
	if problem != "" {
		return problem
	}
	target := schema.Types[relation.TypeRef.Name]
	if relation.Required {
		return fmt.Sprintf("named.field names %s, a required relation: a transition to a category with no named state clears it, so it is Nullable<Relation<%s, ...>> (#817)", named.Field, target.Name)
	}
	if onDelete := relationOnDelete(relation); onDelete != "RESTRICT" && onDelete != "NO ACTION" {
		return fmt.Sprintf("named.field names %s, whose onDelete is %s: a named state a row is in is not deleted, so the relation restricts a delete, Relation<%s, { onDelete: \"RESTRICT\" }> (#817)", named.Field, onDelete, target.Name)
	}
	category := sqlutil.FieldNamed(target, named.Category)
	if category == nil || sqlutil.IsTableRelation(schema, category) {
		return fmt.Sprintf("named.category names %q, which is not a field of %s (its fields: %s)", named.Category, target.Name, fieldNames(target))
	}
	enum := schema.Enums[category.TypeRef.Name]
	if enum == nil || category.TypeRef.IsArray || category.TypeRef.IsMap {
		return fmt.Sprintf("named.category names %s.%s, a %s field: its type is an enum whose values are the Workflow's states (%s) (#817)", target.Name, named.Category, category.TypeRef.Name, strings.Join(config.States, ", "))
	}
	for _, value := range enum.Values {
		if !slices.Contains(config.States, value.Serialized()) {
			return fmt.Sprintf("named.category names %s.%s, whose value %q is not one of the Workflow's states (%s) (#817)", target.Name, named.Category, value.Serialized(), strings.Join(config.States, ", "))
		}
	}
	if frozen, _ := childConstants(target); !slices.Contains(frozen, named.Category) {
		return fmt.Sprintf("named.category names %s.%s, which %s's Constants does not list in fields: a named state in use moves to another category with no transition; freeze it, implements Constants<{ fields: [%q] }> (#817)", target.Name, named.Category, target.Name, named.Category)
	}
	if named.Within != "" {
		within, problem := workflowNamedRelation(schema, td, "within", named.Within)
		if problem != "" {
			return problem
		}
		if within.Name == relation.Name {
			return fmt.Sprintf("named.within names %q, the relation named.field names: a named state's parent is another relation", named.Within)
		}
		theirs := sqlutil.FieldNamed(target, named.Within)
		if theirs == nil || !sqlutil.IsTableRelation(schema, theirs) || theirs.TypeRef.IsArray || theirs.TypeRef.Name != within.TypeRef.Name {
			return fmt.Sprintf("named.within names %s, a relation of %s to %s, and %s has no to-one relation %s to %s: a row takes a named state of its own parent alone (#817)", named.Within, td.Name, within.TypeRef.Name, target.Name, named.Within, within.TypeRef.Name)
		}
	}
	if named.Order != "" {
		if order := sqlutil.FieldNamed(target, named.Order); order == nil || sqlutil.IsTableRelation(schema, order) || order.TypeRef.IsArray || order.TypeRef.IsMap {
			return fmt.Sprintf("named.order names %q, which is not a field of %s that holds one value (its fields: %s)", named.Order, target.Name, fieldNames(target))
		}
	}
	return ""
}

// workflowNamedRelation is the to-one relation of td a member of named
// names, by its name, or the reason it names none.
func workflowNamedRelation(schema *ir.Schema, td *ir.TypeDef, member, name string) (*ir.FieldDef, string) {
	fd := sqlutil.FieldNamed(td, name)
	if fd == nil || !sqlutil.IsTableRelation(schema, fd) || fd.TypeRef.IsArray {
		var relations []string
		for _, f := range td.Fields {
			if f != nil && sqlutil.IsTableRelation(schema, f) && !f.TypeRef.IsArray {
				relations = append(relations, f.Name)
			}
		}
		known := "none"
		if len(relations) > 0 {
			known = strings.Join(relations, ", ")
		}
		return nil, fmt.Sprintf("named.%s names %q, which is not a to-one relation of %s (its relations: %s)", member, name, td.Name, known)
	}
	return fd, ""
}

// relationOnDelete is a relation's ON DELETE action, CASCADE when it names
// none.
func relationOnDelete(fd *ir.FieldDef) string {
	if fd.Relation != nil && fd.Relation.OnDelete != "" {
		return fd.Relation.OnDelete
	}
	return "CASCADE"
}

// fieldNames lists td's fields for a reason, "none" for none.
func fieldNames(td *ir.TypeDef) string {
	var names []string
	for _, f := range td.Fields {
		if f != nil {
			names = append(names, f.Name)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// workflowNamedOf is the field of td whose Workflow binds its named states
// through the to-one relation relation (#817), or "" when none does.
func workflowNamedOf(td *ir.TypeDef, relation string) string {
	if td == nil {
		return ""
	}
	for _, ref := range td.FieldBehaviors() {
		if ref.Name != ir.WorkflowBehavior || len(ref.Config) == 0 {
			continue
		}
		var config struct {
			Named *workflowNamed `json:"named"`
		}
		if json.Unmarshal(ref.Config, &config) == nil && config.Named != nil && config.Named.Field == relation {
			return ref.Field
		}
	}
	return ""
}
