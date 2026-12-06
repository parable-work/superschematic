package schemaconfig

import (
	"archive/zip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestAProviderIsAGoModulePath (D184): an entry with a slash after a host
// name is a Go module path, which no npm name and no directory is, and the
// config refuses one of no module path's form.
func TestAProviderIsAGoModulePath(t *testing.T) {
	for entry, module := range map[string]bool{
		"example.com/acme/sms-relay":  true,
		"example.com/acme/sms/v2":     true,
		"github.com/Acme/Sms_Relay":   true,
		"@example/sms-relay":          false,
		"sms-relay":                   false,
		"lodash.merge":                false,
		"providers/relay":             false,
		"./example.com/relay":         false,
		"../example.com/acme/relay":   false,
		"/example.com/acme/sms-relay": false,
	} {
		if got := IsProviderModulePath(entry); got != module {
			t.Errorf("IsProviderModulePath(%q) = %v, want %v", entry, got, module)
		}
		if module && IsProviderPackageName(entry) {
			t.Errorf("IsProviderPackageName(%q) is true for a module path", entry)
		}
	}
	const config = `{"name": "notes-api", "kind": "API", "providers": [%s], "outputs": {}}`
	if _, err := ReadFile(writeConfig(t, "schema.config.json", strings.Replace(config, "%s", `"example.com/acme/sms-relay", "./relay"`, 1)), coreKinds); err != nil {
		t.Fatalf("a module path: %v", err)
	}
	for _, entry := range []string{"Example.com/relay", "example.com/acme/.relay", "example.com/acme/relay.", "example.com/acme relay/x", "example.com//relay"} {
		_, err := ReadFile(writeConfig(t, "schema.config.json", strings.Replace(config, "%s", `"`+entry+`"`, 1)), coreKinds)
		if err == nil || !strings.Contains(err.Error(), "is no Go module path") {
			t.Errorf("provider %q: %v, want no Go module path", entry, err)
		}
	}
}

// TestAGoModuleProviderResolvesFromTheModuleCache (D184): a provider
// listed by its Go module path resolves as the go command resolves it in
// the service's directory: the module cache's directory of the version the
// go.mod above it requires, or the directory a replace names, with no
// version; a module no go.mod requires, and one not downloaded, are
// refused, naming the commands that fix it, and the load downloads
// nothing.
func TestAGoModuleProviderResolvesFromTheModuleCache(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("the go command resolves a module path")
	}
	// The go command names a directory by its real path.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cache := goModuleCacheForTest(t, root, map[string]map[string]string{
		"example.com/acme/sms-relay@v1.2.0": {"go.mod": "module example.com/acme/sms-relay\n\ngo 1.21\n", "superschematic.json": "{}"},
		"example.com/acme/absent@v0.1.0":    {"go.mod": "module example.com/acme/absent\n\ngo 1.21\n"},
	})
	service := filepath.Join(root, "services", "notes-api")
	local := filepath.Join(root, "providers", "local-relay")
	for _, dir := range []string{service, local} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(local, "go.mod"), "module example.com/acme/local-relay\n\ngo 1.21\n")
	write(filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.21\n\nrequire (\n\texample.com/acme/sms-relay v1.2.0\n\texample.com/acme/local-relay v0.0.0\n)\n\nreplace example.com/acme/local-relay => ./providers/local-relay\n")
	downloadGoModuleForTest(t, root, "example.com/acme/sms-relay")

	got, err := ResolveProviderPackage(service, "example.com/acme/sms-relay")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cache, "example.com", "acme", "sms-relay@v1.2.0"); got.Dir != want || got.ModuleVersion != "v1.2.0" {
		t.Errorf("a module in the cache resolves to %+v, want %s at v1.2.0", got, want)
	}
	if got, err = ResolveProviderPackage(service, "example.com/acme/local-relay"); err != nil || got.Dir != local || got.ModuleVersion != "" {
		t.Errorf("a module replaced by a directory resolves to %+v, %v, want %s with no version", got, err, local)
	}
	_, err = ResolveProviderPackage(service, "example.com/acme/other")
	if err == nil || !strings.Contains(err.Error(), "the go command does not resolve module example.com/acme/other") || !strings.Contains(err.Error(), "go get example.com/acme/other") {
		t.Errorf("a module no go.mod requires: %v", err)
	}
	write(filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.21\n\nrequire example.com/acme/absent v0.1.0\n")
	_, err = ResolveProviderPackage(service, "example.com/acme/absent")
	if err == nil || !strings.Contains(err.Error(), "go mod download example.com/acme/absent") {
		t.Errorf("a module not downloaded: %v", err)
	}
}

// goModuleCacheForTest serves modules, each "path@version" to its files,
// from a module proxy in a directory under root, and points the go command
// at it and at a module cache of root's: GOPROXY, GOMODCACHE (whose path
// it returns), GOFLAGS=-modcacherw, so the test's directory is removed,
// and no checksum database, workspace or toolchain switch.
func goModuleCacheForTest(t *testing.T, root string, modules map[string]map[string]string) string {
	t.Helper()
	proxy := filepath.Join(root, ".goproxy")
	for module, files := range modules {
		path, version, _ := strings.Cut(module, "@")
		dir := filepath.Join(proxy, filepath.FromSlash(path), "@v")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		list, _ := os.ReadFile(filepath.Join(dir, "list"))
		for name, text := range map[string]string{
			"list":            string(list) + version + "\n",
			version + ".info": `{"Version":"` + version + `"}`,
			version + ".mod":  files["go.mod"],
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		f, err := os.Create(filepath.Join(dir, version+".zip"))
		if err != nil {
			t.Fatal(err)
		}
		z := zip.NewWriter(f)
		for name, text := range files {
			w, err := z.Create(module + "/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(text)); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	cache := filepath.Join(root, ".gomodcache")
	t.Setenv("GOPROXY", "file://"+filepath.ToSlash(proxy))
	t.Setenv("GOMODCACHE", cache)
	t.Setenv("GOFLAGS", "-modcacherw")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GONOSUMDB", "")
	t.Setenv("GOPRIVATE", "")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	return cache
}

// downloadGoModuleForTest runs go mod download for module in dir, from the
// proxy goModuleCacheForTest serves.
func downloadGoModuleForTest(t *testing.T, dir, module string) {
	t.Helper()
	cmd := exec.Command("go", "mod", "download", module)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod download %s: %v\n%s", module, err, out)
	}
}
