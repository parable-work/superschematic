package registry

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// CapabilityProfile narrows the core to a curated subset: the schema kinds,
// decorators, type wrappers, behaviors and bundles a schema may use in a
// binary that registers it. It is plain data. An extension registers one
// with RegisterCapabilityProfile, and the loader, `superschematic catalog`
// and `superschematic json-schema` all read it, so what the binary teaches
// is what it accepts.
//
// Every category is an allowlist, and an empty or nil one allows none of the
// core's constructs of that category. That differs from the Kinds lists of
// the specs in this package, where nil means no restriction: a profile
// exists to narrow, and a category left out by mistake must not open every
// construct of it. A profile that means to allow a whole category lists it
// from the registry's enumeration (Kinds, DecoratorNames, TypeWrapperNames,
// BehaviorNames, BundleNames).
//
// A profile narrows the core alone. What an extension registers, a kind, a
// decorator or a behavior, is never prohibited: whoever assembles the
// binary linked the extension. A profile may still list such a name, which
// changes nothing, so a list built from the registry's enumeration is a
// valid profile.
//
// Every name must be registered when Finalize runs. Finalize fails on a
// profile that names anything else, and lists every such name.
type CapabilityProfile struct {
	// Name identifies the profile in diagnostics: "hosted".
	Name string
	// Extension is the registering extension's Name(). Use fills it in
	// for a profile registered from an extension's Register.
	Extension string

	// Kinds are the schema kinds a service may have and a schema may
	// reference: "DB", "API".
	Kinds []string
	// Decorators are decorator names without the "@": "table", "rest". A
	// name covers every target and authoring package the core registers
	// it for.
	Decorators []string
	// TypeWrappers are the type wrappers of the core's authoring packages
	// a field's, an argument's or a result's type may be written with:
	// "Validate", "Relation".
	TypeWrappers []string
	// Behaviors are the behaviors a type may compose, by @behavior, by a
	// field's type or by implements: "Workflow". A behavior a bundle adds
	// as one of its parts is the bundle's and needs no entry here.
	Behaviors []string
	// Bundles are the bundles a table may implement: "Reservation".
	Bundles []string
}

// clone returns p with lists of its own, sorted.
func (p CapabilityProfile) clone() CapabilityProfile {
	sorted := func(names []string) []string {
		out := slices.Clone(names)
		sort.Strings(out)
		return out
	}
	p.Kinds = sorted(p.Kinds)
	p.Decorators = sorted(p.Decorators)
	p.TypeWrappers = sorted(p.TypeWrappers)
	p.Behaviors = sorted(p.Behaviors)
	p.Bundles = sorted(p.Bundles)
	return p
}

// RegisterCapabilityProfile installs the profile that narrows the core. It
// needs a Name. One registry holds one profile: a second registration is an
// error that names both, and Finalize returns it too, so two extensions
// that each bring a profile fail at assembly even when the caller drops the
// error. The names a profile lists are checked by Finalize, once everything
// is registered, so an extension may register its profile before the
// extensions whose constructs it lists.
func (r *Registry) RegisterCapabilityProfile(p CapabilityProfile) error {
	if err := r.registrable("capability profile " + p.Name); err != nil {
		return err
	}
	if p.Name == "" {
		return fmt.Errorf("registry: capability profile has no name")
	}
	if p.Extension == "" {
		p.Extension = r.registering
	}
	if r.profile != nil {
		err := fmt.Errorf("registry: capability profile %q is already registered%s; %q cannot be registered as well%s: a registry holds one capability profile",
			r.profile.Name, byExtension(r.profile.Extension), p.Name, byExtension(p.Extension))
		if r.failed == nil {
			r.failed = err
		}
		return err
	}
	owned := p.clone()
	r.profile = &owned
	r.noteExtension(p.Extension)
	return nil
}

// byExtension is " by extension <name>", or nothing for a profile that
// names no extension.
func byExtension(name string) string {
	if name == "" {
		return ""
	}
	return " by extension " + name
}

// CapabilityProfile returns the registered profile, each list sorted, and
// false when the registry has none: nothing is narrowed.
func (r *Registry) CapabilityProfile() (CapabilityProfile, bool) {
	if r.profile == nil {
		return CapabilityProfile{}, false
	}
	return r.profile.clone(), true
}

