package apigen_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func appTestSchema(apps ...*ir.App) *ir.Schema {
	schema := ir.NewSchema("orders-api", ir.SchemaKindAPI)
	schema.Apps = apps
	schema.OperationSets = []*ir.OperationSet{{
		Name: "OrdersQueries",
		Operations: []*ir.FieldDef{{
			Name:       "getOrder",
			HTTPMethod: "GET",
			RestPath:   "orders",
			TypeRef:    ir.TypeRef{Name: "String"},
		}},
	}}
	return schema
}

func TestWriteAPIApps(t *testing.T) {
	t.Run("no apps writes no apps.go and removes stale file", func(t *testing.T) {
		dir := t.TempDir()
		stale := filepath.Join(dir, apigen.AppsFile)
		if err := os.WriteFile(stale, []byte("// stale\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := apigen.Generate(appTestSchema(), apigen.Options{
			Naming:     naming.Default(),
			ModulePath: naming.Default().GoAPIModule("orders-api"),
			Provider:   sessionauth.Provider{},
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if out.HasApps() {
			t.Fatalf("HasApps = true, want false")
		}
		if err := apigen.WriteAPI(out, dir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		if _, err := os.Stat(stale); !os.IsNotExist(err) {
			t.Fatalf("expected stale %s to be removed, stat err = %v", apigen.AppsFile, err)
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
				"type BackofficeParts struct",
				"Deps Deps",
				"Implementations Implementations",
				"Addr string",
				"MCPConfirmationKey string",
			},
			wantAbsent: []string{
				"Identity",
				"AuthMiddleware",
				"ServiceAuthenticator",
				"import (",
			},
		},
		{
			name:     "public API with custom auth middleware",
			isPublic: true,
			wantContains: []string{
				`"net/http"`,
				"AuthMiddleware func(http.Handler) http.Handler",
			},
			wantAbsent: []string{
				"Identity *identity.Service",
				"ServiceAuthenticator",
			},
		},
		{
			name:        "identity API with service callers",
			isPublic:    true,
			identity:    true,
			serviceAuth: true,
			wantContains: []string{
				"/identity\"",
				"/serviceauth\"",
				"Identity *identity.Service",
				"ServiceAuthenticator serviceauth.Authenticator",
			},
			wantAbsent: []string{
				"AuthMiddleware",
				`"net/http"`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := appTestSchema(&ir.App{Name: "Backoffice"})
			out, err := apigen.Generate(s, apigen.Options{
				Naming:     naming.Default(),
				ModulePath: naming.Default().GoAPIModule("orders-api"),
				IsPublic:   tc.isPublic,
				Provider:   sessionauth.Provider{},
			})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if tc.identity {
				out.Auth.Identity = true
			}
			if tc.serviceAuth {
				out.HasServiceCallers = true
			}
			if !out.HasApps() || out.App("Backoffice") == nil {
				t.Fatalf("expected Backoffice app in output: %+v", out.Apps)
			}
			dir := t.TempDir()
			if err := apigen.WriteAPI(out, dir); err != nil {
				t.Fatalf("WriteAPI: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dir, apigen.AppsFile))
			if err != nil {
				t.Fatalf("read %s: %v", apigen.AppsFile, err)
			}
			text := string(data)
			if _, err := parser.ParseFile(token.NewFileSet(), apigen.AppsFile, data, parser.AllErrors); err != nil {
				t.Fatalf("parse %s: %v\n%s", apigen.AppsFile, err, text)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(text, want) {
					t.Errorf("%s missing %q:\n%s", apigen.AppsFile, want, text)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(text, absent) {
					t.Errorf("%s unexpectedly contains %q:\n%s", apigen.AppsFile, absent, text)
				}
			}
		})
	}
}

func TestWriteAppScaffold(t *testing.T) {
	out, err := apigen.Generate(appTestSchema(&ir.App{Name: "StockBackoffice"}), apigen.Options{
		Naming:     naming.Default(),
		ModulePath: naming.Default().GoAPIModule("orders-api"),
		Provider:   sessionauth.Provider{},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "apps", "stock-backoffice")
	written, err := apigen.WriteAppScaffold(out, "StockBackoffice", dir)
	if err != nil {
		t.Fatalf("WriteAppScaffold: %v", err)
	}
	if !written {
		t.Fatal("WriteAppScaffold reported written=false on empty dir")
	}
	appPath := filepath.Join(dir, apigen.AppScaffoldFile)
	data, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatalf("read %s: %v", appPath, err)
	}
	text := string(data)
	if _, err := parser.ParseFile(token.NewFileSet(), apigen.AppScaffoldFile, data, parser.AllErrors); err != nil {
		t.Fatalf("parse %s: %v\n%s", apigen.AppScaffoldFile, err, text)
	}
	for _, want := range []string{
		"package stockbackoffice",
		`api "example.com/schemas/api/orders-api"`,
		"func Serve(ctx context.Context, parts api.StockBackofficeParts) error",
		"http.StatusNotImplemented",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%s missing %q:\n%s", apigen.AppScaffoldFile, want, text)
		}
	}
	declares, err := apigen.DeclaresFunc(dir, apigen.ServeFunc)
	if err != nil || !declares {
		t.Fatalf("DeclaresFunc(%s) = %t, %v; want true, nil", apigen.ServeFunc, declares, err)
	}
	// Never overwrites an existing package.
	custom := "// custom\npackage stockbackoffice\n"
	if err := os.WriteFile(appPath, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	written, err = apigen.WriteAppScaffold(out, "StockBackoffice", dir)
	if err != nil || written {
		t.Fatalf("second WriteAppScaffold = %t, %v; want false, nil", written, err)
	}
	got, _ := os.ReadFile(appPath)
	if string(got) != custom {
		t.Errorf("second WriteAppScaffold overwrote existing file: %q", string(got))
	}
}
