package rustrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestHandWrittenListFilterCopyHelpers verifies that a hand-written list
// operation (no @tableOperation, so no src/tables.rs) whose item is a @source
// view of a table in Deps.Database emits src/filters.rs with into_orm_filter /
// to_orm_filter covering plain fields, to-one relation paths (#811), and OR
// groups (#816), and wires database_types in lib.rs and Cargo.toml.
func TestHandWrittenListFilterCopyHelpers(t *testing.T) {
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-db: %v", err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-api"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-api: %v", err)
	}

	// Strip every @tableOperation so all lists are hand-written, and drop the
	// ToMany path field (commentBody) on listIssues so listIssues exercises
	// plain fields, ToOne path (teamKey -> team.key), and OR groups (#816).
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			op.TableOperation = nil
			if op.Name == "listIssues" && op.Filter != nil {
				var kept []*ir.FilterField
				for _, f := range op.Filter.Fields {
					if f.Name != "commentBody" {
						kept = append(kept, f)
					}
				}
				op.Filter.Fields = kept
			}
		}
	}

	names := naming.Default()
	opts := Options{
		SchemaName:   "fixture-tracker-api",
		TypesCrate:   names.RustTypesCrate("fixture-tracker-api"),
		Dependencies: map[string]*ir.Schema{"fixture-tracker-db": db},
		Naming:       names,
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
	apiOut, err := apiOutputOf(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("apiOutputOf: %v", err)
	}
	output, err := Generate(api, apiOut, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	// Without Deps.DatabaseTypesCrate, src/filters.rs is not emitted.
	if output.HasFilterCopies() {
		t.Fatalf("expected HasFilterCopies() == false before SetDeps")
	}

	if err := output.SetDeps(DepsInfo{
		Database:           "fixture-tracker-db",
		DatabaseTypesCrate: names.RustTypesCrate("fixture-tracker-db"),
		DatabaseTypesPath:  "../../types/rust/fixture-tracker-db",
	}); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if !output.HasFilterCopies() {
		t.Fatalf("expected HasFilterCopies() == true after SetDeps")
	}
	if !output.HasDatabaseTypes() {
		t.Fatalf("expected HasDatabaseTypes() == true when HasFilterCopies() is true")
	}

	outDir := t.TempDir()
	if err := WriteAPI(output, outDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "src", TablesFile)); err == nil {
		t.Fatalf("expected no src/%s when all operations are hand-written", TablesFile)
	}

	filtersSrc, err := os.ReadFile(filepath.Join(outDir, "src", FiltersFile))
	if err != nil {
		t.Fatalf("read src/%s: %v", FiltersFile, err)
	}
	for _, want := range []string{
		"impl crate::interfaces::IssuesListIssuesFilter {",
		"pub fn into_orm_filter(self) -> crate::database_types::orm::IssueFilter",
		"pub fn to_orm_filter(&self) -> crate::database_types::orm::IssueFilter",
		"title: self.title.map(Into::into),",
		"status: self.status.map(Into::into),",
		"priority: self.priority.map(Into::into),",
		"if let Some(member) = self.team_key {",
		"let (positive, ne, not_in, is_null) = converted.into_path_parts();",
		"crate::database_types::orm::TeamFilter",
		"if !self.or.is_empty() {",
		"any_of: groups,",
	} {
		if !strings.Contains(string(filtersSrc), want) {
			t.Errorf("src/%s missing %q:\n%s", FiltersFile, want, filtersSrc)
		}
	}

	libSrc, err := os.ReadFile(filepath.Join(outDir, "src", "lib.rs"))
	if err != nil {
		t.Fatalf("read src/lib.rs: %v", err)
	}
	for _, want := range []string{
		"mod filters;",
		"pub use schemas_fixture_tracker_db_types as database_types;",
	} {
		if !strings.Contains(string(libSrc), want) {
			t.Errorf("src/lib.rs missing %q:\n%s", want, libSrc)
		}
	}
}

