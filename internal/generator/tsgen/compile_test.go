package tsgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes/behaviortypestest"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// requireOrSkipTSTooling decides what a missing TypeScript toolchain means.
// Locally it stays a skip so `go test ./...` runs without bun. CI sets
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS=1, where a skip would hide a broken gate,
// so it fails instead.
func requireOrSkipTSTooling(t *testing.T, reason string) {
	t.Helper()
	testpaths.RequireOrSkipTS(t, reason)
}

// tsPackageCase is one generated types package: a schema and the loaded
// dependency schemas it imports from, the registry that declares the
// behaviors its types compose, and files to add to the package before it
// is type-checked, by path within it.
type tsPackageCase struct {
	name     string
	schema   *ir.Schema
	deps     map[string]*ir.Schema
	registry *registry.Registry
	extra    map[string]string
	// sqlite generates the package for a DB service that lists the sqlite
	// dialect beside postgres: orm-sqlite.ts too (D182).
	sqlite bool
	// naming is the naming file the package is generated with; the zero
	// value is the defaults.
	naming naming.Naming
	// actor is the DB service's outputs.sql actor options the package is
	// generated with, its import permission among them (#1043, #1044); the
	// zero value is a service that sets none.
	actor sqlutil.Actor
}

// buildTSPackages writes each case's TypeScript types package, wired
// against the real superscalar runtime, into <temp>/types/typescript/<name>
// under a Bun workspace root, as a build lays them out. It installs once at
// the workspace root, which covers every member, and then type-checks (tsc)
// each package in order, so list a dependency before its consumer. It
// returns the directory holding the packages and the bun binary, and skips
// (or fails under SUPERSCHEMATIC_REQUIRE_TS_CHECKS=1) when bun is missing
// or the install fails. TestWorkspaceInstallsFromAnyPackage covers
// installing inside the members.
func buildTSPackages(t *testing.T, cases []tsPackageCase) (typesRoot, bunPath string) {
	t.Helper()
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}

	paths := testpaths.Local(t)

	// Resolve symlinks (macOS /var -> /private/var) so the relative file:
	// spec computed against the temp dir resolves correctly at install time.
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	typesRoot = filepath.Join(tempRoot, "types", "typescript")
	fixedClock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

	for _, tc := range cases {
		output, err := Generate(tc.schema, Options{
			SchemaName:   tc.name,
			Dependencies: tc.deps,
			Registry:     tc.registry,
			Clock:        fixedClock,
			SQLite:       tc.sqlite,
			Naming:       tc.naming,
			Actor:        tc.actor,
		})
		if err != nil {
			t.Fatalf("generate %s: %v", tc.name, err)
		}

		outDir := filepath.Join(typesRoot, tc.name)
		if err := SetScalarLibSpec(output, paths, outDir); err != nil {
			t.Fatalf("set superscalar spec for %s: %v", tc.name, err)
		}
		if len(output.VersionGraphs) > 0 {
			// A facade imports the version-graph package, whose types and
			// wasm build are its dist/.
			requireVersionGraphPackage(t, paths)
			if err := SetVersionGraphLibSpec(output, paths, outDir); err != nil {
				t.Fatalf("set version-graph spec for %s: %v", tc.name, err)
			}
		}
		if output.ORM != nil {
			// orm.ts imports the HTTP runtime's ./postgres entry, whose
			// declarations are its dist/ (D79).
			testpaths.BuildHTTPRuntime(t, bunPath, paths)
		}
		if output.ORM != nil && output.ORM.Rules != nil {
			// orm.ts of a table whose fields are behaviors imports the
			// rules package's initSync, whose declarations and wasm module
			// are its dist/ (D103), rebuilt when the core's crates change.
			testpaths.BuildRulesPackage(t, bunPath, paths)
		}
		if err := WriteTypes(output, outDir); err != nil {
			t.Fatalf("write %s: %v", tc.name, err)
		}
		for rel, text := range tc.extra {
			if err := os.WriteFile(filepath.Join(outDir, rel), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The output root is the Bun workspace root, so a sibling's
	// workspace:* dependency and superscalar resolve for every package.
	if err := (WorkspaceRoot{OutputRoot: tempRoot, Paths: paths}).Write(); err != nil {
		t.Fatalf("write workspace root: %v", err)
	}

	install := exec.Command(bunPath, "install")
	install.Dir = tempRoot
	if out, err := install.CombinedOutput(); err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun install failed (likely offline): %v\n%s", err, out))
	}

	for _, tc := range cases {
		build := exec.Command(bunPath, "x", "tsc")
		build.Dir = filepath.Join(typesRoot, tc.name)
		if out, err := build.CombinedOutput(); err != nil {
			t.Errorf("generated package %s does not type-check: %v\n%s", tc.name, err, out)
		}
	}
	return typesRoot, bunPath
}

// requireVersionGraphPackage skips, or fails under
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS=1, when the version-graph package a
// generated facade depends on has not been built: its dist/ holds the
// declarations tsc reads and the wasm module the facade loads.
func requireVersionGraphPackage(t *testing.T, paths naming.LocalPaths) {
	t.Helper()
	for _, file := range []string{"facade.d.ts", "superschematic_versiongraph.wasm"} {
		if _, err := os.Stat(filepath.Join(paths.VersionGraphTypeScript, "dist", file)); err != nil {
			requireOrSkipTSTooling(t, fmt.Sprintf("build %s (bun install && bun run build) for the version-graph facade: %v", paths.VersionGraphTypeScript, err))
		}
	}
}

// TestGeneratedPackagesCompile generates the TypeScript type packages for
// the fixture services, including every arrays-of-arrays fixture, into a
// temp tree wired against the real superscalar runtime and runs tsc on
// each. This is the cheap end-to-end compile check for the tsgen port.
// Skips when bun is unavailable.
func TestGeneratedPackagesCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}

	load := func(service string) *ir.Schema {
		t.Helper()
		schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		return schema
	}
	dbSchema := load("fixture-db")

	cases := []tsPackageCase{
		{name: "fixture-db", schema: dbSchema},
		{name: "fixture-api", schema: load("fixture-api"), deps: map[string]*ir.Schema{"fixture-db": dbSchema}},
		{name: "fixture-nested-arrays", schema: load("fixture-nested-arrays")},
		{name: "fixture-nested-arrays-db", schema: load("fixture-nested-arrays-db")},
		{name: "fixture-nested-arrays-api", schema: load("fixture-nested-arrays-api")},
		// With the file that holds the released rows' repository to its
		// reads (D139).
		{name: "fixture-version-graph-db", schema: load("fixture-version-graph-db"), extra: map[string]string{"released.check.ts": releasedCheck}},
		{name: "fixture-optimistic-db", schema: load("fixture-optimistic-db")},
		{name: "fixture-user-model-db", schema: load("fixture-user-model-db")},
		behaviorsPackage(t),
		{name: "fixture-queue-db", schema: load("fixture-queue-db")},
	}
	// The state machines' helpers (D118), with the file that checks their
	// types.
	cases = append(cases, stateMachinePackages(t)...)
	buildTSPackages(t, append(cases, loadNestedArraysEdges(t)...))
}

