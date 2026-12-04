package rustgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/testpaths"
)

func TestORMListOpUpdateFieldsAndClauses(t *testing.T) {
	fixture := filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", "fixture-tracker-db")
	schema, err := loader.LoadService(fixture)
	if err != nil {
		t.Fatalf("load fixture-tracker-db: %v", err)
	}
	out, err := Generate(schema, Options{SchemaName: "fixture-tracker-db", SQLite: true})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteTypes(out, dir); err != nil {
		t.Fatalf("WriteTypes: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "src", "orm.rs"))
	if err != nil {
		t.Fatal(err)
	}
	ormRS := string(raw)

	// All 7 concurrent-safe list update clauses must be carried in both Postgres and SQLite definitions.
	for _, clause := range []string{
		`"listAddSet":`,
		`"listAddChanged":`,
		`"listAddWithinMax":`,
		`"listRemoveSet":`,
		`"listRemoveChanged":`,
		`"listPatchSet":`,
		`"listPatchWithinMax":`,
	} {
		if count := strings.Count(ormRS, clause); count < 2 {
			t.Errorf("src/orm.rs has %d occurrences of %s, want >= 2 (postgres + sqlite)", count, clause)
		}
	}

	// IssueUpdate keeps existing watchers field and adds sibling delta fields.
	for _, want := range []string{
		"pub watchers: Option<Option<Vec<IdentityUUID>>>,",
		"pub watchers_add: Option<Vec<IdentityUUID>>,",
		"pub watchers_remove: Option<Vec<IdentityUUID>>,",
		"pub watchers_max: Option<usize>,",
		`state.serialize_field("watchers", &delta)?;`,
		`cannot set both watchers and watchers_add/watchers_remove/watchers_max`,
	} {
		if !strings.Contains(ormRS, want) {
			t.Errorf("src/orm.rs missing %q in IssueUpdate", want)
		}
	}

	// Non-ID-list fields (e.g. Issue.title) must NOT receive _add/_remove/_max siblings.
	for _, forbidden := range []string{
		"pub title_add:",
		"pub title_remove:",
		"pub title_max:",
	} {
		if strings.Contains(ormRS, forbidden) {
			t.Errorf("src/orm.rs unexpectedly contains %q", forbidden)
		}
	}
}

func TestORMBehaviorRulesForwardListOps(t *testing.T) {
	fixture := filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", "fixture-workflow-db")
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(fixture, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-workflow-db: %v", err)
	}
	out, err := Generate(schema, Options{SchemaName: "fixture-workflow-db", SQLite: true, Registry: reg})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	dir := t.TempDir()
	if err := SetLocalPaths(out, testpaths.Local(t), dir); err != nil {
		t.Fatalf("SetLocalPaths: %v", err)
	}
	if err := WriteTypes(out, dir); err != nil {
		t.Fatalf("WriteTypes: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "src", "orm.rs"))
	if err != nil {
		t.Fatal(err)
	}
	ormRS := string(raw)
	if count := strings.Count(ormRS, "adapter::ListOp {"); count != 2 {
		t.Errorf("expected both postgres and sqlite Rules::update to forward adapter::ListOp, found %d occurrences", count)
	}
	if count := strings.Count(ormRS, "list_ops,"); count < 2 {
		t.Errorf("expected ExecuteOptions.list_ops forwarded in postgres and sqlite Rules::update, found %d", count)
	}
}
