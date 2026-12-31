package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/loader"
)

// TestAudienceSourceIsReadBack: the source of an @audience reads back out of
// its trigger's function on Postgres and out of both of its triggers on
// SQLite, whatever the table's options, and out of none of a cascade's. A
// plan tells by it that an owner or a parent changed.
func TestAudienceSourceIsReadBack(t *testing.T) {
	triggers := map[string]AudienceTrigger{}
	parents := 0
	services, err := os.ReadDir(fixturesDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range services {
		name := service.Name()
		if !audienceFixture(t, filepath.Join(fixturesDir, name)) {
			continue
		}
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out, err := Generate(schema, Options{SchemaName: name})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, trigger := range out.AudienceTriggers {
			triggers[name+"/"+trigger.Table] = trigger
			if trigger.Parent != "" {
				parents++
			}
		}
		for _, cascade := range out.AudienceCascades {
			definitions := []string{cascade.FunctionSQL()}
			if sqlite, err := cascade.SQLiteTrigger(out.AudienceTriggers, sqliteQuote); err == nil {
				definitions = append(definitions, sqlite.Definition)
			}
			for _, definition := range definitions {
				if source, ok := ReadAudienceSource(definition); ok || !IsAudienceCascade(definition) {
					t.Errorf("%s: %s's cascade reads as the audience %+v", name, cascade.Table, source)
				}
			}
		}
	}
	if len(triggers) < 20 || parents < 8 {
		t.Fatalf("the fixtures have %d @audience tables, and %d of them inherit", len(triggers), parents)
	}
	// Names a database takes quoted alone.
	odd := triggers["fixture-access-db/document"]
	odd.Owner, odd.Parent, odd.ParentColumn = `"Who ""owns"" it"`, `"order"`, `"parent;order id"`
	triggers["odd names"] = odd
	odd.TenantScoped, odd.ParentTenantScoped = true, true
	triggers["odd names with tenants"] = odd
	for name, trigger := range triggers {
		definitions := map[string]string{"Postgres": trigger.FunctionSQL()}
		for _, sqlite := range trigger.SQLiteTriggers(sqliteQuote) {
			definitions[sqlite.Name] = sqlite.Definition
		}
		if len(definitions) != 3 {
			t.Fatalf("%s has %d definitions", name, len(definitions))
		}
		for of, definition := range definitions {
			if got, ok := ReadAudienceSource(definition); !ok || got != trigger.Source() || IsAudienceCascade(definition) {
				t.Errorf("%s, %s: read %+v, want %+v:\n%s", name, of, got, trigger.Source(), definition)
			}
		}
	}
}

// audienceFixture reports whether a source of the service in dir declares
// an @audience.
func audienceFixture(t *testing.T, dir string) bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "src", "*.schema.*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if source, err := os.ReadFile(file); err != nil {
			t.Fatal(err)
		} else if strings.Contains(string(source), "@audience") {
			return true
		}
	}
	return false
}

// TestAudienceSourceOfReleasedModels: a model recorded by an older compiler
// holds the trigger as that compiler wrote it. released.sql has what each
// commit that changed the text wrote, of tables of the fixtures, under a
// line that says the owner, the parent and the parent's column.
func TestAudienceSourceOfReleasedModels(t *testing.T) {
	released, err := os.ReadFile(filepath.Join("testdata", "audience", "released.sql"))
	if err != nil {
		t.Fatal(err)
	}
	definitions := strings.Split(string(released), "== ")[1:]
	if len(definitions) != 8 {
		t.Fatalf("released.sql has %d definitions", len(definitions))
	}
	for _, each := range definitions {
		header, definition, _ := strings.Cut(each, "\n")
		fields := strings.Split(header, "|")
		want := AudienceSource{Owner: sqlutil.Unquote(fields[1]), Parent: fields[2], ParentColumn: fields[3]}
		if got, ok := ReadAudienceSource(definition); !ok || got != want {
			t.Errorf("%s: read %+v, want %+v:\n%s", fields[0], got, want, definition)
		}
	}
}

// TestLevelsKeyFrom: the key of a table's levels with its source changed is
// the key of the table with that source, and any other text stays.
func TestLevelsKeyFrom(t *testing.T) {
	trigger := AudienceTrigger{Owner: "owner_id", Parent: "folder", ParentColumn: "folder_id", Levels: []AudienceLevel{{Name: "edit"}}, Public: true, Links: true}
	for _, to := range []AudienceTrigger{
		{Owner: `"order"`, Parent: "folder", ParentColumn: "folder_id"},
		{Owner: "owner_id", Parent: `"Shelf"`, ParentColumn: "shelf_id"},
		{Owner: "owner_id"},
	} {
		to.Levels, to.Public, to.Links = trigger.Levels, trigger.Public, trigger.Links
		if got := LevelsKeyFrom(trigger.LevelsKey(), trigger.Source(), to.Source()); got != to.LevelsKey() || got == trigger.LevelsKey() {
			t.Errorf("got %s, want %s", got, to.LevelsKey())
		}
	}
	for _, other := range []string{"", `"status" = 'open'`} {
		if got := LevelsKeyFrom(other, trigger.Source(), AudienceSource{Owner: "x"}); got != other {
			t.Errorf("got %s, want %s", got, other)
		}
	}
}
