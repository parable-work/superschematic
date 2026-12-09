package tsreader

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/registry"
)

// The type wrappers the registry lists, which a capability profile may
// name, are the ones the frontend reads: the wrappers of a field's type,
// RequiredNull and Variant. A wrapper added to one and not the other fails
// here.
func TestRegistryTypeWrappersAreTheOnesTheFrontendReads(t *testing.T) {
	read := []string{"RequiredNull", "Variant"}
	for name := range wrapperNames {
		read = append(read, name)
	}
	sort.Strings(read)
	if listed := registry.New(naming.Default()).TypeWrapperNames(); !slices.Equal(listed, read) {
		t.Fatalf("the registry lists the type wrappers\n%v\nand the frontend reads\n%v", listed, read)
	}
}

// usesOf is the uses the frontend collects from a fixture service, each as
// "file:line:col name".
func usesOf(t *testing.T, fixture string, reg *registry.Registry) []string {
	t.Helper()
	dir := filepath.Join("testdata", "services", fixture)
	_, _, in, err := LoadServiceWithConfig(dir, WithRegistry(reg))
	if err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, use := range in.CapabilityUses {
		if use.Node != "" {
			t.Errorf("a TypeScript use names a node: %+v", use)
		}
		rel, ok := strings.CutPrefix(use.File, filepath.ToSlash(abs)+"/")
		if !ok {
			t.Errorf("a use outside the service's directory: %s", use.File)
		}
		for _, name := range use.Decorators {
			out = append(out, fmt.Sprintf("%s:%d:%d @%s", rel, use.Line, use.Col, name))
		}
		for _, name := range use.TypeWrappers {
			out = append(out, fmt.Sprintf("%s:%d:%d %s", rel, use.Line, use.Col, name))
		}
	}
	return out
}

// The frontend collects the core decorators and type wrappers a service's
// own sources write, each at its position and once, only for a registry
// with a capability profile.
func TestCapabilityUsesAreCollectedForAProfile(t *testing.T) {
	if uses := usesOf(t, "fixture-barrier-db", registry.New(naming.Default())); len(uses) != 0 {
		t.Fatalf("uses collected with no profile: %v", uses)
	}
	reg := registry.New(naming.Default())
	if err := reg.RegisterCapabilityProfile(registry.CapabilityProfile{Name: "hosted", Kinds: []string{"DB"}}); err != nil {
		t.Fatal(err)
	}
	// The collection is the frontend's, whatever the profile allows: the
	// verification pass decides.
	got := usesOf(t, "fixture-barrier-db", reg)
	want := []string{
		"src/rollouts.schema.ts:17:3 @key",
		"src/rollouts.schema.ts:18:7 AutoGenerate",
		"src/rollouts.schema.ts:20:11 HasMany",
		"src/rollouts.schema.ts:26:3 @key",
		"src/rollouts.schema.ts:27:7 AutoGenerate",
		"src/rollouts.schema.ts:29:12 Relation",
	}
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("uses:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A class another service declares, which the frontend resolves for a
// @source view, is that service's: its decorators and wrappers are not
// this service's uses.
func TestCapabilityUsesLeaveOutAnotherServicesClasses(t *testing.T) {
	reg := registry.New(naming.Default())
	if err := reg.RegisterCapabilityProfile(registry.CapabilityProfile{Name: "hosted", Kinds: []string{"API"}}); err != nil {
		t.Fatal(err)
	}
	uses := usesOf(t, "fixture-access-api", reg)
	if len(uses) == 0 {
		t.Fatal("the API fixture writes no decorator")
	}
	for _, use := range uses {
		// The fixture's views are @source views of fixture-access-db's
		// tables, whose keys are @key AutoGenerate<...> fields.
		if strings.HasSuffix(use, " @key") || strings.HasSuffix(use, " AutoGenerate") {
			t.Errorf("a use of the database's class: %s", use)
		}
	}
}
