package agentcatalog

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/registry"
)

// profiled is the core registry with a capability profile registered.
func profiled(t *testing.T, profile registry.CapabilityProfile) *registry.Registry {
	t.Helper()
	reg := registry.New(naming.Naming{})
	if err := generator.RegisterCore(reg); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterCapabilityProfile(profile); err != nil {
		t.Fatal(err)
	}
	if err := reg.Finalize(); err != nil {
		t.Fatal(err)
	}
	return reg
}

// everything is the profile that allows all the core holds.
func everything() registry.CapabilityProfile {
	core := registry.New(naming.Naming{})
	return registry.CapabilityProfile{
		Name:         "whole",
		Kinds:        core.Kinds(),
		Decorators:   core.DecoratorNames(),
		TypeWrappers: core.TypeWrapperNames(),
		Behaviors:    core.BehaviorNames(),
		Bundles:      core.BundleNames(),
	}
}

// A profile that prohibits nothing changes no catalog: the filter only
// takes away.
func TestCatalogsOfAProfileOfEverythingAreUnchanged(t *testing.T) {
	plain := generator.CoreRegistry(naming.Naming{})
	whole := profiled(t, everything())
	if prohibitionsOf(whole) != nil {
		t.Fatal("a profile of everything prohibits something")
	}
	for _, name := range Names() {
		if render(t, name, whole) != render(t, name, plain) {
			t.Errorf("catalog %s changed under a profile of everything", name)
		}
	}
}

// The decorator catalog of a profiled registry has an entry for each
// decorator the profile allows and none for any other, lists the kinds the
// profile allows, and prints a type wrapper with the types of its
// arguments only when the profile allows the wrapper.
func TestDecoratorCatalogFollowsTheProfile(t *testing.T) {
	profile := registry.CapabilityProfile{
		Name:         "hosted",
		Kinds:        []string{"DB", "General"},
		Decorators:   []string{"key", "table"},
		TypeWrappers: []string{"Relation", "Validate"},
	}
	reg := profiled(t, profile)
	catalog := render(t, Decorators, reg)
	for _, spec := range reg.Decorators() {
		entry := "\n### `@" + spec.Name + "`\n"
		if got, want := strings.Contains(catalog, entry), reg.AllowsDecorator(spec); got != want {
			t.Errorf("@%s: entry present = %v, allowed = %v", spec.Name, got, want)
		}
	}
	for _, want := range []string{
		"| `@superschematic/db` | DB |\n",
		"| `@superschematic/schema` | DB, General |\n",
		"type Relation<T, Opts extends RelationOptions<T> = {}>",
		// The types a kept wrapper's arguments name stay with it.
		"type RelationOptions<T = any> = { onDelete?: OnDeleteAction; within?: Within<T> }",
		"type Within<", "type ValidateConfig<T = unknown> = {",
	} {
		if !strings.Contains(catalog, want) {
			t.Errorf("the catalog lost %q", want)
		}
	}
	for _, gone := range []string{
		// A package no allowed kind may import has no row and no section.
		"| `@superschematic/api` |", "## `@superschematic/api`", "## `@superschematic/stack`",
		"type Secret<T>", "type HasMany<T>", "type Workflow<",
		// A prohibited wrapper's config type goes with it.
		"FileUploadConfig", "WorkflowConfig",
	} {
		if strings.Contains(catalog, gone) {
			t.Errorf("the catalog still holds %q", gone)
		}
	}
}

// The behavior catalog of a profiled registry has a section and a config
// type for each behavior the profile allows and for no other.
func TestBehaviorCatalogFollowsTheProfile(t *testing.T) {
	reg := profiled(t, registry.CapabilityProfile{
		Name:       "hosted",
		Kinds:      []string{"General"},
		Decorators: []string{"behavior"},
		Behaviors:  []string{"Comments", "Workflow"},
	})
	catalog := render(t, Behaviors, reg)
	for _, want := range []string{"\n## `Workflow`\n", "\n## `Comments`\n", "Workflow: WorkflowConfig;", "interface CommentsConfig", "interface WorkflowConfig"} {
		if !strings.Contains(catalog, want) {
			t.Errorf("the catalog lost %q", want)
		}
	}
	for _, name := range reg.BehaviorNames() {
		if reg.AllowsBehavior(name) {
			continue
		}
		for _, gone := range []string{"## `" + name + "`", "  " + name + ": ", "interface " + name + "Config"} {
			if strings.Contains(catalog, gone) {
				t.Errorf("the catalog still holds %q", gone)
			}
		}
	}
}

