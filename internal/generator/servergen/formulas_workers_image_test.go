package servergen_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestTheTypeScriptFormulasDockerfileBuildsAnImageThatServes (#1314): the
// Dockerfile of fixture-formulas-api's TypeScript server, whose database
// gives Formulas fields their source, builds from the context a deploy
// writes (stackdeploy.WriteContext) out of a repository root holding what
// ts-shop's does, the behaviors' core with the engine's Cargo workspace,
// and the formula evaluator's package without the dist/ its build writes,
// which the image's build stage emits. The image serves over a SQLite
// file: a create, a read and an update answer the values the sources
// compute (formulasWorkersSettles) with the image's own evaluator, whose
// engine it reads from the installed workspace. It needs Docker and the
// network, builds superscalar's Node addon and the core's module in Rust
// stages, and runs only outside -short.
func TestTheTypeScriptFormulasDockerfileBuildsAnImageThatServes(t *testing.T) {
	needDocker(t)
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skipf("bun not available: %v", err)
	}
	local := testpaths.Local(t)
	repo := testpaths.RepoRoot(t)
	repoRoot := typeScriptDockerRepo(t)
	copyTree(t, local.RulesTypeScript, filepath.Join(repoRoot, "runtime", "rules", "typescript"))
	copyTree(t, local.FormulasTypeScript, filepath.Join(repoRoot, "runtime", "formulas", "typescript"))
	for _, dir := range []string{"engine", "schema", "http", "migrate", "dataplane"} {
		copyTree(t, filepath.Join(repo, "runtime", dir, "rust"), filepath.Join(repoRoot, "runtime", dir, "rust"))
	}

	// A database that lists sqlite first is a SQLite file under Bun (D64),
	// which the container holds: the image needs no database beside it.
	f := loadFormulasServerFixture(t, "sqlite", "postgres")
	f.build(t, repoRoot, formulasServerFakePaths(repoRoot), formulasServerOrder...)
	implementation := filepath.Join(naming.Default().TypeScriptImplementationDir(repoRoot, formulasServerAPI), tsrestgen.ImplementationFile)
	scaffold, err := os.ReadFile(implementation)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(implementation, []byte(formulasWorkersImplementation(t, string(scaffold))), 0o644); err != nil {
		t.Fatal(err)
	}
	// The lockfile the image's install is frozen to, as a project commits
	// it.
	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	image := buildTypeScriptImage(t, repoRoot, filepath.Join(servergen.ServerDir(out, formulasServerStack, formulasServerAPI), servergen.DockerFile))

	// The file goes into the container before it starts, with the directory
	// that holds it, where SQLite keeps its journal too. docker cp gives
	// both to root and keeps their modes, which let the server's user write
	// them. The directory is not /tmp: a kernel whose fs.protected_regular
	// is on refuses another user's file in a sticky directory.
	const held = "/data"
	database := formulasWorkersSQLiteFile(t, bun, f)
	for path, mode := range map[string]os.FileMode{filepath.Dir(database): 0o777, database: 0o666} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	container := docker(t, "create", "-p", "127.0.0.1::8080", "-e", "FIXTURE_FORMULAS_DB_DATABASE_URL=sqlite:"+held+"/"+filepath.Base(database), image)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", container).Run() })
	docker(t, "cp", filepath.Dir(database), container+":"+held)
	docker(t, "start", container)
	formulasWorkersSettles(t, startedContainer(t, container))
	stopsTypeScriptContainer(t, container)
}
