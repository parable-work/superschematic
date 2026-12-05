package servergen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

func verifyTSSyntax(t *testing.T, path string) {
	t.Helper()
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		return
	}
	cmd := exec.Command(bunPath, "-e", "const p = new Bun.Transpiler({ loader: 'ts' }); p.scan(await Bun.file(process.argv[1]).text());", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("TypeScript syntax error in %s: %v\n%s", path, err, out)
	}
}

type tsTenancyFixtureOpts struct {
	dialect       string
	workers       bool
	identity      bool
	runtimeRoutes bool
	mode          string
	failClosed    bool
	issuerClaim   string
	tenantTable   string
	hostField     string
	keyField      string
	keyIsUUID     bool
}

func tsTenancyInput(t *testing.T, opts tsTenancyFixtureOpts) servergen.TypeScriptInput {
	t.Helper()
	dialect := opts.dialect
	if dialect == "" {
		dialect = "postgres"
	}
	deps := tsrestgen.DepsInfo{
		Database:             "app-db",
		Dialect:              dialect,
		ORM:                  "AppDbOrm",
		DatabaseTypesPackage: "@schemas/app-db-types",
	}
	if opts.runtimeRoutes {
		deps.Routes = tsrestgen.DepsRoutes{Search: true}
	}
	out := &tsrestgen.APIOutput{
		SchemaName:              "app-api",
		PackageName:             "@schemas/app-api-api",
		TypesPackage:            "@schemas/app-api-types",
		RuntimePackage:          "@superschematic/http-runtime",
		HasEnvConfig:            true,
		Deps:                    deps,
		HasTenancy:              true,
		DatabaseHasTenancy:      true,
		TenancyMode:             opts.mode,
		FailClosedOnUnknownHost: opts.failClosed,
		TenancyIssuerClaim:      opts.issuerClaim,
	}
	if opts.identity {
		out.Identity = &tsrestgen.IdentityInfo{
			AuthDB:           "app-db",
			DescriptorModule: "@schemas/app-db-types/identity",
		}
	}
	routes := &apigen.APIOutput{
		SchemaName:              "app-api",
		HasTenancy:              true,
		DBHasTenancy:            true,
		TenancyMode:             opts.mode,
		FailClosedOnUnknownHost: opts.failClosed,
		TenancyIssuerClaim:      opts.issuerClaim,
		TenantTable:             opts.tenantTable,
		TenantHostField:         opts.hostField,
		TenantHostColumn:        opts.hostField,
		TenantKeyField:          opts.keyField,
		TenantKeyColumn:         opts.keyField,
		TenantKeyIsUUID:         opts.keyIsUUID,
	}
	cfg := &envgen.ConfigOutput{
		Derived: []envgen.DerivedField{
			{Key: "APP_DB_DATABASE", Kind: ir.EdgeSQL, Service: "app-db"},
		},
	}
	return servergen.TypeScriptInput{
		Stack:   "tenant-stack",
		Server:  "AppServer",
		Dir:     t.TempDir(),
		Workers: opts.workers,
		APIs: []servergen.TypeScriptAPIInput{{
			Output:         out,
			Routes:         routes,
			Config:         cfg,
			Implementation: servergen.TypeScriptImplementation{Package: "@schemas/app-api-implementation"},
		}},
	}
}

