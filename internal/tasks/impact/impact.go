// Package impact traces changes between two compiled API schemas to the
// operations that use each declaration. The report cannot authorize a skip.
package impact

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/parable-work/superschematic/ir"
)

// Report describes the local operations a change reaches in either revision.
// Unknowns names gaps such as a reference outside the supplied service.
type Report struct {
	Version    int         `json:"version"`
	Service    string      `json:"service"`
	Operations []Operation `json:"operations"`
	Unknowns   []string    `json:"unknowns"`
}

// Operation identifies an operation within its declaring set.
type Operation struct {
	Set     string   `json:"set"`
	Name    string   `json:"name"`
	Changes []Change `json:"changes"`
}

// Change names the declaration and direction when a signature leads to it.
type Change struct {
	Kind  string `json:"kind"`
	Side  string `json:"side,omitempty"`
	Type  string `json:"type,omitempty"`
	Field string `json:"field,omitempty"`
}

type key struct{ set, name string }
type use struct {
	key
	side string
}

type analysis struct {
	changes  map[key][]Change
	unknowns map[string]bool
	uses     map[string]map[use]bool
}

// Compare expects the same API at two revisions. It indexes reachability
// independently in each revision so removed edges still explain changes,
// but a path made of edges that never coexisted does not.
func Compare(base, head *ir.Schema) (*Report, error) {
	if base == nil || head == nil || base.Kind != ir.SchemaKindAPI || head.Kind != ir.SchemaKindAPI ||
		base.Name == "" || base.Name != head.Name {
		return nil, fmt.Errorf("expected two compiled IRs for the same named API")
	}
	a := analysis{make(map[key][]Change), make(map[string]bool), make(map[string]map[use]bool)}
	before, err := index(base, &a)
	if err != nil {
		return nil, fmt.Errorf("base: %w", err)
	}
	after, err := index(head, &a)
	if err != nil {
		return nil, fmt.Errorf("head: %w", err)
	}
	for _, id := range keys(before, after, compareKey) {
		old, now := before[id], after[id]
		switch {
		case old.op == nil:
			a.add(id, "operation_added")
		case now.op == nil:
			a.add(id, "operation_removed")
		default:
			a.compareOperation(id, old, now)
		}
	}
	compareTypes(&a, base.Types, head.Types, a.compareObject)
	compareTypes(&a, base.Unions, head.Unions, nil)
	compareTypes(&a, base.Enums, head.Enums, nil)
	compareTypes(&a, base.Scalars, head.Scalars, nil)
	if !reflect.DeepEqual(otherMetadata(*base), otherMetadata(*head)) {
		a.unknowns["service metadata changed"] = true
	}
	return a.report(base.Name), nil
}

func otherMetadata(s ir.Schema) ir.Schema {
	s.OperationSets, s.Types, s.Unions, s.Enums, s.Scalars = nil, nil, nil, nil, nil
	return s
}

func compareKey(x, y key) int {
	return cmp.Or(cmp.Compare(x.set, y.set), cmp.Compare(x.name, y.name))
}

func keys[K comparable, V any](a, b map[K]V, compare func(K, K) int) []K {
	all := slices.AppendSeq(slices.Collect(maps.Keys(a)), maps.Keys(b))
	slices.SortFunc(all, compare)
	return slices.Compact(all)
}

type declaration struct {
	op  *ir.FieldDef
	set *ir.OperationSet
}

func index(s *ir.Schema, a *analysis) (map[key]declaration, error) {
	imports := make(map[string]string)
	for _, imp := range s.Imports {
		for _, symbol := range imp.Types {
			imports[symbol] = imp.Package
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Types)) {
		t := s.Types[name]
		if t == nil || name == "" || t.Name != name {
			return nil, fmt.Errorf("invalid or missing type %q", name)
		}
		if len(fields(*t)) != len(t.Fields) {
			return nil, fmt.Errorf("missing or duplicate fields on %q", name)
		}
	}
	ops := make(map[key]declaration)
	seenSets := make(map[string]bool)
	for _, set := range s.OperationSets {
		if set == nil || set.Name == "" || seenSets[set.Name] {
			return nil, fmt.Errorf("missing or duplicate operation set name")
		}
		seenSets[set.Name] = true
		for _, op := range set.Operations {
			if op == nil || op.Name == "" {
				return nil, fmt.Errorf("%s: missing operation name", set.Name)
			}
			id := key{set.Name, op.Name}
			if _, exists := ops[id]; exists {
				return nil, fmt.Errorf("duplicate operation %s.%s", set.Name, op.Name)
			}
			ops[id] = declaration{op, set}
			if op.FileDownload == nil {
				a.trace(s, imports, use{id, "response"}, []string{op.TypeRef.Name})
			}
			var inputs []string
			for _, arg := range op.Arguments {
				if arg == nil {
					return nil, fmt.Errorf("%s.%s: missing argument", set.Name, op.Name)
				}
				inputs = append(inputs, arg.TypeRef.Name)
			}
			a.trace(s, imports, use{id, "request"}, inputs)
		}
	}
	return ops, nil
}

