package verify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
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
// lookup and each row before with a name nothing else has, a lookup's key
// taken from own fields that are no formulas, and a row before in the order
// of an Ordered field; each formula field, in the config's order, an own field of the table that no
// behavior anchors, Constants does not keep and the table does not
// require, with a function's name or its source (#1314), never both, each
// input an own field of the table other than the field itself, a set, a
// field of a lookup's row or of the row before, or a path whose first
// relation is the table's; every set, lookup and row before read; and no
// fields that read one another in a circle. What only the IR shows is the
// build's: an input that is Secret<T>, which pending would answer, and a
// secret is in no operation's result; what a path, a set and a lookup read of another table; the
// table a lookup or a row before reads, which declares no @audience; and a
// circle of formulas through other tables. A config
// the configSchema refuses is reported by checkTypeBehaviors and left
// alone here.
func (checks *behaviorChecks) checkFormulasConfig(td *ir.TypeDef, ref ir.BehaviorRef, r *Result) {
	config, ok := readFormulas(ref.Config)
	if !ok {
		return
	}
	if why := checks.formulasProblem(td, config); why != "" {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, why)
	}
}

// formulasConfig is a Formulas config as the build reads it: its formula
// fields, its sets, its lookups and its rows before, each in the order the
// config writes them.
type formulasConfig struct {
	names    []string
	from     [][]string
	given    map[string]formulaGiven
	setNames []string
	sets     []formulaSet
	lookups  []formulaLookup
	before   []formulaBefore
}

// formulaLookup is one lookup of a Formulas config (#1315): the table and
// its unique key, each field of it with the own field that holds its value.
type formulaLookup struct {
	name   string
	schema string
	key    []formulaKey
}

// formulaKey is one field of a lookup's key and the own field it is taken
// from.
type formulaKey struct{ theirs, ours string }

// formulaBefore is a row before of a Formulas config: its name and the
// Ordered field in whose order it is.
type formulaBefore struct{ name, field string }

// row is the lookup or the row before an input names (price.unit), with the
// field it reads there; false for any other input. A lookup is nil for the
// row before.
func (c formulasConfig) row(input string) (lookup *formulaLookup, field string, ok bool) {
	head, field, _ := strings.Cut(input, ".")
	for i := range c.lookups {
		if c.lookups[i].name == head {
			return &c.lookups[i], field, true
		}
	}
	return nil, field, slices.ContainsFunc(c.before, func(before formulaBefore) bool { return before.name == head })
}

// formulaGiven is what a formula field gives of its function: its name, or
// its source (#1314), and whether a caller may write over it (#1319).
type formulaGiven struct {
	Function    *string `json:"function"`
	Source      *string `json:"source"`
	Overridable bool    `json:"overridable"`
}

// formulaSet is one set of a Formulas config (#1315): the table whose rows
// point here and its link, what its rows hold, and its fold of a field or
// the fields it hands of each row.
type formulaSet struct {
	Schema string                     `json:"schema"`
	Link   string                     `json:"link"`
	Where  map[string]json.RawMessage `json:"where"`
	// Or holds the conditions a row meets one of, beside Where.
	Or     []map[string]json.RawMessage `json:"or"`
	Fold   *string                      `json:"fold"`
	Field  *string                      `json:"field"`
	Fields []string                     `json:"fields"`
}

// conditions are the set's where and its or, in that order.
func (s formulaSet) conditions() []map[string]json.RawMessage {
	return append([]map[string]json.RawMessage{s.Where}, s.Or...)
}

// paths are the members of the set's conditions that name a field of the
// row a relation of its table reaches (product.category), each once.
func (s formulaSet) paths() []string {
	var out []string
	for _, condition := range s.conditions() {
		for _, member := range sortedKeys(condition) {
			if strings.Contains(member, ".") && !slices.Contains(out, member) {
				out = append(out, member)
			}
		}
	}
	return out
}