// TestHandWrittenListFilterCopyCompilesAndRuns compiles the generated Rust API
// crate with src/filters.rs and executes a Rust integration test verifying
// into_orm_filter and to_orm_filter on plain fields, contains escaping,
// to-one relation paths, and OR groups.
func TestHandWrittenListFilterCopyCompilesAndRuns(t *testing.T) {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping Rust filter copy compile test")
	}

	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-db: %v", err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-api"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-api: %v", err)
	}
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			op.TableOperation = nil
			if op.Name == "listIssues" && op.Filter != nil {
				var kept []*ir.FilterField
				for _, f := range op.Filter.Fields {
					if f.Name != "commentBody" {
						kept = append(kept, f)
					}
				}
				op.Filter.Fields = kept
			}
		}
	}

	paths := testpaths.Local(t)
	names := naming.Default()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dbTypesDir := filepath.Join(root, "types", "rust", "fixture-tracker-db")
	apiTypesDir := filepath.Join(root, "types", "rust", "fixture-tracker-api")
	apiDir := filepath.Join(root, "api", "fixture-tracker-api")

	dbOut, err := rustgen.Generate(db, rustgen.Options{SchemaName: "fixture-tracker-db", Naming: names, Clock: clock})
	if err != nil {
		t.Fatalf("rustgen db: %v", err)
	}
	if err := rustgen.SetLocalPaths(dbOut, paths, dbTypesDir); err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(dbOut, dbTypesDir); err != nil {
		t.Fatalf("WriteTypes db: %v", err)
	}

	apiTypesOut, err := rustgen.Generate(api, rustgen.Options{
		SchemaName:   "fixture-tracker-api",
		Dependencies: map[string]*ir.Schema{"fixture-tracker-db": db},
		Naming:       names,
		Clock:        clock,
	})
	if err != nil {
		t.Fatalf("rustgen api types: %v", err)
	}
	if err := rustgen.SetLocalPaths(apiTypesOut, paths, apiTypesDir); err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(apiTypesOut, apiTypesDir); err != nil {
		t.Fatalf("WriteTypes api: %v", err)
	}

	opts := Options{
		SchemaName:   "fixture-tracker-api",
		Dependencies: map[string]*ir.Schema{"fixture-tracker-db": db},
		TypesCrate:   apiTypesOut.CrateName,
		TypesDir:     apiTypesDir,
		OutputDir:    apiDir,
		Naming:       names,
		Clock:        clock,
	}
	apiOut, err := generateFrom(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("generateFrom: %v", err)
	}
	dbTypesRel, err := naming.RelPath(apiDir, dbTypesDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := apiOut.SetDeps(DepsInfo{
		Database:           "fixture-tracker-db",
		DatabaseTypesCrate: dbOut.CrateName,
		DatabaseTypesPath:  dbTypesRel,
	}); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if err := SetReplacePaths(apiOut, paths, apiDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteAPI(apiOut, apiDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}

	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("read Cargo.lock: %v", err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "Cargo.lock"), lock, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(apiDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	rustTest := `use schemas_fixture_tracker_api_api::{
    database_types::orm::{IssueFilter, TeamFilter},
    runtime::{filter, orm},
    types::IssueStatus,
    IssuesListIssuesFilter,
};

#[test]
fn hand_written_filter_converts_whole_to_orm_filter() {
    let req = IssuesListIssuesFilter {
        title: Some(filter::Text {
            contains: Some("50%_done\\now".to_owned()),
            ..Default::default()
        }),
        status: Some(filter::Equals {
            eq: Some(IssueStatus::Open),
            ..Default::default()
        }),
        priority: Some(filter::Ordered {
            gte: Some(2),
            ne: Some(5),
            ..Default::default()
        }),
        team_key: Some(filter::Text {
            eq: Some("ENG".to_owned()),
            ne: Some("OPS".to_owned()),
            ..Default::default()
        }),
        or: vec![
            IssuesListIssuesFilter {
                title: Some(filter::Text {
                    eq: Some("Alpha".to_owned()),
                    ..Default::default()
                }),
                team_key: Some(filter::Text {
                    eq: Some("CORE".to_owned()),
                    ..Default::default()
                }),
                ..Default::default()
            },
            IssuesListIssuesFilter {
                priority: Some(filter::Ordered {
                    eq: Some(1),
                    ..Default::default()
                }),
                ..Default::default()
            },
        ],
        ..Default::default()
    };

    let cloned = req.to_orm_filter();
    let got: IssueFilter = req.into_orm_filter();
    assert_eq!(cloned, got);
    assert_eq!(
        got.title,
        Some(orm::Text {
            ilike: Some("50\\%\\_done\\\\now".to_owned()),
            ..Default::default()
        })
    );
    assert_eq!(
        got.status,
        Some(orm::Text {
            eq: Some(IssueStatus::Open),
            ..Default::default()
        })
    );
    assert_eq!(
        got.priority,
        Some(orm::Ordered {
            gte: Some(2),
            ne: Some(5),
            ..Default::default()
        })
    );
    assert_eq!(got.all_of.len(), 3);
    assert_eq!(
        got.all_of[0],
        IssueFilter {
            team: Some(Box::new(TeamFilter {
                key: Some(orm::Text {
                    eq: Some("ENG".to_owned()),
                    ..Default::default()
                }),
                ..Default::default()
            })),
            ..Default::default()
        }
    );
    assert_eq!(
        got.all_of[1],
        IssueFilter {
            not: Some(Box::new(IssueFilter {
                team: Some(Box::new(TeamFilter {
                    key: Some(orm::Text {
                        eq: Some("OPS".to_owned()),
                        ..Default::default()
                    }),
                    ..Default::default()
                })),
                ..Default::default()
            })),
            ..Default::default()
        }
    );
    assert_eq!(got.all_of[2].any_of.len(), 2);
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "tests", "filter_copy.rs"), []byte(rustTest), 0o644); err != nil {
		t.Fatal(err)
	}

	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(root, "target")
	}
	cmd := exec.Command(cargo, "test", "--quiet", "--test", "filter_copy")
	cmd.Dir = apiDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test --test filter_copy failed: %v\n%s", err, out)
	}
}
