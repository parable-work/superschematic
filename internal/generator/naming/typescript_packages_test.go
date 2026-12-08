package naming

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestTypeScriptPackages (#1045): [implementation_paths] typescript_packages
// lists the directories of the project's TypeScript packages that are no
// implementation, site or app, which the output root's Bun workspace takes
// in. It is unset by default, a file's list is kept as written, through
// OrDefault too, and a pattern the workspace's two readers would not read
// alike, or that leaves the repository root, fails the load.
func TestTypeScriptPackages(t *testing.T) {
	for name, n := range map[string]Naming{"Default()": Default(), "a zero Naming": (Naming{}).OrDefault()} {
		if got := n.TypeScriptPackageGlobs(); len(got) != 0 {
			t.Errorf("%s: TypeScriptPackageGlobs() = %q, want none", name, got)
		}
	}
	n, err := Parse([]byte("[implementation_paths]\ntypescript_packages = [\"jobs/*\", \"tools/ledger-import\", \"packages/acme-*\", \"libs/*/*\"]\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"jobs/*", "tools/ledger-import", "packages/acme-*", "libs/*/*"}
	if got := n.TypeScriptPackageGlobs(); !reflect.DeepEqual(got, want) {
		t.Errorf("TypeScriptPackageGlobs() = %q, want %q", got, want)
	}
	if got := n.OrDefault().TypeScriptPackageGlobs(); !reflect.DeepEqual(got, want) {
		t.Errorf("OrDefault().TypeScriptPackageGlobs() = %q, want %q", got, want)
	}
	// The other templates keep their defaults beside it.
	if got := n.TypeScriptImplementationGlob(); got != "typescript/*" {
		t.Errorf("TypeScriptImplementationGlob() = %q beside typescript_packages, want the default", got)
	}
	// What it returns is the caller's to change.
	n.TypeScriptPackageGlobs()[0] = "changed"
	if got := n.TypeScriptPackageGlobs()[0]; got != "jobs/*" {
		t.Errorf("a change to the returned list reached the naming: %q", got)
	}

	for _, tc := range []struct{ value, want string }{
		{`[""]`, `implementation_paths.typescript_packages[0] "" is empty`},
		{`["jobs/*", "/abs/jobs/*"]`, `implementation_paths.typescript_packages[1] "/abs/jobs/*" is an absolute path`},
		{`["!jobs/old"]`, `implementation_paths.typescript_packages[0] "!jobs/old" leaves packages out`},
		{`["../elsewhere/*"]`, `implementation_paths.typescript_packages[0] "../elsewhere/*" is not a path under the parent of the schemas root`},
		{`["jobs/../../elsewhere"]`, `is not a path under the parent of the schemas root`},
		{`["./jobs/*"]`, `is not a path under the parent of the schemas root`},
		{`["jobs/*/"]`, `is not a path under the parent of the schemas root`},
		{`["."]`, `is not a path under the parent of the schemas root`},
		{`["jobs\\*"]`, `is not a path under the parent of the schemas root`},
		{`["jobs/**"]`, `implementation_paths.typescript_packages[0] "jobs/**" holds **`},
		{`["jobs/{a,b}"]`, `holds one of ? [ ] { }`},
		{`["jobs/job-?"]`, `holds one of ? [ ] { }`},
		{`["jobs/[ab]"]`, `holds one of ? [ ] { }`},
		{`["jobs/*", "tools/*", "jobs/*"]`, `implementation_paths.typescript_packages[2] "jobs/*" is listed twice`},
	} {
		_, err := Parse([]byte("[implementation_paths]\ntypescript_packages = "+tc.value+"\n"), "test")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("typescript_packages = %s: err = %v, want it to contain %q", tc.value, err, tc.want)
		}
	}
	if _, err := Parse([]byte("[implementation_paths]\ntypescript_packages = \"jobs/*\"\n"), "test"); err == nil {
		t.Error("a typescript_packages that is one string, not a list, loaded")
	}
}

// TestTheDefaultFileNamesTypeScriptPackages: the naming file at the
// repository root, which writes every key out, shows the key, unset as it
// is by default, in a comment a project copies.
func TestTheDefaultFileNamesTypeScriptPackages(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "#   typescript_packages = [\"jobs/*\", \"tools/ledger-import\"]\n") {
		t.Errorf("%s does not show implementation_paths.typescript_packages", FileName)
	}
	n, err := Parse(data, FileName)
	if err != nil {
		t.Fatal(err)
	}
	if got := n.TypeScriptPackageGlobs(); len(got) != 0 {
		t.Errorf("%s sets typescript_packages = %q, which is unset by default", FileName, got)
	}
}
