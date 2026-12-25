package generator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// plBuildRun builds services with every output of a DB service, on both
// dialects, and an API as change says, and answers the root.
func plBuildRun(t *testing.T, services []string, change func(cfg *schemaconfig.SchemaConfig)) (string, error) {
	t.Helper()
	root := testpaths.TempDir(t)
	load := func(name string) (*ir.Schema, *schemaconfig.SchemaConfig) {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		on := func() map[string]any { return map[string]any{"enabled": true} }
		cfg.Outputs["types"] = map[string]any{"go": on(), "typescript": on(), "rust": on()}
		if schema.Kind == ir.SchemaKindDB {
			cfg.Outputs["sql"] = map[string]any{"dialects": []any{"postgres", "sqlite"}}
		} else if change != nil {
			change(cfg)
		}
		return schema, cfg
	}
	for _, service := range services {
		schema, cfg := load(service)
		if _, err := Run(schema, cfg, Options{
			OutputRoot:     root,
			Paths:          testpaths.Local(t),
			Naming:         naming.Default(),
			Clock:          codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) { schema, _ := load(name); return schema, nil },
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, cfg := load(name)
				return cfg, true
			},
		}); err != nil {
			return root, err
		}
	}
	return root, nil
}

// TestPlBuildShareDatabasesCompile builds the databases that share rows
// (#1360, #1348), with tenants and without, and compiles what each
// language's definitions hold of it: which tables have public rows and which
// a link opens, the share descriptor and the identity descriptor's guest
// columns. The runtimes parse the descriptors strictly, so a member one of
// them lacks fails here.
func TestPlBuildShareDatabasesCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the compile of the generated definitions in -short mode")
	}
	services := []string{"fixture-share-db", "fixture-share-plain-db"}
	root, err := plBuildRun(t, services, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("go", func(t *testing.T) {
		env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
		for _, service := range services {
			dir := filepath.Join(root, "orm", service)
			batchOpSDKFile(t, filepath.Join(dir, "descriptor_test.go"), plBuildGoDescriptor(t, filepath.Join(root, "types", "go", service)))
			// The plain database's ORM imports no package of the HTTP
			// runtime, so nothing points the test's import at the checkout's.
			batchOpSDKCommand(t, dir, env, "go", "mod", "edit", "-replace=github.com/parable-work/superschematic/runtime/http/go="+testpaths.Local(t).HTTPRuntimeGo)
			batchOpSDKCommand(t, dir, env, "go", "mod", "tidy")
			batchOpSDKCommand(t, dir, env, "go", "vet", "./...")
			batchOpSDKCommand(t, dir, env, "go", "test", "./...")
		}
	})
	t.Run("typescript", func(t *testing.T) {
		bun, err := exec.LookPath("bun")
		if err != nil {
			testpaths.RequireOrSkipTS(t, "bun not available: "+err.Error())
		}
		testpaths.BuildHTTPRuntime(t, bun, testpaths.Local(t))
		testpaths.BuildRulesPackage(t, bun, testpaths.Local(t))
		install := exec.Command(bun, "install")
		install.Dir = root
		if out, err := install.CombinedOutput(); err != nil {
			testpaths.RequireOrSkipTS(t, "bun install failed (likely offline): "+err.Error()+"\n"+string(out))
		}
		for _, service := range services {
			batchOpSDKCommand(t, filepath.Join(root, "types", "typescript", service), nil, bun, "x", "tsc", "--noEmit")
			batchOpSDKFile(t, filepath.Join(root, "types", "typescript", service, "descriptor.check.ts"), `import { parseIdentityDescriptor } from "@superschematic/http-runtime/identity";
import { identityDescriptor } from "./identity";
import * as postgres from "./orm";
import * as sqlite from "./orm-sqlite";

if (!parseIdentityDescriptor(identityDescriptor).invitation) throw new Error("no invitations");
for (const dialect of [postgres, sqlite]) {
  const [definition] = Object.entries(dialect).filter(([name]) => name.startsWith("fixture") && name.endsWith("Orm")).map(([, value]) => value as { share?: { links?: unknown; invitations?: unknown; targets: Record<string, { public?: boolean; links?: boolean }> } });
  const share = definition?.share;
  if (!share?.links || !share.invitations || !share.targets.Page?.public || !share.targets.Page.links) throw new Error("the share descriptor is not whole");
}
`)
			batchOpSDKCommand(t, filepath.Join(root, "types", "typescript", service), nil, bun, "run", "descriptor.check.ts")
		}
	})
	t.Run("rust", func(t *testing.T) {
		if _, err := exec.LookPath("cargo"); err != nil {
			t.Skip("cargo not found")
		}
		target := testpaths.TempDir(t)
		for _, service := range services {
			dir := filepath.Join(root, "types", "rust", service)
			// The definitions are read when a repository opens, so a test
			// parses them.
			batchOpSDKFile(t, filepath.Join(dir, "tests", "descriptor.rs"), plBuildRustDescriptor(service))
			batchOpSDKCommand(t, dir, []string{"CARGO_TARGET_DIR=" + target}, "cargo", "test", "--quiet", "--features", "postgres,sqlite,superschematic-http-runtime/identity", "--test", "descriptor")
		}
	})
}

