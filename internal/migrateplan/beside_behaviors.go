package migrateplan

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The runtime runs a published type's behaviors in the core, over rows it
// reads, locks and writes itself. A row of the compiled service's is none
// of those: the service's own server writes it, holds it to its own rules,
// and tells the runtime nothing. So a published behavior, formula or
// derived field that would read, hear, link to or write one is refused
// (#1325), before the loader, which knows of no other service, gives a
// reason of its own.

// behaviorPoints are the members of a core behavior's config that name
// something beside the row the use sits on.
type behaviorPoints struct {
	// types name a table.
	types []string
	// links name a to-one relation of the row's, whose target the behavior
	// reads or writes. A member that reads a relation's key alone, such as
	// Ordered's within, is none.
	links []string
	// paths read a value, through to-one relations where it has dots.
	paths []string
}

// coreBehaviorPoints are the points of each core behavior that has any, by
// ConfigPath. An extension's behavior declares what it listens to, which
// behaviorTables reads.
var coreBehaviorPoints = map[string]behaviorPoints{
	"Approvals":    {types: []string{"gates.*.floorFrom.schema", "gates.*.requirementsFrom.schema", "gates.*.receipts.table"}},
	"Blueprint":    {types: []string{"schema"}, links: []string{"from.link", "copyLinks[]"}},
	"Budget":       {links: []string{"meters.*.scope"}},
	"Dependencies": {types: []string{"schemas[]"}},
	"Derived":      {paths: []string{"fields.*.from[]"}},
	"Evidence":     {types: []string{"schemas[]"}},
	"Formulas":     {types: []string{"lookups.*.schema", "sets.*.schema"}, paths: []string{"fields.*.from[]"}},
	"Holds":        {types: []string{"holds.*.schema"}, links: []string{"holds.*.link"}},
	"Lease":        {links: []string{"directOn[].revised.link"}},
	"Numbering":    {links: []string{"scope.link"}},
	"Payments":     {links: []string{"refundOf.link"}},
	"Presence":     {types: []string{"releaseLeases[]"}},
	"Reactions": {
		types: []string{"rules[].when.allTerminal.schema", "rules[].when.anyTerminal.schema", "rules[].then.each.schema"},
		links: []string{"rules[].when.revised.link", "rules[].then.link"},
	},
	"Recurrence": {types: []string{"holidays.table", "relative.type"}, links: []string{"relative.via"}},
	"Rollups":    {types: []string{"rollups.*.schema"}},
	"Workflow":   {links: []string{"named.field", "named.within"}},
}

// publishedTypes are the published service's types a use's config is read
// against, and which names are the compiled service's.
type publishedTypes struct {
	types    map[string]*ir.TypeDef
	compiled func(name string) bool
}

