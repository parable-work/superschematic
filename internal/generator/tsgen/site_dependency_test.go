package tsgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestASiteTakesADependencyThroughTheOutputRootsInstall runs Bun on the
// root partialWorkspace writes, the way the static sites guide adds a
// shadcn component's dependencies to a site (#1050). The output root is
// the workspace's root and is not a directory above the site, so `bun
// add` in the site takes the site for a project of its own and cannot
// resolve its workspace:* dependency. A dependency listed in the site's
// package.json and installed from the output root is linked into the
// site beside the generated package, with no lockfile of the site's own.
// A local file: package stands in for the component's dependency, so the
// test needs no network.
func TestASiteTakesADependencyThroughTheOutputRootsInstall(t *testing.T) {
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
	for _, name := range []string{"a", "b"} {
		api := filepath.Join(w.OutputRoot, "api", name)
		writePackageJSON(t, api, fmt.Sprintf(`{"name": "@acme/%s-api", "version": "0.0.0", "main": "index.js"}`, name))
		if err := os.WriteFile(filepath.Join(api, "index.js"), []byte(fmt.Sprintf("module.exports = { api: %q };\n", name)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	kit := filepath.Join(repo, "vendor", "ui-kit")
	writePackageJSON(t, kit, `{"name": "ui-kit", "version": "1.0.0", "main": "index.js"}`)
	if err := os.WriteFile(filepath.Join(kit, "index.js"), []byte("module.exports = { kit: 'ui-kit' };\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	site := filepath.Join(repo, "web", "shop")
	if err := os.WriteFile(filepath.Join(site, "run.js"), []byte("console.log(require('@acme/b-api').api + ' ' + require('ui-kit').kit);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.Write(); err != nil {
		t.Fatal(err)
	}
	bun := func(dir string, args ...string) (string, error) {
		cmd := exec.Command(bunPath, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := bun(w.OutputRoot, "install"); err != nil {
		t.Fatalf("bun install in the output root: %v\n%s", err, out)
	}

	// What the shadcn CLI runs in the site fails: Bun finds no workspace
	// root above it.
	manifest := filepath.Join(site, "package.json")
	before, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := bun(site, "add", "file:../../vendor/ui-kit"); err == nil {
		t.Fatalf("bun add in the site resolved its workspace:* dependency with no workspace root above it; the static sites guide says it fails (#1050):\n%s", out)
	} else if !strings.Contains(out, "@acme/b-api@workspace:* failed to resolve") {
		t.Fatalf("bun add in the site failed for another reason than its workspace:* dependency: %v\n%s", err, out)
	}
	if err := os.WriteFile(manifest, before, 0o644); err != nil {
		t.Fatal(err)
	}

	// The guide's way: list the dependency in the site's package.json and
	// install from the output root.
	writePackageJSON(t, site, `{"name": "@acme/shop-site", "version": "0.0.0", "dependencies": {"@acme/b-api": "workspace:*", "ui-kit": "file:../../vendor/ui-kit"}}`)
	if out, err := bun(w.OutputRoot, "install"); err != nil {
		t.Fatalf("bun install in the output root with the site's new dependency: %v\n%s", err, out)
	}
	if out, err := bun(site, "run.js"); err != nil || out != "b ui-kit" {
		t.Fatalf("the site read %q (%v), want the generated package and the new dependency: b ui-kit", out, err)
	}
	if _, err := os.Stat(filepath.Join(site, LockfileName)); err == nil {
		t.Errorf("the site has a %s of its own", LockfileName)
	}
	lock, err := os.ReadFile(filepath.Join(w.OutputRoot, LockfileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lock), "ui-kit") {
		t.Errorf("the output root's %s does not name the site's new dependency", LockfileName)
	}
}