func TestTypeScriptServerTenancyModes(t *testing.T) {
	t.Run("host mode with identity store on postgres and sqlite", func(t *testing.T) {
		for _, dialect := range []string{"postgres", "sqlite"} {
			t.Run(dialect, func(t *testing.T) {
				in := tsTenancyInput(t, tsTenancyFixtureOpts{
					dialect:     dialect,
					workers:     true,
					identity:    true,
					mode:        ir.TenancyResolveHost,
					failClosed:  true,
					tenantTable: "Workspace",
					hostField:   "domain",
					keyField:    "id",
					keyIsUUID:   true,
				})
				s, err := servergen.PlanTypeScript(in)
				if err != nil {
					t.Fatalf("PlanTypeScript: %v", err)
				}
				api := s.APIs[0]
				if !api.HasTenancy || api.TenancyMode != ir.TenancyResolveHost || !api.FailClosedOnUnknownHost {
					t.Fatalf("planned API tenancy mismatch: %+v", api)
				}
				if api.DefaultTenantLookupFromDB {
					t.Errorf("expected DefaultTenantLookupFromDB=false when identity is wired")
				}
				if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
					t.Fatalf("WriteTypeScript: %v", err)
				}
				for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
					p := filepath.Join(in.Dir, file)
					verifyTSSyntax(t, p)
					raw, err := os.ReadFile(p)
					if err != nil {
						t.Fatalf("read %s: %v", file, err)
					}
					src := string(raw)
					for _, want := range []string{
						"tenancy: { mode: 'host', failClosedOnUnknownHost: true, skipPaths: ['/healthz', '/readyz'], lookupHost: host => appDbIdentityStore.resolveTenantByHost(host), lookupKey: key => appDbIdentityStore.resolveTenantByKey(key) }",
					} {
						if !strings.Contains(src, want) {
							t.Errorf("%s missing %q:\n%s", file, want, src)
						}
					}
					if strings.Contains(src, "uuidToDb") {
						t.Errorf("%s should not import uuidToDb when identity store handles tenant lookups:\n%s", file, src)
					}
				}
			})
		}
	})

	t.Run("host mode without identity uses ORM asSystem DB lookup with uuidToDb", func(t *testing.T) {
		for _, tc := range []struct {
			dialect    string
			wantImport string
		}{
			{dialect: "postgres", wantImport: "import { uuidToDb } from '@superschematic/http-runtime/postgres';"},
			{dialect: "sqlite", wantImport: "import { uuidToDb } from '@superschematic/http-runtime/d1';"},
		} {
			t.Run(tc.dialect, func(t *testing.T) {
				in := tsTenancyInput(t, tsTenancyFixtureOpts{
					dialect:     tc.dialect,
					workers:     true,
					identity:    false,
					mode:        ir.TenancyResolveHost,
					failClosed:  true,
					tenantTable: "Workspace",
					hostField:   "domain",
					keyField:    "id",
					keyIsUUID:   true,
				})
				s, err := servergen.PlanTypeScript(in)
				if err != nil {
					t.Fatalf("PlanTypeScript: %v", err)
				}
				if !s.APIs[0].DefaultTenantLookupFromDB {
					t.Fatalf("expected DefaultTenantLookupFromDB=true")
				}
				if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
					t.Fatalf("WriteTypeScript: %v", err)
				}
				wantLookup := "lookupHost: async host => { const found = await appApiDeps.orm.asSystem().workspace.findMany({ domain: { eq: host as never } }, { limit: 1, count: false }); const row = found.rows[0]; return row ? uuidToDb(row.id) : null; }"
				for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
					p := filepath.Join(in.Dir, file)
					verifyTSSyntax(t, p)
					raw, err := os.ReadFile(p)
					if err != nil {
						t.Fatalf("read %s: %v", file, err)
					}
					src := string(raw)
					for _, want := range []string{
						tc.wantImport,
						"mode: 'host', failClosedOnUnknownHost: true, skipPaths: ['/healthz', '/readyz']",
						wantLookup,
					} {
						if !strings.Contains(src, want) {
							t.Errorf("%s missing %q:\n%s", file, want, src)
						}
					}
				}
			})
		}
	})

	t.Run("host mode without identity with non-UUID string key omits uuidToDb", func(t *testing.T) {
		in := tsTenancyInput(t, tsTenancyFixtureOpts{
			dialect:     "postgres",
			workers:     true,
			identity:    false,
			mode:        ir.TenancyResolveHost,
			failClosed:  true,
			tenantTable: "Workspace",
			hostField:   "domain",
			keyField:    "slug",
			keyIsUUID:   false,
		})
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		wantLookup := "lookupHost: async host => { const found = await appApiDeps.orm.asSystem().workspace.findMany({ domain: { eq: host as never } }, { limit: 1, count: false }); const row = found.rows[0]; return row ? String(row.slug) : null; }"
		for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
			p := filepath.Join(in.Dir, file)
			verifyTSSyntax(t, p)
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			src := string(raw)
			if !strings.Contains(src, wantLookup) {
				t.Errorf("%s missing %q:\n%s", file, wantLookup, src)
			}
			if strings.Contains(src, "uuidToDb") {
				t.Errorf("%s should not import uuidToDb for non-UUID key:\n%s", file, src)
			}
		}
	})

	t.Run("path-prefix mode without identity supports string and UUID keys", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			keyField   string
			keyIsUUID  bool
			wantLookup string
			wantUUID   bool
		}{
			{
				name:       "string_slug_key",
				keyField:   "slug",
				keyIsUUID:  false,
				wantLookup: "lookupKey: async key => { const found = await appApiDeps.orm.asSystem().workspace.findMany({ slug: { eq: key as never } }, { limit: 1, count: false }); const row = found.rows[0]; return row ? String(row.slug) : null; }",
				wantUUID:   false,
			},
			{
				name:       "uuid_key",
				keyField:   "id",
				keyIsUUID:  true,
				wantLookup: "lookupKey: async key => { let dbKey: string; try { dbKey = uuidToDb(key); } catch { return null; } const found = await appApiDeps.orm.asSystem().workspace.findMany({ id: { eq: dbKey as never } }, { limit: 1, count: false }); const row = found.rows[0]; return row ? uuidToDb(row.id) : null; }",
				wantUUID:   true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in := tsTenancyInput(t, tsTenancyFixtureOpts{
					dialect:     "postgres",
					workers:     true,
					identity:    false,
					mode:        ir.TenancyResolvePathPrefix,
					failClosed:  true,
					tenantTable: "Workspace",
					keyField:    tc.keyField,
					keyIsUUID:   tc.keyIsUUID,
				})
				s, err := servergen.PlanTypeScript(in)
				if err != nil {
					t.Fatalf("PlanTypeScript: %v", err)
				}
				if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
					t.Fatalf("WriteTypeScript: %v", err)
				}
				for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
					p := filepath.Join(in.Dir, file)
					verifyTSSyntax(t, p)
					raw, err := os.ReadFile(p)
					if err != nil {
						t.Fatalf("read %s: %v", file, err)
					}
					src := string(raw)
					for _, want := range []string{
						"mode: 'path-prefix', failClosedOnUnknownHost: true, skipPaths: ['/healthz', '/readyz']",
						tc.wantLookup,
					} {
						if !strings.Contains(src, want) {
							t.Errorf("%s missing %q:\n%s", file, want, src)
						}
					}
					if got := strings.Contains(src, "uuidToDb"); got != tc.wantUUID {
						t.Errorf("%s contains uuidToDb = %t, want %t:\n%s", file, got, tc.wantUUID, src)
					}
				}
			})
		}
	})

	t.Run("issuer-claim mode wires issuerClaim and failClosedOnUnknownHost", func(t *testing.T) {
		in := tsTenancyInput(t, tsTenancyFixtureOpts{
			dialect:     "postgres",
			workers:     true,
			identity:    false,
			mode:        ir.TenancyResolveIssuerClaim,
			failClosed:  false,
			issuerClaim: "org_id",
			tenantTable: "Workspace",
			keyField:    "id",
			keyIsUUID:   true,
		})
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		want := "tenancy: { mode: 'issuer-claim', failClosedOnUnknownHost: false, issuerClaim: 'org_id', skipPaths: ['/healthz', '/readyz'] }"
		for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
			raw, err := os.ReadFile(filepath.Join(in.Dir, file))
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s missing %q:\n%s", file, want, raw)
			}
		}
	})

	t.Run("wired runtime routes mount tenantMiddleware ahead of runtimeRoutes", func(t *testing.T) {
		in := tsTenancyInput(t, tsTenancyFixtureOpts{
			dialect:       "postgres",
			workers:       true,
			identity:      true,
			runtimeRoutes: true,
			mode:          ir.TenancyResolveHost,
			failClosed:    true,
			tenantTable:   "Workspace",
			hostField:     "domain",
			keyField:      "id",
			keyIsUUID:     true,
		})
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		if !s.HasTenancyRuntimeRoutes() {
			t.Fatalf("expected HasTenancyRuntimeRoutes=true")
		}
		if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
			raw, err := os.ReadFile(filepath.Join(in.Dir, file))
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			src := string(raw)
			for _, want := range []string{
				"import { errorHandler, notFoundHandler, tenantMiddleware, type TenantMiddlewareOptions } from '@superschematic/http-runtime/hono';",
				"const appApiTenancy: TenantMiddlewareOptions = { mode: 'host', failClosedOnUnknownHost: true, skipPaths: ['/healthz', '/readyz'], lookupHost: host => appDbIdentityStore.resolveTenantByHost(host), lookupKey: key => appDbIdentityStore.resolveTenantByKey(key) };",
				"app.use('*', tenantMiddleware(appApiTenancy));",
				"tenancy: appApiTenancy",
			} {
				if !strings.Contains(src, want) {
					t.Errorf("%s missing %q:\n%s", file, want, src)
				}
			}
			tenantIdx := strings.Index(src, "app.use('*', tenantMiddleware(appApiTenancy));")
			runtimeIdx := strings.Index(src, "appApiApi.runtimeRoutes(")
			if tenantIdx < 0 || runtimeIdx < 0 || tenantIdx > runtimeIdx {
				t.Errorf("%s must mount tenantMiddleware (%d) before runtimeRoutes (%d)", file, tenantIdx, runtimeIdx)
			}
		}
	})
}

