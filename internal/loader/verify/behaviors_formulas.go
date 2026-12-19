package verify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// formulasBehavior is the name of the core's Formulas (#1312), which a
// table implements.
const formulasBehavior = "Formulas"

// checkFormulasConfig holds the config of a Formulas use the table td
// implements to the table (#1312, #1313, #1315), each problem `type <T>:
// behavior Formulas config: <reason>` and the first reported, in the
// core's words and order (superschematic_rules_behaviors::formulas): each
// set with a name no own field has, folded or handed as fields; each
// formula field, in the config's order, an own field of the table that no
// behavior anchors, Constants does not keep and the table does not
// require, with a function's name or its source (#1314), never both, each
// input an own field of the table other than the field itself, a set, or a
// path whose first relation is the table's; every set read; and no fields
// that read one another in a circle. What only the IR shows is the
// build's: an input that is Secret<T>, which pending would answer, and a
// secret is in no operation's result; what a path and a set read of
// another table; and a circle of formulas through other tables. A config
// the configSchema refuses is reported by checkTypeBehaviors and left
// alone here.
func checkFormulasConfig(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, r *Result) {
	config, ok := readFormulas(ref.Config)
	if !ok {
		return
	}
	if why := formulasProblem(schema, td, config); why != "" {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, why)
	}
}

// formulasConfig is a Formulas config as the build reads it: its formula
// fields and its sets, each in the order the config writes them.
type formulasConfig struct {
	names    []string
	from     [][]string
	given    map[string]formulaGiven
	setNames []string
	sets     []formulaSet
}

// formulaGiven is what a formula field gives of its function: its name, or
// its source (#1314).
type formulaGiven struct {
	Function *string `json:"function"`
	Source   *string `json:"source"`
}

// formulaSet is one set of a Formulas config (#1315): the table whose rows
// point here and its link, what its rows hold, and its fold of a field or
// the fields it hands of each row.
type formulaSet struct {
	Schema string                     `json:"schema"`
	Link   string                     `json:"link"`
	Where  map[string]json.RawMessage `json:"where"`
	Fold   *string                    `json:"fold"`
	Field  *string                    `json:"field"`
	Fields []string                   `json:"fields"`
}

