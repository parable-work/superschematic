package tsrestgen

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func tsAppTestSchema(apps ...*ir.App) *ir.Schema {
	schema := ir.NewSchema("orders-api", ir.SchemaKindAPI)
	schema.Apps = apps
	schema.Types["OrderResponse"] = &ir.TypeDef{
		Name:   "OrderResponse",
		Role:   ir.RoleAPIView,
		Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "String"}, Required: true}},
	}
	schema.OperationSets = []*ir.OperationSet{{
		Name: "OrdersQueries",
		Operations: []*ir.FieldDef{{
			Name:       "getOrder",
			HTTPMethod: "GET",
			RestPath:   "orders",
			TypeRef:    ir.TypeRef{Name: "OrderResponse"},
		}},
	}}
	return schema
}

func TestWriteAPIApps(t *testing.T) {
	t.Run("no apps writes no apps.ts and leaves index and package.json clean", func(t *testing.T) {
		schema := tsAppTestSchema()
		apiOut, err := apigen.Generate(schema, apigen.Options{Naming: naming.Default(), Provider: sessionauth.Provider{}})
		if err != nil {
			t.Fatalf("apigen.Generate: %v", err)
		}
		out, err := Generate(schema, apiOut, Options{SchemaName: "orders-api", Naming: naming.Default()})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		dir := t.TempDir()
		stale := filepath.Join(dir, AppsFile)
		if err := os.WriteFile(stale, []byte("// stale\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := WriteAPI(out, dir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		if _, err := os.Stat(stale); !os.IsNotExist(err) {
			t.Fatalf("expected stale %s to be removed, stat err = %v", AppsFile, err)
		}
		idx, err := os.ReadFile(filepath.Join(dir, "index.ts"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(idx), "./apps") {
			t.Errorf("index.ts unexpectedly exports ./apps:\n%s", idx)
		}
		pkgData, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(pkgData), "./apps") {
			t.Errorf("package.json unexpectedly exports ./apps:\n%s", pkgData)
		}
	})

	cases := []struct {
		name         string
		isPublic     bool
		identity     bool
		serviceAuth  bool
		wantContains []string
		wantAbsent   []string
	}{
		{
			name: "private API",
			wantContains: []string{
				"export interface BackofficeParts",
				"readonly deps: Deps;",
				"readonly implementations: Implementations;",
				"readonly port: number;",
				"readonly addr: string;",
				"readonly signal: AbortSignal;",
				"readonly mcpConfirmationKey?: string;",
				"export type BackofficeServe = (parts: BackofficeParts) => Promise<void> | void;",
			},
			wantAbsent: []string{
				"Authenticator",
				"IdentityService",
				"ServiceAuthenticator",
			},
		},
		{
			name:     "public API with end-user authenticator",
			isPublic: true,
			wantContains: []string{
				"import type { Authenticator }",
				"readonly authenticate: Authenticator;",
			},
			wantAbsent: []string{
				"IdentityService",
				"ServiceAuthenticator",
			},
		},
		{
			name:        "identity API with service callers",
			isPublic:    true,
			identity:    true,
			serviceAuth: true,
			wantContains: []string{
				"import type { ServiceAuthenticator }",
				"import type { IdentityService }",
				"readonly identity: IdentityService;",
				"readonly authenticateService: ServiceAuthenticator;",
			},
			wantAbsent: []string{
				"readonly authenticate:",
				"readonly api:",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := tsAppTestSchema(&ir.App{Name: "Backoffice"})
			apiOut, err := apigen.Generate(schema, apigen.Options{
				Naming:   naming.Default(),
				IsPublic: tc.isPublic,
				Provider: sessionauth.Provider{},
			})
			if err != nil {
				t.Fatalf("apigen.Generate: %v", err)
			}
			if tc.serviceAuth {
				apiOut.HasServiceCallers = true
			}
			out, err := Generate(schema, apiOut, Options{SchemaName: "orders-api", Naming: naming.Default()})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if tc.identity {
				out.Identity = &IdentityInfo{AuthDB: "orders-db", DescriptorModule: "@schemas/orders-db-types"}
			} else if tc.isPublic && len(out.Endpoints) > 0 {
				out.Endpoints[0].RequiresAuth = true
				out.Endpoints[0].PublicRoute = false
			}
			out.SetDeps(DepsInfo{
				Providers: &DepsProviders{Apps: AppsOf(schema)},
			})
			if !out.HasApps() || out.App("Backoffice") == nil {
				t.Fatalf("expected Backoffice app in output: %+v", out.Apps())
			}
			if out.Deps.Providers != nil {
				t.Fatalf("expected empty transient Providers to be cleared after SetDeps, got %+v", out.Deps.Providers)
			}
			dir := t.TempDir()
			if err := WriteAPI(out, dir); err != nil {
				t.Fatalf("WriteAPI: %v", err)
			}
			appsData, err := os.ReadFile(filepath.Join(dir, AppsFile))
			if err != nil {
				t.Fatalf("read %s: %v", AppsFile, err)
			}
			text := string(appsData)
			for _, want := range tc.wantContains {
				if !strings.Contains(text, want) {
					t.Errorf("%s missing %q:\n%s", AppsFile, want, text)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(text, absent) {
					t.Errorf("%s unexpectedly contains %q:\n%s", AppsFile, absent, text)
				}
			}
			idx, err := os.ReadFile(filepath.Join(dir, "index.ts"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(idx), "export * from './apps';") {
				t.Errorf("index.ts missing ./apps export:\n%s", idx)
			}
			pkgData, err := os.ReadFile(filepath.Join(dir, "package.json"))
			if err != nil {
				t.Fatal(err)
			}
			var pkg struct {
				Exports map[string]any `json:"exports"`
			}
			if err := json.Unmarshal(pkgData, &pkg); err != nil {
				t.Fatalf("package.json invalid JSON: %v\n%s", err, pkgData)
			}
			if _, ok := pkg.Exports["./apps"]; !ok {
				t.Errorf("package.json missing ./apps export:\n%s", pkgData)
			}
		})
	}
}

func TestWriteAppScaffold(t *testing.T) {
	schema := tsAppTestSchema(&ir.App{Name: "StockBackoffice"})
	apiOut, err := apigen.Generate(schema, apigen.Options{Naming: naming.Default(), Provider: sessionauth.Provider{}})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	out, err := Generate(schema, apiOut, Options{SchemaName: "orders-api", Naming: naming.Default()})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	out.SetApps(AppsOf(schema))

	dir := filepath.Join(t.TempDir(), "apps", "stock-backoffice")
	written, err := WriteAppScaffold(out, "StockBackoffice", dir, naming.Default())
	if err != nil {
		t.Fatalf("WriteAppScaffold: %v", err)
	}
	if !written {
		t.Fatal("WriteAppScaffold reported written=false on empty dir")
	}
	pkgData, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Name         string            `json:"name"`
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(pkgData, &pkg); err != nil {
		t.Fatalf("invalid app package.json: %v\n%s", err, pkgData)
	}
	if pkg.Name != "@schemas/orders-api-stock-backoffice-app" {
		t.Errorf("package name = %q", pkg.Name)
	}
	if pkg.Dependencies["@schemas/orders-api-api"] != "workspace:*" {
		t.Errorf("dependencies = %v", pkg.Dependencies)
	}
	indexData, err := os.ReadFile(filepath.Join(dir, ImplementationFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"import type { StockBackofficeParts, StockBackofficeServe } from '@schemas/orders-api-api';",
		"export const serve: StockBackofficeServe = async (parts: StockBackofficeParts): Promise<void> => {",
		"status: 501",
	} {
		if !strings.Contains(string(indexData), want) {
			t.Errorf("index.ts missing %q:\n%s", want, indexData)
		}
	}
	exports, err := ExportsName(dir, ServeFunc)
	if err != nil || !exports {
		t.Fatalf("ExportsName(%s) = %t, %v; want true, nil", ServeFunc, exports, err)
	}
	// Never overwrites an existing package.
	custom := "export const serve = async () => {};\n"
	if err := os.WriteFile(filepath.Join(dir, ImplementationFile), []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	written, err = WriteAppScaffold(out, "StockBackoffice", dir, naming.Default())
	if err != nil || written {
		t.Fatalf("second WriteAppScaffold = %t, %v; want false, nil", written, err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, ImplementationFile))
	if string(got) != custom {
		t.Errorf("second WriteAppScaffold overwrote index.ts: %q", string(got))
	}
}
