package behaviorfields

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// relationKeyMembers are the members of a table's behavior configs that
// read a value of a field of the row (#1129): the members
// @superschematic/db types FieldOf<T>, by behavior. A path's segments are
// member names, "*" for each member of an object (a seat, a gate, a meter,
// a state), "[]" for each element of a list, and "{}", last, for each key
// of an object (Constants' oneWay).
var relationKeyMembers = map[string][]string{
	"Constants":     {"fields.[]", "oneWay.{}"},
	"StateRules":    {"states.*.required.[]", "states.*.frozen.[]", "states.*.by.[]"},
	"Approvals":     {"gates.*.resetOn.[]", "gates.*.pinOn.[]", "gates.*.excludeSubjectsIn.[]", "gates.*.when.[].field", "gates.*.requirementsFrom.in", "gates.*.floorFrom.in"},
	"Lease":         {"maxHoldField"},
	"Retries":       {"limitsField", "keyField"},
	"Presence":      {"principalField"},
	"Budget":        {"meters.*.limitField", "meters.*.reserveField"},
	"Seats":         {"seats.*.fromField"},
	"Pool":          {"order"},
	"Moderation":    {"authorField"},
	"Collaborative": {"fields.[]"},
}

// NameRelationKeys rewrites, in the configs of the uses each table of
// schema composes as a table, each member that reads a value of a field
// (relationKeyMembers) and names a to-one relation of the table by its
// name to the field that holds its key: lead to leadId for lead:
// Relation<Account> (#1129). A config reads the key, not the row it points
// at, and either form loads to the same IR. An audit field and a field a
// behavior owns are left as named, as a list of relations is: the checks
// read those by the name given. A config that does not decode is left
// alone for the checks to refuse.
func NameRelationKeys(schema *ir.Schema) {
	if schema == nil {
		return
	}
	for _, td := range schema.Types {
		if td == nil {
			continue
		}
		for i, ref := range td.Behaviors {
			if !ref.FieldAnchored() && !ref.Implements {
				continue
			}
			paths := relationKeyMembers[ref.Name]
			if len(paths) == 0 || len(ref.Config) == 0 {
				continue
			}
			// Rewriting needs a mutable tree of its own. Keep number literals
			// exact through the rewrite and leave any cached view read-only.
			dec := json.NewDecoder(bytes.NewReader(ref.Config))
			dec.UseNumber()
			var config any
			if dec.Decode(&config) != nil {
				continue
			}
			key := func(name string) (string, bool) { return relationKey(schema, td, name) }
			changed := false
			for _, path := range paths {
				if next, ok := rewriteAt(config, strings.Split(path, "."), key); ok {
					config, changed = next, true
				}
			}
			if !changed {
				continue
			}
			if out, err := json.Marshal(config); err == nil {
				td.Behaviors[i].Config = out
			}
		}
	}
}

// relationKey is the field that holds the key of td's to-one relation
// name, and true, or false when name is no such relation.
func relationKey(schema *ir.Schema, td *ir.TypeDef, name string) (string, bool) {
	fd := sqlutil.FieldNamed(td, name)
	if fd == nil || fd.Owned() || sqlutil.AuditField(name) || fd.TypeRef.IsArray || !sqlutil.IsTableRelation(schema, fd) {
		return "", false
	}
	return name + "Id", true
}

// rewriteAt rewrites, in value, the strings path reaches that key gives a
// key field of, and returns the new value and whether any changed.
func rewriteAt(value any, path []string, key func(string) (string, bool)) (any, bool) {
	if len(path) == 0 {
		name, ok := value.(string)
		if !ok {
			return value, false
		}
		if field, ok := key(name); ok {
			return field, true
		}
		return value, false
	}
	changed := false
	switch segment := path[0]; segment {
	case "[]":
		list, ok := value.([]any)
		if !ok {
			return value, false
		}
		for i := range list {
			if next, ok := rewriteAt(list[i], path[1:], key); ok {
				list[i] = next
				changed = true
			}
		}
	case "*":
		object, ok := value.(map[string]any)
		if !ok {
			return value, false
		}
		for member := range object {
			if next, ok := rewriteAt(object[member], path[1:], key); ok {
				object[member] = next
				changed = true
			}
		}
	case "{}":
		object, ok := value.(map[string]any)
		if !ok {
			return value, false
		}
		for _, name := range slices.Sorted(maps.Keys(object)) {
			member := object[name]
			field, ok := key(name)
			if !ok {
				continue
			}
			// A config that names the relation and its key both keeps
			// the key's entry; the checks see the one field.
			if _, taken := object[field]; !taken {
				object[field] = member
			}
			delete(object, name)
			changed = true
		}
	default:
		object, ok := value.(map[string]any)
		if !ok {
			return value, false
		}
		member, ok := object[segment]
		if !ok {
			return value, false
		}
		if next, ok := rewriteAt(member, path[1:], key); ok {
			object[segment] = next
			changed = true
		}
	}
	return value, changed
}