func TestTypeScriptWorkerTenancyRestoration(t *testing.T) {
	t.Run("regular worker restores tenant context in main.ts and drain.ts", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			dialect      string
			tenantScoped bool
		}{
			{name: "postgres_tenant_scoped", dialect: "postgres", tenantScoped: true},
			{name: "sqlite_tenant_scoped", dialect: "sqlite", tenantScoped: true},
			{name: "postgres_global_queue", dialect: "postgres", tenantScoped: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in := tsTenancyInput(t, tsTenancyFixtureOpts{
					dialect:     tc.dialect,
					workers:     true,
					mode:        ir.TenancyResolveHost,
					failClosed:  true,
					tenantTable: "Workspace",
					hostField:   "domain",
					keyField:    "id",
					keyIsUUID:   true,
				})
				in.Server = "ProcessDocs"
				in.Worker = &servergen.WorkerInput{Name: "ProcessDocs"}
				in.APIs[0].Output.Workers = []tsrestgen.WorkerInfo{{
					Name:        "ProcessDocs",
					Method:      "processDocs",
					Queue:       "DocJob",
					Concurrency: 4,
				}}
				in.APIs[0].Routes.Workers = []apigen.WorkerInfo{{
					Name:         "ProcessDocs",
					Method:       "ProcessDocs",
					Queue:        "DocJob",
					Concurrency:  4,
					TenantScoped: tc.tenantScoped,
				}}

				s, err := servergen.PlanTypeScript(in)
				if err != nil {
					t.Fatalf("PlanTypeScript: %v", err)
				}
				if s.Worker == nil || s.Worker.TenantScoped != tc.tenantScoped {
					t.Fatalf("Worker.TenantScoped = %v, want %t", s.Worker, tc.tenantScoped)
				}
				if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
					t.Fatalf("WriteTypeScript: %v", err)
				}

				for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptDrainFile} {
					p := filepath.Join(in.Dir, file)
					verifyTSSyntax(t, p)
					raw, err := os.ReadFile(p)
					if err != nil {
						t.Fatalf("read %s: %v", file, err)
					}
					src := string(raw)
					if tc.tenantScoped {
						for _, want := range []string{
							"restoreWorkerTenantContext, withTenant",
							"...(claim.tenantId !== undefined ? { tenantId: claim.tenantId } : {}),",
							"const tenant = restoreWorkerTenantContext(claim.tenantId ?? '');",
							"return withTenant(tenant, () => telemetry.message(queue.name, claim, () => workers.processDocs(claim.message, handlerSignal)));",
						} {
							if !strings.Contains(src, want) {
								t.Errorf("%s missing %q:\n%s", file, want, src)
							}
						}
					} else {
						for _, unwanted := range []string{"restoreWorkerTenantContext", "withTenant", "claim.tenantId"} {
							if strings.Contains(src, unwanted) {
								t.Errorf("global queue %s should not contain %q:\n%s", file, unwanted, src)
							}
						}
					}
				}
			})
		}
	})

	t.Run("behavior worker restores tenant context in main.ts and drain.ts", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			dialect      string
			tenantScoped bool
		}{
			{name: "postgres_tenant_scoped", dialect: "postgres", tenantScoped: true},
			{name: "sqlite_tenant_scoped", dialect: "sqlite", tenantScoped: true},
			{name: "postgres_non_tenant", dialect: "postgres", tenantScoped: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in := tsTenancyInput(t, tsTenancyFixtureOpts{
					dialect:     tc.dialect,
					workers:     true,
					mode:        ir.TenancyResolveHost,
					failClosed:  true,
					tenantTable: "Workspace",
					hostField:   "domain",
					keyField:    "id",
					keyIsUUID:   true,
				})
				in.Server = "TicketTimers"
				in.Worker = &servergen.WorkerInput{Name: "TicketTimers"}
				behavior := &apigen.BehaviorWorkerInfo{
					Table:                "Ticket",
					Queues:               []string{"TicketDeadline"},
					DeadlineQueue:        "TicketDeadline",
					Subject:              "app-api/TicketTimers",
					DeadlineTenantScoped: tc.tenantScoped,
				}
				in.APIs[0].Output.Workers = []tsrestgen.WorkerInfo{{
					Name:        "TicketTimers",
					Queue:       "TicketDeadline",
					Concurrency: 2,
					Behavior:    behavior,
				}}
				in.APIs[0].Routes.Workers = []apigen.WorkerInfo{{
					Name:        "TicketTimers",
					Queue:       "TicketDeadline",
					Concurrency: 2,
					Behavior:    behavior,
				}}

				s, err := servergen.PlanTypeScript(in)
				if err != nil {
					t.Fatalf("PlanTypeScript: %v", err)
				}
				if s.Worker == nil || s.Worker.TenantScoped != tc.tenantScoped {
					t.Fatalf("Worker.TenantScoped = %v, want %t", s.Worker, tc.tenantScoped)
				}
				if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
					t.Fatalf("WriteTypeScript: %v", err)
				}

				for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptDrainFile} {
					p := filepath.Join(in.Dir, file)
					verifyTSSyntax(t, p)
					raw, err := os.ReadFile(p)
					if err != nil {
						t.Fatalf("read %s: %v", file, err)
					}
					src := string(raw)
					if tc.tenantScoped {
						for _, want := range []string{
							"restoreWorkerTenantContext, withTenant",
							"if (message.tenantId !== undefined && message.tenantId !== '') {",
							"const tenant = restoreWorkerTenantContext(message.tenantId);",
							"return withTenant(tenant, () => telemetry.message(queue.name, message, () => message.handle(handlerSignal)));",
						} {
							if !strings.Contains(src, want) {
								t.Errorf("%s missing %q:\n%s", file, want, src)
							}
						}
					} else {
						for _, unwanted := range []string{"restoreWorkerTenantContext", "withTenant", "message.tenantId"} {
							if strings.Contains(src, unwanted) {
								t.Errorf("non-tenant behavior worker %s should not contain %q:\n%s", file, unwanted, src)
							}
						}
					}
				}
			})
		}
	})
}

