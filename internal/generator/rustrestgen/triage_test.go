package rustrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// triageFixture is fixture-triage-api, whose @triageOperations set serves the
// inbound path's triage of fixture-parties-db (#746).
var triageFixture = behaviorFixture{api: "fixture-triage-api", db: "fixture-parties-db"}

func triageOutputWith(t *testing.T, sqlite bool, rewrite func(*ir.Schema, *DepsInfo)) *APIOutput {
	t.Helper()
	_, db, _ := triageFixture.load(t)
	api, err := loader.LoadService(filepath.Join(fixturesDir, triageFixture.api))
	if err != nil {
		t.Fatalf("load %s: %v", triageFixture.api, err)
	}
	deps := DepsInfo{
		Database:           triageFixture.db,
		SQLite:             sqlite,
		DatabaseTypesCrate: naming.Default().RustTypesCrate(triageFixture.db),
		DatabaseTypesPath:  "../../types/rust/" + triageFixture.db,
	}
	if rewrite != nil {
		rewrite(api, &deps)
	}
	outDir := t.TempDir()
	output, err := generateFrom(api, apiSource{upstream: triageFixture.db, upstreamIR: db}, Options{
		SchemaName:   triageFixture.api,
		Dependencies: map[string]*ir.Schema{triageFixture.db: db},
		TypesCrate:   "schemas-" + triageFixture.api + "-types",
		TypesDir:     filepath.Join(outDir, "types", "rust", triageFixture.api),
		OutputDir:    filepath.Join(outDir, "api", triageFixture.api),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		MCP:          true,
	})
	if err != nil || output == nil {
		t.Fatalf("generate %s: %v, %v", triageFixture.api, output, err)
	}
	if err := output.SetDeps(deps); err != nil {
		t.Fatalf("set deps: %v", err)
	}
	return output
}

// TestTriageOperationsOnARustServer checks that fixture-triage-api's
// @triageOperations set is routed through src/triage.rs and
// Implementations.inbound rather than a TriageImplementation trait (#746).
func TestTriageOperationsOnARustServer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sqlite bool
	}{
		{"postgres", false},
		{"sqlite", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := triageOutputWith(t, tc.sqlite, nil)
			if !output.HasTriageOperations() || !output.HasDatabaseTypes() {
				t.Fatalf("triage %t, database types %t", output.HasTriageOperations(), output.HasDatabaseTypes())
			}
			if !slices.Equal(output.Namespaces, []string{"contact"}) {
				t.Fatalf("namespaces = %v, want [contact]", output.Namespaces)
			}
			var ops []string
			for _, ep := range output.TriageEndpoints() {
				if !ep.RouterServed() {
					t.Errorf("endpoint %s should be RouterServed", ep.Name)
				}
				ops = append(ops, ep.Triage.Operation)
			}
			for _, want := range ir.TriageOperationNames {
				if !slices.Contains(ops, want) {
					t.Errorf("triage endpoints %v missing %q", ops, want)
				}
			}

			dir := t.TempDir()
			if err := SetReplacePaths(output, naming.LocalPaths{HTTPRuntimeRust: "/repo/runtime/http/rust"}, dir); err != nil {
				t.Fatal(err)
			}
			if err := WriteAPI(output, dir); err != nil {
				t.Fatalf("write api: %v", err)
			}

			checks := map[string][]string{
				"src/lib.rs":        {"pub mod triage;"},
				"src/interfaces.rs": {"pub trait ContactImplementation", "pub inbound: crate::runtime::orm::inbound::Inbound,"},
				"src/deps.rs":       {"inbound: Inbound", "inbound,"},
				"src/router.rs": {
					"crate::triage::triage_triage(",
					"crate::triage::triage_triage_message(",
					"crate::triage::triage_settle_onto(",
					"crate::triage::triage_dismiss(",
					"&state.implementations.inbound,",
				},
				"src/triage.rs": {
					"pub async fn triage_triage(",
					"pub async fn triage_triage_message(",
					"pub async fn triage_settle_onto(",
					"pub async fn triage_dismiss(",
					"triage_routes::triage_list(",
					"triage_routes::triage_message(",
					"triage_routes::triage_settle_onto(",
					"triage_routes::triage_dismiss(",
				},
			}
			for file, wants := range checks {
				data, err := os.ReadFile(filepath.Join(dir, file))
				if err != nil {
					t.Fatalf("read %s: %v", file, err)
				}
				text := string(data)
				for _, want := range wants {
					if !strings.Contains(text, want) {
						t.Errorf("%s missing %q:\n%s", file, want, text)
					}
				}
				if file == "src/interfaces.rs" && strings.Contains(text, "TriageImplementation") {
					t.Errorf("src/interfaces.rs should omit TriageImplementation:\n%s", text)
				}
			}

			if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
				for _, rel := range []string{"src/triage.rs", "src/deps.rs", "src/wiring.rs"} {
					cmd := exec.Command(rustfmt, "--edition", "2021", "--check", filepath.Join(dir, rel))
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Errorf("rustfmt --check %s failed: %v\n%s", rel, err, out)
					}
				}
			}
		})
	}
}

// TestTriageOperationsNeedInboundDeps verifies SetDeps refuses a triage API
// whose Deps lack a database or inbound wiring.
func TestTriageOperationsNeedInboundDeps(t *testing.T) {
	_, db, _ := triageFixture.load(t)
	api, err := loader.LoadService(filepath.Join(fixturesDir, triageFixture.api))
	if err != nil {
		t.Fatalf("load %s: %v", triageFixture.api, err)
	}
	outDir := t.TempDir()
	output, err := generateFrom(api, apiSource{upstream: triageFixture.db, upstreamIR: db}, Options{
		SchemaName:   triageFixture.api,
		Dependencies: map[string]*ir.Schema{triageFixture.db: db},
		TypesCrate:   "schemas-" + triageFixture.api + "-types",
		TypesDir:     filepath.Join(outDir, "types", "rust", triageFixture.api),
		OutputDir:    filepath.Join(outDir, "api", triageFixture.api),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if err := output.SetDeps(DepsInfo{}); err == nil || !strings.Contains(err.Error(), "hold no database") {
		t.Errorf("SetDeps without database = %v", err)
	}
	// Strip the database from output.databases so wiring produces no Inbound.
	output.databases = map[string]*ir.Schema{}
	if err := output.SetDeps(DepsInfo{
		Database:           triageFixture.db,
		DatabaseTypesCrate: naming.Default().RustTypesCrate(triageFixture.db),
		DatabaseTypesPath:  "../../types/rust/" + triageFixture.db,
	}); err == nil || !strings.Contains(err.Error(), "Deps.Wiring holds no inbound path") {
		t.Errorf("SetDeps without inbound wiring = %v", err)
	}
}
