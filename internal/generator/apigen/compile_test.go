package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/ormgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestSessionProviderAPIDependsOnGenericRuntimeOnly generates the types, ORM
// and API modules for the fixture services into a temp tree mirroring the
// dist layout, wires the real superscalar module, and runs go build and go
// vet on the API module. It also proves that the core session provider
// emits an API module whose dependency closure holds the generic
// http-runtime session package and none of the Acme runtime packages
// (docs/extension-model.md section 8.2). The Acme provider's module is
// compiled by every service that builds against the schemas dist.
func TestSessionProviderAPIDependsOnGenericRuntimeOnly(t *testing.T) {
	apiDir := buildFixtureAPI(t, sessionauth.Provider{})

	list := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", "./...")
	list.Dir = apiDir
	out, err := list.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	deps := strings.Split(strings.TrimSpace(string(out)), "\n")
	runtimeModule := naming.Default().HTTPRuntimeGoModule
	sawSession := false
	for _, dep := range deps {
		if !strings.HasPrefix(dep, runtimeModule+"/") {
			continue
		}
		switch strings.TrimPrefix(dep, runtimeModule+"/") {
		case "session":
			sawSession = true
		case "authmw", "authz":
			t.Errorf("session-provider API depends on Acme runtime package %s", dep)
		}
		// requestctx is allowed: its logger, client-IP and CheckContext
		// helpers are generic and the core context.tmpl uses them.
	}
	if !sawSession {
		t.Errorf("session-provider API does not depend on %s/session; runtime deps: %v", runtimeModule, deps)
	}

	// The emitted source itself carries no Acme auth vocabulary. (The
	// fixture schema has its own Tenant table and TenantView type, so the
	// check names the Acme auth identifiers, not the word.)
	sources, err := filepath.Glob(filepath.Join(apiDir, "*.go"))
	if err != nil {
		t.Fatalf("glob generated sources: %v", err)
	}
	banned := []string{
		"runtimeauthz", "runtimeauthmw", "scalars.Permission", "Impersonat", "compat_web_api",
		"TenantCache", "TenantResolutionMiddleware", "TenantPermissionsMiddleware", "RequireTenantPermissions", "X-Tenant",
	}
	for _, path := range sources {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, banned := range banned {
			if strings.Contains(string(src), banned) {
				t.Errorf("%s: session-provider output mentions %q", filepath.Base(path), banned)
			}
		}
	}
}

// TestRoutesImportTimeForAManualRoutesTimedDirectives compiles an API whose
// other routes carry only @bodyLimit and whose @manualRouteRegistration
// operation carries @rateLimit and @timeout. RegisterRoutes mounts the
// manual route behind them, from Config.ManualRoutes (D51), so routes.go
// imports time for its middlewares alone.
func TestRoutesImportTimeForAManualRoutesTimedDirectives(t *testing.T) {
	buildFixtureAPI(t, sessionauth.Provider{}, moveTimedDirectivesToManualRoutes)
}

// statusAPI is a schema local to apigen's testdata: one GET operation
// without arguments that returns an object.
const statusAPI = "status-api"

func loadStatusAPI(t *testing.T) *ir.Schema {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join("testdata", "services", statusAPI))
	if err != nil {
		t.Fatalf("load %s: %v", statusAPI, err)
	}
	return schema
}

// TestRoutesImportTypesOnlyWhenAHandlerUsesThem compiles the API module of
// status-api, whose one handler parses no parameter, validates no value and
// decodes no body. Those are what routes.go uses the generated types module
// for, so it must not import it here.
func TestRoutesImportTypesOnlyWhenAHandlerUsesThem(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	runGoAPIModule(t, writeGoAPIModule(t, loadStatusAPI(t), statusAPI))
}

// TestPublicRoutesImportTypesOnlyWhenAHandlerUsesThem is the same check on
// a public API: fixture-api, with fixture-db as its authDb, left with
// status-api's type and operation alone.
func TestPublicRoutesImportTypesOnlyWhenAHandlerUsesThem(t *testing.T) {
	status := loadStatusAPI(t)
	buildFixtureAPI(t, sessionauth.Provider{}, func(schema *ir.Schema) {
		schema.Types["Status"] = status.Types["Status"]
		schema.OperationSets = status.OperationSets
	})
}