// checkBehaviors refuses a use of the published types' behaviors that
// reaches a type of the compiled service's.
func (c *compiledService) checkBehaviors(published publishedTypes) error {
	for _, name := range slices.Sorted(maps.Keys(published.types)) {
		td := published.types[name]
		if td == nil || published.compiled(name) {
			continue
		}
		for _, ref := range td.Behaviors {
			if err := c.checkBehavior(published, td, ref); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *compiledService) checkBehavior(published publishedTypes, td *ir.TypeDef, ref ir.BehaviorRef) error {
	if len(ref.Config) == 0 {
		return nil
	}
	config, err := behaviorconfig.Value(ref)
	if err != nil {
		return nil // The loader refuses a config that does not read.
	}
	use := td.Name + "'s " + ref.Name
	if ref.Field != "" {
		use = td.Name + "." + ref.Field + "'s " + ref.Name
	}
	const why = "a published type's behaviors read, hear and write the rows of its own service alone"
	points := coreBehaviorPoints[ref.Name]
	for _, path := range points.types {
		for _, v := range registry.ConfigValues(config, path) {
			if target, _ := v.Value.(string); published.compiled(target) {
				return fmt.Errorf("%s names %s in %s, a type of %s, the compiled service: %s", use, target, v.At, c.name, why)
			}
		}
	}
	for _, target := range behaviorTables(td, ref, c.registry) {
		if published.compiled(target) {
			return fmt.Errorf("%s reads %s, a type of %s, the compiled service: %s", use, target, c.name, why)
		}
	}
	for _, path := range points.links {
		for _, v := range registry.ConfigValues(config, path) {
			link, _ := v.Value.(string)
			if target := published.target(td, link); published.compiled(target) {
				return fmt.Errorf("%s goes through %s.%s in %s to %s, a type of %s, the compiled service: %s", use, td.Name, link, v.At, target, c.name, why)
			}
		}
	}
	reads := func(from *ir.TypeDef, at, path string) error {
		if member, target := published.through(from, path); target != "" {
			return fmt.Errorf("%s reads %s in %s, through %s from a row of %s, a type of %s, the compiled service, whose changes the runtime is not told of: read a field of %s or of another type of its own service", use, path, at, member, target, c.name, from.Name)
		}
		return nil
	}
	for _, path := range points.paths {
		for _, v := range registry.ConfigValues(config, path) {
			if read, ok := v.Value.(string); ok {
				if err := reads(td, v.At, read); err != nil {
					return err
				}
			}
		}
	}
	// A next reads the row after the one a relation points at, of the row
	// the rule sets: the use's own, the one a link points at, or each of a
	// table's.
	for _, v := range registry.ConfigValues(config, "rules[].then") {
		if ref.Name != "Reactions" {
			break
		}
		of := td
		if link := registry.ConfigValues(v.Value, "link"); len(link) > 0 {
			name, _ := link[0].Value.(string)
			of = published.types[published.target(td, name)]
		} else if each := registry.ConfigValues(v.Value, "each.schema"); len(each) > 0 {
			name, _ := each[0].Value.(string)
			of = published.types[name]
		}
		for _, next := range registry.ConfigValues(v.Value, "set.*.next") {
			relation := strings.TrimSuffix(strings.TrimPrefix(next.At, "set."), ".next")
			if of == nil {
				continue
			}
			if target := published.target(of, relation); published.compiled(target) {
				return fmt.Errorf("%s goes through %s.%s in %s.%s to %s, a type of %s, the compiled service: %s", use, of.Name, relation, v.At, next.At, target, c.name, why)
			}
		}
	}
	if ref.Name != "Formulas" {
		return nil
	}
	// A set's own members read from its table's rows.
	for _, v := range registry.ConfigValues(config, "sets.*") {
		set, _ := v.Value.(map[string]any)
		name, _ := set["schema"].(string)
		of := published.types[name]
		if of == nil {
			continue
		}
		for _, read := range setReads(set) {
			if err := reads(of, v.At+"."+read.member, read.path); err != nil {
				return err
			}
		}
	}
	return nil
}

// behaviorTables are the tables a use's declaration says it reads or hears
// beside its own, an extension's behavior's too.
func behaviorTables(td *ir.TypeDef, ref ir.BehaviorRef, reg *registry.Registry) []string {
	out := slices.Concat(registry.BehaviorReadsFor(ref), reg.BehaviorHearsFor(td.Name, ref))
	for _, listen := range reg.BehaviorListensFor(ref) {
		out = append(out, listen.Type)
	}
	return out
}

// setRead is a value of its table's rows a Formulas set reads, by the
// member that names it.
type setRead struct{ member, path string }

// setReads are the values a Formulas set reads of its table's rows: field,
// fields, and the names its conditions, where and or, are keyed by.
func setReads(set map[string]any) []setRead {
	var out []setRead
	if field, ok := set["field"].(string); ok {
		out = append(out, setRead{"field", field})
	}
	for _, v := range registry.ConfigValues(set, "fields[]") {
		if field, ok := v.Value.(string); ok {
			out = append(out, setRead{"fields", field})
		}
	}
	where, _ := set["where"].(map[string]any)
	for _, field := range slices.Sorted(maps.Keys(where)) {
		out = append(out, setRead{"where", field})
	}
	for _, v := range registry.ConfigValues(set, "or[]") {
		either, _ := v.Value.(map[string]any)
		for _, field := range slices.Sorted(maps.Keys(either)) {
			out = append(out, setRead{"or", field})
		}
	}
	return out
}

// field is td's field named name, one a type it extends or a trait it
// implements gives it included, or nil.
func (p publishedTypes) field(td *ir.TypeDef, name string) *ir.FieldDef {
	seen := map[string]bool{}
	for at := []*ir.TypeDef{td}; len(at) > 0; at = at[1:] {
		if at[0] == nil || seen[at[0].Name] {
			continue
		}
		seen[at[0].Name] = true
		for _, fd := range at[0].Fields {
			if fd != nil && fd.Name == name {
				return fd
			}
		}
		at = append(at, p.types[at[0].Extends])
		for _, trait := range at[0].Implements {
			at = append(at, p.types[trait.Name])
		}
	}
	return nil
}

// target is the type td's to-one relation named link points at, or "".
func (p publishedTypes) target(td *ir.TypeDef, link string) string {
	fd := p.field(td, link)
	switch {
	case fd == nil || fd.TypeRef.IsArray || fd.TypeRef.IsMap:
		return ""
	case fd.Relation != nil && fd.Relation.Type != "":
		return fd.Relation.Type
	}
	return fd.TypeRef.Name
}

// through is the first compiled type a dotted path of from's reads a field
// of, with the relation that leads to it ("Record.page"), or "" for a path
// that reaches none.
func (p publishedTypes) through(from *ir.TypeDef, path string) (member, target string) {
	hops := strings.Split(path, ".")
	for _, hop := range hops[:len(hops)-1] {
		if from == nil {
			return "", ""
		}
		next := p.target(from, hop)
		if p.compiled(next) {
			return from.Name + "." + hop, next
		}
		from = p.types[next]
	}
	return "", ""
}

// checkDocuments is checkBehaviors of the published documents, as they are
// before the loader has read them.
func (c *compiledService) checkDocuments(docs []loader.SourcedDocument, declared map[string]string) error {
	published := publishedTypes{types: map[string]*ir.TypeDef{}, compiled: func(name string) bool {
		return name != "" && declared[name] == "" && c.schema.Types[name] != nil
	}}
	for _, sourced := range docs {
		for name, td := range sourced.Document.Types {
			published.types[name] = td
		}
	}
	return c.checkBehaviors(published)
}

// checkLoaded is checkBehaviors of the loaded schema, whose types carry the
// parts of the bundles they compose too.
func (c *compiledService) checkLoaded(schema *ir.Schema) error {
	return c.checkBehaviors(publishedTypes{types: schema.Types, compiled: func(name string) bool {
		td := schema.Types[name]
		return td != nil && td.Borrowed != ""
	}})
}
