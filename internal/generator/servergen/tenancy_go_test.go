package servergen_test

import (
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func goTenancyInput(repoRoot string, withIdentity, withMemoryStore, withWiring bool) servergen.Input {
	in := goWiringInput(repoRoot)
	o := in.APIs[0].Output
	o.HasTenancy = true
	o.DBHasTenancy = true
	o.TenancyMode = ir.TenancyResolveHost
	o.FailClosedOnUnknownHost = true
	o.TenantTable = "Workspace"
	o.TenantHostField = "host"
	o.TenantHostColumn = "host"
	o.TenantKeyField = "id"
	o.TenantKeyColumn = "id"
	o.TenantKeyIsUUID = true
	o.ORMModule = o.Deps.ORMModule
	o.Auth.Identity = withIdentity
	if !withWiring {
		o.Deps.Wiring = nil
	}
	if withMemoryStore {
		o.Deps.MemoryStores = []apigen.DepsMemoryStore{{Service: "cache", Field: "Cache"}}
		o.EnvConfig.Derived = append(o.EnvConfig.Derived, envgen.DerivedField{
			Key:     "CACHE_MEMORY_STORE",
			GoName:  "CacheMemoryStore",
			Kind:    ir.EdgeMemoryStore,
			Service: "cache",
		})
	}
	return in
}

func TestGoServerTenancyIdentityAndRedisPrefixable(t *testing.T) {
	repoRoot := testpaths.TempDir(t)
	in := goTenancyInput(repoRoot, true, true, true)
	s, err := servergen.Plan(in)
	if err != nil {
		t.Fatalf("servergen.Plan: %v", err)
	}
	if len(s.APIs) != 1 {
		t.Fatalf("expected 1 API, got %d", len(s.APIs))
	}
	api := s.APIs[0]
	if !api.HasTenancy || api.TenancyMode != ir.TenancyResolveHost || !api.FailClosedOnUnknownHost ||
		api.TenantTable != "Workspace" || api.TenantHostField != "host" || api.TenantHostColumn != "host" ||
		api.TenantKeyField != "id" || api.TenantKeyColumn != "id" || !api.TenantKeyIsUUID ||
		!api.DefaultTenantLookupFromDB {
		t.Fatalf("shared servergen API tenancy metadata mismatch: %+v", api)
	}
	if err := servergen.Write(s, in.Dir); err != nil {
		t.Fatalf("servergen.Write: %v", err)
	}

	mainPath := filepath.Join(in.Dir, servergen.MainFile)
	mainBytes, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	mainSrc := string(mainBytes)
	if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
		t.Fatalf("generated main.go syntax error: %v\n%s", err, mainSrc)
	}
	collapsedMain := strings.Join(strings.Fields(mainSrc), " ")
	for _, want := range []string{
		`runtime/http/go/tenancy`,
		`tenancy.Middleware(tenancy.MiddlewareConfig{`,
		`Mode: tenancy.ModeHost,`,
		`FailClosedOnUnknownHost: &fixtureWorkflowApiFailClosed,`,
		`LookupHost: fixtureWorkflowDbIdentityStore.ResolveTenantByHost,`,
		`LookupKey: fixtureWorkflowDbIdentityStore.ResolveTenantByKey,`,
		`SkipPaths: []string{"/healthz", "/readyz"},`,
		`TenantMiddleware: fixtureWorkflowApiTenantMiddleware,`,
		`fixtureWorkflowApiWired = wiredTenancy(fixtureWorkflowApiWired, fixtureWorkflowApiTenantMiddleware)`,
		`func wiredTenancy(routes *chi.Mux, tenantMiddleware func(http.Handler) http.Handler) *chi.Mux`,
	} {
		if !strings.Contains(collapsedMain, want) {
			t.Errorf("main.go missing %q:\n%s", want, mainSrc)
		}
	}

	memPath := filepath.Join(in.Dir, servergen.MemoryStoresFile)
	memBytes, err := os.ReadFile(memPath)
	if err != nil {
		t.Fatalf("read memorystores.go: %v", err)
	}
	memSrc := string(memBytes)
	if _, err := parser.ParseFile(token.NewFileSet(), memPath, memSrc, 0); err != nil {
		t.Fatalf("generated memorystores.go syntax error: %v\n%s", err, memSrc)
	}
	collapsedMem := strings.Join(strings.Fields(memSrc), " ")
	for _, want := range []string{
		`_ memorystore.Prefixable = (*redisStore)(nil)`,
		`func (s *redisStore) WithPrefix(prefix string) memorystore.Store`,
		`type prefixedRedisStore struct`,
		`_ memorystore.Prefixable = (*prefixedRedisStore)(nil)`,
		`func (p *prefixedRedisStore) Close() error { return nil }`,
		`func (p *prefixedRedisStore) Add(ctx context.Context, ref memorystore.Ref, member string, ttl time.Duration, maxMembers int) error { return p.base.setAdd(ctx, p.prefix, ref, member, ttl, maxMembers) }`,
		`func (p *prefixedRedisStore) Remove(ctx context.Context, ref memorystore.Ref, member string) error { return p.base.setRemove(ctx, p.prefix, ref, member) }`,
		`func (p *prefixedRedisStore) Members(ctx context.Context, ref memorystore.Ref, maxMembers int) ([]string, error) { return p.base.setMembers(ctx, p.prefix, ref, maxMembers) }`,
	} {
		if !strings.Contains(collapsedMem, want) {
			t.Errorf("memorystores.go missing %q:\n%s", want, memSrc)
		}
	}

	if testing.Short() {
		return
	}

	// Verify the generated memorystores.go compiles and implements Prefixable cleanly.
	paths := testpaths.Local(t)
	checkDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(checkDir, "memorystores.go"), memBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	relHTTP, err := filepath.Rel(checkDir, paths.HTTPRuntimeGo)
	if err != nil {
		t.Fatal(err)
	}
	relRoot, err := filepath.Rel(checkDir, filepath.Dir(filepath.Dir(filepath.Dir(paths.HTTPRuntimeGo))))
	if err != nil {
		t.Fatal(err)
	}
	relIR, err := filepath.Rel(checkDir, filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(paths.HTTPRuntimeGo))), "ir"))
	if err != nil {
		t.Fatal(err)
	}
	relSchema, err := filepath.Rel(checkDir, paths.SchemaRuntimeGo)
	if err != nil {
		t.Fatal(err)
	}
	relScalar, err := filepath.Rel(checkDir, paths.ScalarGo)
	if err != nil {
		t.Fatal(err)
	}
	goMod := "module example.com/test/memorystoreprefix\n\n" +
		"go " + servergen.GoVersion + "\n\n" +
		"require (\n" +
		"\tgithub.com/parable-work/superschematic/runtime/http/go " + servergen.ZeroVersion + "\n" +
		"\tgithub.com/redis/go-redis/v9 v9.23.0\n" +
		"\tgo.uber.org/zap v1.28.0\n" +
		")\n\n" +
		"replace (\n" +
		"\tgithub.com/parable-work/superschematic => " + filepath.ToSlash(relRoot) + "\n" +
		"\tgithub.com/parable-work/superschematic/ir => " + filepath.ToSlash(relIR) + "\n" +
		"\tgithub.com/parable-work/superschematic/runtime/http/go => " + filepath.ToSlash(relHTTP) + "\n" +
		"\tgithub.com/parable-work/superschematic/runtime/schema/go => " + filepath.ToSlash(relSchema) + "\n" +
		"\tgithub.com/parable-work/superscalar/go => " + filepath.ToSlash(relScalar) + "\n" +
		")\n"
	if err := os.WriteFile(filepath.Join(checkDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	unitTest := `package main

import (
	"context"
	"errors"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

func TestRedisStoreWithPrefixIsolation(t *testing.T) {
	base := &redisStore{prefix: "cache"}
	tcAlpha := tenancy.NewForTest("tenant-alpha", "alpha.example.test")
	scoped, err := memorystore.ForTenant(base, tcAlpha)
	if err != nil {
		t.Fatalf("ForTenant: %v", err)
	}
	if _, ok := scoped.(*prefixedRedisStore); !ok {
		t.Fatalf("expected *prefixedRedisStore from Prefixable fast path, got %T", scoped)
	}
	if got := scoped.Name(); got != "cache@tenant-alpha" {
		t.Fatalf("scoped.Name() = %q, want %q", got, "cache@tenant-alpha")
	}
	ref := memorystore.Ref{Declaration: "rate", Name: "rate:k"}
	if got := memorystore.FullName(scoped.Name(), ref); got != "cache@tenant-alpha:rate:k" {
		t.Fatalf("FullName = %q, want %q", got, "cache@tenant-alpha:rate:k")
	}
	// Closing a tenant view must not close the shared base store.
	if err := scoped.Close(); err != nil {
		t.Fatalf("scoped.Close: %v", err)
	}
	if base.closed.Load() {
		t.Fatalf("closing tenant view closed the shared redisStore")
	}
	// ForContext must fail closed without a tenant in context.
	if _, err := memorystore.ForContext(context.Background(), base); !errors.Is(err, memorystore.ErrInvalidTenant) {
		t.Fatalf("ForContext without tenant = %v, want ErrInvalidTenant", err)
	}
}
`
	if err := os.WriteFile(filepath.Join(checkDir, "prefix_test.go"), []byte(unitTest), 0o644); err != nil {
		t.Fatal(err)
	}
	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir = checkDir
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy failed: %v\n%s", err, out)
	}
	runTest := exec.Command("go", "test", "-v", "-count=1", ".")
	runTest.Dir = checkDir
	if out, err := runTest.CombinedOutput(); err != nil {
		t.Fatalf("generated memorystores.go WithPrefix test failed: %v\n%s", err, out)
	}
}