// reads are the fields of its table a set reads of each row: the field it
// folds, the fields it hands and the fields its where holds, each once.
func (s formulaSet) reads() []string {
	var out []string
	if s.Field != nil {
		out = append(out, *s.Field)
	}
	for _, field := range s.Fields {
		if !slices.Contains(out, field) {
			out = append(out, field)
		}
	}
	for _, field := range sortedKeys(s.Where) {
		if !slices.Contains(out, field) {
			out = append(out, field)
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// readFormulas reads a Formulas config; false for one that does not read,
// which the configSchema's check reports.
func readFormulas(raw json.RawMessage) (formulasConfig, bool) {
	var config formulasConfig
	var members struct {
		Fields json.RawMessage `json:"fields"`
		Sets   json.RawMessage `json:"sets"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &members) != nil {
		return config, false
	}
	names, fields, err := orderedDerived(members.Fields)
	if err != nil || json.Unmarshal(members.Fields, &config.given) != nil {
		return config, false
	}
	config.names = names
	config.from = make([][]string, len(fields))
	for i, field := range fields {
		config.from[i] = field.From
	}
	if len(members.Sets) == 0 {
		return config, true
	}
	dec := json.NewDecoder(bytes.NewReader(members.Sets))
	if _, err := dec.Token(); err != nil {
		return config, false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return config, false
		}
		name, _ := key.(string)
		var set formulaSet
		if dec.Decode(&set) != nil {
			return config, false
		}
		config.setNames = append(config.setNames, name)
		config.sets = append(config.sets, set)
	}
	return config, true
}

// formulasOf is the Formulas config of a table, when it implements one
// that reads.
func formulasOf(td *ir.TypeDef) (formulasConfig, bool) {
	if td == nil {
		return formulasConfig{}, false
	}
	for _, ref := range td.TableBehaviors() {
		if ref.Name == formulasBehavior && !ref.FieldAnchored() {
			return readFormulas(ref.Config)
		}
	}
	return formulasConfig{}, false
}

// formulasProblem is the first problem of a table's Formulas config, or "".
func formulasProblem(schema *ir.Schema, td *ir.TypeDef, config formulasConfig) string {
	own := specFieldNames(schema, td)
	kept := constantsFields(td)
	names, from, given := config.names, config.from, config.given
	for i, name := range config.setNames {
		if why := formulaSetShape(td, own, name, config.sets[i]); why != "" {
			return why
		}
	}
	// The formula fields of the table a path reads on another of its rows,
	// by the field that reads them: the circle check's alone.
	across := make([][]string, len(names))
	for i, name := range names {
		if !slices.Contains(own, name) {
			return fmt.Sprintf("fields: %s has no field %s", td.Name, name)
		}
		for _, anchored := range td.FieldBehaviors() {
			if anchored.Field == name {
				return fmt.Sprintf("fields: %s is %s's field, which only its operations change", name, anchored.Name)
			}
		}
		if slices.Contains(kept, name) {
			return fmt.Sprintf("fields: %s is a field Constants keeps, which no function may write after the create", name)
		}
		for _, fd := range td.Fields {
			if fd != nil && !fd.Owned() && fd.Name == name && fd.Required {
				return fmt.Sprintf("fields: %s is required, and a formula's field holds no value until its function is settled", name)
			}
		}
		switch one := given[name]; {
		case one.Function == nil && one.Source == nil:
			return fmt.Sprintf("fields: %s names no function and gives no source", name)
		case one.Function != nil && one.Source != nil:
			return fmt.Sprintf("fields: %s names a function and gives a source: a formula has one or the other", name)
		}
		for _, input := range from[i] {
			switch {
			case strings.Contains(input, "."):
				formula, why := formulaPathOnType(schema, td, own, names, name, input)
				if why != "" {
					return why
				}
				if formula != "" {
					across[i] = append(across[i], formula)
				}
			case input == name:
				return fmt.Sprintf("fields: %s reads itself", name)
			case slices.Contains(config.setNames, input):
			case !slices.Contains(own, input):
				return fmt.Sprintf("fields: %s reads %s, which %s does not have", name, input, td.Name)
			}
		}
	}
	for _, set := range config.setNames {
		read := false
		for _, inputs := range from {
			read = read || slices.Contains(inputs, set)
		}
		if !read {
			return fmt.Sprintf("sets: %s is read by no formula", set)
		}
	}
	withAcross := make([][]string, len(from))
	for i := range from {
		withAcross[i] = append(slices.Clone(from[i]), across[i]...)
	}
	if why := formulasCircle(names, withAcross); why != "" {
		return why
	}
	if why := formulasCircle(names, from); why != "" {
		return why
	}
	secret := secretFields(td)
	for i, name := range names {
		for _, input := range from[i] {
			if secret[input] {
				return fmt.Sprintf("fields: %s reads %s, which is secret: a secret is in no operation's result", name, input)
			}
		}
	}
	for i, name := range names {
		for _, input := range from[i] {
			if !strings.Contains(input, ".") {
				continue
			}
			if why := formulaPathProblem(schema, td, name, input); why != "" {
				return why
			}
		}
	}
	for i, name := range config.setNames {
		if why := formulaSetProblem(schema, td, name, config.sets[i]); why != "" {
			return why
		}
	}
	return formulasAcrossTables(schema, td, config)
}

// formulaSetShape is what the core's define check refuses of a set: a name
// an own field has, and a fold and fields that do not go together.
func formulaSetShape(td *ir.TypeDef, own []string, name string, set formulaSet) string {
	const oneOrOther = "a set is folded to one number or handed as the fields it names of each row"
	if slices.Contains(own, name) {
		return fmt.Sprintf("sets: %s is a field of %s too, and an input's name is one or the other", name, td.Name)
	}
	switch {
	case set.Fold == nil && set.Field == nil && len(set.Fields) == 0:
		return fmt.Sprintf("sets: %s gives no fold and no fields: %s", name, oneOrOther)
	case set.Fold == nil && set.Field != nil:
		return fmt.Sprintf("sets: %s names the field %s and no fold to take of it", name, *set.Field)
	case set.Fold != nil && len(set.Fields) > 0:
		return fmt.Sprintf("sets: %s gives a fold and fields: %s", name, oneOrOther)
	case set.Fold != nil && *set.Fold == "count" && set.Field != nil:
		return fmt.Sprintf("sets: %s counts its rows, and names the field %s, which a count does not read", name, *set.Field)
	case set.Fold != nil && *set.Fold != "count" && set.Field == nil:
		return fmt.Sprintf("sets: %s takes the %s of no field", name, *set.Fold)
	}
	return ""
}

// formulaPathOnType is what the core's define check refuses of a path: a
// segment that is empty, a first relation that is not the table's, and,
// while the relations stay on the table, a relation or a field it lacks and
// the reading field itself. It gives the field the path ends at when that
// is a formula of the table, for the circle check.
func formulaPathOnType(schema *ir.Schema, td *ir.TypeDef, own, names []string, name, input string) (string, string) {
	segments := strings.Split(input, ".")
	if slices.Contains(segments, "") {
		return "", fmt.Sprintf("fields: %s reads %s, which is no path of to-one relations to a field", name, input)
	}
	relations, leaf := segments[:len(segments)-1], segments[len(segments)-1]
	at := td.Name
	for _, hop := range relations {
		if at != td.Name {
			break
		}
		target, listed := toOneTarget(schema, td, hop)
		if target == "" {
			return "", fmt.Sprintf("fields: %s reads %s: %s is not a to-one relation of %s (its relations: %s)", name, input, hop, td.Name, listed)
		}
		at = target
	}
	if at != td.Name {
		return "", ""
	}
	switch {
	case leaf == name:
		return "", fmt.Sprintf("fields: %s reads %s, which is the field itself on another %s", name, input, td.Name)
	case !slices.Contains(own, leaf):
		return "", fmt.Sprintf("fields: %s reads %s: %s has no field %s", name, input, td.Name, leaf)
	case slices.Contains(names, leaf):
		return leaf, ""
	}
	return "", ""
}

// toOneTarget is the table a to-one relation of td points at, by the
// relation's name, or "" with td's to-one relations listed.
func toOneTarget(schema *ir.Schema, td *ir.TypeDef, relation string) (string, string) {
	var names []string
	target := ""
	for _, fd := range toOneRelations(schema, td) {
		names = append(names, fd.Name)
		if fd.Name == relation {
			target = fd.TypeRef.Name
		}
	}
	if len(names) == 0 {
		return target, "none"
	}
	return target, strings.Join(names, ", ")
}

// formulaPathEnd follows a path from td to the table it ends at and the
// field it reads there; a nil table for a path that does not reach one.
func formulaPathEnd(schema *ir.Schema, td *ir.TypeDef, input string) (*ir.TypeDef, string) {
	segments := strings.Split(input, ".")
	at := td
	for _, hop := range segments[:len(segments)-1] {
		target, _ := toOneTarget(schema, at, hop)
		if at = schema.Types[target]; target == "" || at == nil {
			return nil, ""
		}
	}
	return at, segments[len(segments)-1]
}

// formulaPathProblem is what only the build sees of a path: each relation
// after the first a to-one relation of the table the one before reaches,
// and its field one of the last table, not secret and neither a list nor a
// map.
func formulaPathProblem(schema *ir.Schema, td *ir.TypeDef, name, input string) string {
	segments := strings.Split(input, ".")
	at := td
	for _, hop := range segments[:len(segments)-1] {
		target, listed := toOneTarget(schema, at, hop)
		if target == "" {
			return fmt.Sprintf("fields: %s reads %s: %s is not a to-one relation of %s (its relations: %s)", name, input, hop, at.Name, listed)
		}
		next := schema.Types[target]
		if next == nil || next.Role != ir.RoleDBTable {
			return fmt.Sprintf("fields: %s reads %s: %s is not a table of %s", name, input, target, schema.Name)
		}
		at = next
	}
	leaf := segments[len(segments)-1]
	if !slices.Contains(specFieldNames(schema, at), leaf) {
		return fmt.Sprintf("fields: %s reads %s: %s has no field %s", name, input, at.Name, leaf)
	}
	if secretFields(at)[leaf] {
		return fmt.Sprintf("fields: %s reads %s, which is secret: a secret is in no operation's result", name, input)
	}
	return ""
}

// formulaSetProblem is what only the build sees of a set: its table one of
// the database that composes a behavior, as a rollup's does, its link that
// table's to-one relation to td, and each
// field it reads one of that table, not secret: a number or an integer for
// a sum, a min and a max, and a string, a number or a boolean for a where,
// whose gt, gte, lt and lte take a number or a string field and an operand
// of its kind.
func formulaSetProblem(schema *ir.Schema, td *ir.TypeDef, name string, set formulaSet) string {
	linking := schema.Types[set.Schema]
	if linking == nil || linking.Role != ir.RoleDBTable || linking.JsonField {
		return fmt.Sprintf("sets: %s: %s is not a table of %s", name, set.Schema, schema.Name)
	}
	link := fieldNamedIn(linking, set.Link)
	if link == nil || link.Owned() || !sqlutil.IsTableRelation(schema, link) || link.TypeRef.IsArray || link.TypeRef.Name != td.Name {
		var pointing []string
		for _, fd := range toOneRelations(schema, linking) {
			if fd.TypeRef.Name == td.Name {
				pointing = append(pointing, fd.Name)
			}
		}
		known := "none"
		if len(pointing) > 0 {
			known = strings.Join(pointing, ", ")
		}
		return fmt.Sprintf("sets: %s: %s has no to-one relation %s to %s (its relations to %s: %s)", name, set.Schema, set.Link, td.Name, td.Name, known)
	}
	if len(linking.TableBehaviors()) == 0 {
		return fmt.Sprintf("sets: %s: %s composes no behavior, so the behaviors' core holds none of its rows and no worker runs its change queue: a set reads a table that composes one (D103)", name, set.Schema)
	}
	secret := secretFields(linking)
	for _, field := range set.reads() {
		column := rollupColumn(schema, linking, field)
		if column == nil {
			return fmt.Sprintf("sets: %s: %s has no field %s a set reads", name, set.Schema, field)
		}
		if secret[field] {
			return fmt.Sprintf("sets: %s reads %s's %s, which is secret: a secret is in no operation's result", name, set.Schema, field)
		}
	}
	if set.Fold != nil && set.Field != nil {
		if column := rollupColumn(schema, linking, *set.Field); column != nil && !slices.Contains(rollupNumbers, column.Type) {
			return fmt.Sprintf("sets: %s: %s takes a number or integer field, and %s's %s holds %s", name, *set.Fold, set.Schema, *set.Field, rollupKind(column))
		}
	}
	for _, field := range sortedKeys(set.Where) {
		column := rollupColumn(schema, linking, field)
		if column == nil {
			continue
		}
		number := slices.Contains(rollupNumbers, column.Type)
		scalar := column.Type == "string" || column.Type == "boolean" || number || schema.Enums[column.Type] != nil
		if !scalar {
			return fmt.Sprintf("sets: %s: where holds a string, a number or a boolean, and %s's %s holds %s", name, set.Schema, field, rollupKind(column))
		}
		// A test that orders (#1315) is held to a field it can compare and
		// to an operand of the field's kind: the core orders two numbers
		// and two strings, and nothing else. A bare value is an eq, and no
		// object.
		var tests map[string]json.RawMessage
		if json.Unmarshal(set.Where[field], &tests) != nil {
			continue
		}
		for _, test := range formulaWhereOrders {
			operand, given := tests[test]
			if !given {
				continue
			}
			if column.Type != "string" && !number {
				return fmt.Sprintf("sets: %s: where's %s orders a number or a string field, and %s's %s holds %s", name, test, set.Schema, field, rollupKind(column))
			}
			var value any
			_ = json.Unmarshal(operand, &value)
			_, text := value.(string)
			_, numeric := value.(float64)
			if (number && !numeric) || (!number && !text) {
				return fmt.Sprintf("sets: %s: where's %s orders %s's %s, which holds %s, against %s", name, test, set.Schema, field, rollupKind(column), compactJSON(operand))
			}
		}
	}
	return ""
}

// formulaWhereOrders are the tests of a set's where that order a field's
// value against their operand, in the order a refusal names the first that
// fails: the core's Condition orders numbers by value and strings by code
// point (superschematic_rules::Condition), and the handler's publish holds
// them to the same fields (formulas_linked_check_of).
var formulaWhereOrders = []string{"gt", "gte", "lt", "lte"}

// formulaNode is a formula field of a table.
type formulaNode struct{ table, field string }

func (n formulaNode) String() string { return n.table + "." + n.field }

// formulaReads are the formula fields a formula field reads, on its own
// row, on a row a path reaches and on the rows of a set, in the order its
// from gives them, each once.
func formulaReads(schema *ir.Schema, node formulaNode) []formulaNode {
	td := schema.Types[node.table]
	config, ok := formulasOf(td)
	at := slices.Index(config.names, node.field)
	if !ok || at < 0 {
		return nil
	}
	var out []formulaNode
	add := func(table *ir.TypeDef, field string) {
		other, ok := formulasOf(table)
		next := formulaNode{table.Name, field}
		if ok && slices.Contains(other.names, field) && !slices.Contains(out, next) {
			out = append(out, next)
		}
	}
	for _, input := range config.from[at] {
		switch set := slices.Index(config.setNames, input); {
		case strings.Contains(input, "."):
			if end, leaf := formulaPathEnd(schema, td, input); end != nil {
				add(end, leaf)
			}
		case set >= 0:
			if linking := schema.Types[config.sets[set].Schema]; linking != nil {
				for _, field := range config.sets[set].reads() {
					add(linking, field)
				}
			}
		default:
			add(td, input)
		}
	}
	return out
}

// formulasAcrossTables names a circle of formulas that comes back to a
// field of td through another table, which the core's check of one table
// does not see: from each formula field of td, in the config's order, it
// follows what each field reads, first input first, until the field
// repeats. "" when none does.
func formulasAcrossTables(schema *ir.Schema, td *ir.TypeDef, config formulasConfig) string {
	for _, name := range config.names {
		start := formulaNode{td.Name, name}
		var path []formulaNode
		seen := map[formulaNode]bool{}
		var walk func(at formulaNode) []formulaNode
		walk = func(at formulaNode) []formulaNode {
			path = append(path, at)
			defer func() { path = path[:len(path)-1] }()
			for _, next := range formulaReads(schema, at) {
				if next == start {
					return append(slices.Clone(path), next)
				}
				if seen[next] {
					continue
				}
				seen[next] = true
				if ring := walk(next); ring != nil {
					return ring
				}
			}
			return nil
		}
		ring := walk(start)
		if ring == nil {
			continue
		}
		through := false
		parts := make([]string, len(ring))
		for i, node := range ring {
			parts[i] = node.String()
			through = through || node.table != td.Name
		}
		if through {
			return fmt.Sprintf("fields: %s: formulas that read one another in a circle have no order to compute in", strings.Join(parts, " reads "))
		}
	}
	return ""
}

// formulasCircle names a circle among a config's formula fields, as the
// core's dependency order finds it: it places, again and again, the first
// field in the config's order whose formula inputs are all placed, and
// when none can be, follows the first field left through each one's first
// unplaced input until a field repeats. "" for a config with an order.
func formulasCircle(names []string, from [][]string) string {
	placed := map[string]bool{}
	left := slices.Clone(names)
	reads := func(name string) []string {
		var out []string
		for _, input := range from[slices.Index(names, name)] {
			if slices.Contains(names, input) {
				out = append(out, input)
			}
		}
		return out
	}
	for len(left) > 0 {
		next := slices.IndexFunc(left, func(name string) bool {
			for _, input := range reads(name) {
				if !placed[input] {
					return false
				}
			}
			return true
		})
		if next < 0 {
			break
		}
		placed[left[next]] = true
		left = slices.Delete(left, next, next+1)
	}
	if len(left) == 0 {
		return ""
	}
	var path []string
	at := left[0]
	for {
		if start := slices.Index(path, at); start >= 0 {
			ring := append(slices.Clone(path[start:]), at)
			return fmt.Sprintf("fields: %s: formulas that read one another in a circle have no order to compute in", strings.Join(ring, " reads "))
		}
		path = append(path, at)
		next := ""
		for _, input := range reads(at) {
			if !placed[input] {
				next = input
				break
			}
		}
		if next == "" {
			return fmt.Sprintf("fields: %s cannot be ordered", at)
		}
		at = next
	}
}