// plBuildGoDescriptor is the test of a Go ORM's descriptors, whose identity
// descriptor the types module in types holds.
func plBuildGoDescriptor(t *testing.T, types string) string {
	t.Helper()
	mod, err := os.ReadFile(filepath.Join(types, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	module := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(string(mod), "\n", 2)[0], "module "))
	return `package orm

import (
	"testing"

	types "` + module + `"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
)

func TestDescriptor(t *testing.T) {
	page, ok := ShareTables.Targets["Page"]
	if !ok || !page.Public || !page.Links || ShareTables.Links == nil || ShareTables.Invitations == nil || len(ShareTables.Mentions) != 1 {
		t.Fatalf("the share descriptor holds %+v", ShareTables)
	}
	identified, err := identity.ParseDescriptor([]byte(types.IdentityDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	if identified.Invitation == nil {
		t.Fatal("the identity descriptor names no invitations")
	}
}
`
}

// plBuildRustDescriptor is the test of the Rust types' definitions of one
// service, on both dialects.
func plBuildRustDescriptor(service string) string {
	return "use schemas_" + strings.ReplaceAll(service, "-", "_") + `_types as types;
use superschematic_http_runtime::identity::Descriptor;

#[test]
fn descriptor() {
    for definition in [
        types::orm::postgres_definition().unwrap(),
        types::orm::sqlite_definition().unwrap(),
    ] {
        let share = definition.share.as_ref().expect("a share descriptor");
        assert!(share.links.is_some() && share.invitations.is_some());
        assert!(share.targets["Page"].public && share.targets["Page"].links);
        assert_eq!(share.mentions.len(), 1);
    }
    let identity = Descriptor::parse(types::IDENTITY_DESCRIPTOR).unwrap();
    assert!(identity.invitation.is_some());
}
`
}

// TestPlBuildShareServersRefused: until a language's server runs them, an
// API that shares rows is refused by name, by the build and by check, and
// not built with a route that answers less than it should (#1360).
func TestPlBuildShareServersRefused(t *testing.T) {
	for _, language := range []string{APILanguageGo, APILanguageTypeScript, APILanguageRust} {
		if shareServers[language] {
			continue
		}
		api := func(cfg *schemaconfig.SchemaConfig) {
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": language}
		}
		_, err := plBuildRun(t, []string{"fixture-share-api"}, api)
		if err == nil || !strings.Contains(err.Error(), "and a "+language+" server does not hold its callers") {
			t.Errorf("%s: the build says %v", language, err)
		}
		schema, cfg, loadErr := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-share-api"))
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		api(cfg)
		if err := CheckPreflight(schema, cfg, Options{Paths: testpaths.Local(t), LoadDependency: func(name string) (*ir.Schema, error) {
			return loader.LoadService(filepath.Join(tsFixtures, name))
		}}); err == nil || !strings.Contains(err.Error(), "does not hold its callers") {
			t.Errorf("%s: check says %v", language, err)
		}
		// An API with no such operation is refused for its database.
		schema.OperationSets = nil
		if err := CheckPreflight(schema, cfg, Options{Paths: testpaths.Local(t), LoadDependency: func(name string) (*ir.Schema, error) {
			return loader.LoadService(filepath.Join(tsFixtures, name))
		}}); err == nil || !strings.Contains(err.Error(), "fixture-share-db's Invitation keeps who a row is shared with") {
			t.Errorf("%s: check of the database says %v", language, err)
		}
	}
}