func TestGoServerTenancyDefaultDBLookupWithoutIdentity(t *testing.T) {
	t.Run("plain router delegates default lookup to RegisterRoutes DB", func(t *testing.T) {
		repoRoot := testpaths.TempDir(t)
		in := goTenancyInput(repoRoot, false, false, false)
		in.APIs[0].Output.IsPublic = false
		in.APIs[0].Output.Endpoints = nil
		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatalf("servergen.Plan: %v", err)
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatalf("servergen.Write: %v", err)
		}
		mainPath := filepath.Join(in.Dir, servergen.MainFile)
		mainBytes, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		mainSrc := string(mainBytes)
		if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
			t.Fatalf("main.go syntax error: %v\n%s", err, mainSrc)
		}
		collapsed := strings.Join(strings.Fields(mainSrc), " ")
		if !strings.Contains(collapsed, "DB: fixtureWorkflowDb,") {
			t.Errorf("expected DB passed for default tenant lookup:\n%s", mainSrc)
		}
		if strings.Contains(mainSrc, "runtime/http/go/tenancy") {
			t.Errorf("unexpected direct tenancy import when RegisterRoutes handles DB lookup:\n%s", mainSrc)
		}
	})

	t.Run("wired routes reuse NewTenantMiddlewareFromDB", func(t *testing.T) {
		repoRoot := testpaths.TempDir(t)
		in := goTenancyInput(repoRoot, false, false, true)
		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatalf("servergen.Plan: %v", err)
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatalf("servergen.Write: %v", err)
		}
		mainPath := filepath.Join(in.Dir, servergen.MainFile)
		mainBytes, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		mainSrc := string(mainBytes)
		if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
			t.Fatalf("main.go syntax error: %v\n%s", err, mainSrc)
		}
		collapsed := strings.Join(strings.Fields(mainSrc), " ")
		for _, want := range []string{
			`fixtureWorkflowApiTenantMiddleware := fixtureworkflowapi.NewTenantMiddlewareFromDB(fixtureWorkflowDb)`,
			`TenantMiddleware: fixtureWorkflowApiTenantMiddleware,`,
			`fixtureWorkflowApiWired = wiredTenancy(fixtureWorkflowApiWired, fixtureWorkflowApiTenantMiddleware)`,
		} {
			if !strings.Contains(collapsed, want) {
				t.Errorf("main.go missing %q:\n%s", want, mainSrc)
			}
		}
	})
}

