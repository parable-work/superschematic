package cigen_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/cigen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/release"
	ir "github.com/parable-work/superschematic/ir"
	publicregistry "github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

var update = flag.Bool("update", false, "rewrite the golden workflows")

const (
	// fixture is the stack the tests build, in the YAML data form.
	fixture = "testdata/shop-stack"
	// services holds the services the stack deploys.
	services = "../stackgen/testdata/services"
	// golden is the workflow the fixture renders at release version.
	golden  = "testdata/golden/shop-stack.yml"
	version = "1.2.3"
	// workflow is where the generator writes the fixture's workflow,
	// under the output root.
	workflow = "ci/shop-stack/github/shop-stack.yml"
)

// pulumi is the tool the fake provisioner declares in these tests, as the
// pulumi provisioner declares its CLI.
var pulumi = publicregistry.CLITool{Name: "pulumi", Version: "3.259.0"}

// testRelease is the release the tests render as, with a made-up digest
// of its archives for each platform.
var testRelease = release.Release{
	Version:  version,
	ScalarGo: "v0.0.0-20260928143325-10cf493f485e",
	Archives: map[string]string{
		"darwin-arm64": strings.Repeat("1", 64),
		"darwin-x64":   strings.Repeat("2", 64),
		"linux-arm64":  strings.Repeat("3", 64),
		"linux-x64":    strings.Repeat("4", 64),
	},
}

// repo is the fixture stack in a repository of its own: the stack's service
// at schemas/services/shop-stack, a bun.lock at the schemas root, and the
// build's output root outside the repository.
type repo struct {
	root    string
	stack   string
	out     string
	reg     *registry.Registry
	release release.Release
	log     bytes.Buffer
}

type repoOption func(t *testing.T, root string)