// moveTimedDirectivesToManualRoutes leaves @bodyLimit as the only directive
// on the routes that are not @manualRouteRegistration and gives the manual
// ones @rateLimit and @timeout.
func moveTimedDirectivesToManualRoutes(schema *ir.Schema) {
	untimed := func(mw *ir.MiddlewareConfig) *ir.MiddlewareConfig {
		if mw == nil {
			return nil
		}
		return &ir.MiddlewareConfig{BodyLimit: mw.BodyLimit}
	}
	one := 1
	for _, set := range schema.OperationSets {
		set.Middleware = untimed(set.Middleware)
		for _, op := range set.Operations {
			if op.ManualRouteRegistration {
				op.Middleware = &ir.MiddlewareConfig{RateLimit: &one, Timeout: &one}
				continue
			}
			op.Middleware = untimed(op.Middleware)
		}
	}
}

// buildFixtureAPI generates fixture-db types and ORM and the fixture-api
// types and API module with provider into a temp dist-shaped tree, runs go
// mod tidy, go build and go vet on the API module, and returns its directory.
// Each mutateAPI function edits the loaded fixture-api IR first.
func buildFixtureAPI(t *testing.T, provider apigen.AuthProvider, mutateAPI ...func(*ir.Schema)) string {
	t.Helper()
	return buildFixtureAPIOver(t, provider, nil, mutateAPI...)
}

// buildFixtureAPIOver is buildFixtureAPI over dbSchema, a fixture-db IR the
// caller loaded and edited, in place of the fixture-db it loads when
// dbSchema is nil.
func buildFixtureAPIOver(t *testing.T, provider apigen.AuthProvider, dbSchema *ir.Schema, mutateAPI ...func(*ir.Schema)) string {
	t.Helper()
	return buildPublicAPIOver(t, provider, "fixture-api", dbSchema, mutateAPI...)
}

// buildPublicAPIOver is buildFixtureAPIOver for apiService, any API fixture,
// generated as a public API over fixture-db.
func buildPublicAPIOver(t *testing.T, provider apigen.AuthProvider, apiService string, dbSchema *ir.Schema, mutateAPI ...func(*ir.Schema)) string {
	t.Helper()
	return buildPublicAPIWithKeys(t, provider, apiService, dbSchema, nil, mutateAPI...)
}

// buildPublicAPIWithKeys is buildPublicAPIOver with the extensions'
// principal @rateLimit keys (D131).
func buildPublicAPIWithKeys(t *testing.T, provider apigen.AuthProvider, apiService string, dbSchema *ir.Schema, rateLimitKeys []apigen.RateLimitKey, mutateAPI ...func(*ir.Schema)) string {
	t.Helper()
	return buildPublicAPI(t, provider, apiService, dbSchema, rateLimitKeys, nil, mutateAPI...)
}

// buildFixtureAPIWithSubscriptions is buildFixtureAPI with
// outputs.api.subscriptions set (#927).
func buildFixtureAPIWithSubscriptions(t *testing.T, provider apigen.AuthProvider, subscriptions *apigen.SubscriptionsConfig, mutateAPI ...func(*ir.Schema)) string {
	t.Helper()
	return buildPublicAPI(t, provider, "fixture-api", nil, nil, subscriptions, mutateAPI...)
}