const scrubbed = "`@rawSql`, `Secret<T>`, `Timers`"

// scrub takes out of a page what names a prohibited construct as code, by
// the kind of block that names it, and leaves the rest as it was written.
func TestScrub(t *testing.T) {
	reg := profiled(t, registry.CapabilityProfile{
		Name:         "hosted",
		Kinds:        []string{"DB"},
		Decorators:   []string{"key", "table", "tableOperation"},
		TypeWrappers: []string{"Validate"},
		Behaviors:    []string{"Workflow"},
	})
	p := prohibitionsOf(reg)
	if p == nil {
		t.Fatal("the profile prohibits nothing")
	}
	page := strings.Join([]string{
		"# Page",
		"",
		"A table has a `@key`. It may carry `@rawSql` too. And a `Validate<T, C>`",
		"field, which is plain text. A Secret is a word here, not code.",
		"",
		"## Tables",
		"",
		"| Need | Declare |",
		"| --- | --- |",
		"| A table | `@table` |",
		"| Raw SQL | `@rawSql({ ... })` |",
		"| A route over a table | `@tableOperation` |",
		"",
		"- `@key` marks the key.",
		"- `Secret<string>` hides a value,",
		"  on a second line.",
		"- `Workflow<{ ... }>` is a behavior.",
		"",
		"```ts",
		"type Secret<T> = T",
		"```",
		"",
		"The comment of the declaration above.",
		"",
		"```ts",
		"type Validate<T, C> = T",
		"```",
		"",
		"Its comment stays.",
		"",
		"## `Timers`",
		"",
		"Everything under a prohibited heading goes.",
		"",
		"### Fields",
		"",
		"- `deadline`",
		"",
		"## Only prohibited rows",
		"",
		"| Need | Declare |",
		"| --- | --- |",
		"| Deadlines | `implements Timers<Ticket, { ... }>` |",
		"| A bundle | \"Reservation\" |",
		"",
		"## Last",
		"",
		"Text with an address, a@rawSql.example, and @superschematic/db, stays.",
		"",
	}, "\n")
	want := strings.Join([]string{
		"# Page",
		"",
		"A table has a `@key`. And a `Validate<T, C>` field, which is plain text.",
		"A Secret is a word here, not code.",
		"",
		"## Tables",
		"",
		"| Need | Declare |",
		"| --- | --- |",
		"| A table | `@table` |",
		"| A route over a table | `@tableOperation` |",
		"",
		"- `@key` marks the key.",
		"- `Workflow<{ ... }>` is a behavior.",
		"",
		"```ts",
		"type Validate<T, C> = T",
		"```",
		"",
		"Its comment stays.",
		"",
		"## Last",
		"",
		"Text with an address, a@rawSql.example, and @superschematic/db, stays.",
		"",
	}, "\n")
	got := string(scrub([]byte(page), p))
	if got != want {
		t.Fatalf("scrub:\n%s\nwant:\n%s", got, want)
	}
	if p.mentions(got) {
		t.Fatal("the scrubbed page still names a prohibited construct")
	}
	if !p.mentions(scrubbed) {
		t.Fatal("the prohibitions do not match what the profile prohibits")
	}
	// A page that names nothing prohibited comes back as it went in.
	clean := "# Page\n\nA table has a `@key`.\n\n\n- one\n- two\n"
	if got := string(scrub([]byte(clean), p)); got != "# Page\n\nA table has a `@key`.\n\n- one\n- two\n" {
		t.Fatalf("scrub of a clean page: %q", got)
	}
}

// A name two categories register is prohibited only when the profile
// allows it in neither: the bundle Assignment keeps the behavior of that
// name on the page.
func TestANameAllowedInOneCategoryIsNotScrubbed(t *testing.T) {
	bundle := profiled(t, registry.CapabilityProfile{Name: "hosted", Kinds: []string{"DB"}, Bundles: []string{"Assignment"}})
	if p := prohibitionsOf(bundle); p.name("Assignment") || p.mentions("`Assignment`") {
		t.Fatal("Assignment is prohibited though the profile allows the bundle")
	}
	neither := profiled(t, registry.CapabilityProfile{Name: "hosted", Kinds: []string{"DB"}})
	if p := prohibitionsOf(neither); !p.name("Assignment") || !p.mentions("`Assignment`") {
		t.Fatal("Assignment is not prohibited though the profile allows neither the bundle nor the behavior")
	}
}
