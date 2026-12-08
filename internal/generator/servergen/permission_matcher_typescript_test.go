package servergen_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestTypeScriptServerHandsTheImplementationsMatcherOn (D103, #587): a
// TypeScript server hands its router the implementation's
// permissionMatcher when the implementation exports one, through the API
// package's matcherOptionsOf, with the permissions of the API's catalog,
// which the behaviors' core holds a caller to as the matcher grants them;
// an implementation that exports none leaves the router's default rule.
// fixture-workflow-api authenticates its end users and serves
// fixture-workflow-db's Workflows, whose configs name orders.ship,
// orders.write and payments.refund. Outside -short mode the server
// type-checks with the scaffold, which exports no matcher, and with an
// implementation that exports one, and not with one whose permissionMatcher
// is no PermissionMatcher; and matcherOptionsOf, run under Bun, answers
// the matcher and the catalog for an implementation with one and nothing
// for one without.
func TestTypeScriptServerHandsTheImplementationsMatcherOn(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptBehaviorsFixture(t)
	f.build(t, repoRoot, tsBehaviorsFakePaths(repoRoot), tsBehaviorsOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	main := read(filepath.Join(servergen.ServerDir(out, tsBehaviorsStack, tsBehaviorsServer), servergen.TypeScriptMainFile))
	if want := "authenticate: fixtureWorkflowApiAuthenticate, ...fixtureWorkflowApiApi.matcherOptionsOf(fixtureWorkflowApiImpl), orm: fixtureWorkflowApiDeps.orm"; !strings.Contains(main, want) {
		t.Errorf("main.ts does not hand the router the implementation's matcher (%s):\n%s", want, main)
	}
	deps := read(filepath.Join(generator.APIDir(out, tsBehaviorsServer), "deps.ts"))
	if want := "return permissionMatcher ? { permissionMatcher, behaviorPermissions: ['orders.ship', 'orders.write', 'payments.refund'] as const } : {};"; !strings.Contains(deps, want) {
		t.Errorf("deps.ts's matcherOptionsOf does not answer the catalog (%s):\n%s", want, deps)
	}
	if testing.Short() {
		return
	}

	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	testpaths.BuildRulesPackage(t, bun, paths)
	realRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f = loadTypeScriptBehaviorsFixture(t)
	f.build(t, realRoot, paths, tsBehaviorsOrder...)
	realOut := filepath.Join(realRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = realOut
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	server := servergen.ServerDir(realOut, tsBehaviorsStack, tsBehaviorsServer)
	impl := naming.Default().TypeScriptImplementationDir(realRoot, tsBehaviorsServer)
	typecheck := func(dir string) (string, error) {
		check := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		check.Dir = dir
		output, err := check.CombinedOutput()
		return string(output), err
	}
	for _, dir := range []string{server, impl} {
		if output, err := typecheck(dir); err != nil {
			t.Fatalf("tsc in %s with the scaffold: %v\n%s", dir, err, output)
		}
	}
	scaffold := read(filepath.Join(impl, "index.ts"))
	withMatcher := scaffold + "\n/** A root permission covers every permission; any other covers itself. */\nexport const permissionMatcher = (held: readonly string[], required: readonly string[]): boolean =>\n  held.includes('root') || required.some(p => held.includes(p));\n"
	if err := os.WriteFile(filepath.Join(impl, "index.ts"), []byte(withMatcher), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{server, impl} {
		if output, err := typecheck(dir); err != nil {
			t.Fatalf("tsc in %s with a permissionMatcher: %v\n%s", dir, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(impl, "index.ts"), []byte(scaffold+"\nexport const permissionMatcher = 'root';\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := typecheck(server); err == nil || !strings.Contains(output, "permissionMatcher") {
		t.Errorf("tsc in %s with a string for a permissionMatcher = %v, want it refused:\n%s", server, err, output)
	}

	// What matcherOptionsOf answers, run from the server's package, which
	// resolves the API's.
	script := `import * as api from '@schemas/fixture-workflow-api-api';
const matcher = (held: readonly string[]) => held.includes('root');
const options = api.matcherOptionsOf({ create: null, permissionMatcher: matcher });
console.log(JSON.stringify({
  matcher: options.permissionMatcher === matcher,
  permissions: options.behaviorPermissions,
  none: api.matcherOptionsOf({ create: null }),
}));
`
	if err := os.WriteFile(filepath.Join(server, "matcher-check.ts"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bun, "matcher-check.ts")
	run.Dir = server
	output, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("bun matcher-check.ts: %v\n%s", err, output)
	}
	if got, want := strings.TrimSpace(lastLine(string(output))), `{"matcher":true,"permissions":["orders.ship","orders.write","payments.refund"],"none":{}}`; got != want {
		t.Errorf("matcherOptionsOf answered %s, want %s", got, want)
	}
}

// lastLine is the last line of text that holds anything.
func lastLine(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	return lines[len(lines)-1]
}
