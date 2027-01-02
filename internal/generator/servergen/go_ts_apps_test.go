package servergen_test

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func loadAppFixtureInLanguage(t *testing.T, lang string) fixture {
	t.Helper()
	f := loadAppFixture(t)
	switch lang {
	case "GO":
		f.configs[appAPI].Outputs = map[string]any{
			"types": map[string]any{"go": map[string]any{"enabled": true}},
			"api":   map[string]any{"enabled": true, "language": "GO"},
		}
	case "TYPESCRIPT":
		f.configs[appAPI].Outputs = map[string]any{
			"types": map[string]any{"typescript": map[string]any{"enabled": true}},
			"api":   map[string]any{"enabled": true, "language": "TYPESCRIPT"},
		}
	default:
		t.Fatalf("unexpected language %q", lang)
	}
	return f
}

// TestGoAppBuildAndScaffold builds the app fixture in Go end-to-end: verifies
// apps.go in the generated API module, one-time scaffolding of apps/backoffice
// (app.go + go.mod), main.go / go.mod / identity.go / serviceauth.go /
// Dockerfile / Dockerfile.dockerignore in server/<stack>/<app>, non-overwrite
// on rebuild, missing Serve refusal, and CheckScaffoldDependencies warnings (#654).
func TestGoAppBuildAndScaffold(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadAppFixtureInLanguage(t, "GO")
	f.build(t, repoRoot, fakePaths(repoRoot), appOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")

	// Resolved environment contains the Go app on the fake app platform.
	envData, err := os.ReadFile(filepath.Join(out, "stack", appStack, "Cloud", "environment.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env ir.ResolvedEnvironment
	if err := json.Unmarshal(envData, &env); err != nil {
		t.Fatal(err)
	}
	appDeploy := env.Deployable(appName)
	if appDeploy == nil || appDeploy.Kind != ir.DeployableApp || appDeploy.Language != "GO" || appDeploy.Platform != stacktest.AppPlatform || !appDeploy.Exposed {
		t.Fatalf("resolved Go app = %+v", appDeploy)
	}

	// API module generated apps.go with BackofficeParts (identity + service auth).
	appsGo, err := os.ReadFile(filepath.Join(generator.APIDir(out, appAPI), apigen.AppsFile))
	if err != nil {
		t.Fatalf("read api apps.go: %v", err)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), apigen.AppsFile, appsGo, parser.AllErrors); err != nil {
		t.Fatalf("parse api apps.go: %v\n%s", err, appsGo)
	}
	for _, want := range []string{
		"type BackofficeParts struct",
		"Identity *identity.Service",
		"ServiceAuthenticator serviceauth.Authenticator",
		"API stackconfig.Service",
		"Addr string",
	} {
		if !strings.Contains(string(appsGo), want) {
			t.Errorf("apps.go missing %q:\n%s", want, appsGo)
		}
	}

	// Scaffold written once under apps/backoffice.
	appDir := naming.Default().GoAppDir(repoRoot, appAPI, "Backoffice")
	appScaffold, err := os.ReadFile(filepath.Join(appDir, apigen.AppScaffoldFile))
	if err != nil {
		t.Fatalf("read app scaffold: %v", err)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), apigen.AppScaffoldFile, appScaffold, parser.AllErrors); err != nil {
		t.Fatalf("parse app.go: %v\n%s", err, appScaffold)
	}
	appGoMod, err := os.ReadFile(filepath.Join(appDir, servergen.ModFile))
	if err != nil {
		t.Fatalf("read app go.mod: %v", err)
	}
	if !strings.Contains(string(appGoMod), "module example.com/schemas/apps/desk-app-api-backoffice") {
		t.Errorf("unexpected app go.mod:\n%s", appGoMod)
	}

	// Entrypoint module written under server/desk-app-stack/desk-app-api-backoffice.
	entryDir := servergen.ServerDir(out, appStack, appName)
	mainGo, err := os.ReadFile(filepath.Join(entryDir, servergen.MainFile))
	if err != nil {
		t.Fatalf("read entrypoint main.go: %v", err)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), servergen.MainFile, mainGo, parser.AllErrors); err != nil {
		t.Fatalf("parse entrypoint main.go: %v\n%s", err, mainGo)
	}
	for _, want := range []string{
		`backoffice "example.com/schemas/apps/desk-app-api-backoffice"`,
		"BackofficeParts{",
		"Identity:",
		"ServiceAuthenticator:",
		`stackconfig.LoadService("DESK_APP_API_SERVICE")`,
		"API:",
		"backoffice.Serve(ctx, parts)",
	} {
		if !strings.Contains(string(mainGo), want) {
			t.Errorf("main.go missing %q:\n%s", want, mainGo)
		}
	}
	for _, absent := range []string{"chi.NewRouter", "RegisterRoutes", "/healthz", "/readyz"} {
		if strings.Contains(string(mainGo), absent) {
			t.Errorf("app main.go unexpectedly contains %q:\n%s", absent, mainGo)
		}
	}
	for _, helper := range []string{servergen.IdentityFile, servergen.ServiceAuthFile, servergen.DockerFile, servergen.DockerIgnoreFile} {
		if _, err := os.Stat(filepath.Join(entryDir, helper)); err != nil {
			t.Errorf("missing entrypoint file %s: %v", helper, err)
		}
	}
	entryGoMod, err := os.ReadFile(filepath.Join(entryDir, servergen.ModFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(entryGoMod), "github.com/go-chi/chi/v5") {
		t.Errorf("app go.mod should not directly require chi:\n%s", entryGoMod)
	}
	if !strings.Contains(string(entryGoMod), "example.com/schemas/apps/desk-app-api-backoffice => ../../../../../apps/backoffice") {
		t.Errorf("app go.mod missing replace for app module:\n%s", entryGoMod)
	}
	dockerIgnore, err := os.ReadFile(filepath.Join(entryDir, servergen.DockerIgnoreFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dockerIgnore), "!apps/backoffice\n") {
		t.Errorf("Dockerfile.dockerignore missing app dir:\n%s", dockerIgnore)
	}

	// Second build preserves edits to apps/backoffice/app.go.
	edited := "package backoffice\n\nimport (\n\t\"context\"\n\tapi \"example.com/schemas/api/desk-app-api\"\n)\n\n// custom edit\nfunc Serve(ctx context.Context, parts api.BackofficeParts) error { return nil }\n"
	if err := os.WriteFile(filepath.Join(appDir, apigen.AppScaffoldFile), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	f.build(t, repoRoot, fakePaths(repoRoot), appStack)
	after, err := os.ReadFile(filepath.Join(appDir, apigen.AppScaffoldFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != edited {
		t.Errorf("rebuild overwrote edited app.go")
	}

	// CheckScaffoldDependencies detects missing replace in existing app go.mod.
	if err := os.WriteFile(filepath.Join(appDir, servergen.ModFile), []byte("module example.com/schemas/apps/desk-app-api-backoffice\n\ngo "+servergen.GoVersion+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	warnings := generator.CheckScaffoldDependencies(f.schemas[appAPI], f.configs[appAPI], f.options(repoRoot, fakePaths(repoRoot)))
	foundAppWarn := false
	for _, w := range warnings {
		if w.File == filepath.Join(appDir, servergen.ModFile) && strings.Contains(w.Message, "app Backoffice of desk-app-api") {
			foundAppWarn = true
		}
	}
	if !foundAppWarn {
		t.Errorf("expected CheckScaffoldDependencies warning for Go app go.mod, got %+v", warnings)
	}

	// Missing Serve function in existing Go app package is refused.
	if err := os.WriteFile(filepath.Join(appDir, apigen.AppScaffoldFile), []byte("package backoffice\n\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = generator.Run(f.schemas[appStack], f.configs[appStack], f.options(repoRoot, fakePaths(repoRoot)))
	if err == nil || !strings.Contains(err.Error(), "which declares no Serve") {
		t.Fatalf("expected missing Serve refusal, got %v", err)
	}
}

// TestTypeScriptAppBuildAndMirror builds the app fixture in TypeScript
// end-to-end: verifies apps.ts, one-time scaffolding of apps/backoffice,
// main.ts / package.json / Dockerfile / Dockerfile.dockerignore, Bun workspace
// inclusion of apps/*, mirrored output root (--out) with impl/<api>.<app>,
// missing serve refusal, Workers refusal, and CheckScaffoldDependencies (#654).
func TestTypeScriptAppBuildAndMirror(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadAppFixtureInLanguage(t, "TYPESCRIPT")
	f.build(t, repoRoot, tsFakePaths(repoRoot), appOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")

	// Resolved environment contains the TypeScript app on the fake app platform.
	envData, err := os.ReadFile(filepath.Join(out, "stack", appStack, "Cloud", "environment.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env ir.ResolvedEnvironment
	if err := json.Unmarshal(envData, &env); err != nil {
		t.Fatal(err)
	}
	appDeploy := env.Deployable(appName)
	if appDeploy == nil || appDeploy.Kind != ir.DeployableApp || appDeploy.Language != "TYPESCRIPT" || appDeploy.Platform != stacktest.AppPlatform || !appDeploy.Exposed {
		t.Fatalf("resolved TypeScript app = %+v", appDeploy)
	}

	// API package generated apps.ts and re-exports it.
	appsTS, err := os.ReadFile(filepath.Join(generator.APIDir(out, appAPI), tsrestgen.AppsFile))
	if err != nil {
		t.Fatalf("read api apps.ts: %v", err)
	}
	for _, want := range []string{
		"export interface BackofficeParts",
		"readonly identity: IdentityService;",
		"readonly authenticateService: ServiceAuthenticator;",
		"readonly api: Service;",
		"export type BackofficeServe = (parts: BackofficeParts) => Promise<void> | void;",
	} {
		if !strings.Contains(string(appsTS), want) {
			t.Errorf("apps.ts missing %q:\n%s", want, appsTS)
		}
	}

	// Scaffold written once under apps/backoffice.
	appDir := naming.Default().TypeScriptAppDir(repoRoot, appAPI, "Backoffice")
	for _, file := range []string{"package.json", "tsconfig.json", "index.ts"} {
		if _, err := os.Stat(filepath.Join(appDir, file)); err != nil {
			t.Fatalf("missing app scaffold %s: %v", file, err)
		}
	}

	// Bun workspace root includes ../../apps/* now that apps/backoffice exists.
	rootPkgData, err := os.ReadFile(filepath.Join(out, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rootPkg struct {
		Workspaces []string `json:"workspaces"`
	}
	if err := json.Unmarshal(rootPkgData, &rootPkg); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rootPkg.Workspaces, "../../apps/*") {
		t.Errorf("workspace root missing ../../apps/*: %v", rootPkg.Workspaces)
	}

	// Entrypoint package written under server/desk-app-stack/desk-app-api-backoffice.
	entryDir := servergen.ServerDir(out, appStack, appName)
	mainTS, err := os.ReadFile(filepath.Join(entryDir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatalf("read entrypoint main.ts: %v", err)
	}
	for _, want := range []string{
		"import * as backofficeApp from '@schemas/desk-app-api-backoffice-app';",
		"const parts: deskAppApiApi.BackofficeParts = {",
		"identity: deskAppApiIdentity,",
		"authenticateService,",
		"await backofficeApp.serve(parts);",
	} {
		if !strings.Contains(string(mainTS), want) {
			t.Errorf("main.ts missing %q:\n%s", want, mainTS)
		}
	}
	for _, absent := range []string{"new Hono()", "buildRouter", "/healthz", "/readyz"} {
		if strings.Contains(string(mainTS), absent) {
			t.Errorf("app main.ts unexpectedly contains %q:\n%s", absent, mainTS)
		}
	}
	entryPkgData, err := os.ReadFile(filepath.Join(entryDir, servergen.TypeScriptPackageFile))
	if err != nil {
		t.Fatal(err)
	}
	var entryPkg struct {
		Name         string            `json:"name"`
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(entryPkgData, &entryPkg); err != nil {
		t.Fatalf("invalid entrypoint package.json: %v\n%s", err, entryPkgData)
	}
	if entryPkg.Name != "@schemas/desk-app-stack-desk-app-api-backoffice-app" {
		t.Errorf("entrypoint package name = %q", entryPkg.Name)
	}
	if entryPkg.Dependencies["@schemas/desk-app-api-backoffice-app"] != "workspace:*" {
		t.Errorf("entrypoint dependencies missing app package: %v", entryPkg.Dependencies)
	}
	dockerIgnore, err := os.ReadFile(filepath.Join(entryDir, servergen.DockerIgnoreFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"!apps/*/package.json\n", "!apps/backoffice\n"} {
		if !strings.Contains(string(dockerIgnore), want) {
			t.Errorf("Dockerfile.dockerignore missing %q:\n%s", want, dockerIgnore)
		}
	}

	// Building into a non-default output root mirrors apps/backoffice into impl/desk-app-api.backoffice.
	altOut := filepath.Join(repoRoot, "alt-dist")
	for _, name := range appOrder {
		opts := f.options(repoRoot, tsFakePaths(repoRoot))
		opts.SchemasRoot = filepath.Join(repoRoot, "schemas")
		opts.OutputRoot = altOut
		if _, err := generator.Run(f.schemas[name], f.configs[name], opts); err != nil {
			t.Fatalf("mirrored build %s: %v", name, err)
		}
	}
	appMirror := servergen.AppMirrorDir(altOut, appAPI, "Backoffice")
	mirrorPkg, err := os.ReadFile(filepath.Join(appMirror, servergen.TypeScriptPackageFile))
	if err != nil {
		t.Fatalf("missing TS app mirror package.json at %s: %v", appMirror, err)
	}
	if !strings.Contains(string(mirrorPkg), "The mirror of app Backoffice of desk-app-api") {
		t.Errorf("unexpected mirror notice:\n%s", mirrorPkg)
	}
	if _, err := os.Stat(filepath.Join(appMirror, "index.ts")); err != nil {
		t.Errorf("missing index.ts in TS app mirror: %v", err)
	}

	// CheckScaffoldDependencies detects missing API dependency in app package.json.
	origPkg, err := os.ReadFile(filepath.Join(appDir, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "package.json"), []byte(`{"name":"@schemas/desk-app-api-backoffice-app","private":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	warnings := generator.CheckScaffoldDependencies(f.schemas[appAPI], f.configs[appAPI], f.options(repoRoot, tsFakePaths(repoRoot)))
	foundAppWarn := false
	for _, w := range warnings {
		if w.File == filepath.Join(appDir, "package.json") && strings.Contains(w.Message, "app Backoffice of desk-app-api") {
			foundAppWarn = true
		}
	}
	if !foundAppWarn {
		t.Errorf("expected CheckScaffoldDependencies warning for TS app package.json, got %+v", warnings)
	}
	if err := os.WriteFile(filepath.Join(appDir, "package.json"), origPkg, 0o644); err != nil {
		t.Fatal(err)
	}

	// Missing serve export in existing TypeScript app package is refused.
	if err := os.WriteFile(filepath.Join(appDir, "index.ts"), []byte("export const run = async () => {};\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = generator.Run(f.schemas[appStack], f.configs[appStack], f.options(repoRoot, tsFakePaths(repoRoot)))
	if err == nil || !strings.Contains(err.Error(), "which exports no serve") {
		t.Fatalf("expected missing serve refusal, got %v", err)
	}
}

func TestTypeScriptAppRefusesWorkersBundle(t *testing.T) {
	out := &tsrestgen.APIOutput{
		SchemaName:  "orders-api",
		PackageName: "@schemas/orders-api-api",
	}
	out.SetApps([]tsrestgen.AppInfo{{Name: "Backoffice", Parts: "BackofficeParts"}})
	_, err := servergen.PlanTypeScript(servergen.TypeScriptInput{
		Stack:  "orders-stack",
		Server: "orders-api-backoffice",
		Dir:    filepath.Join(t.TempDir(), "server", "orders-stack", "orders-api-backoffice"),
		APIs: []servergen.TypeScriptAPIInput{{
			Output:         out,
			Implementation: servergen.TypeScriptImplementation{Package: "@schemas/orders-api-implementation"},
		}},
		App: &servergen.TypeScriptAppInput{
			Name:           "Backoffice",
			Implementation: servergen.TypeScriptImplementation{Package: "@schemas/orders-api-backoffice-app"},
		},
		Workers: true,
	})
	if err == nil || !strings.Contains(err.Error(), "Workers entrypoint is built for a server, a job or a worker alone") {
		t.Fatalf("expected Workers bundle refusal for TS app, got %v", err)
	}
}

// TestGoAppEntrypointCompiles verifies that the generated Go app scaffold and
// entrypoint pass go mod tidy, go vet, and go build end-to-end (#654).
func TestGoAppEntrypointCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	paths := testpaths.Local(t)
	repoRoot := t.TempDir()
	f := loadAppFixtureInLanguage(t, "GO")
	f.build(t, repoRoot, paths, appOrder...)

	out := filepath.Join(repoRoot, "schemas", "dist")
	appDir := naming.Default().GoAppDir(repoRoot, appAPI, "Backoffice")
	goCommand(t, appDir, "mod", "tidy")
	goCommand(t, appDir, "vet", "./...")
	goCommand(t, appDir, "build", "./...")

	entryDir := servergen.ServerDir(out, appStack, appName)
	goCommand(t, entryDir, "mod", "tidy")
	goCommand(t, entryDir, "vet", ".")
	goCommand(t, entryDir, "build", "-o", filepath.Join(t.TempDir(), "app"), ".")
}

// TestTypeScriptAppEntrypointTypeChecks verifies that the generated TypeScript
// app scaffold and entrypoint install in the Bun workspace and pass tsc
// --noEmit end-to-end (#654).
func TestTypeScriptAppEntrypointTypeChecks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := loadAppFixtureInLanguage(t, "TYPESCRIPT")
	f.build(t, repoRoot, paths, appOrder...)

	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, dir := range []string{
		naming.Default().TypeScriptAppDir(repoRoot, appAPI, "Backoffice"),
		servergen.ServerDir(out, appStack, appName),
	} {
		cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc --noEmit in %s: %v\n%s", dir, err, output)
		}
	}
}
