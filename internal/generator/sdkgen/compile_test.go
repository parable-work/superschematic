package sdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/toolsutil/toolstest"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// requireOrSkipTSTooling decides what a missing TypeScript toolchain means.
// Locally it stays a skip so `go test ./...` runs without bun. CI sets
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS=1, where a skip is exactly the failure being guarded
// against: TestGeneratedSDKCompiles skipped silently on a bad superscalar path.
func requireOrSkipTSTooling(t *testing.T, reason string) {
	t.Helper()
	testpaths.RequireOrSkipTS(t, reason)
}

// TestGeneratedSDKCompiles generates the fixture-api TypeScript SDK wired
// against a locally built types package and runs tsc on it. This catches
// broken imports and invalid syntax in SDK templates that golden comparison
// alone would bless. Skips when bun is unavailable.
func TestGeneratedSDKCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}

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
	fixedClock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

	schema, apiOutput, parseable := loadFixtureAPI(t)

	upstream, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}

	// Build the type packages the SDK resolves its peer dependency against,
	// in dependency order: fixture-api's compiled dist/ needs fixture-db's.
	typesCases := []struct {
		name   string
		schema *ir.Schema
		deps   map[string]*ir.Schema
	}{
		{name: "fixture-db", schema: upstream},
		{name: "fixture-api", schema: schema, deps: map[string]*ir.Schema{"fixture-db": upstream}},
	}
	for _, tc := range typesCases {
		tsOutput, err := tsgen.Generate(tc.schema, tsgen.Options{
			SchemaName:   tc.name,
			Dependencies: tc.deps,
			DependencyPackages: map[string]string{
				"fixture-db": naming.Default().NpmTypesPackage("fixture-db"),
			},
			Clock: fixedClock,
		})
		if err != nil {
			t.Fatalf("tsgen.Generate %s: %v", tc.name, err)
		}
		typesDir := filepath.Join(tempRoot, "types", "typescript", tc.name)
		if err := tsgen.SetScalarLibSpec(tsOutput, paths, typesDir); err != nil {
			t.Fatalf("set superscalar spec for %s: %v", tc.name, err)
		}
		if err := tsgen.WriteTypes(tsOutput, typesDir); err != nil {
			t.Fatalf("write types %s: %v", tc.name, err)
		}
		// Mirror the output layout: the output root is the Bun workspace root.
		if err := (tsgen.WorkspaceRoot{OutputRoot: tempRoot, Paths: paths}).Write(); err != nil {
			t.Fatalf("write workspace root: %v", err)
		}

		install := exec.Command(bunPath, "install")
		install.Dir = typesDir
		if out, err := install.CombinedOutput(); err != nil {
			requireOrSkipTSTooling(t, fmt.Sprintf("bun install failed for types %s (likely offline): %v\n%s", tc.name, err, out))
		}
		build := exec.Command(bunPath, "x", "tsc")
		build.Dir = typesDir
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("types package %s does not type-check: %v\n%s", tc.name, err, out)
		}
	}

	sdkOutput, err := Generate(apiOutput, parseable, fixedClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	// The SDK package.json carries a file: dependency on the types package
	// at the dist-relative location, so the temp tree mirrors the dist
	// layout: sdk/typescript/<name> resolves ../../../types/typescript/<name>.
	sdkDir := filepath.Join(tempRoot, "sdk", "typescript", "fixture-api")
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, fixedClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	if err := CompileSDK(sdkDir, filepath.Join(tempRoot, "types", "typescript", "fixture-api")); err != nil {
		t.Fatalf("generated SDK does not type-check: %v", err)
	}
	requireToolsBuilt(t, sdkDir)

	// The SDK that loads its validators on its first call (D82)
	// type-checks too, against the same types package.
	sdkOutput.LazyValidation = true
	lazyDir := filepath.Join(tempRoot, "sdk", "typescript-lazy", "fixture-api")
	if err := WriteSDKWithTools(sdkOutput, apiOutput, lazyDir, fixedClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	if err := CompileSDK(lazyDir, filepath.Join(tempRoot, "types", "typescript", "fixture-api")); err != nil {
		t.Fatalf("the SDK with lazyValidation does not type-check: %v", err)
	}

	// The SDK with permissions.ts
	// (typescript.sdk_operation_permissions = "on") type-checks with a file
	// that holds each operation's name and permissions to their types.
	sdkOutput.LazyValidation = false
	sdkOutput.OperationPermissions = true
	permissionsDir := filepath.Join(tempRoot, "sdk", "typescript-permissions", "fixture-api")
	if err := WriteSDKWithTools(sdkOutput, apiOutput, permissionsDir, fixedClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	if err := os.WriteFile(filepath.Join(permissionsDir, "permissions.check.ts"), []byte(permissionsCheck), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CompileSDK(permissionsDir, filepath.Join(tempRoot, "types", "typescript", "fixture-api")); err != nil {
		t.Fatalf("the SDK with permissions.ts does not type-check: %v", err)
	}
}

// requireToolsBuilt checks that the SDK package's own build (CompileSDK)
// compiled tools/index.ts, so a type error in it fails that build.
func requireToolsBuilt(t *testing.T, sdkDir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(sdkDir, "dist", "tools", "index.js")); err != nil {
		t.Errorf("the SDK build did not compile tools/index.ts: %v", err)
	}
}

// TestGeneratedMCPToolsCompile type-checks the fixture-mcp SDK, whose
// tools/index.ts carries visible, hidden and unclassified MCP records and
// replay contracts, as the core writes it, as a tool hook with its own
// keys leaves it, and under an extension's invocation policy.
func TestGeneratedMCPToolsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)

	for _, tc := range []struct {
		name       string
		hooks      []apigen.ToolHook
		invocation apigen.ToolInvocationPolicy
		rewrite    func(*testing.T, *ir.Schema)
	}{
		{name: "core keys"},
		{name: "hook keys", hooks: []apigen.ToolHook{acmeStyleHook}},
		{name: "extension invocation policy", invocation: toolstest.ReviewPolicy, rewrite: toolstest.UseReviewPolicy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apiOutput, parseable := loadMCPFixtureWith(t, tc.invocation, tc.rewrite, tc.hooks...)
			compileToolsSDK(t, bunPath, paths, "fixture-mcp", apiOutput, parseable)
		})
	}
}