// behaviorsPackage is the behavior types fixture's package (D58), with a
// file that holds a read's behaviors as a TicketBehaviors: tsc checks each
// behavior's exact name and every field's type, and refuses a state
// Ticket's Workflow does not have.
func behaviorsPackage(t *testing.T) tsPackageCase {
	t.Helper()
	reg := behaviortypestest.Registry(t)
	check := "import type { TicketBehaviors, TicketState } from './types';\n\n" +
		"export const read: TicketBehaviors = " + behaviortypestest.TicketBehaviors + ";\n\n" +
		"export const status: TicketState = read.Workflow.status;\n" +
		"export const average: unknown = read['acme.Rating'].ratingAverage;\n" +
		"// @ts-expect-error Ticket's Workflow has no state closed.\n" +
		"export const closed: TicketState = 'closed';\n"
	return tsPackageCase{
		name:     behaviortypestest.Service,
		schema:   behaviortypestest.Schema(t, reg),
		registry: reg,
		extra:    map[string]string{"behaviors.check.ts": check},
	}
}

// TestNullableObjectMapParserCompiles type-checks a generated package with
// an optional map of a nested type. Its values are `T | null` in the public
// type, so parse<Type>FromJSON must map a null or absent entry to null; it
// returned the raw `unknown` entry, which does not type-check.
func TestNullableObjectMapParserCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, "bun unavailable")
	}
	paths := testpaths.Local(t)
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-maps"))
	if err != nil {
		t.Fatal(err)
	}
	container := schema.Types["MapContainer"]
	container.Fields = append(container.Fields, &ir.FieldDef{
		Name: "receipts", TypeRef: ir.TypeRef{Name: "MapValue", IsMap: true},
	})
	output, err := Generate(schema, Options{SchemaName: "fixture-maps", Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatal(err)
	}
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tempRoot, "types", "typescript", "fixture-maps")
	if err := SetScalarLibSpec(output, paths, dir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	if err := (WorkspaceRoot{OutputRoot: tempRoot, Paths: paths}).Write(); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bunPath, "install")
	install.Dir = dir
	if out, err := install.CombinedOutput(); err != nil {
		requireOrSkipTSTooling(t, "bun install failed (likely offline): "+err.Error()+"\n"+string(out))
	}
	check := exec.Command(bunPath, "x", "tsc", "--noEmit")
	check.Dir = dir
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("generated nullable object map parser does not type-check: %v\n%s", err, out)
	}
}

// TestDocTextCannotCloseComment type-checks a package whose type, field,
// enum, enum value and union docs contain "*/". Unescaped, the text closes
// the JSDoc comment and tsc reads the rest of the doc as TypeScript.
func TestDocTextCannotCloseComment(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	const doc = "Closes */ early.\nLast line ends the comment. */"
	schema := ir.NewSchema("doc-escape", ir.SchemaKindGeneral)
	schema.Enums["DocKind"] = &ir.EnumDef{
		Name: "DocKind", Comment: doc,
		Values: []ir.EnumValueDef{{Name: "FIRST", Comment: doc}},
	}
	for _, name := range []string{"DocRecord", "DocOther"} {
		schema.Types[name] = &ir.TypeDef{
			Name: name, Role: ir.RoleEmbeddedStruct, Comment: doc,
			Fields: []*ir.FieldDef{{Name: "value", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Comment: doc}},
		}
	}
	schema.Unions["DocItem"] = &ir.UnionDef{Name: "DocItem", Types: []string{"DocRecord", "DocOther"}, Comment: doc}
	buildTSPackages(t, []tsPackageCase{{name: "doc-escape", schema: schema}})
}
