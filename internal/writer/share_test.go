package writer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestPlBuildShareRoundTrip: the links, guests, invitations and mentions of
// a database (#1360, #1348), and an API's sets over them, written in each
// format and read back, are the same expanded IR, and no format writes what
// the loader fills.
func TestPlBuildShareRoundTrip(t *testing.T) {
	db, err := loader.LoadService(tsFixtures + "/fixture-share-db")
	if err != nil {
		t.Fatal(err)
	}
	dependency := loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
		if name != db.Name {
			return nil, fmt.Errorf("no service %s", name)
		}
		return db, nil
	})
	for _, tc := range []struct {
		fixture, config string
		ts, added       []string
	}{
		{"fixture-share-db", `{"name": "fixture-share-db", "kind": "DB", "tenancy": {"table": "Workspace", "defaultScoped": true}, "outputs": {}}`,
			[]string{"@shareLinks()", "@invitations()", "@tenantMembers({ guests: true })", "public: true", "links: ShareLink", "@mentions<Page>({ people: Person, queue: PageMentions })"},
			[]string{"tokenHash", "acceptedAt", "PageMentionedPeople", "rowKey"}},
		{"fixture-share-plain-db", `{"name": "fixture-share-plain-db", "kind": "DB", "outputs": {}}`,
			[]string{`guest: "guest"`, "@shareLinks()", "public: true"}, []string{"tokenHash", "acceptedAt"}},
		{"fixture-share-api", `{"name": "fixture-share-api", "kind": "API", "dependencies": [{"name": "fixture-share-db", "kind": "DB"}], "tenancy": {"resolve": "host"}, "outputs": {}}`,
			[]string{"@shareLinkOperations(Page)", "@invitationOperations(Page", "@linkAccess()"},
			[]string{"RowShareLink", "RowInvitation", "RowShareLevel", "openToLinks", "shareLinkOperation\"", "RowMention"}},
	} {
		schema, err := loader.LoadService(tsFixtures+"/"+tc.fixture, dependency)
		if err != nil {
			t.Fatal(err)
		}
		// A method's @publicRoute has no written form, and a data file names
		// the tables its types take from beside those its sets serve.
		schema.OperationSets = slices.DeleteFunc(schema.OperationSets, func(set *ir.OperationSet) bool { return set.Name == "Site" })
		plBuildImports(schema)
		want := normalizeIR(t, schema)
		for _, format := range []Format{FormatTS, FormatJSON, FormatYAML} {
			t.Run(tc.fixture+"/"+string(format), func(t *testing.T) {
				dir := t.TempDir()
				if _, err := WriteService(schema, format, dir); err != nil {
					t.Fatalf("WriteService: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(tc.config+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				source := writtenSource(t, schema, format)
				if format == FormatTS {
					writeTSProject(t, dir, schema)
					for _, want := range tc.ts {
						if !strings.Contains(source, want) {
							t.Errorf("written ts lacks %q:\n%s", want, source)
						}
					}
				}
				for _, added := range tc.added {
					if strings.Contains(source, added) {
						t.Errorf("written %s carries the loader's %s", format, added)
					}
				}
				reloaded, err := loader.LoadService(dir, dependency)
				if err != nil {
					dumpService(t, dir)
					t.Fatalf("reloading %s output: %v", format, err)
				}
				plBuildImports(reloaded)
				if got := normalizeIR(t, reloaded); got != want {
					t.Errorf("IR mismatch after writing %s: %s", format, plBuildFirstDifference(want, got))
				}
			})
		}
	}
}

func plBuildImports(schema *ir.Schema) {
	for i := range schema.Imports {
		schema.Imports[i].Types = []string{"Board", "Note", "Page"}
	}
}

func plBuildFirstDifference(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := range w {
		if i >= len(g) || w[i] != g[i] {
			end := min(i+6, len(w), len(g))
			start := max(0, i-6)
			return fmt.Sprintf("line %d\nwant:\n%s\ngot:\n%s", i, strings.Join(w[start:end], "\n"), strings.Join(g[start:end], "\n"))
		}
	}
	return "the reloaded one is longer"
}