// AllowsKind reports whether the registry's capability profile lets a
// service have, or a schema reference, the schema kind: always when no
// profile is registered or an extension registered the kind, else when the
// profile lists it.
func (r *Registry) AllowsKind(kind string) bool {
	if r.profile == nil {
		return true
	}
	if spec, ok := r.kinds[kind]; ok && spec.Extension != "" {
		return true
	}
	return slices.Contains(r.profile.Kinds, kind)
}

// AllowsDecorator reports whether the registry's capability profile lets a
// schema write the decorator: always when no profile is registered or the
// spec is an extension's, else when the profile lists its name.
func (r *Registry) AllowsDecorator(spec DecoratorSpec) bool {
	if r.profile == nil || spec.Extension != "" {
		return true
	}
	return slices.Contains(r.profile.Decorators, spec.Name)
}

// AllowsTypeWrapper reports whether the registry's capability profile lets
// a schema write the type wrapper: always when no profile is registered,
// else when the profile lists it.
func (r *Registry) AllowsTypeWrapper(name string) bool {
	if r.profile == nil {
		return true
	}
	return slices.Contains(r.profile.TypeWrappers, name)
}

// AllowsBehavior reports whether the registry's capability profile lets a
// type compose the behavior: always when no profile is registered or an
// extension registered the behavior, else when the profile lists it.
func (r *Registry) AllowsBehavior(name string) bool {
	if r.profile == nil {
		return true
	}
	if b, ok := r.behaviors[name]; ok && b.Extension != "" {
		return true
	}
	return slices.Contains(r.profile.Behaviors, name)
}

// AllowsBundle reports whether the registry's capability profile lets a
// table implement the bundle: always when no profile is registered, else
// when the profile lists it.
func (r *Registry) AllowsBundle(name string) bool {
	if r.profile == nil {
		return true
	}
	return slices.Contains(r.profile.Bundles, name)
}

// DecoratorNames returns the name of every registered decorator, the
// core's and the extensions', once each and sorted. A name registered for
// several targets or packages appears once, as a CapabilityProfile lists
// it. It is safe to call after Finalize.
func (r *Registry) DecoratorNames() []string {
	seen := make(map[string]bool, len(r.decorators))
	names := make([]string, 0, len(r.decorators))
	for key := range r.decorators {
		if !seen[key.name] {
			seen[key.name] = true
			names = append(names, key.name)
		}
	}
	sort.Strings(names)
	return names
}

// BundleNames returns the registered bundle names, sorted. It is safe to
// call after Finalize.
func (r *Registry) BundleNames() []string {
	names := make([]string, 0, len(r.bundles))
	for name := range r.bundles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// checkCapabilityProfile rejects a profile that names a construct no one
// registered, with every such name, by category and sorted: a misspelt name
// would otherwise allow nothing and say nothing. It also rejects a profile
// under which no schema kind is left, since no service could load.
func (r *Registry) checkCapabilityProfile() error {
	if r.profile == nil {
		return nil
	}
	p := r.profile
	decorators := map[string]bool{}
	for key := range r.decorators {
		decorators[key.name] = true
	}
	categories := []struct {
		label      string
		names      []string
		registered func(string) bool
	}{
		{"kinds", p.Kinds, func(name string) bool { _, ok := r.kinds[name]; return ok }},
		{"decorators", p.Decorators, func(name string) bool { return decorators[name] }},
		{"type wrappers", p.TypeWrappers, func(name string) bool { return r.typeWrappers[name] }},
		{"behaviors", p.Behaviors, func(name string) bool { _, ok := r.behaviors[name]; return ok }},
		{"bundles", p.Bundles, func(name string) bool { _, ok := r.bundles[name]; return ok }},
	}
	var unknown []string
	for _, category := range categories {
		var missing []string
		for _, name := range category.names {
			if !category.registered(name) && !slices.Contains(missing, name) {
				missing = append(missing, name)
			}
		}
		if len(missing) == 0 {
			continue
		}
		sort.Strings(missing)
		quoted := make([]string, len(missing))
		for i, name := range missing {
			quoted[i] = fmt.Sprintf("%q", name)
		}
		unknown = append(unknown, category.label+" "+strings.Join(quoted, ", "))
	}
	if len(unknown) > 0 {
		return fmt.Errorf("registry: capability profile %q names constructs that are not registered: %s", p.Name, strings.Join(unknown, "; "))
	}
	for _, kind := range r.Kinds() {
		if r.AllowsKind(kind) {
			return nil
		}
	}
	return fmt.Errorf("registry: capability profile %q allows no schema kind, so no service could load (registered kinds: %v)", p.Name, r.Kinds())
}
