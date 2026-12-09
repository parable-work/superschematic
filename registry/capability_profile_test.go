package registry

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// profileRegistry is a core registry that Finalize accepts: the default
// naming with the core's own auth provider, and a generator of each name
// the core kinds' pipelines list.
func profileRegistry(t *testing.T) *Registry {
	t.Helper()
	n := naming.Default()
	n.AuthProvider = sessionauth.Name
	reg := New(n)
	for _, name := range []string{"types", "sql", "orm", "api", "sdks", "envConfig", "stack", "site", "memorystore", "tasks"} {
		if err := reg.RegisterGenerator(GeneratorSpec{Name: name, Generate: noopGenerate}); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

// wholeCore is the profile that allows everything r holds, from its
// enumeration.
func wholeCore(r *Registry) CapabilityProfile {
	return CapabilityProfile{
		Name:         "whole",
		Kinds:        r.Kinds(),
		Decorators:   r.DecoratorNames(),
		TypeWrappers: r.TypeWrapperNames(),
		Behaviors:    r.BehaviorNames(),
		Bundles:      r.BundleNames(),
	}
}

// A registry with no profile narrows nothing, and Finalize accepts it.
func TestNoCapabilityProfileAllowsEverything(t *testing.T) {
	reg := profileRegistry(t)
	if err := reg.Finalize(); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.CapabilityProfile(); ok {
		t.Fatal("a registry no profile was registered with reports one")
	}
	table, _ := reg.Decorator("table", TargetType)
	if !reg.AllowsKind("Stack") || !reg.AllowsDecorator(table) || !reg.AllowsTypeWrapper("Secret") || !reg.AllowsBehavior("Workflow") || !reg.AllowsBundle("Reservation") {
		t.Fatal("a registry with no profile prohibits a core construct")
	}
}

// Every category of a profile is an allowlist: what it lists is allowed,
// and a category left empty or nil allows none of the core's constructs.
func TestCapabilityProfileCategoriesAreAllowlists(t *testing.T) {
	reg := profileRegistry(t)
	if err := reg.RegisterCapabilityProfile(CapabilityProfile{
		Name:         "hosted",
		Kinds:        []string{"General", "DB"},
		Decorators:   []string{"key", "table"},
		TypeWrappers: []string{"Validate"},
		Behaviors:    nil,
		Bundles:      []string{},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Finalize(); err != nil {
		t.Fatal(err)
	}
	profile, ok := reg.CapabilityProfile()
	if !ok || profile.Name != "hosted" || !slices.Equal(profile.Kinds, []string{"DB", "General"}) {
		t.Fatalf("CapabilityProfile() = %+v, %v", profile, ok)
	}
	// The copy is the caller's: changing it changes nothing.
	profile.Kinds[0] = "Stack"
	if reg.AllowsKind("Stack") {
		t.Fatal("a change to the returned profile reached the registry")
	}

	table, _ := reg.Decorator("table", TargetType)
	rawSQL, _ := reg.Decorator("rawSql", TargetType)
	fieldKey, _ := reg.Decorator("key", TargetField)
	classKey, _ := reg.Decorator("key", TargetType)
	checks := []struct {
		what string
		got  bool
		want bool
	}{
		{"kind DB", reg.AllowsKind("DB"), true},
		{"kind API", reg.AllowsKind("API"), false},
		{"@table", reg.AllowsDecorator(table), true},
		{"@rawSql", reg.AllowsDecorator(rawSQL), false},
		// A decorator's name covers every target and package.
		{"@key on a field", reg.AllowsDecorator(fieldKey), true},
		{"@key on a class", reg.AllowsDecorator(classKey), true},
		{"Validate", reg.AllowsTypeWrapper("Validate"), true},
		{"Secret", reg.AllowsTypeWrapper("Secret"), false},
		{"Workflow, with no behavior listed", reg.AllowsBehavior("Workflow"), false},
		{"Reservation, with no bundle listed", reg.AllowsBundle("Reservation"), false},
	}
	for _, check := range checks {
		if check.got != check.want {
			t.Errorf("%s: allowed = %v, want %v", check.what, check.got, check.want)
		}
	}
}

// narrowing is an extension with a kind, a decorator and a behavior of its
// own, which registers a profile that lists none of them.
type narrowing struct{}

func (narrowing) Name() string { return "narrowing" }

func (narrowing) Register(r *Registry) error {
	if err := r.RegisterKind(KindSpec{Name: "Ledger", Extension: "narrowing", StructRole: ir.RoleEmbeddedStruct}); err != nil {
		return err
	}
	if err := r.RegisterDecorator(DecoratorSpec{
		Name: "audited", Extension: "narrowing", Packages: []string{"@narrowing/schema"}, Target: TargetType,
		Apply: func(Node, []any, Site) error { return nil },
	}); err != nil {
		return err
	}
	if err := r.RegisterBehavior(BehaviorSpec{Extension: "narrowing", Declaration: declaration("narrowing.Tally", nil)}); err != nil {
		return err
	}
	return r.RegisterCapabilityProfile(CapabilityProfile{Name: "narrow", Kinds: []string{"General"}})
}

// A profile narrows the core alone: what an extension registers is allowed
// whether the profile lists it or not, and listing it is no error.
func TestCapabilityProfileNeverProhibitsAnExtensionsConstructs(t *testing.T) {
	reg := profileRegistry(t)
	if err := reg.Use(narrowing{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Finalize(); err != nil {
		t.Fatal(err)
	}
	profile, _ := reg.CapabilityProfile()
	if profile.Extension != "narrowing" {
		t.Fatalf("the profile's extension is %q, want the registering extension", profile.Extension)
	}
	audited, _ := reg.Decorator("audited", TargetType)
	if !reg.AllowsKind("Ledger") || !reg.AllowsDecorator(audited) || !reg.AllowsBehavior("narrowing.Tally") {
		t.Fatal("the profile prohibits a construct its own extension registered")
	}
	if reg.AllowsKind("DB") || reg.AllowsBehavior("Workflow") {
		t.Fatal("the profile allows a core construct it does not list")
	}

	// The enumeration lists the extension's names, and a profile built
	// from it is valid.
	listed := profileRegistry(t)
	if err := listed.RegisterKind(KindSpec{Name: "Ledger", Extension: "narrowing", StructRole: ir.RoleEmbeddedStruct}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(listed.Kinds(), "Ledger") {
		t.Fatal("Kinds() leaves out the extension's kind")
	}
	if err := listed.RegisterCapabilityProfile(wholeCore(listed)); err != nil {
		t.Fatal(err)
	}
	if err := listed.Finalize(); err != nil {
		t.Fatalf("a profile of everything the registry enumerates: %v", err)
	}
}

// Finalize fails on a profile that names what no one registered, and names
// every such construct, by category and sorted, not the first alone.
func TestFinalizeRejectsAProfileThatNamesUnregisteredConstructs(t *testing.T) {
	reg := profileRegistry(t)
	if err := reg.RegisterCapabilityProfile(CapabilityProfile{
		Name:         "hosted",
		Kinds:        []string{"Web", "DB", "Batch"},
		Decorators:   []string{"zebra", "table", "@key", "apple"},
		TypeWrappers: []string{"Wrap", "Validate"},
		Behaviors:    []string{"Workflow", "Nope", ""},
		Bundles:      []string{"Pack", "Reservation", "Pack"},
	}); err != nil {
		t.Fatalf("RegisterCapabilityProfile checks no name: %v", err)
	}
	err := reg.Finalize()
	const want = `registry: capability profile "hosted" names constructs that are not registered: ` +
		`kinds "Batch", "Web"; decorators "@key", "apple", "zebra"; type wrappers "Wrap"; behaviors "", "Nope"; bundles "Pack"`
	if err == nil || err.Error() != want {
		t.Fatalf("Finalize() = %v\nwant %s", err, want)
	}
	// A registry that failed to finalize stays open and stays failed.
	if err := reg.Finalize(); err == nil {
		t.Fatal("a second Finalize passed")
	}
}

// One registry holds one profile. The second registration is an error that
// names both, and Finalize fails on it even when the caller dropped that
// error.
func TestFinalizeRejectsASecondProfile(t *testing.T) {
	reg := profileRegistry(t)
	if err := reg.RegisterCapabilityProfile(CapabilityProfile{Name: "hosted", Extension: "platform", Kinds: []string{"DB"}}); err != nil {
		t.Fatal(err)
	}
	const want = `registry: capability profile "hosted" is already registered by extension platform; "sandbox" cannot be registered as well by extension other: a registry holds one capability profile`
	err := reg.RegisterCapabilityProfile(CapabilityProfile{Name: "sandbox", Extension: "other", Kinds: []string{"API"}})
	if err == nil || err.Error() != want {
		t.Fatalf("second RegisterCapabilityProfile = %v\nwant %s", err, want)
	}
	if err := reg.Finalize(); err == nil || err.Error() != want {
		t.Fatalf("Finalize() = %v\nwant %s", err, want)
	}
	// The first profile stands: the second replaced nothing.
	if profile, _ := reg.CapabilityProfile(); profile.Name != "hosted" {
		t.Fatalf("the registry holds profile %q", profile.Name)
	}
}

// A profile needs a name, cannot be registered after Finalize, and must
// leave a schema kind: with none no service could load.
func TestCapabilityProfileRegistrationRules(t *testing.T) {
	reg := profileRegistry(t)
	if err := reg.RegisterCapabilityProfile(CapabilityProfile{Kinds: []string{"DB"}}); err == nil || !strings.Contains(err.Error(), "has no name") {
		t.Fatalf("a profile with no name: %v", err)
	}
	if err := reg.RegisterCapabilityProfile(CapabilityProfile{Name: "empty", Decorators: []string{"table"}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Finalize(); err == nil || !strings.Contains(err.Error(), `capability profile "empty" allows no schema kind`) {
		t.Fatalf("Finalize() of a profile with no kind = %v", err)
	}

	done := profileRegistry(t)
	if err := done.Finalize(); err != nil {
		t.Fatal(err)
	}
	if err := done.RegisterCapabilityProfile(CapabilityProfile{Name: "late", Kinds: []string{"DB"}}); err == nil || !strings.Contains(err.Error(), "after Finalize") {
		t.Fatalf("a profile registered after Finalize: %v", err)
	}
}

// The enumeration helpers return sorted lists of their own, the same before
// and after Finalize: a caller that changes one changes nothing.
func TestCapabilityEnumerationReturnsSortedCopies(t *testing.T) {
	reg := profileRegistry(t)
	before := wholeCore(reg)
	if err := reg.Finalize(); err != nil {
		t.Fatal(err)
	}
	lists := map[string]func() []string{
		"Kinds":            reg.Kinds,
		"DecoratorNames":   reg.DecoratorNames,
		"TypeWrapperNames": reg.TypeWrapperNames,
		"BehaviorNames":    reg.BehaviorNames,
		"BundleNames":      reg.BundleNames,
	}
	wants := map[string][]string{
		"Kinds": before.Kinds, "DecoratorNames": before.Decorators, "TypeWrapperNames": before.TypeWrappers,
		"BehaviorNames": before.Behaviors, "BundleNames": before.Bundles,
	}
	for name, list := range lists {
		got := list()
		if len(got) == 0 {
			t.Errorf("%s() is empty", name)
			continue
		}
		if !sort.StringsAreSorted(got) {
			t.Errorf("%s() is not sorted: %v", name, got)
		}
		if !slices.Equal(got, wants[name]) {
			t.Errorf("%s() changed across Finalize", name)
		}
		if len(slices.Compact(slices.Clone(got))) != len(got) {
			t.Errorf("%s() repeats a name: %v", name, got)
		}
		got[0] = "changed"
		if list()[0] == "changed" {
			t.Errorf("%s() returned the registry's own list", name)
		}
	}
	// A decorator registered for several targets is one name.
	if n := len(slices.DeleteFunc(reg.DecoratorNames(), func(name string) bool { return name != "auth" })); n != 1 {
		t.Errorf("DecoratorNames() lists auth %d times", n)
	}
	for _, name := range []string{"Validate", "Relation", "RefersTo", "Variant"} {
		if !reg.IsTypeWrapper(name) {
			t.Errorf("%s is not a type wrapper of the registry", name)
		}
	}
}

// classification is what a downstream platform keeps beside its extension:
// the profile it registers and the core constructs it has looked at and
// decided against.
type classification struct {
	allowed    CapabilityProfile
	prohibited CapabilityProfile
}

// unclassified lists every construct the registry holds that the
// classification neither allows nor prohibits: the test a downstream
// platform runs in CI, written from the enumeration helpers alone.
func unclassified(reg *Registry, c classification) []string {
	var out []string
	check := func(category string, registered, allowed, prohibited []string) {
		for _, name := range registered {
			if !slices.Contains(allowed, name) && !slices.Contains(prohibited, name) {
				out = append(out, category+" "+name)
			}
		}
	}
	check("kind", reg.Kinds(), c.allowed.Kinds, c.prohibited.Kinds)
	check("decorator", reg.DecoratorNames(), c.allowed.Decorators, c.prohibited.Decorators)
	check("type wrapper", reg.TypeWrapperNames(), c.allowed.TypeWrappers, c.prohibited.TypeWrappers)
	check("behavior", reg.BehaviorNames(), c.allowed.Behaviors, c.prohibited.Behaviors)
	check("bundle", reg.BundleNames(), c.allowed.Bundles, c.prohibited.Bundles)
	return out
}

// The enumeration helpers are enough for a downstream exhaustiveness
// check: a platform that has classified every core construct passes, and a
// core that gains a decorator, a behavior and a kind fails the check with
// each one named until the platform classifies it.
func TestDownstreamExhaustivenessCheck(t *testing.T) {
	today := profileRegistry(t)
	whole := wholeCore(today)
	c := classification{
		allowed: CapabilityProfile{
			Name:         "hosted",
			Kinds:        []string{"API", "DB", "General"},
			Decorators:   []string{"key", "rest", "table"},
			TypeWrappers: []string{"Nullable", "Validate"},
			Behaviors:    []string{"Workflow"},
		},
	}
	// Everything else the platform has seen and decided against.
	c.prohibited = CapabilityProfile{
		Kinds:        without(whole.Kinds, c.allowed.Kinds),
		Decorators:   without(whole.Decorators, c.allowed.Decorators),
		TypeWrappers: without(whole.TypeWrappers, c.allowed.TypeWrappers),
		Behaviors:    without(whole.Behaviors, c.allowed.Behaviors),
		Bundles:      whole.Bundles,
	}
	if err := today.RegisterCapabilityProfile(c.allowed); err != nil {
		t.Fatal(err)
	}
	if err := today.Finalize(); err != nil {
		t.Fatal(err)
	}
	if got := unclassified(today, c); len(got) != 0 {
		t.Fatalf("every construct is classified, and the check reports %v", got)
	}

	// The next release of the core: a decorator, a behavior and a kind the
	// platform has not seen.
	upgraded := profileRegistry(t)
	if err := upgraded.RegisterDecorator(DecoratorSpec{
		Name: "shiny", Packages: []string{pkgSchema}, Target: TargetType,
		Apply: func(Node, []any, Site) error { return nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.RegisterBehavior(BehaviorSpec{Declaration: declaration("Glow", nil)}); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.RegisterKind(KindSpec{Name: "Widget", StructRole: ir.RoleEmbeddedStruct}); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.RegisterCapabilityProfile(c.allowed); err != nil {
		t.Fatal(err)
	}
	// The profile is still valid, and still prohibits what it does not
	// list: the new constructs are closed until someone allows them.
	if err := upgraded.Finalize(); err != nil {
		t.Fatal(err)
	}
	shiny, _ := upgraded.Decorator("shiny", TargetType)
	if upgraded.AllowsDecorator(shiny) || upgraded.AllowsBehavior("Glow") || upgraded.AllowsKind("Widget") {
		t.Fatal("a construct the profile does not list is allowed")
	}
	got := unclassified(upgraded, c)
	want := []string{"kind Widget", "decorator shiny", "behavior Glow"}
	if !slices.Equal(got, want) {
		t.Fatalf("unclassified after the upgrade = %v, want %v", got, want)
	}
}

// without returns names with each of drop removed.
func without(names, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(drop, name) })
}