// withGit makes root a repository.
func withGit(t *testing.T, root string) {
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// withWorkflows makes the repository's .github/workflows, holding a
// workflow of its own.
func withWorkflows(t *testing.T, root string) {
	dir := filepath.Join(root, ".github", "workflows")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ci.yml"), []byte("name: ci\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// withOutputs replaces the stack config's outputs block.
func withOutputs(outputs string) repoOption {
	return func(t *testing.T, root string) {
		config := "name: shop-stack\nkind: Stack\noutputs: " + outputs + "\n"
		if err := os.WriteFile(filepath.Join(root, "schemas", "services", "shop-stack", "schema.config.yaml"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newRepo(t *testing.T, opts ...repoOption) *repo {
	t.Helper()
	root := t.TempDir()
	stackDir := filepath.Join(root, "schemas", "services", "shop-stack")
	for _, file := range []string{"schema.config.yaml", "src/stack.schema.yaml"} {
		data, err := os.ReadFile(filepath.Join(fixture, file))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(stackDir, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "schemas", "bun.lock"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, opt := range opts {
		opt(t, root)
	}
	reg, err := publicregistry.Assemble(publicregistry.DefaultNaming(), &stacktest.Extension{Tools: []publicregistry.CLITool{pulumi}})
	if err != nil {
		t.Fatal(err)
	}
	return &repo{root: root, stack: stackDir, out: t.TempDir(), reg: reg, release: testRelease}
}

// build runs the stack's generators as a single build does.
func (r *repo) build(t *testing.T) (*registry.Result, error) {
	t.Helper()
	schema, cfg, err := loader.LoadServiceWithConfig(r.stack, loader.WithRegistry(r.reg))
	if err != nil {
		return nil, err
	}
	return generator.Run(schema, cfg, generator.Options{
		OutputRoot:  r.out,
		ServicePath: r.stack,
		Registry:    r.reg,
		Release:     &r.release,
		Log:         &r.log,
		LoadDependency: func(name string) (*ir.Schema, error) {
			return loader.LoadService(r.serviceDir(name), loader.WithRegistry(r.reg))
		},
		LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
			return buildplan.ReadConfig(r.serviceDir(name), r.reg)
		},
	})
}

// serviceDir is where the build loads the service name from: the
// repository's services root, when a test put it there, else the services
// the stack deploys.
func (r *repo) serviceDir(name string) string {
	if dir := filepath.Join(r.root, "schemas", "services", name); name != "shop-stack" {
		if _, err := os.Stat(dir); err == nil {
			return dir
		}
	}
	return filepath.Join(services, name)
}

// withRootStack puts testdata/root's stock-stack and the API it deploys,
// stock-app-api, whose app Backoffice needs topcoat, in the repository's
// services root beside shop-stack.
func withRootStack(t *testing.T, root string) {
	for _, service := range []string{"stock-stack", "stock-app-api"} {
		src := filepath.Join("testdata", "root", service)
		err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			dst := filepath.Join(root, "schemas", "services", service, rel)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			return os.WriteFile(dst, readFile(t, path), 0o644)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func (r *repo) mustBuild(t *testing.T) *registry.Result {
	t.Helper()
	result, err := r.build(t)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, r.log.String())
	}
	return result
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestGoldenWorkflow renders the stack's workflow and checks it against the
// golden file, which -update rewrites, and its structure: the triggers,
// the jobs in order, the needs chain, each job's condition, the fork guard
// on every pull request job that signs in, and what each job signs in as.
func TestGoldenWorkflow(t *testing.T) {
	r := newRepo(t, withGit, withWorkflows)
	result := r.mustBuild(t)
	if got, want := result.Outputs[cigen.Name], cigen.OutDir(r.out, "shop-stack"); got != want {
		t.Errorf("ci output = %q, want %q", got, want)
	}
	got := readFile(t, filepath.Join(r.out, filepath.FromSlash(workflow)))
	if *update {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want := readFile(t, golden); !bytes.Equal(got, want) {
		t.Errorf("%s differs from %s; run with -update and review the diff", workflow, golden)
	}

	w := parseWorkflow(t, got)
	if w.name != "shop-stack" {
		t.Errorf("name = %q", w.name)
	}
	if want := []string{"check", "prepare", "plan-beta", "plan-live", "preview-review", "deploy-beta", "deploy-live"}; !slices.Equal(w.order, want) {
		t.Fatalf("jobs = %v, want %v", w.order, want)
	}
	on := w.on
	if !slices.Equal(on.PullRequest.Branches, []string{"main"}) || !slices.Equal(on.PullRequest.Types, []string{"opened", "synchronize", "reopened", "closed"}) {
		t.Errorf("pull_request = %+v", on.PullRequest)
	}
	if !slices.Equal(on.Push.Branches, []string{"main"}) {
		t.Errorf("push = %+v", on.Push)
	}

	const (
		pullRequest = "github.event_name == 'pull_request' && github.event.action != 'closed' && github.event.pull_request.head.repo.full_name == github.repository"
		preview     = "!cancelled() && github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository && needs.prepare.result == 'success' && (github.event.action == 'closed' || needs.check.result == 'success')"
		prepare     = "github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository"
		push        = "github.event_name != 'pull_request' && github.ref == 'refs/heads/main'"
	)
	for _, tc := range []struct {
		id, needs, cond, environment, role, account string
	}{
		{"check", "", "github.event.action != 'closed'", "", "", ""},
		{"prepare", "", prepare, "", "", ""},
		{"plan-beta", "check, prepare", pullRequest, "", "planner", "shop-stack-planner@acme-beta.fake.test"},
		{"plan-live", "check, prepare", pullRequest, "", "planner", "shop-stack-planner@acme-live.fake.test"},
		{"preview-review", "check, prepare", preview, "", "deployer", "shop-stack-deployer@acme-beta.fake.test"},
		{"deploy-beta", "check, prepare", push, "Beta", "deployer", "shop-stack-deployer@acme-beta.fake.test"},
		{"deploy-live", "deploy-beta, prepare", push, "Live", "deployer", "shop-stack-deployer@acme-live.fake.test"},
	} {
		j := w.jobs[tc.id]
		if string(j.Needs) != tc.needs || j.If != tc.cond || j.Environment != tc.environment {
			t.Errorf("%s: needs %q, if %q, environment %q; want %q, %q, %q", tc.id, j.Needs, j.If, j.Environment, tc.needs, tc.cond, tc.environment)
		}
		signIn := j.step("Sign in to Google Cloud as " + tc.role)
		switch {
		case tc.role == "":
			if j.Permissions["id-token"] != "" || signIn != nil {
				t.Errorf("%s asks for an identity token or signs in", tc.id)
			}
		case signIn == nil:
			t.Errorf("%s does not sign in as %s", tc.id, tc.role)
		default:
			if j.Permissions["id-token"] != "write" || j.Permissions["contents"] != "read" {
				t.Errorf("%s: permissions %v", tc.id, j.Permissions)
			}
			if signIn.With["service_account"] != tc.account || !strings.HasSuffix(signIn.With["workload_identity_provider"], "/workloadIdentityPools/shop-stack-ci/providers/ci") {
				t.Errorf("%s signs in with %v", tc.id, signIn.With)
			}
			if strings.HasPrefix(tc.id, "deploy-") == strings.Contains(j.If, "github.repository") {
				t.Errorf("%s: a pull request job, and only one, guards against forks: %s", tc.id, j.If)
			}
		}
		if install := j.step("Install superschematic " + version); install == nil || !strings.Contains(install.Run, "sha256sum --check --ignore-missing SHA256SUMS") ||
			!strings.Contains(install.Run, "https://github.com/parable-work/superschematic/releases/download/v1.2.3") {
			t.Errorf("%s does not install release %s checked against SHA256SUMS", tc.id, version)
		}
		// A cloud job installs the packages with none of their scripts,
		// for the loader to read their types (D47, amended).
		name, run := "Install the schemas root's packages", "bun install --frozen-lockfile"
		if tc.role != "" {
			name, run = name+", running none of their scripts", run+" --ignore-scripts"
		}
		if packages := j.step(name); packages == nil || packages.Run != run || packages.WorkingDirectory != "schemas" {
			t.Errorf("%s does not install the schemas root's packages with %s: %+v", tc.id, run, packages)
		}
		if bun := j.step("Set up Bun"); bun == nil || bun.With["bun-version"] != servergen.BunVersion {
			t.Errorf("%s does not set up Bun at tools.env's %s: %+v", tc.id, servergen.BunVersion, bun)
		}
	}
	for _, id := range []string{"plan-beta", "preview-review", "deploy-live"} {
		if s := w.jobs[id].step("Install the pulumi CLI"); s == nil || s.With["pulumi-version"] != pulumi.Version {
			t.Errorf("%s does not install the pulumi CLI at %s", id, pulumi.Version)
		}
	}
	if w.jobs["deploy-live"].Concurrency.Group != "shop-stack-Live" || w.jobs["deploy-live"].Concurrency.CancelInProgress {
		t.Errorf("deploy-live concurrency = %+v", w.jobs["deploy-live"].Concurrency)
	}
	if g := w.jobs["preview-review"].Concurrency.Group; g != "shop-stack-Review-${{ github.event.pull_request.number }}" {
		t.Errorf("preview-review concurrency group = %q", g)
	}
	review := w.jobs["preview-review"]
	if s := review.step("Deploy Review for the pull request"); s == nil || s.If != "github.event.action != 'closed'" ||
		s.Run != `superschematic stack deploy Review --stack schemas/services/shop-stack --prepared "$RUNNER_TEMP/prepared" --param pr=${{ github.event.pull_request.number }} --acknowledgments schemas/services/shop-stack/acknowledgments` {
		t.Errorf("preview-review's deploy = %+v", s)
	}
	// A plan and a deploy read the migration hazards the repository
	// acknowledges, from beside the Stack service (#636); a
	// destroy plans no migration.
	for _, tc := range []struct{ job, step, run string }{
		{"plan-beta", "Plan Beta", `superschematic stack plan Beta --stack schemas/services/shop-stack --prepared "$RUNNER_TEMP/prepared" --acknowledgments schemas/services/shop-stack/acknowledgments`},
		{"deploy-beta", "Deploy Beta", `superschematic stack deploy Beta --stack schemas/services/shop-stack --prepared "$RUNNER_TEMP/prepared" --acknowledgments schemas/services/shop-stack/acknowledgments`},
		{"deploy-live", "Deploy Live", `superschematic stack deploy Live --stack schemas/services/shop-stack --prepared "$RUNNER_TEMP/prepared" --acknowledgments schemas/services/shop-stack/acknowledgments`},
	} {
		if s := w.jobs[tc.job].step(tc.step); s == nil || s.Run != tc.run {
			t.Errorf("%s's %q = %+v, want it to run %s", tc.job, tc.step, s, tc.run)
		}
	}
	if s := review.step("Destroy Review for the pull request"); s == nil || s.If != "github.event.action == 'closed'" ||
		s.Run != `superschematic stack destroy Review --stack schemas/services/shop-stack --prepared "$RUNNER_TEMP/prepared" --param pr=${{ github.event.pull_request.number }} --yes` {
		t.Errorf("preview-review's destroy = %+v", s)
	}
	check := w.jobs["check"]
	workflowCheck := "Check the workflow .github/workflows/shop-stack.yml"
	if s := check.step(workflowCheck); s == nil || s.WorkingDirectory != "" {
		t.Errorf("check checks the workflow with %+v", s)
	}
	if i, j := check.index("Build the services"), check.index(workflowCheck); i < 0 || j != i+1 {
		t.Errorf("check checks the workflow at step %d, want %d, after Build the services", j, i+1)
	}
	for _, id := range w.order[1:] {
		if w.jobs[id].step(workflowCheck) != nil {
			t.Errorf("%s checks the workflow, which only check does", id)
		}
	}
	// check compiles the module of each Go server, then of each Go job and
	// worker, shop-orders' ShipOrders and FulfilOrders, which link the same
	// archives and import the same implementation.
	compiles := []struct{ kind, name string }{
		{"server", "Orders"}, {"server", "shop-api"}, {"job", "shop-orders-ship-orders"}, {"worker", "shop-orders-fulfil-orders"},
	}
	// shop-db declares a queue, so check holds the queue workflow current
	// too, right after the stack's (#673).
	queueCheck := "Check the workflow .github/workflows/shop-stack-queue.yml"
	if i, j := check.index(workflowCheck), check.index(queueCheck); j != i+1 {
		t.Errorf("check checks the queue workflow at step %d, want %d, after the stack's", j, i+1)
	}
	previous := check.index(queueCheck)
	for _, c := range compiles {
		name := "Compile " + c.kind + " " + c.name
		s := check.step(name)
		if s == nil || s.Run != "go build -mod=mod -o /dev/null ." || s.WorkingDirectory != "schemas/dist/server/shop-stack/"+c.name {
			t.Errorf("check compiles %s %s with %+v", c.kind, c.name, s)
		}
		if i := check.index(name); i != previous+1 {
			t.Errorf("check compiles %s %s at step %d, want %d, after the step before it", c.kind, c.name, i, previous+1)
		} else {
			previous = i
		}
	}
	if s := check.step("Build the services"); s == nil || s.Run != "superschematic build-all schemas/services" {
		t.Errorf("check builds with %+v", s)
	}
	// check builds the site in its package under the repository root,
	// after it installs the workspace, as stack deploy does (D55).
	install := "Install the TypeScript workspace from schemas/dist/bun.lock"
	if s := check.step("Build site shop-web"); s == nil || s.Run != "bun run build" || s.WorkingDirectory != "web/shop-web" {
		t.Errorf("check builds site shop-web with %+v", s)
	}
	if i, j := check.index(install), check.index("Build site shop-web"); i < 0 || i > j {
		t.Errorf("check installs the workspace at step %d, after it builds the site at step %d", i, j)
	}
	// prepare builds, installs the workspace and prepares, for the pull
	// request; when it closes, it prepares the documents alone, which the
	// preview's destroy reads. No cloud job builds or installs.
	prep := w.jobs["prepare"]
	if i, k, p := prep.index(install), prep.index("Build the services"), prep.index("Prepare Beta, Live, Review"); k < 0 || i < k || p < i {
		t.Errorf("prepare builds at step %d, installs the workspace at step %d and prepares at step %d", k, i, p)
	}
	if s := prep.step("Prepare Beta, Live, Review"); s == nil || s.If != "github.event.action != 'closed'" ||
		s.Run != `superschematic stack prepare Beta Live Review --stack schemas/services/shop-stack --dir "$RUNNER_TEMP/prepared"` {
		t.Errorf("prepare's step = %+v", s)
	}
	if s := prep.step("Prepare the documents of Beta, Live, Review for the destroy"); s == nil || s.If != "github.event.action == 'closed'" || !strings.HasSuffix(s.Run, " --no-build") {
		t.Errorf("prepare's step for the destroy = %+v", s)
	}
	if s := prep.Steps[len(prep.Steps)-1]; !strings.HasPrefix(s.Uses, "actions/upload-artifact@") || s.With["name"] != "prepared" || s.With["path"] != "${{ runner.temp }}/prepared" {
		t.Errorf("prepare ends with %+v, not the upload", s)
	}
	for _, id := range w.order[2:] {
		j := w.jobs[id]
		if j.step(install) != nil || j.step("Build the services") != nil {
			t.Errorf("%s builds or installs the workspace", id)
		}
		if s := j.step("Download what prepare made"); s == nil || s.With["name"] != "prepared" || s.With["path"] != "${{ runner.temp }}/prepared" {
			t.Errorf("%s downloads %+v", id, s)
		}
	}
	// check links the servers against the release's archives for the
	// runner's platform, checked against the digest the binary names,
	// before it compiles them; no other job compiles a server.
	archives := check.step("Install the static archives")
	for _, want := range []string{
		`curl -fsSL -o "$dir/archives.tar.gz" https://github.com/parable-work/superschematic/releases/download/v1.2.3/superschematic-archives_1.2.3_linux-x64.tar.gz`,
		`echo "` + testRelease.Archives["linux-x64"] + `  $dir/archives.tar.gz" | sha256sum --check -`,
		`echo "CGO_LDFLAGS=-L$dir/lib" >> "$GITHUB_ENV"`,
	} {
		if archives == nil || !strings.Contains(archives.Run, want) {
			t.Errorf("check's archives step lacks %q: %+v", want, archives)
		}
	}
	if i, j := check.index("Install the static archives"), check.index("Compile server Orders"); i < 0 || i > j {
		t.Errorf("check installs the archives at step %d, after compiling at step %d", i, j)
	}
	for _, id := range w.order[1:] {
		if w.jobs[id].step("Install the static archives") != nil {
			t.Errorf("%s installs the static archives, which only check links", id)
		}
	}
	if !bytes.HasPrefix(got, []byte("# Code generated by superschematic 1.2.3 from stack shop-stack. DO NOT EDIT.\n")) ||
		!bytes.Contains(got, []byte("# - Dev is on the local target: superschematic stack dev runs it.")) {
		t.Errorf("the header does not say what generated the workflow and why Dev has no job:\n%s", got)
	}

	// The install wrote the same file beside the repository's own
	// workflow, which it left alone.
	installed := filepath.Join(r.root, ".github", "workflows", "shop-stack.yml")
	if !bytes.Equal(readFile(t, installed), got) {
		t.Errorf("%s is not the workflow the build wrote", installed)
	}
	if string(readFile(t, filepath.Join(r.root, ".github", "workflows", "ci.yml"))) != "name: ci\n" {
		t.Error("the install changed the repository's own workflow")
	}
}

// TestNoCIWritesNothing: a stack whose config names no CI renderer gets no
// workflow, even in a repository with .github/workflows.
func TestNoCIWritesNothing(t *testing.T) {
	r := newRepo(t, withGit, withWorkflows, withOutputs("{}"))
	result := r.mustBuild(t)
	if dir, ok := result.Outputs[cigen.Name]; ok {
		t.Errorf("ci output = %q", dir)
	}
	if _, err := os.Stat(cigen.OutDir(r.out, "shop-stack")); !os.IsNotExist(err) {
		t.Errorf("the build wrote %s: %v", cigen.OutDir(r.out, "shop-stack"), err)
	}
	if _, err := os.Stat(filepath.Join(r.root, ".github", "workflows", "shop-stack.yml")); !os.IsNotExist(err) {
		t.Errorf("the build installed a workflow: %v", err)
	}
}

// TestInstallNeedsTheDirectory: without .github/workflows, or without a
// repository, the build writes the workflow under the output root alone,
// says why it did not install it, and renders it the same.
func TestInstallNeedsTheDirectory(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []repoOption
		log  func(r *repo) string
	}{
		{"no directory", []repoOption{withGit}, func(r *repo) string {
			return "not installed: " + filepath.Join(r.root, ".github", "workflows") + " does not exist"
		}},
		{"no repository", nil, func(r *repo) string { return "not installed: no repository holds " + r.stack }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t, tc.opts...)
			r.mustBuild(t)
			got := readFile(t, filepath.Join(r.out, filepath.FromSlash(workflow)))
			if !bytes.Equal(got, readFile(t, golden)) {
				t.Errorf("%s differs from %s", workflow, golden)
			}
			if _, err := os.Stat(filepath.Join(r.root, ".github")); !os.IsNotExist(err) {
				t.Errorf("the build made .github: %v", err)
			}
			if want := "github CI of stack shop-stack " + tc.log(r); !strings.Contains(r.log.String(), want) {
				t.Errorf("the log does not say the install was skipped (%q):\n%s", want, r.log.String())
			}
		})
	}
}

// TestInstallTakesTheConfiguredDirectory: outputs.ci.github.install names
// another directory, and branch another branch.
func TestInstallTakesTheConfiguredDirectory(t *testing.T) {
	r := newRepo(t, withGit, withWorkflows, withOutputs(`{ci: {github: {branch: release/v1, install: ci/workflows}}}`))
	if err := os.MkdirAll(filepath.Join(r.root, "ci", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.mustBuild(t)
	got := readFile(t, filepath.Join(r.root, "ci", "workflows", "shop-stack.yml"))
	w := parseWorkflow(t, got)
	if !slices.Equal(w.on.Push.Branches, []string{"release/v1"}) || w.jobs["deploy-beta"].If != "github.event_name != 'pull_request' && github.ref == 'refs/heads/release/v1'" {
		t.Errorf("the workflow does not deploy from release/v1: %+v, %q", w.on.Push, w.jobs["deploy-beta"].If)
	}
	if _, err := os.Stat(filepath.Join(r.root, ".github", "workflows", "shop-stack.yml")); !os.IsNotExist(err) {
		t.Errorf("the build installed into .github/workflows as well: %v", err)
	}
	if w.jobs["check"].step("Check the workflow ci/workflows/shop-stack.yml") == nil {
		t.Errorf("check does not check the configured install path ci/workflows/shop-stack.yml")
	}
	if w.jobs["check"].step("Check the workflow .github/workflows/shop-stack.yml") != nil {
		t.Errorf("check checks the default .github/workflows/shop-stack.yml instead of ci/workflows/shop-stack.yml")
	}
}

// TestUnknownRendererIsRefused: outputs.ci naming a renderer no extension
// registered fails the build before anything is written.
func TestUnknownRendererIsRefused(t *testing.T) {
	r := newRepo(t, withGit, withOutputs(`{ci: {circle: {}}}`))
	_, err := r.build(t)
	want := `outputs.ci names CI renderer "circle", which is not registered (registered CI renderers: github)`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("build = %v, want an error containing %q", err, want)
	}
	if _, err := os.Stat(cigen.OutDir(r.out, "shop-stack")); !os.IsNotExist(err) {
		t.Errorf("the build wrote %s", cigen.OutDir(r.out, "shop-stack"))
	}
}

// TestCheckoutBuild: a binary built from a checkout names no release, so
// every job's install step fails and says to generate the workflow again
// with a release.
func TestCheckoutBuild(t *testing.T) {
	r := newRepo(t, withGit)
	r.release = release.Release{}
	r.mustBuild(t)
	got := readFile(t, filepath.Join(r.out, filepath.FromSlash(workflow)))
	if !bytes.HasPrefix(got, []byte("# Code generated by superschematic (a checkout build, no release) from stack shop-stack. DO NOT EDIT.\n")) {
		t.Errorf("the header does not say a checkout build generated it:\n%s", got)
	}
	w := parseWorkflow(t, got)
	for _, id := range w.order {
		s := w.jobs[id].step("Install superschematic")
		if s == nil || !strings.HasSuffix(s.Run, "generate this workflow again with a released superschematic\" && exit 1") {
			t.Errorf("%s's install step = %+v", id, s)
		}
	}
	if bytes.Contains(got, []byte("releases/download")) {
		t.Error("a checkout build's workflow downloads a release")
	}
	if w.jobs["check"].step("Install the static archives") != nil {
		t.Error("a checkout build's check installs static archives")
	}
	lint(t, filepath.Join(r.out, filepath.FromSlash(workflow)))
}

// TestReleaseWithoutDigests: a release binary its release workflow did not
// build, such as one go install built, names no digest of the release's
// archives, so check's archives step fails and says to generate the
// workflow again with the release's own binary.
func TestReleaseWithoutDigests(t *testing.T) {
	r := newRepo(t, withGit)
	r.release = release.Release{Version: version}
	r.mustBuild(t)
	path := filepath.Join(r.out, filepath.FromSlash(workflow))
	w := parseWorkflow(t, readFile(t, path))
	s := w.jobs["check"].step("Install the static archives")
	if s == nil || !strings.Contains(s.Run, "names no digest of its release's static archives for linux-x64") || !strings.HasSuffix(s.Run, "&& exit 1") {
		t.Errorf("check's archives step = %+v", s)
	}
	lint(t, path)
}

// TestActionlint runs actionlint, when it is installed, over the golden
// workflow.
func TestActionlint(t *testing.T) {
	if _, err := exec.LookPath("actionlint"); err != nil {
		t.Skip("actionlint is not installed")
	}
	lint(t, golden)
}

// lint runs actionlint over a workflow when it is installed, and shellcheck
// over its scripts when that is, with testdata/actionlint.yaml naming the
// goldens' self-hosted runner labels.
func lint(t *testing.T, path string) {
	t.Helper()
	bin, err := exec.LookPath("actionlint")
	if err != nil {
		return
	}
	if out, err := exec.Command(bin, "-no-color", "-config-file", filepath.Join("testdata", "actionlint.yaml"), path).CombinedOutput(); err != nil {
		t.Errorf("actionlint %s: %v\n%s", path, err, out)
	}
}

// TestRendererNamesEnvironmentsWithNoJob: an environment with several
// parameters, one whose target gives no identity yet and one whose target
// has no CI seam get no job, and the header says why; a renderer refuses
// an identity kind or a tool it does not know.
func TestRendererNamesEnvironmentsWithNoJob(t *testing.T) {
	env := func(name string, params ...string) *ir.ResolvedEnvironment {
		return &ir.ResolvedEnvironment{Stack: "shop-stack", Environment: name, Target: stacktest.Target, Parameters: params}
	}
	identity := &publicregistry.CIIdentity{Kind: stacktest.WorkloadIdentity, Fields: map[string]string{"provider": "projects/1/p", "account": "a@b"}}
	req := publicregistry.CIRequest{
		Stack:   publicregistry.CIStack{Name: "shop-stack", Dir: "schemas/services/shop-stack", ServicesRoot: "schemas/services", SchemasRoot: "schemas", OutputRoot: "schemas/dist"},
		Options: publicregistry.CIOptions{Branch: "main"},
		Version: version,
		Environments: []publicregistry.CIEnvironment{
			{Environment: env("Staging"), HasSeam: true, Planner: identity, Deployer: identity},
			{Environment: env("Matrix", "pr", "region"), HasSeam: true, Planner: identity, Deployer: identity},
			{Environment: env("Production"), HasSeam: true},
			{Environment: &ir.ResolvedEnvironment{Stack: "shop-stack", Environment: "Edge", Target: "edge"}},
		},
	}
	files, err := cigen.GitHub().Render(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "shop-stack.yml" {
		t.Fatalf("files = %+v", files)
	}
	got := string(files[0].Data)
	for _, note := range []string{
		"# - Matrix takes 2 parameters (pr, region): CI deploys a member of an\n#   environment with one.",
		"# - Production has no CI identity for planner or deployer yet: run\n#   superschematic stack bootstrap Production --stack\n#   schemas/services/shop-stack, which records it, and build again.",
		"# - Edge is on the edge target, which gives a CI job no way to sign in.",
	} {
		if !strings.Contains(got, note) {
			t.Errorf("the header does not say\n%s\n%s", note, got)
		}
	}
	w := parseWorkflow(t, files[0].Data)
	if want := []string{"check", "prepare", "plan-staging", "deploy-staging"}; !slices.Equal(w.order, want) {
		t.Errorf("jobs = %v, want %v", w.order, want)
	}
	if s := w.jobs["check"].step("Set up Go"); s != nil {
		t.Error("check sets up Go for a stack with no Go server")
	}
	if s := w.jobs["check"].step("Install the schemas root's packages"); s != nil {
		t.Error("check installs packages for a schemas root with no lockfile")
	}
	if s := w.jobs["check"].step("Set up Bun"); s != nil {
		t.Error("check sets up Bun for a stack with no TypeScript server and a schemas root with no lockfile")
	}

	unknown := req
	unknown.Environments = []publicregistry.CIEnvironment{{Environment: env("Staging"), HasSeam: true,
		Planner: &publicregistry.CIIdentity{Kind: "aws-oidc"}, Deployer: identity}}
	if _, err := cigen.GitHub().Render(unknown); err == nil || !strings.Contains(err.Error(), `cannot sign in with a CI identity of kind "aws-oidc"`) {
		t.Errorf("an unknown identity kind: %v", err)
	}
	tool := req
	tool.Environments = []publicregistry.CIEnvironment{{Environment: env("Staging"), HasSeam: true, Planner: identity, Deployer: identity,
		Tools: []publicregistry.CLITool{{Name: "terraform", Version: "1.9.0"}}}}
	if _, err := cigen.GitHub().Render(tool); err == nil || !strings.Contains(err.Error(), "has no step that installs tool terraform") {
		t.Errorf("an unknown tool: %v", err)
	}
}

// TestGoJobsAndWorkersInCheck: a stack whose Go deployables are a job and
// a worker alone, with no Go server, still gets the release's archives and
// Go in check, which compiles the job's module, then the worker's.
func TestGoJobsAndWorkersInCheck(t *testing.T) {
	req := storefrontRequest()
	env := *req.Environments[0].Environment
	env.Deployables = []*ir.ResolvedDeployable{
		{Name: "shop-orders-fulfil-orders", Kind: ir.DeployableWorker, Language: publicregistry.APILanguageGo, Services: []ir.ServiceRef{{Name: "shop-orders", Kind: ir.SchemaKindAPI}}},
		{Name: "shop-orders-ship-orders", Kind: ir.DeployableJob, Language: publicregistry.APILanguageGo, Services: []ir.ServiceRef{{Name: "shop-orders", Kind: ir.SchemaKindAPI}}},
	}
	req.Environments[0].Environment = &env
	req.Stack.TypeScriptImplementations = nil
	files, err := cigen.GitHub().Render(req)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "storefront-stack.yml")
	if err := os.WriteFile(path, files[0].Data, 0o644); err != nil {
		t.Fatal(err)
	}
	lint(t, path)
	var names []string
	for _, s := range parseWorkflow(t, files[0].Data).jobs["check"].Steps {
		names = append(names, s.Name)
	}
	want := []string{
		"Check out", "Install superschematic " + version, "Install the static archives", "Set up Go", "Build the services",
		"Check the workflow .github/workflows/storefront-stack.yml",
		"Compile job shop-orders-ship-orders", "Compile worker shop-orders-fulfil-orders",
	}
	if !slices.Equal(names, want) {
		t.Errorf("check's steps:\n%q\nwant:\n%q", names, want)
	}
}

// tsGolden is the workflow of a stack whose TypeScript servers, job and
// worker stand beside a Go server, which TestTypeScriptServersInCheck
// renders.
const tsGolden = "testdata/golden/storefront-stack.yml"

// storefrontRequest is a stack with a Go server, two TypeScript ones, a
// TypeScript job of shop-pricing and a TypeScript worker of
// shop-storefront (D52, D53), whose schemas root has no lockfile, in one
// cloud environment.
func storefrontRequest() publicregistry.CIRequest {
	deployable := func(kind ir.DeployableKind, name, language string, services ...string) *ir.ResolvedDeployable {
		d := &ir.ResolvedDeployable{Name: name, Kind: kind, Language: language}
		for _, s := range services {
			d.Services = append(d.Services, ir.ServiceRef{Name: s, Kind: ir.SchemaKindAPI})
		}
		return d
	}
	server := func(name, language string, services ...string) *ir.ResolvedDeployable {
		return deployable(ir.DeployableServer, name, language, services...)
	}
	identity := func(role string) *publicregistry.CIIdentity {
		return &publicregistry.CIIdentity{Kind: stacktest.WorkloadIdentity, Fields: map[string]string{
			"provider": "projects/123456789012/locations/global/workloadIdentityPools/storefront-stack-ci/providers/ci",
			"account":  "storefront-stack-" + role + "@acme-staging.fake.test",
		}}
	}
	return publicregistry.CIRequest{
		Stack: publicregistry.CIStack{
			Name: "storefront-stack", Dir: "schemas/services/storefront-stack", ServicesRoot: "schemas/services", SchemasRoot: "schemas", OutputRoot: "schemas/dist",
			TypeScriptImplementations: map[string]string{"shop-storefront": "typescript/shop-storefront", "shop-pricing": "typescript/shop-pricing"},
		},
		Options: publicregistry.CIOptions{Branch: "main"},
		Version: version,
		Archives: map[string]publicregistry.CIArchive{"linux-x64": {
			URL:    "https://github.com/parable-work/superschematic/releases/download/v1.2.3/superschematic-archives_1.2.3_linux-x64.tar.gz",
			SHA256: testRelease.Archives["linux-x64"],
		}},
		Environments: []publicregistry.CIEnvironment{{
			Environment: &ir.ResolvedEnvironment{Stack: "storefront-stack", Environment: "Staging", Target: stacktest.Target, Deployables: []*ir.ResolvedDeployable{
				server("Orders", publicregistry.APILanguageGo, "shop-orders"),
				server("pricing", publicregistry.APILanguageTypeScript, "shop-pricing"),
				server("storefront", publicregistry.APILanguageTypeScript, "shop-storefront"),
				deployable(ir.DeployableWorker, "shop-storefront-remind-shoppers", publicregistry.APILanguageTypeScript, "shop-storefront"),
				deployable(ir.DeployableJob, "shop-pricing-refresh-quotes", publicregistry.APILanguageTypeScript, "shop-pricing"),
			}},
			HasSeam: true, Planner: identity("planner"), Deployer: identity("deployer"),
		}},
	}
}

// TestTypeScriptServersInCheck: check sets up Bun at the release tools.env
// pins, though the schemas root has no lockfile, and after the build and
// the Go server's compile installs the output root's Bun workspace from
// its lockfile, then type-checks each TypeScript server's package, then
// each TypeScript job's and worker's (D52, D53), then the implementation
// each imports, with the compiler the install linked (D51, amended). No
// other job installs the workspace. The golden, which -update rewrites,
// shows the job.
func TestTypeScriptServersInCheck(t *testing.T) {
	files, err := cigen.GitHub().Render(storefrontRequest())
	if err != nil {
		t.Fatal(err)
	}
	got := files[0].Data
	if *update {
		if err := os.WriteFile(tsGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want := readFile(t, tsGolden); !bytes.Equal(got, want) {
		t.Errorf("the workflow differs from %s; run with -update and review the diff", tsGolden)
	}
	lint(t, tsGolden)

	w := parseWorkflow(t, got)
	check := w.jobs["check"]
	var names []string
	for _, s := range check.Steps {
		names = append(names, s.Name)
	}
	install := "Install the TypeScript workspace from schemas/dist/bun.lock"
	want := []string{
		"Check out", "Install superschematic " + version, "Install the static archives", "Set up Go", "Set up Bun",
		"Build the services", "Check the workflow .github/workflows/storefront-stack.yml", "Compile server Orders", install,
		"Type-check server pricing", "Type-check server storefront",
		"Type-check job shop-pricing-refresh-quotes", "Type-check worker shop-storefront-remind-shoppers",
		"Type-check the implementation of shop-pricing", "Type-check the implementation of shop-storefront",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("check's steps:\n%q\nwant:\n%q", names, want)
	}
	if s := check.step("Set up Bun"); s.With["bun-version"] != servergen.BunVersion {
		t.Errorf("check sets up Bun %q, want tools.env's %s", s.With["bun-version"], servergen.BunVersion)
	}
	if s := check.step(install); s.WorkingDirectory != "schemas/dist" || !strings.Contains(s.Run, "bun install --frozen-lockfile") {
		t.Errorf("check installs the workspace with %+v", s)
	}
	for name, dir := range map[string]string{
		"Type-check server pricing":                         "schemas/dist/server/storefront-stack/pricing",
		"Type-check server storefront":                      "schemas/dist/server/storefront-stack/storefront",
		"Type-check job shop-pricing-refresh-quotes":        "schemas/dist/server/storefront-stack/shop-pricing-refresh-quotes",
		"Type-check worker shop-storefront-remind-shoppers": "schemas/dist/server/storefront-stack/shop-storefront-remind-shoppers",
		"Type-check the implementation of shop-pricing":     "typescript/shop-pricing",
		"Type-check the implementation of shop-storefront":  "typescript/shop-storefront",
	} {
		if s := check.step(name); s.WorkingDirectory != dir || s.Run != "bun x --no-install tsc --noEmit -p tsconfig.json" {
			t.Errorf("%s: %+v", name, s)
		}
	}
	for _, id := range w.order[1:] {
		if w.jobs[id].step(install) != nil || w.jobs[id].step("Set up Bun") != nil {
			t.Errorf("%s installs the TypeScript workspace, which only check does", id)
		}
	}
}

// TestTheWorkspaceStepRefusesALockfileItCannotInstall runs check's install
// of the TypeScript workspace: without a lockfile it fails and says to
// commit one; under Bun, with a lockfile the manifests no longer match it
// fails and says the lockfile is stale, and with a current one it passes.
func TestTheWorkspaceStepRefusesALockfileItCannotInstall(t *testing.T) {
	files, err := cigen.GitHub().Render(storefrontRequest())
	if err != nil {
		t.Fatal(err)
	}
	script := parseWorkflow(t, files[0].Data).jobs["check"].step("Install the TypeScript workspace from schemas/dist/bun.lock").Run
	run := func(dir string) (string, error) {
		cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// A workspace of members with no dependencies, which installs with no
	// registry.
	dir := t.TempDir()
	workspace := func(members ...string) {
		t.Helper()
		list, err := json.Marshal(members)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name": "@acme/workspace", "private": true, "workspaces": `+string(list)+"}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if err := os.MkdirAll(filepath.Join(dir, m), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, m, "package.json"), []byte(`{"name": "@acme/`+m+`", "private": true}`+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	workspace("api")
	out, err := run(dir)
	if want := "::error file=schemas/dist/bun.lock::schemas/dist/bun.lock is not committed; build every service, run bun install in schemas/dist and commit schemas/dist/bun.lock"; err == nil || !strings.Contains(out, want) {
		t.Errorf("without a lockfile: %v\n%s", err, out)
	}

	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun is not installed")
	}
	install := exec.Command(bun, "install")
	install.Dir = dir
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("bun install: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "bun.lock")); err != nil {
		t.Fatalf("bun install wrote no lockfile: %v", err)
	}
	if out, err := run(dir); err != nil {
		t.Errorf("with the lockfile the install wrote: %v\n%s", err, out)
	}
	// A workspace that gains a member no longer matches its lockfile.
	workspace("api", "sdk")
	out, err = run(dir)
	if want := "::error file=schemas/dist/bun.lock::schemas/dist/bun.lock does not match the packages the build wrote"; err == nil || !strings.Contains(out, want) {
		t.Errorf("with a stale lockfile: %v\n%s", err, out)
	}
}

// TestCheckFindsTheTypeScriptImplementations builds a stack of TypeScript
// servers, with ts-shop's job and worker: the workflow's check type-checks
// each server's, job's and worker's package, and each served API's
// implementation where the naming file's [implementation_paths]
// typescript template puts it, relative to the repository root.
func TestCheckFindsTheTypeScriptImplementations(t *testing.T) {
	const tsServices = "../servergen/testdata/typescript/services"
	for _, tc := range []struct {
		name     string
		template string
		want     map[string]string
	}{
		{"default", "", map[string]string{"ts-pricing": "typescript/ts-pricing", "ts-shop": "typescript/ts-shop"}},
		{"template", "apps/{service}/server", map[string]string{"ts-pricing": "apps/ts-pricing/server", "ts-shop": "apps/ts-shop/server"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			withGit(t, root)
			stackDir := filepath.Join(root, "schemas", "services", "ts-cloud-stack")
			if err := os.MkdirAll(filepath.Join(stackDir, "src"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stackDir, "schema.config.yaml"), []byte("name: ts-cloud-stack\nkind: Stack\noutputs: {ci: {github: {}}}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stackDir, "src", "stack.schema.yaml"), readFile(t, filepath.Join(tsServices, "ts-cloud-stack", "src", "stack.schema.yaml")), 0o644); err != nil {
				t.Fatal(err)
			}
			names := publicregistry.DefaultNaming()
			names.ImplementationPaths.TypeScript = tc.template
			reg, err := publicregistry.Assemble(names, &stacktest.Extension{})
			if err != nil {
				t.Fatal(err)
			}
			schema, cfg, err := loader.LoadServiceWithConfig(stackDir, loader.WithRegistry(reg))
			if err != nil {
				t.Fatal(err)
			}
			out := t.TempDir()
			var log bytes.Buffer
			if _, err := generator.Run(schema, cfg, generator.Options{
				OutputRoot: out, ServicePath: stackDir, Registry: reg, Naming: names, Release: &testRelease, Log: &log,
				LoadDependency: func(name string) (*ir.Schema, error) {
					return loader.LoadService(filepath.Join(tsServices, name), loader.WithRegistry(reg))
				},
				LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
					return buildplan.ReadConfig(filepath.Join(tsServices, name), reg)
				},
			}); err != nil {
				t.Fatalf("build: %v\n%s", err, log.String())
			}
			w := parseWorkflow(t, readFile(t, filepath.Join(out, "ci", "ts-cloud-stack", "github", "ts-cloud-stack.yml")))
			check := w.jobs["check"]
			for service, dir := range tc.want {
				if s := check.step("Type-check the implementation of " + service); s == nil || s.WorkingDirectory != dir {
					t.Errorf("check type-checks %s's implementation with %+v, want it in %s", service, s, dir)
				}
			}
			for _, p := range []struct{ kind, name string }{
				{"server", "ts-pricing"}, {"server", "ts-shop"}, {"job", "ts-shop-sweep-carts"}, {"worker", "ts-shop-remind-shoppers"},
			} {
				if s := check.step("Type-check " + p.kind + " " + p.name); s == nil || s.WorkingDirectory != "schemas/dist/server/ts-cloud-stack/"+p.name {
					t.Errorf("check type-checks %s %s with %+v", p.kind, p.name, s)
				}
			}
			if check.step("Set up Go") != nil {
				t.Error("check sets up Go for a stack with no Go server")
			}
		})
	}
}

// TestSitesInTheWorkflow: stack deploy builds a site with Bun (D55), so in
// a project whose schemas root installs with npm, check sets up Bun at the
// release tools.env pins, installs the output root's workspace and builds
// the site; the prepare job does the same and builds it for the deploys,
// and no cloud job sets up Bun or installs the workspace (D47, amended).
// Every job sets up Node.js at the release tools.env pins for
// npm ci. A stack whose environment deploys a site it does not locate is
// refused.
func TestSitesInTheWorkflow(t *testing.T) {
	identity := &publicregistry.CIIdentity{Kind: stacktest.WorkloadIdentity, Fields: map[string]string{"provider": "projects/1/p", "account": "a@b"}}
	env := func(name string, params ...string) *ir.ResolvedEnvironment {
		return &ir.ResolvedEnvironment{Stack: "web-stack", Environment: name, Target: stacktest.Target, Parameters: params, Deployables: []*ir.ResolvedDeployable{
			{Name: "shop-web", Kind: ir.DeployableSite, Site: &ir.ResolvedSite{Dir: "web/shop-web", Build: "bundle", Output: "dist"}},
		}}
	}
	req := publicregistry.CIRequest{
		Stack: publicregistry.CIStack{
			Name: "web-stack", Dir: "schemas/services/web-stack", ServicesRoot: "schemas/services", SchemasRoot: "schemas", OutputRoot: "schemas/dist",
			PackageManager: publicregistry.PackageManagerNPM,
			Sites:          map[string]publicregistry.CISite{"shop-web": {Dir: "apps/web/shop-web", Build: "bundle"}},
		},
		Options: publicregistry.CIOptions{Branch: "main"},
		Version: version,
		Environments: []publicregistry.CIEnvironment{
			{Environment: env("Staging"), HasSeam: true, Planner: identity, Deployer: identity},
			{Environment: env("Preview", "pr"), HasSeam: true, Planner: identity, Deployer: identity},
		},
	}
	files, err := cigen.GitHub().Render(req)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "web-stack.yml")
	if err := os.WriteFile(path, files[0].Data, 0o644); err != nil {
		t.Fatal(err)
	}
	lint(t, path)

	w := parseWorkflow(t, files[0].Data)
	install := "Install the TypeScript workspace from schemas/dist/bun.lock"
	names := func(id string) []string {
		var out []string
		for _, s := range w.jobs[id].Steps {
			out = append(out, s.Name)
		}
		return out
	}
	if got, want := names("check"), []string{"Check out", "Install superschematic " + version, "Set up Bun", "Set up Node.js",
		"Install the schemas root's packages", "Build the services", "Check the workflow .github/workflows/web-stack.yml", install, "Build site shop-web"}; !slices.Equal(got, want) {
		t.Errorf("check's steps:\n%q\nwant:\n%q", got, want)
	}
	if s := w.jobs["check"].step("Build site shop-web"); s.WorkingDirectory != "apps/web/shop-web" || s.Run != "bun run bundle" {
		t.Errorf("check builds the site with %+v", s)
	}
	// prepare builds the site for the deploys, after the build and the
	// workspace's install; the deploy builds nothing (D47, amended).
	if got, want := names("prepare"), []string{"Check out", "Install superschematic " + version, "Set up Node.js",
		"Install the schemas root's packages", "Set up Bun", "Build the services", install, "Prepare Staging, Preview",
		"Prepare the documents of Staging, Preview for the destroy", "Upload what prepare made"}; !slices.Equal(got, want) {
		t.Errorf("prepare's steps:\n%q\nwant:\n%q", got, want)
	}
	if got, want := names("deploy-staging"), []string{"Check out", "Install superschematic " + version, "Set up Node.js",
		"Install the schemas root's packages, running none of their scripts", "Download what prepare made", "Sign in to Google Cloud as deployer", "Deploy Staging"}; !slices.Equal(got, want) {
		t.Errorf("deploy-staging's steps:\n%q\nwant:\n%q", got, want)
	}
	for _, id := range []string{"check", "prepare"} {
		if s := w.jobs[id].step("Set up Bun"); s == nil || s.With["bun-version"] != servergen.BunVersion {
			t.Errorf("%s sets up Bun with %+v, want tools.env's %s", id, s, servergen.BunVersion)
		}
	}
	// The npm project's packages install on tools.env's Node in every job,
	// the plan's included, never on whichever release is the current LTS.
	for _, id := range w.order {
		if s := w.jobs[id].step("Set up Node.js"); s == nil || s.With["node-version"] != cigen.NodeVersion {
			t.Errorf("%s sets up Node.js with %+v, want tools.env's %s", id, s, cigen.NodeVersion)
		}
	}
	if !bytes.Contains(files[0].Data, []byte(`node-version: "`+cigen.NodeVersion+`"`)) {
		t.Errorf("the workflow does not quote Node's release %s, which YAML would read as a number:\n%s", cigen.NodeVersion, files[0].Data)
	}
	prepare := w.jobs["prepare"]
	if s := prepare.step(install); s == nil || s.If != "github.event.action != 'closed'" {
		t.Errorf("prepare installs the workspace with %+v", s)
	}
	for _, id := range []string{"plan-staging", "deploy-staging", "preview-preview"} {
		if job := w.jobs[id]; job.step("Set up Bun") != nil || job.step(install) != nil {
			t.Errorf("%s sets up Bun or installs the workspace, though prepare built the site", id)
		}
	}

	unlocated := req
	unlocated.Stack.Sites = nil
	if _, err := cigen.GitHub().Render(unlocated); err == nil || !strings.Contains(err.Error(), "environment Staging deploys site shop-web, whose package the stack does not locate") {
		t.Errorf("a site the stack does not locate: %v", err)
	}
}

// TestBundlesInTheWorkflow: check bundles each TypeScript server some
// environment places on a platform whose artifact is a bundle with
// bundle.ts --check after type-checking it, as a deploy bundles it, and no
// server only on images; the prepare job sets up Bun and installs the
// workspace, since it runs bundle.ts, and no cloud job does (D64; D47,
// amended).
func TestBundlesInTheWorkflow(t *testing.T) {
	identity := &publicregistry.CIIdentity{Kind: stacktest.WorkloadIdentity, Fields: map[string]string{"provider": "projects/1/p", "account": "a@b"}}
	env := func(name string, artifact ir.Artifact, params ...string) *ir.ResolvedEnvironment {
		return &ir.ResolvedEnvironment{Stack: "edge-stack", Environment: name, Target: stacktest.Target, Parameters: params, Deployables: []*ir.ResolvedDeployable{
			{Name: "shop-storefront", Kind: ir.DeployableServer, Language: publicregistry.APILanguageTypeScript, Artifact: artifact},
			{Name: "shop-pricing", Kind: ir.DeployableServer, Language: publicregistry.APILanguageTypeScript, Artifact: ir.ArtifactImage},
		}}
	}
	req := publicregistry.CIRequest{
		Stack: publicregistry.CIStack{
			Name: "edge-stack", Dir: "schemas/services/edge-stack", ServicesRoot: "schemas/services", SchemasRoot: "schemas", OutputRoot: "schemas/dist",
			PackageManager: publicregistry.PackageManagerNPM,
		},
		Options: publicregistry.CIOptions{Branch: "main"},
		Version: version,
		Environments: []publicregistry.CIEnvironment{
			{Environment: env("Dev", ir.ArtifactImage), HasSeam: true, Planner: identity, Deployer: identity},
			{Environment: env("Staging", ir.ArtifactBundle), HasSeam: true, Planner: identity, Deployer: identity},
			{Environment: env("Preview", ir.ArtifactBundle, "pr"), HasSeam: true, Planner: identity, Deployer: identity},
		},
	}
	files, err := cigen.GitHub().Render(req)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "edge-stack.yml")
	if err := os.WriteFile(path, files[0].Data, 0o644); err != nil {
		t.Fatal(err)
	}
	lint(t, path)

	w := parseWorkflow(t, files[0].Data)
	check := w.jobs["check"]
	bundle := "Bundle server shop-storefront for Workers"
	if s := check.step(bundle); s == nil || s.WorkingDirectory != "schemas/dist/server/edge-stack/shop-storefront" || s.Run != "bun bundle.ts --check" {
		t.Errorf("check bundles the storefront with %+v", s)
	}
	if i, j := check.index("Type-check server shop-storefront"), check.index(bundle); i < 0 || j < i {
		t.Errorf("check bundles the storefront at step %d, before it type-checks it at step %d", j, i)
	}
	if check.step("Bundle server shop-pricing for Workers") != nil {
		t.Error("check bundles shop-pricing, which every environment runs from an image")
	}
	// prepare sets up Bun and installs the workspace, since it runs
	// bundle.ts; no cloud job does (D47, amended).
	install := "Install the TypeScript workspace from schemas/dist/bun.lock"
	if job := w.jobs["prepare"]; job.step("Set up Bun") == nil || job.step(install) == nil {
		t.Error("prepare does not set up Bun and install the workspace before it bundles")
	}
	for _, id := range []string{"deploy-dev", "plan-staging", "deploy-staging", "preview-preview"} {
		if job := w.jobs[id]; job.step("Set up Bun") != nil || job.step(install) != nil {
			t.Errorf("%s sets up Bun or installs the workspace, though prepare bundled", id)
		}
	}
}

// TestCloudJobsSignInLast: every cloud job of every golden workflow, the
// gcp ones here and the cloudflare target's, runs no project code: no
// build, no Bun, no package's script, no sidecar document. The prepare job
// ran it with no identity token and no secret (D47, amended), and a cloud
// job's steps are the checkout, superschematic's releases, the package
// managers' set-up, the schemas root's install with no scripts, the
// provisioner's tools, the download of what prepare made, the sign-in,
// and last the stack commands, each with --prepared. No tool it runs comes
// from the Actions cache, which check's and prepare's dependencies can
// write: setup-bun downloads Bun every time, and setup-node restores no
// package manager's cache. Only superschematic's release installs write
// $GITHUB_PATH or $GITHUB_ENV, which persist to the later steps. So no
// step of the job asks for an identity token with the project's code, no
// child finds the credentials file or the environment
// google-github-actions/auth leaves, and only the stack commands read a
// secret (D47, amended; D64).
func TestCloudJobsSignInLast(t *testing.T) {
	goldens, err := filepath.Glob("testdata/golden/*.yml")
	if err != nil || len(goldens) == 0 {
		t.Fatalf("no golden workflows: %v", err)
	}
	cloudflare, err := filepath.Glob("../../../extensions/cloudflare/testdata/golden/ci/*.yml")
	if err != nil || len(cloudflare) == 0 {
		t.Fatalf("no cloudflare golden workflows: %v", err)
	}
	gcp, err := filepath.Glob("../../../extensions/gcp/testdata/golden/ci/*.yml")
	if err != nil || len(gcp) == 0 {
		t.Fatalf("no gcp golden workflows: %v", err)
	}
	// The actions and commands a cloud job may take, none of which runs
	// the project's code.
	actions := []string{"actions/checkout@", "oven-sh/setup-bun@", "actions/setup-node@", "pulumi/actions@", "actions/download-artifact@", "google-github-actions/auth@"}
	trusted := func(s parsedStep) bool {
		switch {
		case s.Uses != "":
			return slices.ContainsFunc(actions, func(a string) bool { return strings.HasPrefix(s.Uses, a) })
		case strings.HasPrefix(s.Name, "Install superschematic"):
			// The release's binaries, by curl, checked against SHA256SUMS.
			return !strings.Contains(s.Run, "bun") && !strings.Contains(s.Run, "npm")
		case s.Run == "bun install --frozen-lockfile --ignore-scripts", s.Run == "npm ci --ignore-scripts":
			return true
		}
		return isStackCommand(s)
	}
	for _, path := range slices.Concat(goldens, cloudflare, gcp) {
		w := parseWorkflow(t, readFile(t, path))
		for _, id := range w.order {
			j := w.jobs[id]
			at := slices.IndexFunc(j.Steps, func(s parsedStep) bool { return strings.HasPrefix(s.Uses, "google-github-actions/auth@") })
			if (at >= 0) != (j.Permissions["id-token"] == "write") {
				t.Errorf("%s: %s signs in at step %d with permissions %v", path, id, at, j.Permissions)
			}
			// A step's env may hold a dispatch's inputs (#673); a cloud
			// job is one that signs in or reads a secret.
			readsSecret := func(s parsedStep) bool {
				return slices.ContainsFunc(slices.Collect(maps.Values(s.Env)), func(v string) bool { return strings.Contains(v, "secrets.") })
			}
			cloud := at >= 0 || slices.ContainsFunc(j.Steps, readsSecret)
			if at >= 0 {
				commands := j.Steps[at+1:]
				if len(commands) == 0 {
					t.Errorf("%s: %s signs in and runs nothing after", path, id)
				}
				for _, s := range commands {
					if !isStackCommand(s) {
						t.Errorf("%s: %s runs %q after it signs in, which only a stack command does", path, id, s.Name)
					}
				}
			}
			if cloud {
				for _, s := range j.Steps {
					if !trusted(s) {
						t.Errorf("%s: %s, a cloud job, runs %q (%s%s), which may run the project's code", path, id, s.Name, s.Uses, s.Run)
					}
				}
				if !slices.ContainsFunc(j.Steps, func(s parsedStep) bool { return strings.HasPrefix(s.Uses, "actions/download-artifact@") }) {
					t.Errorf("%s: %s, a cloud job, does not download what prepare made", path, id)
				}
				if !strings.Contains(string(j.Needs), "prepare") {
					t.Errorf("%s: %s, a cloud job, needs %q, not prepare", path, id, j.Needs)
				}
				for _, s := range j.Steps {
					switch {
					case strings.HasPrefix(s.Uses, "oven-sh/setup-bun@") && s.With["no-cache"] != "true":
						t.Errorf("%s: %s sets up Bun from the Actions cache: %v", path, id, s.With)
					case strings.HasPrefix(s.Uses, "actions/setup-node@") && (s.With["package-manager-cache"] != "false" || s.With["cache"] != ""):
						t.Errorf("%s: %s sets up Node.js with a package manager's cache: %v", path, id, s.With)
					case strings.HasPrefix(s.Uses, "actions/cache"):
						t.Errorf("%s: %s restores the Actions cache", path, id)
					case (strings.Contains(s.Run, "GITHUB_PATH") || strings.Contains(s.Run, "GITHUB_ENV")) && !strings.HasPrefix(s.Name, "Install superschematic"):
						t.Errorf("%s: %s, %s writes the environment of the later steps", path, id, s.Name)
					}
				}
			}
			if id == "prepare" {
				upload := j.Steps[len(j.Steps)-1]
				if !strings.HasPrefix(upload.Uses, "actions/upload-artifact@") || upload.With["retention-days"] != "1" {
					t.Errorf("%s: prepare uploads with %+v, not for a day", path, upload)
				}
			}
			if id == "prepare" && (j.Permissions["id-token"] != "" || len(j.Env) > 0 || slices.ContainsFunc(j.Steps, readsSecret)) {
				t.Errorf("%s: prepare holds an identity token or a secret", path)
			}
			for k, v := range j.Env {
				if strings.Contains(v, "secrets.") {
					t.Errorf("%s: %s gives every step the secret %s", path, id, k)
				}
			}
			for _, s := range j.Steps {
				for k, v := range s.Env {
					if strings.Contains(v, "secrets.") && !isStackCommand(s) {
						t.Errorf("%s: %s, %s reads the secret %s, which only a stack command does", path, id, s.Name, k)
					}
				}
				for k, v := range s.With {
					if strings.Contains(v, "secrets.") {
						t.Errorf("%s: %s, %s hands the secret %s to an action", path, id, s.Name, k)
					}
				}
			}
		}
	}
}

// isStackCommand reports whether s runs one stack command on what the
// prepare job made, and nothing else.
func isStackCommand(s parsedStep) bool {
	return s.Uses == "" && strings.HasPrefix(s.Run, "superschematic stack ") &&
		!strings.ContainsAny(s.Run, ";&|`\n") && !strings.Contains(s.Run, "$(") &&
		strings.Contains(s.Run, ` --prepared "$RUNNER_TEMP/prepared"`)
}

// parsed is a workflow as yaml.v3 reads it, its jobs in order.
type parsed struct {
	name  string
	on    triggers
	order []string
	jobs  map[string]parsedJob
}

type triggers struct {
	PullRequest struct {
		Branches []string `yaml:"branches"`
		Types    []string `yaml:"types"`
	} `yaml:"pull_request"`
	Push struct {
		Branches []string `yaml:"branches"`
	} `yaml:"push"`
}

type parsedJob struct {
	Name        string            `yaml:"name"`
	Needs       needs             `yaml:"needs"`
	If          string            `yaml:"if"`
	Environment string            `yaml:"environment"`
	Permissions map[string]string `yaml:"permissions"`
	Env         map[string]string `yaml:"env"`
	Services    map[string]struct {
		Image string            `yaml:"image"`
		Env   map[string]string `yaml:"env"`
		Ports []string          `yaml:"ports"`
	} `yaml:"services"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress bool   `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Steps []parsedStep `yaml:"steps"`
}

// needs is a job's needs, one job or a list, joined by ", ".
type needs string

func (n *needs) UnmarshalYAML(node *yaml.Node) error {
	var list []string
	if node.Kind == yaml.SequenceNode {
		if err := node.Decode(&list); err != nil {
			return err
		}
	} else {
		list = []string{node.Value}
	}
	*n = needs(strings.Join(list, ", "))
	return nil
}

type parsedStep struct {
	Name             string            `yaml:"name"`
	If               string            `yaml:"if"`
	Uses             string            `yaml:"uses"`
	WorkingDirectory string            `yaml:"working-directory"`
	With             map[string]string `yaml:"with"`
	Env              map[string]string `yaml:"env"`
	Run              string            `yaml:"run"`
}

// index is the position of the step named name, or -1.
func (j parsedJob) index(name string) int {
	for i := range j.Steps {
		if j.Steps[i].Name == name {
			return i
		}
	}
	return -1
}

func (j parsedJob) step(name string) *parsedStep {
	for i := range j.Steps {
		if j.Steps[i].Name == name {
			return &j.Steps[i]
		}
	}
	return nil
}

func parseWorkflow(t *testing.T, data []byte) parsed {
	t.Helper()
	var doc struct {
		Name string    `yaml:"name"`
		On   triggers  `yaml:"on"`
		Jobs yaml.Node `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("the workflow is not YAML: %v\n%s", err, data)
	}
	out := parsed{name: doc.Name, on: doc.On, jobs: map[string]parsedJob{}}
	for i := 0; i+1 < len(doc.Jobs.Content); i += 2 {
		id := doc.Jobs.Content[i].Value
		var j parsedJob
		if err := doc.Jobs.Content[i+1].Decode(&j); err != nil {
			t.Fatalf("job %s: %v", id, err)
		}
		out.order = append(out.order, id)
		out.jobs[id] = j
	}
	return out
}

// TestAPITokenIdentity: a job whose identity is a cloudflare-api-token
// (D64) signs in with no action and asks for no identity token: the env of
// each step that runs a stack command, and of no other step and not the
// job's, reads the token and the state's passphrase from the workflow's
// secrets the identity names, a deploy job's from its GitHub environment,
// a plan's and a preview's from the repository's. A field that is no
// secret's name is refused.
func TestAPITokenIdentity(t *testing.T) {
	identity := func(token, passphrase string) *publicregistry.CIIdentity {
		return &publicregistry.CIIdentity{Kind: "cloudflare-api-token", Fields: map[string]string{"token": token, "passphrase": passphrase}}
	}
	env := func(name string, params ...string) *ir.ResolvedEnvironment {
		return &ir.ResolvedEnvironment{Stack: "edge-stack", Environment: name, Target: "edge", Provisioner: "pulumi", Parameters: params}
	}
	tools := []publicregistry.CLITool{pulumi}
	request := func(envs ...publicregistry.CIEnvironment) publicregistry.CIRequest {
		return publicregistry.CIRequest{
			Stack: publicregistry.CIStack{
				Name: "edge-stack", Dir: "schemas/services/edge-stack", ServicesRoot: "schemas/services",
				SchemasRoot: "schemas", OutputRoot: "schemas/dist",
			},
			Environments: envs,
			Options:      publicregistry.CIOptions{Branch: "main"},
			Version:      version,
		}
	}
	files, err := cigen.GitHub().Render(request(
		publicregistry.CIEnvironment{
			Environment: env("Staging"), HasSeam: true, Tools: tools,
			Planner:  identity("CLOUDFLARE_PLANNER_TOKEN_STAGING", "PULUMI_CONFIG_PASSPHRASE_STAGING"),
			Deployer: identity("CLOUDFLARE_API_TOKEN", "PULUMI_CONFIG_PASSPHRASE"),
		},
		publicregistry.CIEnvironment{
			Environment: env("Preview", "pr"), HasSeam: true, Tools: tools,
			Deployer: identity("CLOUDFLARE_PREVIEW_TOKEN_PREVIEW", "PULUMI_CONFIG_PASSPHRASE_PREVIEW"),
		},
	))
	if err != nil {
		t.Fatal(err)
	}
	w := parseWorkflow(t, files[0].Data)
	if want := []string{"check", "prepare", "plan-staging", "preview-preview", "deploy-staging"}; !slices.Equal(w.order, want) {
		t.Fatalf("jobs = %v, want %v", w.order, want)
	}
	for id, want := range map[string]struct {
		secrets  [2]string
		commands []string
	}{
		"plan-staging":    {[2]string{"CLOUDFLARE_PLANNER_TOKEN_STAGING", "PULUMI_CONFIG_PASSPHRASE_STAGING"}, []string{"Plan Staging"}},
		"preview-preview": {[2]string{"CLOUDFLARE_PREVIEW_TOKEN_PREVIEW", "PULUMI_CONFIG_PASSPHRASE_PREVIEW"}, []string{"Deploy Preview for the pull request", "Destroy Preview for the pull request"}},
		"deploy-staging":  {[2]string{"CLOUDFLARE_API_TOKEN", "PULUMI_CONFIG_PASSPHRASE"}, []string{"Deploy Staging"}},
	} {
		j := w.jobs[id]
		if j.Env != nil {
			t.Errorf("%s: the job's env is %v, which every step would see", id, j.Env)
		}
		var withEnv []string
		for _, s := range j.Steps {
			if s.Env == nil {
				continue
			}
			withEnv = append(withEnv, s.Name)
			if got := s.Env; len(got) != 2 || got["CLOUDFLARE_API_TOKEN"] != "${{ secrets."+want.secrets[0]+" }}" || got["PULUMI_CONFIG_PASSPHRASE"] != "${{ secrets."+want.secrets[1]+" }}" {
				t.Errorf("%s, %s: env %v, want the secrets %v", id, s.Name, got, want.secrets)
			}
			if !strings.HasPrefix(s.Run, "superschematic stack ") {
				t.Errorf("%s, %s: a step that runs %q reads the secrets", id, s.Name, s.Run)
			}
		}
		if !slices.Equal(withEnv, want.commands) {
			t.Errorf("%s: the steps that read the secrets are %v, want %v", id, withEnv, want.commands)
		}
		if j.Permissions != nil {
			t.Errorf("%s asks for permissions %v; the token needs no identity token", id, j.Permissions)
		}
		for _, s := range j.Steps {
			if strings.HasPrefix(s.Name, "Sign in") {
				t.Errorf("%s has a sign-in step %q", id, s.Name)
			}
		}
	}
	if w.jobs["deploy-staging"].Environment != "Staging" {
		t.Errorf("deploy-staging runs in GitHub environment %q, whose secrets it reads", w.jobs["deploy-staging"].Environment)
	}
	if w.jobs["check"].Env != nil {
		t.Errorf("check has env %v", w.jobs["check"].Env)
	}

	_, err = cigen.GitHub().Render(request(publicregistry.CIEnvironment{
		Environment: env("Staging"), HasSeam: true, Tools: tools,
		Planner:  identity("CLOUDFLARE_PLANNER_TOKEN_STAGING", "PASS }} ${{ github.token"),
		Deployer: identity("CLOUDFLARE_API_TOKEN", "PULUMI_CONFIG_PASSPHRASE"),
	}))
	if err == nil || !strings.Contains(err.Error(), "the name of a GitHub Actions secret") {
		t.Errorf("a passphrase field that is no secret's name: %v", err)
	}
}

// TestTheWorkflowStepRefusesAMissingOrStaleWorkflow runs check's workflow
// freshness step in a repository: an untracked workflow fails; a committed
// copy that matches the build output passes; one the build changed fails
// with the git diff; a missing or differing build output copy fails
// (catching removed outputs.ci.github or a moved outputs.ci.github.install);
// a custom outputs.ci.github.install checks that path; and an extension CLI
// names its own binary in the fix.
func TestTheWorkflowStepRefusesAMissingOrStaleWorkflow(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}

	type harness struct {
		repo string
		run  func() (string, error)
		git  func(args ...string)
	}
	setup := func(t *testing.T, script string) harness {
		t.Helper()
		dir := t.TempDir()
		gitIn := func(args ...string) {
			t.Helper()
			cmd := exec.Command(git, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
			}
		}
		gitIn("init", "--quiet")
		return harness{
			repo: dir,
			git:  gitIn,
			run: func() (string, error) {
				cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				return string(out), err
			},
		}
	}
	write := func(t *testing.T, root, rel string, data []byte) string {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("default install dir", func(t *testing.T) {
		files, err := cigen.GitHub().Render(storefrontRequest())
		if err != nil {
			t.Fatal(err)
		}
		const (
			installed = ".github/workflows/storefront-stack.yml"
			generated = "schemas/dist/ci/storefront-stack/github/storefront-stack.yml"
		)
		s := parseWorkflow(t, files[0].Data).jobs["check"].step("Check the workflow " + installed)
		if s == nil || s.WorkingDirectory != "" {
			t.Fatalf("workflow check step = %+v", s)
		}
		h := setup(t, s.Run)
		installedPath := write(t, h.repo, installed, files[0].Data)
		generatedPath := write(t, h.repo, generated, files[0].Data)

		// Untracked workflow.
		out, err := h.run()
		if want := "::error file=" + installed + "::" + installed + " is not committed; build every service (superschematic build-all schemas/services), which writes " + installed + ", and commit it"; err == nil || !strings.Contains(out, want) {
			t.Errorf("an untracked workflow: %v\n%s", err, out)
		}

		// Committed workflow matching the generated copy.
		h.git("add", installed)
		h.git("commit", "--quiet", "-m", "workflow")
		if out, err := h.run(); err != nil {
			t.Errorf("a committed workflow matching the build output: %v\n%s", err, out)
		}

		// Modified workflow (git diff mismatch, as when build-all overwrites a stale workflow).
		modified := append(slices.Clone(files[0].Data), []byte("# stale diff\n")...)
		if err := os.WriteFile(installedPath, modified, 0o644); err != nil {
			t.Fatal(err)
		}
		out, err = h.run()
		if want := "::error file=" + installed + "::" + installed + " does not match what the build wrote; build every service (superschematic build-all schemas/services), which writes " + installed + ", and commit it"; err == nil || !strings.Contains(out, want) || !strings.Contains(out, "+# stale diff") {
			t.Errorf("a modified workflow: %v\n%s", err, out)
		}

		// Restore installed so git diff is clean, then remove the generated copy.
		h.git("checkout", "--", installed)
		if err := os.Remove(generatedPath); err != nil {
			t.Fatal(err)
		}
		out, err = h.run()
		if want := "::error file=" + installed + "::the build did not write " + generated; err == nil || !strings.Contains(out, want) {
			t.Errorf("a missing generated copy: %v\n%s", err, out)
		}

		// Differing generated copy (as when outputs.ci.github.install moved).
		if err := os.WriteFile(generatedPath, append(slices.Clone(files[0].Data), []byte("# moved install\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err = h.run()
		if want := "::error file=" + installed + "::" + installed + " does not match " + generated; err == nil || !strings.Contains(out, want) || !strings.Contains(out, "+# moved install") {
			t.Errorf("a differing generated copy: %v\n%s", err, out)
		}
	})

	t.Run("custom install dir", func(t *testing.T) {
		req := storefrontRequest()
		req.Options.Install = "ci/workflows"
		files, err := cigen.GitHub().Render(req)
		if err != nil {
			t.Fatal(err)
		}
		wfPath := filepath.Join(t.TempDir(), "storefront-stack.yml")
		if err := os.WriteFile(wfPath, files[0].Data, 0o644); err != nil {
			t.Fatal(err)
		}
		lint(t, wfPath)

		const (
			installed = "ci/workflows/storefront-stack.yml"
			generated = "schemas/dist/ci/storefront-stack/github/storefront-stack.yml"
		)
		s := parseWorkflow(t, files[0].Data).jobs["check"].step("Check the workflow " + installed)
		if s == nil {
			t.Fatalf("check has no step for custom install path %s", installed)
		}
		h := setup(t, s.Run)
		installedPath := write(t, h.repo, installed, files[0].Data)
		write(t, h.repo, generated, files[0].Data)

		out, err := h.run()
		if want := "::error file=" + installed + "::" + installed + " is not committed"; err == nil || !strings.Contains(out, want) {
			t.Errorf("untracked custom install workflow: %v\n%s", err, out)
		}
		h.git("add", installed)
		h.git("commit", "--quiet", "-m", "workflow")
		if out, err := h.run(); err != nil {
			t.Errorf("clean custom install workflow: %v\n%s", err, out)
		}
		if err := os.WriteFile(installedPath, append(slices.Clone(files[0].Data), []byte("# drift\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err = h.run()
		if want := "::error file=" + installed + "::" + installed + " does not match what the build wrote"; err == nil || !strings.Contains(out, want) {
			t.Errorf("modified custom install workflow: %v\n%s", err, out)
		}
	})

	t.Run("extension CLI", func(t *testing.T) {
		files, err := cigen.GitHub().Render(appRequest("topcoat"))
		if err != nil {
			t.Fatal(err)
		}
		const (
			installed = ".github/workflows/stock-stack.yml"
			generated = "schemas/dist/ci/stock-stack/github/stock-stack.yml"
		)
		s := parseWorkflow(t, files[0].Data).jobs["check"].step("Check the workflow " + installed)
		if s == nil {
			t.Fatalf("check has no workflow freshness step")
		}
		if strings.Contains(s.Run, "(superschematic build-all") {
			t.Errorf("workflow check step hardcodes superschematic instead of superschematic-topcoat:\n%s", s.Run)
		}
		h := setup(t, s.Run)
		write(t, h.repo, installed, files[0].Data)
		write(t, h.repo, generated, files[0].Data)

		out, err := h.run()
		if want := "(superschematic-topcoat build-all schemas/services)"; err == nil || !strings.Contains(out, want) {
			t.Errorf("extension CLI untracked workflow: %v\n%s", err, out)
		}
		h.git("add", installed)
		h.git("commit", "--quiet", "-m", "workflow")
		if out, err := h.run(); err != nil {
			t.Errorf("extension CLI clean workflow: %v\n%s", err, out)
		}
	})
}

// TestQueryVerifyInCheck: a stack whose DB services declare queries installs
// superschematic-migrate in check, attaches a Postgres (or pgvector) service
// container only when a query runs on Postgres, and verifies each DB service's
// queries and queries.lock freshness (issue #665).
func TestQueryVerifyInCheck(t *testing.T) {
	t.Run("postgres queries", func(t *testing.T) {
		req := storefrontRequest()
		req.Stack.QueryServices = []publicregistry.CIQueryService{
			{Name: "ledger-db", Dir: "schemas/services/ledger-db", Postgres: true},
		}
		files, err := cigen.GitHub().Render(req)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "storefront-stack.yml")
		if err := os.WriteFile(path, files[0].Data, 0o644); err != nil {
			t.Fatal(err)
		}
		lint(t, path)

		check := parseWorkflow(t, files[0].Data).jobs["check"]
		pg, ok := check.Services["postgres"]
		if !ok || pg.Image != "postgres:16-alpine" {
			t.Fatalf("check.services.postgres = %+v (present=%v), want postgres:16-alpine", pg, ok)
		}
		if s := check.step("Install superschematic-migrate " + version); s == nil || !strings.Contains(s.Run, "superschematic-migrate") {
			t.Fatalf("check lacks superschematic-migrate install step: %+v", check.Steps)
		}
		v := check.step("Verify queries of ledger-db")
		if v == nil {
			t.Fatalf("check lacks Verify queries of ledger-db step")
		}
		if !strings.Contains(v.Env["SUPERSCHEMATIC_QUERIES_DATABASE_URL"], "postgres://postgres:postgres@localhost:5432/postgres") {
			t.Errorf("verify env = %+v", v.Env)
		}
		if !strings.Contains(v.Run, "superschematic queries verify schemas/services/ledger-db") ||
			!strings.Contains(v.Run, "git diff --exit-code -- schemas/services/ledger-db/queries.lock") {
			t.Errorf("verify run = %s", v.Run)
		}
	})

	t.Run("pgvector queries", func(t *testing.T) {
		req := storefrontRequest()
		req.Stack.QueryServices = []publicregistry.CIQueryService{
			{Name: "search-db", Dir: "schemas/services/search-db", Postgres: true, NeedsVectors: true},
		}
		files, err := cigen.GitHub().Render(req)
		if err != nil {
			t.Fatal(err)
		}
		check := parseWorkflow(t, files[0].Data).jobs["check"]
		if pg := check.Services["postgres"]; !strings.HasPrefix(pg.Image, "pgvector/pgvector:") {
			t.Fatalf("pgvector image = %q, want pgvector/pgvector:*", pg.Image)
		}
	})

	t.Run("sqlite-only queries", func(t *testing.T) {
		req := storefrontRequest()
		req.Stack.QueryServices = []publicregistry.CIQueryService{
			{Name: "local-db", Dir: "schemas/services/local-db", SQLite: true},
		}
		files, err := cigen.GitHub().Render(req)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "storefront-stack.yml")
		if err := os.WriteFile(path, files[0].Data, 0o644); err != nil {
			t.Fatal(err)
		}
		lint(t, path)

		check := parseWorkflow(t, files[0].Data).jobs["check"]
		if len(check.Services) != 0 {
			t.Fatalf("sqlite-only queries unexpectedly attached services: %+v", check.Services)
		}
		if check.step("Install superschematic-migrate "+version) == nil {
			t.Fatal("sqlite-only check lacks superschematic-migrate install step")
		}
		v := check.step("Verify queries of local-db")
		if v == nil || len(v.Env) != 0 || !strings.Contains(v.Run, "superschematic queries verify schemas/services/local-db") {
			t.Fatalf("sqlite-only verify step = %+v", v)
		}
	})
}