func buildPublicAPI(t *testing.T, provider apigen.AuthProvider, apiService string, dbSchema *ir.Schema, rateLimitKeys []apigen.RateLimitKey, subscriptions *apigen.SubscriptionsConfig, mutateAPI ...func(*ir.Schema)) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}

	paths := testpaths.Local(t)

	if dbSchema == nil {
		var err error
		dbSchema, err = loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
		if err != nil {
			t.Fatalf("load fixture-db: %v", err)
		}
	}
	apiSchema, err := loader.LoadService(filepath.Join(fixturesDir, apiService))
	if err != nil {
		t.Fatalf("load %s: %v", apiService, err)
	}
	for _, mutate := range mutateAPI {
		mutate(apiSchema)
	}

	fixedClock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	dbTypesModule := "example.com/schemas/types/go/fixture-db"
	apiTypesModule := "example.com/schemas/types/go/" + apiService

	tempRoot := t.TempDir()
	dbTypesDir := filepath.Join(tempRoot, "types", "go", "fixture-db")
	apiTypesDir := filepath.Join(tempRoot, "types", "go", apiService)
	ormDir := filepath.Join(tempRoot, "orm", "fixture-db")
	apiDir := filepath.Join(tempRoot, "api", apiService)

	dbTypesOutput, err := typegen.Generate(dbSchema, typegen.Options{
		SchemaName: "fixture-db",
		ModulePath: dbTypesModule,
		Clock:      fixedClock,
	})
	if err != nil {
		t.Fatalf("generate fixture-db types: %v", err)
	}
	if err := typegen.SetReplacePaths(dbTypesOutput, paths, dbTypesDir); err != nil {
		t.Fatalf("set fixture-db types replace paths: %v", err)
	}
	if err := typegen.WriteTypes(dbTypesOutput, dbTypesDir); err != nil {
		t.Fatalf("write fixture-db types: %v", err)
	}

	apiTypesOutput, err := typegen.Generate(apiSchema, typegen.Options{
		SchemaName: apiService,
		ModulePath: apiTypesModule,
		Dependencies: map[string]*ir.Schema{
			"fixture-db": dbSchema,
		},
		DependencyModules: map[string]string{
			"fixture-db": dbTypesModule,
		},
		Clock: fixedClock,
	})
	if err != nil {
		t.Fatalf("generate %s types: %v", apiService, err)
	}
	if err := typegen.SetReplacePaths(apiTypesOutput, paths, apiTypesDir); err != nil {
		t.Fatalf("set %s types replace paths: %v", apiService, err)
	}
	if err := typegen.WriteTypes(apiTypesOutput, apiTypesDir); err != nil {
		t.Fatalf("write %s types: %v", apiService, err)
	}

	ormOutput, err := ormgen.Generate(dbSchema, ormgen.Options{
		SchemaName:  "fixture-db",
		ModulePath:  "example.com/schemas/orm/fixture-db",
		TypesModule: dbTypesModule,
		Clock:       fixedClock,
	})
	if err != nil {
		t.Fatalf("generate orm: %v", err)
	}
	if err := ormgen.SetReplacePaths(ormOutput, paths, ormDir); err != nil {
		t.Fatalf("set orm replace paths: %v", err)
	}
	if err := ormgen.WriteORM(ormOutput, ormDir); err != nil {
		t.Fatalf("write orm: %v", err)
	}

	apiOutput, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:       provider,
		SchemaName:     apiService,
		ModulePath:     "example.com/schemas/api/" + apiService,
		TypesModule:    apiTypesModule,
		IsPublic:       true,
		UpstreamSchema: "fixture-db",
		UpstreamIR:     dbSchema,
		RateLimitKeys:  rateLimitKeys,
		Subscriptions:  subscriptions,
		Clock:          fixedClock,
	})
	if err != nil {
		t.Fatalf("generate api: %v", err)
	}
	if apiOutput == nil {
		t.Fatalf("expected API output for %s", apiService)
	}
	if err := apigen.SetReplacePaths(apiOutput, paths, apiDir); err != nil {
		t.Fatalf("set api replace paths: %v", err)
	}
	if err := apigen.WriteAPI(apiOutput, apiDir); err != nil {
		t.Fatalf("write api: %v", err)
	}

	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir = apiDir
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy: %v\n%s", err, out)
	}

	build := exec.Command("go", "build", "./...")
	build.Dir = apiDir
	if out, err := build.CombinedOutput(); err != nil {
		t.Errorf("generated API module does not compile: %v\n%s", err, out)
	}

	vet := exec.Command("go", "vet", "./...")
	vet.Dir = apiDir
	if out, err := vet.CombinedOutput(); err != nil {
		t.Errorf("generated API module fails go vet: %v\n%s", err, out)
	}
	return apiDir
}
