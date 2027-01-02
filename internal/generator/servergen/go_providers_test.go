package servergen

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestGoProviderPackages runs the packages' own tests independently of a
// stack build. Use the generator's SDK pins in an alternate modfile so
// neither the generator nor the HTTP runtime needs these dependencies.
func TestGoProviderPackages(t *testing.T) {
	paths := testpaths.Local(t)
	n := naming.Default()
	s := Server{
		Module: "example.org/providers", GoVersion: GoVersion, Naming: n,
		Databases: []*Database{{}}, CloudSQL: []string{"db"},
		Buckets: []*Bucket{{}}, MemoryStores: []*MemoryStore{{}},
	}
	in := Input{Modules: []Module{
		{Path: n.HTTPRuntimeGoModule, Dir: paths.HTTPRuntimeGo, Direct: true},
		{Path: n.SchemaRuntimeGoModule, Dir: paths.SchemaRuntimeGo},
		{Path: n.SchemaIRGoModule, Dir: paths.SchemaIR},
		{Path: n.ScalarGoModule, Dir: paths.ScalarGo},
	}}
	// -modfile keeps the original module root for relative replacements.
	if err := s.planModule(in, testpaths.RepoRoot(t)); err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(t.TempDir(), "providers.mod")
	if err := render("go.mod.tmpl", mod, &s); err != nil {
		t.Fatal(err)
	}
	for _, pkg := range []string{"buckets", "cloudsql", "redisstore"} {
		t.Run(pkg, func(t *testing.T) {
			cmd := exec.Command("go", "test", "-v", "-modfile="+mod, "-mod=mod", "./_providers/"+pkg)
			// Use self-contained unit tests. Integration tests below cover
			// the GCS emulator and live Valkey with the generated wrappers.
			cmd.Env = append(cmd.Environ(), "GOWORK=off", "SHOP_MEDIA_BUCKET_ENDPOINT=",
				"SHOP_DB_DATABASE_CLOUD_SQL_INSTANCE=", "SUPERSCHEMATIC_TEST_MEMORY_STORE=")
			if testing.Short() {
				cmd.Env = append(cmd.Env, "GOPROXY=off", "GOSUMDB=off")
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				if testing.Short() && strings.Contains(string(out), "module lookup disabled by GOPROXY=off") {
					t.Skip("optional SDKs are not in the local Go module cache")
				}
				t.Fatalf("go test: %v\n%s", err, out)
			}
			t.Logf("%s", out)
		})
	}
}

func TestGoProviderSelection(t *testing.T) {
	dir := t.TempDir()
	n := naming.Default()
	n.GoModuleRoot = "example.org/project/v2"
	n.HTTPRuntimeGoModule = "example.org/shared/http"
	s := Server{
		Module: ModulePath(n, "stack", "worker"), Naming: n, Kind: "worker",
		APIs:      []*API{{HasTenancy: true}},
		Databases: []*Database{{}}, CloudSQL: []string{"db"},
		Buckets: []*Bucket{{}}, MemoryStores: []*MemoryStore{{}},
	}
	write := func() {
		t.Helper()
		if err := writeGoProviders(&s, dir); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		t.Helper()
		src, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(src)
	}
	absent := func(name string) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale %s: %v", name, err)
		}
	}
	write()
	providers := []struct{ wrapper, pkg string }{
		{BucketsFile, "buckets"}, {MemoryStoresFile, "redisstore"}, {CloudSQLFile, "cloudsql"},
	}
	for _, p := range providers {
		wrapper := read(p.wrapper)
		if !strings.Contains(wrapper, `"`+s.Module+"/internal/"+p.pkg+`"`) {
			t.Errorf("%s does not import the entrypoint's provider", p.wrapper)
		}
		for _, text := range []string{wrapper, read("internal/" + p.pkg + "/provider.go")} {
			if !strings.Contains(text, n.HTTPRuntimeGoModule+"/") || strings.Contains(text, naming.Default().HTTPRuntimeGoModule) {
				t.Errorf("wrong runtime in %s provider or wrapper", p.pkg)
			}
		}
		absent("internal/" + p.pkg + "/provider_test.go")
	}
	const prefix = "internal/redisstore/prefix.go"
	if !strings.Contains(read(prefix), n.HTTPRuntimeGoModule+"/memorystore") {
		t.Error("Redis tenant views import the wrong runtime")
	}
	s.APIs[0].HasTenancy = false
	write()
	absent(prefix)
	read("internal/redisstore/provider.go")
	s.Buckets, s.MemoryStores, s.CloudSQL = nil, nil, nil
	write()
	for _, p := range providers {
		absent(p.wrapper)
		absent("internal/" + p.pkg + "/provider.go")
	}
}

func TestGoProviderPreservesOtherSources(t *testing.T) {
	for _, name := range []string{BucketsFile, "internal/buckets/provider.go"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			const original = "package buckets\n"
			if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
				t.Fatal(err)
			}
			s := Server{Naming: naming.Default()}
			if err := writeGoProviders(&s, dir); err != nil {
				t.Fatal(err)
			}
			s.Buckets = []*Bucket{{}}
			if err := writeGoProviders(&s, dir); err == nil {
				t.Error("accepted a conflicting provider path")
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != original {
				t.Errorf("hand-written provider changed: %q, %v", got, err)
			}
		})
	}
}