func TestGoServerTenancyIssuerClaimWithoutIdentity(t *testing.T) {
	repoRoot := testpaths.TempDir(t)
	in := goTenancyInput(repoRoot, false, false, false)
	o := in.APIs[0].Output
	o.TenancyMode = ir.TenancyResolveIssuerClaim
	o.TenancyIssuerClaim = "org_id"
	s, err := servergen.Plan(in)
	if err != nil {
		t.Fatalf("servergen.Plan: %v", err)
	}
	if err := servergen.Write(s, in.Dir); err != nil {
		t.Fatalf("servergen.Write: %v", err)
	}
	mainPath := filepath.Join(in.Dir, servergen.MainFile)
	mainBytes, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	mainSrc := string(mainBytes)
	if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
		t.Fatalf("main.go syntax error: %v\n%s", err, mainSrc)
	}
	collapsed := strings.Join(strings.Fields(mainSrc), " ")
	for _, want := range []string{
		`runtime/http/go/tenancy`,
		`Mode: tenancy.ModeIssuerClaim,`,
		`IssuerClaim: "org_id",`,
		`TenantMiddleware: fixtureWorkflowApiTenantMiddleware,`,
	} {
		if !strings.Contains(collapsed, want) {
			t.Errorf("main.go missing %q:\n%s", want, mainSrc)
		}
	}
}

