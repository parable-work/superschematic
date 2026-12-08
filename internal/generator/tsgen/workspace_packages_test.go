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

// otherPackages is partialWorkspace with the naming file's
// [implementation_paths] typescript_packages set (#1045), and three
// packages at the directories it lists: a job that depends on a's API
// package, one that depends on b's, and a tool that depends on the first
// job.
func otherPackages(t *testing.T) (WorkspaceRoot, string) {
	t.Helper()
	w, b := partialWorkspace(t)
	w.Naming.ImplementationPaths.TypeScriptPackages = []string{"jobs/*", "tools/ledger-import"}
	repo := w.RepositoryRoot
	writePackageJSON(t, filepath.Join(repo, "jobs", "import-a"), `{"name": "@acme/import-a", "version": "0.0.0", "dependencies": {"@acme/a-api": "workspace:*"}}`)
	writePackageJSON(t, filepath.Join(repo, "jobs", "import-b"), `{"name": "@acme/import-b", "version": "0.0.0", "dependencies": {"@acme/b-api": "workspace:*"}}`)
	writePackageJSON(t, filepath.Join(repo, "tools", "ledger-import"), `{"name": "@acme/ledger-import", "version": "0.0.0", "devDependencies": {"@acme/import-a": "workspace:*"}}`)
	// A package beside the listed tool, which no entry names.
	writePackageJSON(t, filepath.Join(repo, "tools", "scratch"), `{"name": "@acme/scratch", "version": "0.0.0", "dependencies": {"@acme/nowhere": "workspace:*"}}`)
	return w, b
}

// TestWorkspaceRootListsTheProjectsOtherPackages (#1045): the root's
// members include each directory [implementation_paths]
// typescript_packages lists, after the implementations and the sites, so a
// package there names a generated package with workspace:*. One whose
// workspace dependency the output root lacks is left out, as an
// implementation is, and one that depends on another listed package
// follows it. Another output root, which lists the mirrors, lists none of
// them; a naming file without the key writes the root it wrote.
func TestWorkspaceRootListsTheProjectsOtherPackages(t *testing.T) {
	w, b := otherPackages(t)
	full := []string{"types/typescript/*", "sdk/typescript/*", "api/*", "server/*/*", "../../typescript/*", "../../web/*", "../../jobs/*", "../../tools/ledger-import"}
	if got := manifestWorkspaces(t, w); fmt.Sprint(got) != fmt.Sprint(full) {
		t.Fatalf("every package built: workspaces %q, want %q", got, full)
	}

	if err := os.RemoveAll(b); err != nil {
		t.Fatal(err)
	}
	partial := append(append([]string(nil), full...), "!../../jobs/import-b", "!../../typescript/b", "!../../typescript/d", "!../../web/shop")
	if got := manifestWorkspaces(t, w); fmt.Sprint(got) != fmt.Sprint(partial) {
		t.Fatalf("b's API not built: workspaces %q, want %q", got, partial)
	}
	// With a's API gone too, the job that needs it goes, and the tool that
	// needs the job.
	if err := os.RemoveAll(filepath.Join(w.OutputRoot, "api", "a")); err != nil {
		t.Fatal(err)
	}
	got := manifestWorkspaces(t, w)
	for _, want := range []string{"!../../jobs/import-a", "!../../jobs/import-b", "!../../tools/ledger-import"} {
		if !strings.Contains(fmt.Sprint(got), want) {
			t.Errorf("no API built: workspaces %q, want %s among them", got, want)
		}
	}
	if strings.Contains(fmt.Sprint(got), "scratch") {
		t.Errorf("workspaces %q name tools/scratch, which no entry lists", got)
	}

	mirrored := w
	mirrored.OutputRoot = filepath.Join(w.RepositoryRoot, "other")
	mirrored.Mirrored = true
	if got, want := manifestWorkspaces(t, mirrored), []string{"types/typescript/*", "sdk/typescript/*", "api/*", "server/*/*", "impl/*"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("another output root: workspaces %q, want %q", got, want)
	}

	// An entry a template already gives is listed once.
	repeated, _ := partialWorkspace(t)
	plain := manifestWorkspaces(t, repeated)
	repeated.Naming.ImplementationPaths.TypeScriptPackages = []string{"typescript/*", "web/*"}
	if got := manifestWorkspaces(t, repeated); fmt.Sprint(got) != fmt.Sprint(plain) {
		t.Errorf("entries the templates give: workspaces %q, want %q", got, plain)
	}
}

// TestAPackageOutsideTheWorkspaceLinksTheGeneratedPackages runs Bun on the
// root TestWorkspaceRootListsTheProjectsOtherPackages writes (#1045): one
// install at the output root links a generated package into the
// node_modules of a job outside it, so the job reads what the next build
// writes with no install between, where a file: dependency holds a copy;
// and without the naming key the same install gives the job nothing.
func TestAPackageOutsideTheWorkspaceLinksTheGeneratedPackages(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping bun install check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	w, _ := otherPackages(t)
	w.Paths = testpaths.Local(t)
	api := filepath.Join(w.OutputRoot, "api", "a")
	writePackageJSON(t, api, `{"name": "@acme/a-api", "version": "0.0.0", "main": "index.js"}`)
	build := func(revision int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(api, "index.js"), []byte(fmt.Sprintf("module.exports = { revision: %d };\n", revision)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	job := filepath.Join(w.RepositoryRoot, "jobs", "import-a")
	if err := os.WriteFile(filepath.Join(job, "run.js"), []byte("console.log(require('@acme/a-api').revision);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	install := func() {
		t.Helper()
		cmd := exec.Command(bunPath, "install")
		cmd.Dir = w.OutputRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bun install: %v\n%s", err, out)
		}
	}
	run := func() (string, error) {
		cmd := exec.Command(bunPath, "run.js")
		cmd.Dir = job
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	linked := filepath.Join(job, "node_modules", "@acme", "a-api")

	// Without the key the job is no member: the install links it nothing.
	without := w
	without.Naming.ImplementationPaths.TypeScriptPackages = nil
	build(1)
	if err := without.Write(); err != nil {
		t.Fatal(err)
	}
	install()
	if _, err := os.Lstat(linked); err == nil {
		t.Fatalf("%s exists though no workspace pattern takes the job in", linked)
	}
	if out, err := run(); err == nil {
		t.Fatalf("the job resolved @acme/a-api outside the workspace: %s", out)
	}

	if err := w.Write(); err != nil {
		t.Fatal(err)
	}
	install()
	info, err := os.Lstat(linked)
	if err != nil {
		t.Fatalf("the install did not give the job @acme/a-api: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is %s, want a link to the generated package", linked, info.Mode())
	}
	if resolved, err := filepath.EvalSymlinks(linked); err != nil || resolved != api {
		t.Fatalf("%s resolves to %s (%v), want %s", linked, resolved, err, api)
	}
	if out, err := run(); err != nil || out != "1" {
		t.Fatalf("the job read revision %q (%v), want 1", out, err)
	}
	// The next build's output is what the job reads, with no install.
	build(2)
	if out, err := run(); err != nil || out != "2" {
		t.Fatalf("after the next build the job read revision %q (%v), want 2", out, err)
	}
	// The lockfile is the root's alone.
	if _, err := os.Stat(filepath.Join(job, LockfileName)); err == nil {
		t.Errorf("the job has a %s of its own", LockfileName)
	}
}