func (a *analysis) trace(s *ir.Schema, imports map[string]string, u use, todo []string) {
	seen := make(map[string]bool)
	for len(todo) != 0 {
		name := todo[0]
		todo = todo[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		if a.uses[name] == nil {
			a.uses[name] = make(map[use]bool)
		}
		a.uses[name][u] = true
		switch {
		case s.Types[name] != nil:
			for _, f := range s.Types[name].Fields {
				if !f.RequiredNull {
					todo = append(todo, f.TypeRef.Name)
				}
			}
		case s.Unions[name] != nil:
			todo = append(todo, s.Unions[name].Types...)
		case s.Enums[name] != nil, s.Scalars[name] != nil, ir.IsBuiltinScalar(name),
			name == ir.LanguageString.String(), name == ir.LanguageBoolean.String(), name == ir.LanguageNumber.String():
			// A terminal definition.
		case imports[name] != "":
			a.unknowns[fmt.Sprintf("external package %q", imports[name])] = true
		default:
			a.unknowns[fmt.Sprintf("unresolved type %q", name)] = true
		}
	}
}

func (a *analysis) add(id key, kind string) {
	a.changes[id] = append(a.changes[id], Change{Kind: kind})
}

func (a *analysis) compareOperation(id key, old, now declaration) {
	x, y := *old.op, *now.op
	if !slices.Equal(x.Permissions, y.Permissions) {
		a.add(id, "permissions_changed")
	}
	if !reflect.DeepEqual(x.Arguments, y.Arguments) {
		a.add(id, "arguments_changed")
	}
	if x.TypeRef != y.TypeRef || x.Required != y.Required {
		a.add(id, "result_changed")
	}
	// Compare the remaining metadata as a whole, so a new IR member
	// cannot silently disappear when it has no specific change kind yet.
	x.Permissions, x.Arguments, x.TypeRef, x.Required = y.Permissions, y.Arguments, y.TypeRef, y.Required
	if x.Auth != y.Auth || x.Public != y.Public || x.PublicAllowTenantGlobalDB != y.PublicAllowTenantGlobalDB ||
		x.RequireOwnership != y.RequireOwnership || x.Encrypted != y.Encrypted ||
		!reflect.DeepEqual(x.ServiceCallers, y.ServiceCallers) || !reflect.DeepEqual(x.Middleware, y.Middleware) {
		a.add(id, "policy_changed")
		x.Auth, x.Public, x.PublicAllowTenantGlobalDB = y.Auth, y.Public, y.PublicAllowTenantGlobalDB
		x.RequireOwnership, x.Encrypted = y.RequireOwnership, y.Encrypted
		x.ServiceCallers, x.Middleware = y.ServiceCallers, y.Middleware
	}
	if !reflect.DeepEqual(x, y) {
		a.add(id, "operation_metadata_changed")
	}
	p, q := *old.set, *now.set
	p.Operations, q.Operations = nil, nil
	if !reflect.DeepEqual(p, q) {
		a.add(id, "set_metadata_changed")
	}
}

func compareTypes[T any](a *analysis, base, head map[string]*T, details func(string, T, T)) {
	for _, name := range keys(base, head, cmp.Compare[string]) {
		old, now := base[name], head[name]
		switch {
		case old == nil && now == nil:
			a.unknowns[fmt.Sprintf("missing definition %q", name)] = true
		case old == nil:
			a.changed(name, "", "type_added")
		case now == nil:
			a.changed(name, "", "type_removed")
		case !reflect.DeepEqual(old, now):
			if details != nil {
				details(name, *old, *now)
			} else {
				a.changed(name, "", "type_changed")
			}
		}
	}
}

func (a *analysis) changed(name, field, kind string) {
	if len(a.uses[name]) == 0 {
		a.unknowns[fmt.Sprintf("changed type %q outside operation signatures", name)] = true
	}
	for _, u := range slices.SortedFunc(maps.Keys(a.uses[name]), func(x, y use) int {
		return cmp.Or(compareKey(x.key, y.key), cmp.Compare(x.side, y.side))
	}) {
		a.changes[u.key] = append(a.changes[u.key], Change{kind, u.side, name, field})
	}
}

func fields(t ir.TypeDef) map[string]*ir.FieldDef {
	m := make(map[string]*ir.FieldDef, len(t.Fields))
	for _, f := range t.Fields {
		if f != nil && f.Name != "" {
			m[f.Name] = f
		}
	}
	return m
}

func (a *analysis) compareObject(name string, old, now ir.TypeDef) {
	before, after := fields(old), fields(now)
	old.Fields, now.Fields = nil, nil
	if !reflect.DeepEqual(old, now) {
		a.changed(name, "", "type_changed")
	}
	for _, field := range keys(before, after, cmp.Compare[string]) {
		switch {
		case before[field] == nil:
			a.changed(name, field, "field_added")
		case after[field] == nil:
			a.changed(name, field, "field_removed")
		default:
			x, y := *before[field], *after[field]
			if x.Required != y.Required {
				if y.Required {
					a.changed(name, field, "field_required")
				} else {
					a.changed(name, field, "field_optional")
				}
			}
			x.Required = y.Required
			if !reflect.DeepEqual(x, y) {
				a.changed(name, field, "field_changed")
			}
		}
	}
}

func (a *analysis) report(service string) *Report {
	r := &Report{Version: 1, Service: service, Operations: []Operation{}, Unknowns: []string{}}
	for reason := range a.unknowns {
		r.Unknowns = append(r.Unknowns, reason)
	}
	slices.Sort(r.Unknowns)
	for k, changes := range a.changes {
		slices.SortFunc(changes, func(x, y Change) int {
			return cmp.Or(cmp.Compare(x.Kind, y.Kind), cmp.Compare(x.Side, y.Side), cmp.Compare(x.Type, y.Type), cmp.Compare(x.Field, y.Field))
		})
		r.Operations = append(r.Operations, Operation{k.set, k.name, changes})
	}
	slices.SortFunc(r.Operations, func(x, y Operation) int {
		return cmp.Or(cmp.Compare(x.Set, y.Set), cmp.Compare(x.Name, y.Name))
	})
	return r
}