func TestGoWorkerTenancyRestoration(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sqlite       bool
		tenantScoped bool
	}{
		{name: "postgres_tenant_scoped", sqlite: false, tenantScoped: true},
		{name: "sqlite_tenant_scoped", sqlite: true, tenantScoped: true},
		{name: "postgres_global_queue", sqlite: false, tenantScoped: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoRoot := testpaths.TempDir(t)
			in := goTenancyInput(repoRoot, false, false, false)
			o := in.APIs[0].Output
			o.Deps.SQLite = tc.sqlite
			o.Workers = []apigen.WorkerInfo{{
				Name:         "ProcessDocs",
				Method:       "ProcessDocs",
				Queue:        "DocJob",
				Concurrency:  4,
				TenantScoped: tc.tenantScoped,
			}}
			in.Server = "workflow-process-docs"
			in.Dir = filepath.Join(filepath.Dir(in.Dir), in.Server)
			in.Worker = &servergen.WorkerInput{Name: "ProcessDocs"}

			w, err := servergen.Plan(in)
			if err != nil {
				t.Fatalf("servergen.Plan: %v", err)
			}
			if w.Worker.TenantScoped != tc.tenantScoped {
				t.Fatalf("w.Worker.TenantScoped = %v, want %v", w.Worker.TenantScoped, tc.tenantScoped)
			}
			if err := servergen.Write(w, in.Dir); err != nil {
				t.Fatalf("servergen.Write: %v", err)
			}
			mainPath := filepath.Join(in.Dir, servergen.MainFile)
			mainBytes, err := os.ReadFile(mainPath)
			if err != nil {
				t.Fatal(err)
			}
			mainSrc := string(mainBytes)
			if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
				t.Fatalf("worker main.go syntax error: %v\n%s", err, mainSrc)
			}
			if tc.tenantScoped {
				for _, want := range []string{
					`runtime/http/go/tenancy`,
					`tc, err := tenancy.RestoreForWorker(claim.TenantID)`,
					`ctx = tenancy.WithContext(ctx, tc)`,
					`return workers.ProcessDocs(ctx, claim.Message)`,
				} {
					if !strings.Contains(mainSrc, want) {
						t.Errorf("tenant-scoped worker main.go missing %q:\n%s", want, mainSrc)
					}
				}
			} else {
				if strings.Contains(mainSrc, "RestoreForWorker") || strings.Contains(mainSrc, "runtime/http/go/tenancy") {
					t.Errorf("non-tenant worker main.go should not import or call tenancy:\n%s", mainSrc)
				}
			}
		})
	}
}
