package tsgen

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestNewSiteWorkspace: a site's own workspace names the generated
// packages and the checkouts [paths] names from the site's directory, at
// whatever depth the naming file's site template puts it, and overrides
// nothing with no checkout (#1050).
func TestNewSiteWorkspace(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	n := naming.Naming{NpmScope: "@acme"}
	paths := naming.LocalPaths{
		ScalarTypeScript: filepath.Join(repo, "third_party", "superscalar"),
		RulesTypeScript:  filepath.Join(repo, "runtime", "rules"),
	}
	for _, tc := range []struct{ dir, up string }{{"web/shop", "../../"}, {"apps/sites/shop", "../../../"}} {
		got, err := NewSiteWorkspace(filepath.Join(repo, filepath.FromSlash(tc.dir)), filepath.Join(repo, "schemas", "dist"), n, paths)
		if err != nil {
			t.Fatal(err)
		}
		root := tc.up + "schemas/dist"
		if want := []string{root + "/types/typescript/*", root + "/sdk/typescript/*", root + "/ui/typescript/*"}; got.Root != root || !slices.Equal(got.Packages, want) {
			t.Errorf("site at %s: root %s, packages %q, want %s and %q", tc.dir, got.Root, got.Packages, root, want)
		}
		if want := []tsutil.Dependency{
			{Name: "@superschematic/rules", Spec: "file:" + tc.up + "runtime/rules"},
			{Name: "superscalar", Spec: "file:" + tc.up + "third_party/superscalar"},
		}; !slices.Equal(got.Overrides, want) {
			t.Errorf("site at %s: overrides %q, want %q", tc.dir, got.Overrides, want)
		}
	}
	bare, err := NewSiteWorkspace(filepath.Join(repo, "web", "shop"), filepath.Join(repo, "schemas", "dist"), n, naming.LocalPaths{})
	if err != nil || len(bare.Overrides) != 0 || len(bare.Packages) != 3 {
		t.Errorf("site with no checkout: %+v, %v", bare, err)
	}
}

// TestASiteTakesADependencyFromItsOwnDirectory runs Bun as `bun add` and
// the shadcn CLI run it in a site (#1050). The output root, the project's
// workspace root, is not a directory above the site, so without a
// workspace of the site's own Bun cannot resolve its workspace:*
// dependency. With the one a scaffold writes (SiteWorkspace), and saving
// no lockfile, as its bunfig.toml says, the add links the dependency and
// the generated packages into the site. The output root's lockfile lacks
// the dependency until an install there records it, which also links the
// site and the generated packages back into the root's node_modules. A
// local file: package stands in for the component's dependency, so the
// test needs no network.
func TestASiteTakesADependencyFromItsOwnDirectory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping bun install check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	w, _ := partialWorkspace(t)
	w.Paths = testpaths.Local(t)
	repo := w.RepositoryRoot
	script := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The SDK reaches its types package with workspace:*, and that one
	// superscalar by name, as the generated packages do.
	types := filepath.Join(w.OutputRoot, "types", "typescript", "b")
	writePackageJSON(t, types, `{"name": "@acme/b-types", "version": "0.0.0", "main": "index.js", "dependencies": {"superscalar": "*"}}`)
	script(types, "index.js", "require.resolve('superscalar'); module.exports = { types: 'b' };")
	sdk := filepath.Join(w.OutputRoot, "sdk", "typescript", "b")
	writePackageJSON(t, sdk, `{"name": "@acme/b-sdk", "version": "0.0.0", "main": "index.js", "dependencies": {"@acme/b-types": "workspace:*"}}`)
	script(sdk, "index.js", "module.exports = { sdk: require('@acme/b-types').types };")
	kit := filepath.Join(repo, "vendor", "ui-kit")
	writePackageJSON(t, kit, `{"name": "ui-kit", "version": "1.0.0", "main": "index.js"}`)
	script(kit, "index.js", "module.exports = { kit: 'ui-kit' };")
	site := filepath.Join(repo, "web", "shop")
	script(site, "run.js", "console.log(require('@acme/b-sdk').sdk + ' ' + require('ui-kit').kit);")
	plain := map[string]any{"name": "@acme/shop-site", "version": "0.0.0", "dependencies": map[string]string{"@acme/b-sdk": "workspace:*"}}
	writeSite := func(manifest map[string]any) {
		t.Helper()
		data, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		writePackageJSON(t, site, string(data))
	}
	writeSite(plain)
	if err := w.Write(); err != nil {
		t.Fatal(err)
	}
	bun := func(dir string, args ...string) (string, error) {
		cmd := exec.Command(bunPath, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	install := func(args ...string) {
		t.Helper()
		if out, err := bun(w.OutputRoot, append([]string{"install"}, args...)...); err != nil {
			t.Fatalf("bun install %s in the output root: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	lockfile := func() string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(w.OutputRoot, LockfileName))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	install()
	before := lockfile()

	if out, err := bun(site, "add", "file:../../vendor/ui-kit"); err == nil {
		t.Fatalf("bun add resolved the workspace:* dependency of a site with no workspace, so a site needs none (#1050):\n%s", out)
	} else if !strings.Contains(out, "@acme/b-sdk@workspace:* failed to resolve") {
		t.Fatalf("bun add in the site failed for another reason than its workspace:* dependency: %v\n%s", err, out)
	}

	ws, err := NewSiteWorkspace(site, w.OutputRoot, w.Naming, w.Paths)
	if err != nil {
		t.Fatal(err)
	}
	overrides := map[string]string{}
	for _, o := range ws.Overrides {
		overrides[o.Name] = o.Spec
	}
	plain["workspaces"], plain["overrides"] = ws.Packages, overrides
	writeSite(plain)
	if err := os.WriteFile(filepath.Join(site, "bunfig.toml"), []byte("[install.lockfile]\nsave = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The site is a member of the output root's workspace, where its own
	// lists say nothing.
	install()
	if got := lockfile(); got != before {
		t.Errorf("the site's workspace changed the output root's %s:\n%s\nwant\n%s", LockfileName, got, before)
	}
	install("--frozen-lockfile")

	if out, err := bun(site, "add", "file:../../vendor/ui-kit"); err != nil {
		t.Fatalf("bun add in the site: %v\n%s", err, out)
	}
	runs := func(after string) {
		t.Helper()
		if out, err := bun(site, "run.js"); err != nil || out != "b ui-kit" {
			t.Fatalf("after %s the site read %q (%v), want the generated packages and the new dependency: b ui-kit", after, out, err)
		}
		if _, err := os.Stat(filepath.Join(site, LockfileName)); err == nil {
			t.Errorf("after %s the site has a %s of its own", after, LockfileName)
		}
	}
	runs("bun add in the site")
	if got := lockfile(); got != before {
		t.Errorf("bun add in the site changed the output root's %s:\n%s", LockfileName, got)
	}
	if out, err := bun(w.OutputRoot, "install", "--frozen-lockfile"); err == nil {
		t.Errorf("a frozen install took a dependency the %s lacks:\n%s", LockfileName, out)
	}

	install()
	runs("bun install in the output root")
	if !strings.Contains(lockfile(), "ui-kit") {
		t.Errorf("the output root's %s does not name the site's new dependency", LockfileName)
	}
	install("--frozen-lockfile")
	linked, err := filepath.EvalSymlinks(filepath.Join(types, "node_modules", "superscalar"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(linked, filepath.Join(w.OutputRoot, "node_modules")+string(filepath.Separator)) {
		t.Errorf("after the output root's install a generated package takes superscalar from %s, outside the root's node_modules", linked)
	}
}