// TestGeneratedRefsToolsCompile type-checks the fixture-refs-api SDK, whose
// tools/index.ts carries D61's references and D62's search mark, as the
// core writes them and as a hook renames their keys.
func TestGeneratedRefsToolsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	for _, tc := range []struct {
		name  string
		hooks []apigen.ToolHook
	}{
		{name: "core keys"},
		{name: "hook keys", hooks: []apigen.ToolHook{renamingRefsHook}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apiOutput, parseable := loadRefsFixture(t, tc.hooks...)
			compileToolsSDK(t, bunPath, paths, "fixture-refs-api", apiOutput, parseable)
		})
	}
}

// compileToolsSDK builds fixture's types package, then writes its SDK with
// the tool documents from apiOutput and type-checks it, tools/index.ts
// included.
func compileToolsSDK(t *testing.T, bunPath string, paths naming.LocalPaths, fixture string, apiOutput *apigen.APIOutput, parseable map[string]bool) {
	t.Helper()
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture))
	if err != nil {
		t.Fatal(err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: fixture, Clock: mcpClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	typesDir := filepath.Join(tempRoot, "types", "typescript", fixture)
	if err := tsgen.SetScalarLibSpec(tsOutput, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := tsgen.WriteTypes(tsOutput, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := (tsgen.WorkspaceRoot{OutputRoot: tempRoot, Paths: paths}).Write(); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bunPath, "install")
	install.Dir = typesDir
	if out, err := install.CombinedOutput(); err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun install failed for types %s (likely offline): %v\n%s", fixture, err, out))
	}
	build := exec.Command(bunPath, "x", "tsc")
	build.Dir = typesDir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("types package %s does not type-check: %v\n%s", fixture, err, out)
	}

	sdkOutput, err := Generate(apiOutput, parseable, mcpClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	sdkDir := filepath.Join(tempRoot, "sdk", "typescript", fixture)
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, mcpClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	if err := CompileSDK(sdkDir, typesDir); err != nil {
		t.Fatalf("generated SDK does not type-check: %v", err)
	}
	requireToolsBuilt(t, sdkDir)
}
