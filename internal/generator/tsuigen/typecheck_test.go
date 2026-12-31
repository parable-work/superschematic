package tsuigen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/registry"
)

// The React releases the render test installs beside the package's
// own devDependencies: a site brings its own React, the package's peer.
// react-test-renderer runs the hooks, whose effects a static render skips.
const (
	reactVersion             = "19.2.0"
	reactDOMVersion          = "19.2.0"
	reactTestRendererVersion = "19.2.0"
)

// TestTheGoldenPackageTypeChecksAndRenders writes fixture-ui-api's types
// package and its database's, its SDK and its form and record models into
// one Bun workspace,
// as a build does, and checks that the models' package is what the golden
// pins; then runs tsc --noEmit on it, React's components with them, against
// the SDK and @types/react, and runs test_ui_models.tsx in it with bun: the
// models read and validate a form through the types package's validators,
// submit through the SDK, map a 400's errors to their paths, and React's
// components render a form, its errors and a record, and a resource's
// list, detail, create and edit views; a @subscribable list stays current
// through the SDK's live client.
func TestTheGoldenPackageTypeChecksAndRenders(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the TypeScript check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	f := loadFixture(t)
	uiDir, run := f.workspace(t, bunPath, true)
	root := filepath.Dir(filepath.Dir(filepath.Dir(uiDir)))
	run(uiDir, "x", "tsc", "--noEmit", "--pretty", "false", "-p", ".")

	// React and its server renderer, which a site brings, beside the
	// package's @types/react.
	reactDir := filepath.Join(root, "react")
	if err := os.MkdirAll(reactDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"name":"react-for-tests","private":true,"dependencies":{"react":%q,"react-dom":%q,"react-test-renderer":%q}}`, reactVersion, reactDOMVersion, reactTestRendererVersion)
	if err := os.WriteFile(filepath.Join(reactDir, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	reactInstall := exec.Command(bunPath, "install")
	reactInstall.Dir = reactDir
	if out, err := reactInstall.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install of react failed (likely offline): %v\n%s", err, out))
	}
	for _, pkg := range []string{"react", "react-dom", "react-test-renderer"} {
		link := filepath.Join(uiDir, "node_modules", pkg)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.RemoveAll(link)
		if err := os.Symlink(filepath.Join(reactDir, "node_modules", pkg), link); err != nil {
			t.Fatal(err)
		}
	}
	test, err := os.ReadFile("test_ui_models.tsx")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "ui.test.tsx"), test, 0o644); err != nil {
		t.Fatal(err)
	}
	run(uiDir, "test", "./ui.test.tsx")
}

// workspace writes the types packages of the fixture API and of its
// database, whose table's @source views the API's re-exports, its SDK and
// its form and record models into one Bun workspace, as a build does, and
// installs it. With pinned, the models' package is first held to the
// golden of every file it writes. It answers the models' package's
// directory, ui/typescript/<service> under the workspace's root, and a
// run of bun in a directory, which fails the test on an error.
func (f fixture) workspace(t *testing.T, bunPath string, pinned bool) (uiDir string, run func(dir string, args ...string)) {
	t.Helper()
	paths := testpaths.Local(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{f.database, f.service} {
		schema, deps := f.schema, f.deps
		if name == f.database {
			schema, deps = f.deps[f.database], nil
		}
		tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: name, Clock: fixtureClock, Registry: registry.New(naming.Default()), Dependencies: deps})
		if err != nil {
			t.Fatalf("tsgen.Generate %s: %v", name, err)
		}
		typesDir := filepath.Join(root, "types", "typescript", name)
		if err := tsgen.SetScalarLibSpec(tsOutput, paths, typesDir); err != nil {
			t.Fatal(err)
		}
		if err := tsgen.WriteTypes(tsOutput, typesDir); err != nil {
			t.Fatal(err)
		}
	}
	sdkDir := filepath.Join(root, "sdk", "typescript", f.service)
	if err := sdkgen.WriteSDKWithTools(f.sdk, f.api, sdkDir, fixtureClock); err != nil {
		t.Fatal(err)
	}
	uiDir = filepath.Join(root, "ui", "typescript", f.service)
	if err := f.pkg.Write(uiDir); err != nil {
		t.Fatal(err)
	}
	if pinned {
		for name, want := range treeOf(t, filepath.Join("testdata", "golden", f.service)) {
			got, err := os.ReadFile(filepath.Join(uiDir, name))
			if err != nil || string(got) != string(want) {
				t.Fatalf("%s is not what the golden pins (%v): regenerate it with -update", name, err)
			}
		}
	}
	if err := (tsgen.WorkspaceRoot{OutputRoot: root, Paths: paths}).Write(); err != nil {
		t.Fatal(err)
	}
	run = func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(bunPath, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bun %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	install := exec.Command(bunPath, "install")
	install.Dir = root
	if out, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed (likely offline): %v\n%s", err, out))
	}
	return uiDir, run
}

// TestAPlainIDIsChosenFromTheRowsItNames: a form offers the rows that a plain
// ID may name (ForeignKey) as it does a relation's, each by the value that the
// field holds, its key or another. The package type checks where the ID's own
// type is not the key's.
func TestAPlainIDIsChosenFromTheRowsItNames(t *testing.T) {
	f := fixture{service: "fixture-links-api", database: "fixture-links-db"}.load(t)
	var got []string
	for _, choice := range f.pkg.Choices {
		got = append(got, choice.Target+"."+choice.Value)
	}
	slices.Sort(got)
	if want := []string{"CommentView.id", "MemberView.email", "MemberView.id", "PhotoView.id"}; !slices.Equal(got, want) {
		t.Errorf("the forms choose from %v, want %v", got, want)
	}
	if testing.Short() {
		t.Skip("skipping the TypeScript check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	uiDir, run := f.workspace(t, bunPath, false)
	run(uiDir, "x", "tsc", "--noEmit", "--pretty", "false", "-p", ".")
}