// reads are the fields of its table a set reads of each row: the field it
// folds, the fields it hands and the own fields its conditions hold, each
// once.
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
	for _, condition := range s.conditions() {
		for _, field := range sortedKeys(condition) {
			if !strings.Contains(field, ".") && !slices.Contains(out, field) {
				out = append(out, field)
			}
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
		Fields  json.RawMessage `json:"fields"`
		Sets    json.RawMessage `json:"sets"`
		Lookups json.RawMessage `json:"lookups"`
		Before  json.RawMessage `json:"before"`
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
	sets := eachMember(members.Sets, func(name string, set formulaSet) bool {
		config.setNames = append(config.setNames, name)
		config.sets = append(config.sets, set)
		return true
	})
	lookups := eachMember(members.Lookups, func(name string, given struct {
		Schema string          `json:"schema"`
		Key    json.RawMessage `json:"key"`
	}) bool {
		lookup := formulaLookup{name: name, schema: given.Schema}
		read := eachMember(given.Key, func(theirs, ours string) bool {
			lookup.key = append(lookup.key, formulaKey{theirs, ours})
			return true
		})
		config.lookups = append(config.lookups, lookup)
		return read
	})
	before := eachMember(members.Before, func(name, field string) bool {
		config.before = append(config.before, formulaBefore{name, field})
		return true
	})
	return config, sets && lookups && before
}

// eachMember reads the members of a JSON object, in the order it writes
// them, and gives each to take; false for an object that does not read or a
// member take refuses. An absent object has no members.
func eachMember[V any](object json.RawMessage, take func(name string, value V) bool) bool {
	if len(object) == 0 {
		return true
	}
	dec := json.NewDecoder(bytes.NewReader(object))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		name, _ := key.(string)
		var value V
		if dec.Decode(&value) != nil || !take(name, value) {
			return false
		}
	}
	return true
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
func (checks *behaviorChecks) formulasProblem(td *ir.TypeDef, config formulasConfig) string {
	schema := checks.schema
	own := checks.specFieldNames(td)
	kept := constantsFields(td)
	names, from, given := config.names, config.from, config.given
	for i, name := range config.setNames {
		if why := formulaSetShape(td, own, name, config.sets[i]); why != "" {
			return why
		}
	}
	if why := formulaRowsProblem(schema, td, own, config); why != "" {
		return why
	}
	// The formula fields of the table a path or a lookup reads on another of
	// its rows, by the field that reads them: the circle check's alone.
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
			if lookup, field, ok := config.row(input); ok {
				if why := formulaRowOnType(td, own, name, input, lookup, field); why != "" {
					return why
				}
				if lookup != nil && lookup.schema == td.Name && slices.Contains(names, field) {
					across[i] = append(across[i], field)
				}
				continue
			}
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
	readsRow := func(of string) bool {
		return slices.ContainsFunc(from, func(inputs []string) bool {
			return slices.ContainsFunc(inputs, func(input string) bool { return strings.HasPrefix(input, of+".") })
		})
	}
	for _, lookup := range config.lookups {
		if !readsRow(lookup.name) {
			return fmt.Sprintf("lookups: %s is read by no formula", lookup.name)
		}
	}
	for _, before := range config.before {
		if !readsRow(before.name) {
			return fmt.Sprintf("before: %s is read by no formula", before.name)
		}
	}
	withAcross := make([][]string, len(from))
	for i := range from {
		withAcross[i] = append(slices.Clone(from[i]), across[i]...)
	}
	if why := formulasCircle(names, withAcross); why != "" {
		return why
	}
	if why := formulasAcrossAndBefore(config, withAcross, across); why != "" {
		return why
	}
	if why := formulasCircle(names, from); why != "" {
		return why
	}
	for i, name := range names {
		for _, input := range from[i] {
			if why := unreadable(td, input); why != "" {
				return fmt.Sprintf("fields: %s reads %s, which is %s", name, input, why)
			}
			if lookup, field, ok := config.row(input); ok && lookup == nil {
				if why := unreadable(td, field); why != "" {
					return fmt.Sprintf("fields: %s reads %s, which is %s", name, input, why)
				}
			}
		}
	}
	for i, name := range names {
		for _, input := range from[i] {
			if _, _, ok := config.row(input); ok || !strings.Contains(input, ".") {
				continue
			}
			if why := checks.formulaPathProblem(td, name, input); why != "" {
				return why
			}
		}
	}
	for i, name := range config.setNames {
		if why := checks.formulaSetProblem(td, name, config.sets[i]); why != "" {
			return why
		}
	}
	for _, lookup := range config.lookups {
		if why := checks.formulaLookupProblem(td, config, lookup); why != "" {
			return why
		}
	}
	if len(config.before) > 0 && td.Audience != nil {
		return fmt.Sprintf("before: %s reads the row before of %s, which declares @audience: a caller places its row beside one it may not see, and reads that row's values", config.before[0].name, td.Name)
	}
	return formulasAcrossTables(schema, td, config)
}

// unreadable is why no function reads a field of td, or "": a secret is in
// no operation's result. An Encrypted<T> field is secret too.
func unreadable(td *ir.TypeDef, name string) string {
	if secretFields(td)[name] {
		return "secret: a secret is in no operation's result"
	}
	return ""
}

// formulaRowsProblem is what the core's define check refuses of the
// config's lookups and rows before: a name a field, a relation, a set or
// another of them has, a key taken from a field that is not the table's or
// is a formula, and a row before in the order of no Ordered field.
func formulaRowsProblem(schema *ir.Schema, td *ir.TypeDef, own []string, config formulasConfig) string {
	taken := func(member, name string) string {
		what := ""
		if slices.ContainsFunc(toOneRelations(schema, td), func(fd *ir.FieldDef) bool { return fd.Name == name }) {
			what = "relation"
		}
		if slices.Contains(own, name) {
			what = "field"
		}
		if what == "" {
			return ""
		}
		return fmt.Sprintf("%s: %s is a %s of %s too, and an input's name is one or the other", member, name, what, td.Name)
	}
	twice := func(member, name, other string) string {
		return fmt.Sprintf("%s: %s is one of %s too, and an input's name is one or the other", member, name, other)
	}
	for _, lookup := range config.lookups {
		if why := taken("lookups", lookup.name); why != "" {
			return why
		}
		for _, key := range lookup.key {
			if !slices.Contains(own, key.ours) {
				return fmt.Sprintf("lookups: %s takes its key's %s from %s, which %s does not have", lookup.name, key.theirs, key.ours, td.Name)
			}
			if slices.Contains(config.names, key.ours) {
				return fmt.Sprintf("lookups: %s takes its key's %s from %s, a formula: a key is what the row holds, and not what a function gives it", lookup.name, key.theirs, key.ours)
			}
		}
	}
	for _, before := range config.before {
		if why := taken("before", before.name); why != "" {
			return why
		}
		if !slices.ContainsFunc(td.FieldBehaviors(), func(use ir.BehaviorRef) bool { return use.Name == "Ordered" && use.Field == before.field }) {
			return fmt.Sprintf("before: %s is the row before in the order of %s, which is no Ordered field of %s", before.name, before.field, td.Name)
		}
	}
	for _, lookup := range config.lookups {
		if slices.Contains(config.setNames, lookup.name) {
			return twice("lookups", lookup.name, "sets")
		}
	}
	for _, before := range config.before {
		if slices.Contains(config.setNames, before.name) {
			return twice("before", before.name, "sets")
		}
		if slices.ContainsFunc(config.lookups, func(lookup formulaLookup) bool { return lookup.name == before.name }) {
			return twice("before", before.name, "lookups")
		}
	}
	return ""
}

// formulaRowOnType is what the core's define check refuses of an input that
// names a lookup, or the row before when lookup is nil: one that is no
// field of the row, and, of a row of the table itself, a field the table
// lacks and, for a lookup, the reading field itself.
func formulaRowOnType(td *ir.TypeDef, own []string, name, input string, lookup *formulaLookup, field string) string {
	if field == "" || strings.Contains(field, ".") {
		of, _, _ := strings.Cut(input, ".")
		return fmt.Sprintf("fields: %s reads %s: %s is a row, read by one of its fields (%s.<field>)", name, input, of, of)
	}
	switch {
	case lookup != nil && lookup.schema != td.Name:
	case !slices.Contains(own, field):
		return fmt.Sprintf("fields: %s reads %s: %s has no field %s", name, input, td.Name, field)
	case lookup != nil && field == name:
		return fmt.Sprintf("fields: %s reads %s, which is the field itself on another %s", name, input, td.Name)
	}
	return ""
}

// formulaLookupProblem is what only the build sees of a lookup: its table
// one of the database that composes a behavior, as a set's does, and
// declares no @audience; its key the table's own key or one of its unique
// keys, whole, each field of the type of the own field it is taken from;
// and each field the formulas read one of that table, none of them secret.
func (checks *behaviorChecks) formulaLookupProblem(td *ir.TypeDef, config formulasConfig, lookup formulaLookup) string {
	schema := checks.schema
	name := lookup.name
	found := schema.Types[lookup.schema]
	if found == nil || found.Role != ir.RoleDBTable || found.JsonField {
		return fmt.Sprintf("lookups: %s: %s is not a table of %s", name, lookup.schema, schema.Name)
	}
	switch {
	case len(found.TableBehaviors()) == 0:
		return fmt.Sprintf("lookups: %s: %s composes no behavior, so the behaviors' core holds none of its rows and no worker runs its change queue: a lookup reads a table that composes one (D103)", name, found.Name)
	case found.Audience != nil:
		return fmt.Sprintf("lookups: %s: %s declares @audience, and the key a lookup reads by is a caller's own to write: it would read the values of a row it may not see", name, found.Name)
	case found.TenantScoped && !td.TenantScoped:
		return fmt.Sprintf("lookups: %s: %s is @tenantScoped and %s is not: a lookup finds a row of its own row's tenant", name, found.Name, td.Name)
	}
	theirs := make([]string, len(lookup.key))
	for i, key := range lookup.key {
		theirs[i] = key.theirs
	}
	own := keyFieldOf(found)
	if len(theirs) != 1 || own == nil || theirs[0] != own.Name {
		if !checks.uniqueOver(found, theirs) {
			return fmt.Sprintf("lookups: %s: %s is no unique key of %s: a lookup names every field of its key, or of one unique key with no condition and no expression, so it finds one row", name, strings.Join(theirs, ", "), found.Name)
		}
	}
	for _, key := range lookup.key {
		held := checks.rollupColumn(td, key.ours)
		kind := ""
		if own != nil && key.theirs == own.Name {
			if kind = own.TypeRef.Name; slices.Contains(rollupNumbers, kind) {
				return fmt.Sprintf("lookups: %s: %s's key %s holds %s, and a lookup by a table's key takes a text one", name, found.Name, key.theirs, numberWords(kind))
			}
		} else if column := checks.rollupColumn(found, key.theirs); column != nil {
			kind = column.Type
		}
		for _, on := range []struct {
			td    *ir.TypeDef
			field string
		}{{found, key.theirs}, {td, key.ours}} {
			if why := unreadable(on.td, on.field); why != "" {
				return fmt.Sprintf("lookups: %s finds its row by %s's %s, which is %s", name, on.td.Name, on.field, why)
			}
		}
		switch {
		case kind == "" || held == nil || strings.HasPrefix(kind, "Temporal.") || kind == "Generic.JSON":
			return fmt.Sprintf("lookups: %s takes its key's %s from %s: a key holds a string, a number, a boolean, an enum's value or an id, and no list, map, JSON or time", name, key.theirs, key.ours)
		case kind != held.Type && (!slices.Contains(rollupNumbers, kind) || !slices.Contains(rollupNumbers, held.Type)):
			return fmt.Sprintf("lookups: %s takes its key's %s, which holds a %s, from %s, which holds a %s", name, key.theirs, kind, key.ours, held.Type)
		}
	}
	fields := checks.specFieldNames(found)
	for i, reading := range config.names {
		for _, input := range config.from[i] {
			of, field, ok := config.row(input)
			if !ok || of == nil || of.name != name {
				continue
			}
			if !slices.Contains(fields, field) {
				return fmt.Sprintf("fields: %s reads %s: %s has no field %s", reading, input, found.Name, field)
			}
			if why := unreadable(found, field); why != "" {
				return fmt.Sprintf("fields: %s reads %s, which is %s", reading, input, why)
			}
		}
	}
	return ""
}

// numberWords names a numeric type in a sentence.
func numberWords(kind string) string {
	if kind == "number" {
		return "a number"
	}
	return "a " + kind
}

// keyFieldOf is the @key field of a table, or nil.
func keyFieldOf(td *ir.TypeDef) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			return fd
		}
	}
	return nil
}

