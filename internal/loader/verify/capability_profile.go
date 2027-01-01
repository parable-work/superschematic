package verify

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// CapabilityUse is one place a schema source writes a core decorator or a
// core type wrapper. Neither survives into the IR under its name, so the
// readers collect the uses, as they collect import sites, and the pass
// holds them to the registry's capability profile. A reader collects them
// only when the registry has a profile.
//
// The TypeScript frontend names the one construct it resolved, with its
// position. A data form has properties in place of decorators and wrappers:
// its use names every construct that writes the property, and the property
// stands when the profile allows one of them.
type CapabilityUse struct {
	// Decorators are decorator names without the "@".
	Decorators []string
	// TypeWrappers are type wrapper names.
	TypeWrappers []string

	// File is the schema source file. Line and Col are the 1-based
	// position of the decorator or the wrapper, zero for a data form.
	File string
	Line int
	Col  int

	// Node is the path of the property in a data form
	// ("types.Order.fields[total].secret"), empty for the TypeScript form.
	Node string
}

// CheckCapabilityProfile holds a schema to the registry's capability
// profile alone (checkCapabilityProfile), which Run runs among the rest.
// The loader runs it before the passes that expand a schema's bundles and
// behaviors, so a schema that uses what the profile prohibits fails on that
// and nothing is built from the prohibited construct.
func CheckCapabilityProfile(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	// A nil registry is the core's, which has no profile.
	if in.Registry != nil {
		checkCapabilityProfile(schema, in, in.Registry, r)
	}
	return r
}

// checkCapabilityProfile reports every construct of the schema the
// registry's capability profile does not allow (registry.CapabilityProfile):
// the service's kind and the kinds of the services it references
// (ir.Schema.References), the behaviors and the bundles its types compose, and the core
// decorators and type wrappers its sources write (Input.CapabilityUses).
// Each finding names the profile and the construct, at the file that holds
// it, and at the line of a decorator or a wrapper of a TypeScript source. A
// registry with no profile reports nothing. A construct an extension
// registered is never prohibited, and neither is a behavior a bundle added
// as one of its parts: the bundle is what the schema wrote.
func checkCapabilityProfile(schema *ir.Schema, in Input, reg *registry.Registry, r *Result) {
	profile, ok := reg.CapabilityProfile()
	if !ok {
		return
	}
	seen := map[string]bool{}
	report := func(file string, line, col int, format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		key := fmt.Sprintf("%s:%d:%d:%s", file, line, col, msg)
		if seen[key] {
			return
		}
		seen[key] = true
		r.errorAt(file, line, col, "%s", msg)
	}

	if kind := string(schema.Kind); !reg.AllowsKind(kind) {
		report("", 0, 0, "service %s: schema kind %s is not allowed by capability profile %q (allowed kinds: %s)",
			schema.Name, kind, profile.Name, strings.Join(allowedKinds(reg), ", "))
	}
	for _, ref := range schema.References {
		if kind := string(ref.Kind); !reg.AllowsKind(kind) {
			report("", 0, 0, "service %s: referenced service %s is of schema kind %s, which capability profile %q does not allow", schema.Name, ref.Name, kind, profile.Name)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		for _, ref := range td.Bundles {
			if !reg.AllowsBundle(ref.Name) {
				report(td.Owner, 0, 0, "type %s: bundle %s is not allowed by capability profile %q", td.Name, ref.Name, profile.Name)
			}
		}
		for _, ref := range td.Behaviors {
			if ref.Bundle != "" || reg.AllowsBehavior(ref.Name) {
				continue
			}
			if ref.Field != "" {
				report(td.Owner, 0, 0, "type %s: field %s: behavior %s is not allowed by capability profile %q", td.Name, ref.Field, ref.Name, profile.Name)
				continue
			}
			report(td.Owner, 0, 0, "type %s: behavior %s is not allowed by capability profile %q", td.Name, ref.Name, profile.Name)
		}
	}

	for _, use := range in.CapabilityUses {
		if capabilityUseAllowed(use, profile) {
			continue
		}
		at := ""
		if use.Node != "" {
			at = use.Node + ": "
		}
		names := capabilityUseNames(use)
		if len(names) == 1 {
			report(use.File, use.Line, use.Col, "%s%s is not allowed by capability profile %q", at, names[0], profile.Name)
			continue
		}
		report(use.File, use.Line, use.Col, "%scapability profile %q allows none of %s, which write this property", at, profile.Name, strings.Join(names, ", "))
	}
}

// capabilityUseAllowed reports whether the profile lists one of the
// constructs the use names. A use that names none is allowed.
func capabilityUseAllowed(use CapabilityUse, profile registry.CapabilityProfile) bool {
	if len(use.Decorators) == 0 && len(use.TypeWrappers) == 0 {
		return true
	}
	for _, name := range use.Decorators {
		if slices.Contains(profile.Decorators, name) {
			return true
		}
	}
	for _, name := range use.TypeWrappers {
		if slices.Contains(profile.TypeWrappers, name) {
			return true
		}
	}
	return false
}

// capabilityUseNames names the use's constructs as a finding writes them:
// "@rawSql", "type wrapper Secret".
func capabilityUseNames(use CapabilityUse) []string {
	names := make([]string, 0, len(use.Decorators)+len(use.TypeWrappers))
	for _, name := range use.Decorators {
		names = append(names, "@"+name)
	}
	for _, name := range use.TypeWrappers {
		names = append(names, "type wrapper "+name)
	}
	return names
}

// allowedKinds are the registered kinds the registry's profile allows.
func allowedKinds(reg *registry.Registry) []string {
	var kinds []string
	for _, kind := range reg.Kinds() {
		if reg.AllowsKind(kind) {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}