func TestTypeScriptServerTenancyNonTenantUnchanged(t *testing.T) {
	deps := tsrestgen.DepsInfo{
		Database:             "plain-db",
		Dialect:              "postgres",
		ORM:                  "PlainDbOrm",
		DatabaseTypesPackage: "@schemas/plain-db-types",
	}
	in := servergen.TypeScriptInput{
		Stack:   "plain-stack",
		Server:  "PlainServer",
		Dir:     t.TempDir(),
		Workers: true,
		APIs: []servergen.TypeScriptAPIInput{{
			Output: &tsrestgen.APIOutput{
				SchemaName:     "plain-api",
				PackageName:    "@schemas/plain-api-api",
				TypesPackage:   "@schemas/plain-api-types",
				RuntimePackage: "@superschematic/http-runtime",
				HasEnvConfig:   true,
				Deps:           deps,
			},
			Routes: &apigen.APIOutput{SchemaName: "plain-api"},
			Config: &envgen.ConfigOutput{
				Derived: []envgen.DerivedField{
					{Key: "PLAIN_DB_DATABASE", Kind: ir.EdgeSQL, Service: "plain-db"},
				},
			},
			Implementation: servergen.TypeScriptImplementation{Package: "@schemas/plain-api-implementation"},
		}},
	}
	s, err := servergen.PlanTypeScript(in)
	if err != nil {
		t.Fatalf("PlanTypeScript: %v", err)
	}
	if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
		t.Fatalf("WriteTypeScript: %v", err)
	}
	for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
		raw, err := os.ReadFile(filepath.Join(in.Dir, file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		src := string(raw)
		for _, unwanted := range []string{"tenancy:", "tenantMiddleware", "uuidToDb", "restoreWorkerTenantContext", "withTenant"} {
			if strings.Contains(src, unwanted) {
				t.Errorf("non-tenant %s should not contain %q:\n%s", file, unwanted, src)
			}
		}
	}
}