// uniqueOver says whether one unique key of td is over exactly the fields
// named, in any order: a @unique field, or a unique @index with neither a
// where nor an expression, beside the tenant's id on a @tenantScoped table.
func (checks *behaviorChecks) uniqueOver(td *ir.TypeDef, fields []string) bool {
	for _, fd := range td.Fields {
		if fd != nil && fd.Unique && !fd.Key && len(fields) == 1 && fd.Name == fields[0] {
			return true
		}
	}
	columns := checks.specFields(td)
	for _, idx := range td.Indexes {
		keys, all := idx.FieldKeys()
		if !idx.Unique || idx.Where != "" || !all {
			continue
		}
		var over []string
		for _, key := range keys {
			if td.TenantScoped && sqlutil.IndexKeyMatches(key, ir.TenantIDColumn) {
				continue
			}
			at := slices.IndexFunc(columns, func(column behaviorlayout.Column) bool {
				return column.Field == key || sqlutil.IndexKeyMatches(key, column.Column)
			})
			if at < 0 {
				over = nil
				break
			}
			over = append(over, columns[at].Field)
		}
		if len(over) == len(fields) && !slices.ContainsFunc(over, func(field string) bool { return !slices.Contains(fields, field) }) {
			return true
		}
	}
	return false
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
// and its field one of the last table, not secret.
func (checks *behaviorChecks) formulaPathProblem(td *ir.TypeDef, name, input string) string {
	schema := checks.schema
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
	if !slices.Contains(checks.specFieldNames(at), leaf) {
		return fmt.Sprintf("fields: %s reads %s: %s has no field %s", name, input, at.Name, leaf)
	}
	if why := unreadable(at, leaf); why != "" {
		return fmt.Sprintf("fields: %s reads %s, which is %s", name, input, why)
	}
	return ""
}

// formulaSetProblem is what only the build sees of a set: its table one of
// the database that composes a behavior, as a rollup's does, its link that
// table's to-one relation to td, each field it reads one of that table,
// not secret, a number or an integer for a sum, a
// min and a max, and what its conditions hold (formulaConditionProblem).
func (checks *behaviorChecks) formulaSetProblem(td *ir.TypeDef, name string, set formulaSet) string {
	schema := checks.schema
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
	for _, field := range set.reads() {
		column := checks.rollupColumn(linking, field)
		if column == nil {
			return fmt.Sprintf("sets: %s: %s has no field %s a set reads", name, set.Schema, field)
		}
		if why := unreadable(linking, field); why != "" {
			return fmt.Sprintf("sets: %s reads %s's %s, which is %s", name, set.Schema, field, why)
		}
	}
	if set.Fold != nil && set.Field != nil {
		if column := checks.rollupColumn(linking, *set.Field); column != nil && !slices.Contains(rollupNumbers, column.Type) {
			return fmt.Sprintf("sets: %s: %s takes a number or integer field, and %s's %s holds %s", name, *set.Fold, set.Schema, *set.Field, rollupKind(column))
		}
	}
	for _, condition := range set.conditions() {
		for _, member := range sortedKeys(condition) {
			if why := checks.formulaConditionProblem(linking, name, member, condition[member]); why != "" {
				return why
			}
		}
	}
	return ""
}

// formulaConditionProblem is what only the build sees of one member of a
// set's where or of its or: an own field of the linking table, or a field
// of the row one of its to-one relations reaches, that is not secret
// and holds a string, a number, a boolean, a date or
// a date-time. Its gt, gte, lt and lte take no boolean and no enum, and an
// operand of the field's kind; a date's and a date-time's every operand is
// the text of one.
func (checks *behaviorChecks) formulaConditionProblem(linking *ir.TypeDef, name, member string, given json.RawMessage) string {
	schema := checks.schema
	on, field := linking, member
	if relation, leaf, ok := strings.Cut(member, "."); ok {
		if strings.Contains(leaf, ".") || relation == "" || leaf == "" {
			return fmt.Sprintf("sets: %s: where's %s is no field of the row one to-one relation of %s reaches (<relation>.<field>)", name, member, linking.Name)
		}
		target, listed := toOneTarget(schema, linking, relation)
		if target == "" {
			return fmt.Sprintf("sets: %s: where's %s: %s is not a to-one relation of %s (its relations: %s)", name, member, relation, linking.Name, listed)
		}
		if on, field = schema.Types[target], leaf; on == nil || on.Role != ir.RoleDBTable {
			return fmt.Sprintf("sets: %s: where's %s: %s is not a table of %s", name, member, target, schema.Name)
		}
		if checks.rollupColumn(on, field) == nil {
			return fmt.Sprintf("sets: %s: where's %s: %s has no field %s a set reads", name, member, on.Name, field)
		}
		if why := unreadable(on, field); why != "" {
			return fmt.Sprintf("sets: %s reads %s's %s, which is %s", name, on.Name, field, why)
		}
	}
	column := checks.rollupColumn(on, field)
	if column == nil {
		return ""
	}
	number := slices.Contains(rollupNumbers, column.Type)
	moment := formulaMoment(column)
	if column.Type != "string" && column.Type != "boolean" && !number && schema.Enums[column.Type] == nil && moment == "" {
		return fmt.Sprintf("sets: %s: where holds a string, a number, a boolean, a date or a date-time, and %s's %s holds %s", name, on.Name, field, rollupKind(column))
	}
	// A bare value is an eq, and no object.
	var tests map[string]json.RawMessage
	if json.Unmarshal(given, &tests) != nil {
		tests = map[string]json.RawMessage{"eq": given}
	}
	// A test that orders (#1315) is held to a field it can compare and to an
	// operand of the field's kind: the core orders two numbers, two strings,
	// two days and two instants, and nothing else.
	for _, test := range formulaWhereOrders {
		operand, given := tests[test]
		if !given || moment != "" {
			continue
		}
		if column.Type != "string" && !number {
			return fmt.Sprintf("sets: %s: where's %s orders a number, a string, a date or a date-time field, and %s's %s holds %s", name, test, on.Name, field, rollupKind(column))
		}
		var value any
		_ = json.Unmarshal(operand, &value)
		_, text := value.(string)
		_, numeric := value.(float64)
		if (number && !numeric) || (!number && !text) {
			return fmt.Sprintf("sets: %s: where's %s orders %s's %s, which holds %s, against %s", name, test, on.Name, field, rollupKind(column), compactJSON(operand))
		}
	}
	if moment == "" {
		return ""
	}
	for _, test := range formulaWhereMoments {
		operand, given := tests[test]
		if !given {
			continue
		}
		operands := []json.RawMessage{operand}
		if test == "in" {
			operands = nil
			_ = json.Unmarshal(operand, &operands)
		}
		for _, one := range operands {
			var text string
			err := json.Unmarshal(one, &text)
			if err == nil {
				_, err = time.Parse(moment, text)
			}
			if err == nil {
				continue
			}
			kind := "a date-time, whose operands are the text of one with its zone (2026-01-31T09:00:00Z)"
			if moment == time.DateOnly {
				kind = "a date, whose operands are the text of one (2026-01-31)"
			}
			return fmt.Sprintf("sets: %s: where's %s tests %s's %s, %s, against %s", name, test, on.Name, field, kind, compactJSON(one))
		}
	}
	return ""
}

// formulaMoment is the layout of the text an operand of a date's or a
// date-time's test is, and "" for a column that holds neither.
func formulaMoment(column *behaviorlayout.Column) string {
	switch {
	case column.Type == "Temporal.Date":
		return time.DateOnly
	case column.Convert == behaviorlayout.ConvertEpochMillis:
		return time.RFC3339
	}
	return ""
}

// formulaWhereMoments are the tests of a set's where that compare a date or
// a date-time with an operand, in the order a refusal names the first that
// fails.
var formulaWhereMoments = []string{"eq", "ne", "gt", "gte", "lt", "lte", "in"}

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
// row, on a row a path or a lookup reaches, on the row before and on the
// rows of a set and those its conditions reach, in the order its from gives
// them, each once.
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
		if lookup, field, ok := config.row(input); ok {
			row := td
			if lookup != nil {
				row = schema.Types[lookup.schema]
			}
			if row != nil {
				add(row, field)
			}
			continue
		}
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
				for _, path := range config.sets[set].paths() {
					if end, leaf := formulaPathEnd(schema, linking, path); end != nil {
						add(end, leaf)
					}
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
// repeats. A circle td's fields close alone is formulasCircle's and
// formulasAcrossAndBefore's to judge: along the row before it is a running
// total. "" when none does.
func formulasAcrossTables(schema *ir.Schema, td *ir.TypeDef, config formulasConfig) string {
	// A field is followed once on the way that has not left td, and once on
	// one that has.
	type step struct {
		at   formulaNode
		left bool
	}
	for _, name := range config.names {
		start := formulaNode{td.Name, name}
		var path []formulaNode
		seen := map[step]bool{}
		var walk func(at step) []formulaNode
		walk = func(at step) []formulaNode {
			path = append(path, at.at)
			defer func() { path = path[:len(path)-1] }()
			for _, read := range formulaReads(schema, at.at) {
				next := step{read, at.left || read.table != td.Name}
				if next.left && read == start {
					return append(slices.Clone(path), read)
				}
				if seen[next] || read == start {
					continue
				}
				seen[next] = true
				if ring := walk(next); ring != nil {
					return ring
				}
			}
			return nil
		}
		ring := walk(step{at: start})
		if ring == nil {
			continue
		}
		parts := make([]string, len(ring))
		for i, node := range ring {
			parts[i] = node.String()
		}
		return fmt.Sprintf("fields: %s: formulas that read one another in a circle have no order to compute in", strings.Join(parts, " reads "))
	}
	return ""
}

// formulasAcrossAndBefore names a circle that passes the row before and a
// row of the table another way leads to, as the core's across_and_before
// does. The row before is always nearer the group's first, so formulas that
// read one another along it alone end there; a path or a lookup may lead
// forward again. reads are what each field reads of the table's formulas,
// those of across among them; "" when there is none.
func formulasAcrossAndBefore(config formulasConfig, reads, across [][]string) string {
	follow := func(name string) []string {
		at := slices.Index(config.names, name)
		if at < 0 {
			return nil
		}
		var out, before []string
		for _, input := range reads[at] {
			if lookup, field, ok := config.row(input); ok {
				if lookup == nil {
					before = append(before, field)
				}
			} else if slices.Contains(config.names, input) {
				out = append(out, input)
			}
		}
		return append(out, before...)
	}
	for i, name := range config.names {
		for _, formula := range across[i] {
			paths, met := [][]string{{name, formula}}, []string{formula}
			for len(paths) > 0 {
				path := paths[len(paths)-1]
				paths = paths[:len(paths)-1]
				for _, next := range follow(path[len(path)-1]) {
					if next == name {
						return fmt.Sprintf("fields: %s: formulas that read one another in a circle have no order to compute in, and the row before ends one only when nothing else leads to another row", strings.Join(append(slices.Clone(path), next), " reads "))
					}
					if !slices.Contains(met, next) {
						met = append(met, next)
						paths = append(paths, append(slices.Clone(path), next))
					}
				}
			}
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
