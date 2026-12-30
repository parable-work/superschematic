package cigen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/queryverify"
	"github.com/parable-work/superschematic/internal/release"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// GitHubRenderer is the name of the core's CI renderer, GitHub Actions,
// and GitHubDir the directory GitHub reads a repository's workflows from.
const (
	GitHubRenderer = "github"
	GitHubDir      = ".github/workflows"
)

// GitHub is the core's CI renderer: one GitHub Actions workflow per stack,
// `<stack>.yml` (docs/stack-model.md, section 11.3, D47).
func GitHub() registry.CIRendererSpec {
	return registry.CIRendererSpec{Name: GitHubRenderer, Dir: GitHubDir, Render: renderGitHub, RenderTasks: renderGitHubTasks}
}

// action is a GitHub action pinned by commit, with the release the commit
// is, as this repository's own workflows pin theirs.
type action struct {
	repo, commit, release string
}

func (a action) String() string { return a.repo + "@" + a.commit + " # " + a.release }

// The actions the workflow uses. Every one but google-github-actions/auth
// is at the commit .github/workflows/ci.yml pins, which a test holds them
// to.
var (
	actionCheckout   = action{"actions/checkout", "3d3c42e5aac5ba805825da76410c181273ba90b1", "v7.0.1"}
	actionSetupGo    = action{"actions/setup-go", "b7ad1dad31e06c5925ef5d2fc7ad053ef454303e", "v7.0.0"}
	actionSetupBun   = action{"oven-sh/setup-bun", "0c5077e51419868618aeaa5fe8019c62421857d6", "v2.2.0"}
	actionSetupNode  = action{"actions/setup-node", "820762786026740c76f36085b0efc47a31fe5020", "v7.0.0"}
	actionPulumi     = action{"pulumi/actions", "8e5e406f4007fca908480587cb9893c07090f58d", "v7.0.0"}
	actionGoogleAuth = action{"google-github-actions/auth", "7c6bc770dae815cd3e89ee6cdf493a5fab2cc093", "v3.0.0"}
	actionUpload     = action{"actions/upload-artifact", "043fb46d1a93c77aae656e7c1c64a875d1fc6a0a", "v7.0.1"}
	actionDownload   = action{"actions/download-artifact", "3e5f45b2cfb9172054b4087a40e8e0b5a5461e7c", "v8.0.1"}
	// The two halves of actions/cache, which a Tasks workflow that reuses
	// a pass looks one up with and keeps one with.
	actionCacheRestore = action{"actions/cache/restore", "55cc8345863c7cc4c66a329aec7e433d2d1c52a9", "v6.1.0"}
	actionCacheSave    = action{"actions/cache/save", "55cc8345863c7cc4c66a329aec7e433d2d1c52a9", "v6.1.0"}
)

// preparedArtifact names the artifact the prepare job uploads and every
// cloud job downloads: the directory `stack prepare` wrote (D47,
// amended), in the runner's temporary directory, preparedDir.
const (
	preparedArtifact = "prepared"
	preparedDir      = "${{ runner.temp }}/prepared"
	preparedFlag     = `--prepared "$RUNNER_TEMP/prepared"`
)

// gcpWorkloadIdentity is the identity kind of gcp's CI seam: Workload
// Identity Federation through the provider bootstrap creates, as the
// role's service account. google-github-actions/auth signs in with it and
// writes a credentials file, which gives superschematic and Pulumi
// application default credentials, and exports its path and the project
// to every later step of the job: so the job signs in after its installs
// and builds, which run the pull request's lockfile and scripts, and
// right before its stack commands (cloudSetup). It runs no project code:
// the prepare job ran it, with no identity token (D47, amended).
const gcpWorkloadIdentity = "gcp-workload-identity"

// cloudflareAPIToken is the identity kind of the cloudflare target's CI
// seam (D64): a long-lived account token and the state's passphrase, each
// a secret of the workflow, whose names its fields `token` and
// `passphrase` give. No action signs in with it: the env of each step that
// runs a stack command reads both secrets, CLOUDFLARE_API_TOKEN for the
// provider and the state store, and PULUMI_CONFIG_PASSPHRASE for the
// state's secrets, and no other step sees them: not the install of a
// pull request's lockfile, whose packages' scripts run with the step's
// environment.
const cloudflareAPIToken = "cloudflare-api-token"

// secretName is a GitHub Actions secret's name: letters, digits and
// underscores, not beginning with a digit.
var secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// pulumiTool is the pulumi provisioner's CLI, which pulumi/actions
// installs.
const pulumiTool = "pulumi"

// runnerPlatform is the platform of the runner every job runs on,
// ubuntu-latest, by the name the release's assets carry.
const runnerPlatform = "linux-x64"

// The expressions the jobs' conditions are made of.
const (
	onPullRequest  = "github.event_name == 'pull_request'"
	notClosed      = "github.event.action != 'closed'"
	closed         = "github.event.action == 'closed'"
	sameRepository = "github.event.pull_request.head.repo.full_name == github.repository"
	prNumber       = "${{ github.event.pull_request.number }}"
)

// renderGitHub writes the stack's workflow.
func renderGitHub(req registry.CIRequest) ([]registry.CIFile, error) {
	g := github{req: req, branch: req.Options.Branch}
	if g.branch == "" {
		g.branch = registry.DefaultCIBranch
	}
	var err error
	if g.cli, g.why, err = cliOf(req); err != nil {
		return nil, err
	}
	queue, err := g.renderQueue()
	if err != nil {
		return nil, err
	}
	g.queue = queue != nil
	data, err := g.render()
	if err != nil {
		return nil, err
	}
	files := []registry.CIFile{{Path: GitHubWorkflow(req.Stack.Name), Data: data}}
	if queue != nil {
		files = append(files, registry.CIFile{Path: GitHubQueueWorkflow(req.Stack.Name), Data: queue})
	}
	return files, nil
}

// GitHubWorkflow is the file name of stack's workflow in its install
// directory. A gcp bootstrap admits a pull request's run as the planner
// only from this workflow (D69, #646).
func GitHubWorkflow(stack string) string { return stack + ".yml" }

type github struct {
	req    registry.CIRequest
	branch string
	// cli is the superschematic binary every job installs and runs, and
	// why is the header's sentence that says why, when it is not
	// superschematic (cliOf).
	cli, why string
	// queue is whether the stack has a queue workflow (renderQueue), which
	// check holds current beside the stack's.
	queue bool
}

// installDir is the directory, relative to the repository root, the
// workflow is installed into: outputs.ci.github.install, or GitHubDir
// when unset.
func (g github) installDir() string {
	if g.req.Options.Install != "" {
		return g.req.Options.Install
	}
	return GitHubDir
}

// coreCLI is the binary a release ships: the core with the official
// extensions linked.
const coreCLI = release.CLI

// cliOf is the binary the workflow installs and runs, and why when it is
// not superschematic: superschematic, unless an app needs an extension its
// build needs (D78), which the released superschematic does not link, and
// whose build superschematic refuses. The apps are the stack's and those of
// the services root's other stacks (RootApps): every job builds the whole
// root. The binary that links an extension e is superschematic-e, as the
// refusal says: the official extensions superschematic links, with e
// beside them, so it builds every service the released binary does. The
// release ships one for each of release.ExtensionCLIs, and the workflow
// installs it in every job as it installs superschematic. An extension the
// release ships no binary of, and apps that need two extensions between
// them, which no one binary links, are refused: the workflow's build
// would refuse the root on every run.
func cliOf(req registry.CIRequest) (string, string, error) {
	needs := map[string][]string{}
	need := func(app string, exts []string) {
		for _, ext := range exts {
			if !slices.Contains(needs[ext], app) {
				needs[ext] = append(needs[ext], app)
			}
		}
	}
	for _, env := range req.Environments {
		for _, d := range env.Environment.Deployables {
			if d.Kind == ir.DeployableApp && d.App != nil {
				need(fmt.Sprintf("app %s of %s", d.App.Name, d.App.API), d.App.Extensions)
			}
		}
	}
	for _, a := range req.RootApps {
		need(fmt.Sprintf("app %s of %s in stack %s", a.App.Name, a.App.API, a.Stack), a.App.Extensions)
	}
	switch exts := slices.Sorted(maps.Keys(needs)); len(exts) {
	case 0:
		return coreCLI, "", nil
	case 1:
		if !slices.Contains(release.ExtensionCLIs, exts[0]) {
			return "", "", fmt.Errorf("stack %s: %s needs the %s extension, and superschematic's release ships no binary that links it, so the workflow's build would refuse the services root; build the stack's CI yourself with a binary that links it", req.Stack.Name, strings.Join(needs[exts[0]], " and "), exts[0])
		}
		cli := release.ExtensionCLI(exts[0])
		return cli, fmt.Sprintf("Every job runs %s, the release's superschematic with the %s extension linked too: its build of the services root builds %s, which needs it.", cli, exts[0], strings.Join(needs[exts[0]], " and ")), nil
	default:
		var named []string
		for _, ext := range exts {
			named = append(named, fmt.Sprintf("%s needs %s", strings.Join(needs[ext], " and "), ext))
		}
		return "", "", fmt.Errorf("stack %s: %s; one binary builds the services root in CI, and no superschematic-<extension> links more than one extension: give the apps one extension between them", req.Stack.Name, strings.Join(named, ", "))
	}
}

// job is one job of the workflow.
type job struct {
	id, name    string
	needs       string
	cond        string
	environment string
	// cloud jobs sign in with an identity token they ask GitHub for.
	cloud       bool
	concurrency string
	services    []jobService
	steps       []step
}

// jobService is a service container attached to a GitHub Actions job (e.g.
// Postgres for `superschematic queries verify`).
type jobService struct {
	id      string
	image   string
	env     [][2]string
	ports   []string
	options string
}

// signedIn is how a cloud job signs in: a step, which may ask GitHub for
// an identity token, or environment variables that each step running a
// stack command reads from the workflow's secrets (D64).
type signedIn struct {
	step    *step
	idToken bool
	env     [][2]string
}

// step is one step of a job.
type step struct {
	name string
	// id names the step for a job's outputs, and shell is the shell its
	// run starts in when it is not the job's.
	id, shell string
	cond      string
	uses      *action
	dir       string
	with      [][2]string
	// env is the step's environment variables, in order: what a stack
	// command signs in with when the identity is a secret (D64).
	env [][2]string
	run string
}

func (g github) render() ([]byte, error) {
	st := g.req.Stack
	var notes []string
	var plans, previews, deploys []job
	var prepared []string
	previous := "check"
	for _, env := range g.req.Environments {
		e := env.Environment
		switch {
		case e.Target == local.Target:
			notes = append(notes, fmt.Sprintf("%s is on the %s target: %s stack dev runs it.", e.Environment, local.Target, g.cli))
			continue
		case e.IsBinary():
			notes = append(notes, fmt.Sprintf("%s is on the %s target, which builds one binary and rolls nothing out (D116): %s stack build %s builds it, and check holds its recorded plans and compiles its crate.", e.Environment, e.Target, g.cli, e.Environment))
			continue
		case len(e.Parameters) > 1:
			notes = append(notes, fmt.Sprintf("%s takes %d parameters (%s): CI deploys a member of an environment with one.", e.Environment, len(e.Parameters), strings.Join(e.Parameters, ", ")))
			continue
		case !env.HasSeam:
			notes = append(notes, fmt.Sprintf("%s is on the %s target, which gives a CI job no way to sign in.", e.Environment, e.Target))
			continue
		}
		roles := []registry.CIRole{registry.CIPlanner, registry.CIDeployer}
		if len(e.Parameters) == 1 {
			roles = roles[1:]
		}
		var missing []string
		for _, role := range roles {
			if env.Identity(role) == nil {
				missing = append(missing, string(role))
			}
		}
		if len(missing) > 0 {
			notes = append(notes, fmt.Sprintf("%s has no CI identity for %s yet: run %s stack bootstrap %s --stack %s, which records it, and build again.",
				e.Environment, strings.Join(missing, " or "), g.cli, e.Environment, st.Dir))
			continue
		}
		prepared = append(prepared, e.Environment)
		if len(e.Parameters) == 1 {
			j, err := g.preview(env)
			if err != nil {
				return nil, err
			}
			previews = append(previews, j)
			continue
		}
		plan, err := g.plan(env)
		if err != nil {
			return nil, err
		}
		plans = append(plans, plan)
		deploy, err := g.deploy(env, previous)
		if err != nil {
			return nil, err
		}
		deploys = append(deploys, deploy)
		previous = deploy.id
	}
	for _, env := range g.req.Environments {
		for _, d := range env.Environment.Deployables {
			if _, ok := st.Sites[d.Name]; d.Kind == ir.DeployableSite && !ok {
				return nil, fmt.Errorf("environment %s deploys site %s, whose package the stack does not locate", env.Environment.Environment, d.Name)
			}
		}
	}
	jobs := []job{g.check()}
	if len(prepared) > 0 {
		jobs = append(jobs, g.prepare(prepared, len(previews) > 0))
	}
	jobs = append(jobs, plans...)
	jobs = append(jobs, previews...)
	jobs = append(jobs, deploys...)
	seen := map[string]string{}
	for _, j := range jobs {
		if other, dup := seen[j.id]; dup {
			return nil, fmt.Errorf("jobs %q and %q both take the id %s; rename an environment", other, j.name, j.id)
		}
		seen[j.id] = j.name
	}

	w := &yamlWriter{}
	g.header(w, notes)
	w.line(0, "name: "+scalar(st.Name))
	w.blank()
	w.line(0, "on:")
	w.line(1, "pull_request:")
	w.line(2, "branches: ["+scalar(g.branch)+"]")
	w.line(2, "types: [opened, synchronize, reopened, closed]")
	w.line(1, "push:")
	w.line(2, "branches: ["+scalar(g.branch)+"]")
	w.line(1, "workflow_dispatch:")
	w.blank()
	w.line(0, "permissions:")
	w.line(1, "contents: read")
	w.blank()
	w.line(0, "jobs:")
	for i, j := range jobs {
		if i > 0 {
			w.blank()
		}
		j.write(w)
	}
	return w.bytes(), nil
}

// header writes the comment that opens the workflow.
func (g github) header(w *yamlWriter, notes []string) {
	st := g.req.Stack
	by := "superschematic " + g.req.Version
	if g.req.Version == "" {
		by = "superschematic (a checkout build, no release)"
	}
	w.line(0, fmt.Sprintf("# Code generated by %s from stack %s. DO NOT EDIT.", by, st.Name))
	w.line(0, "#")
	w.comment(0, fmt.Sprintf("The stack's service is %s. Change it and build it again with %s build, which writes this file.", st.Dir, g.cli))
	w.line(0, "#")
	if g.why != "" {
		w.comment(0, g.why)
		w.line(0, "#")
	}
	w.comment(0, fmt.Sprintf("On a pull request to %[1]s, check builds the stack and compiles its servers, jobs and workers with no credentials; each plan job plans a cloud environment as its planner account, and each preview job deploys a member of an environment with one parameter for the pull request, and destroys it when the pull request closes. A pull request from a fork runs check alone. On a push to %[1]s, each deploy job deploys a cloud environment in the order the stack declares them, in the GitHub environment of its name, whose required reviewers approve it.", g.branch))
	w.line(0, "#")
	w.comment(0, "The prepare job runs, with no credentials, all the project code the cloud jobs need: the build, the installs, the sites' and bundles' builds and the sidecar documents (superschematic stack prepare). A cloud job takes what it made: it runs no build, no package's script and no sidecar document, and its only package manager run, the schemas root's install with --ignore-scripts, which the loader reads the types of, is on a Bun or Node.js downloaded from its release, never restored from a cache another job could write.")
	if len(notes) > 0 {
		w.line(0, "#")
		w.line(0, "# Environments with no job:")
		for _, note := range notes {
			w.item(0, note)
		}
	}
	w.blank()
}

// check is the job that builds the stack, checks that the committed
// workflow matches what the build wrote (D47), fails on a warning the
// project has not accepted, and compiles its servers, jobs and workers,
// with no credentials: levels 1 to 3 of section 10. Each Go
// server, job and worker's module compiles, against the release's static
// archives; for the TypeScript ones and the sites it
// installs the output root's Bun workspace from the lockfile the project
// commits, which fails when the lockfile is missing or does not match the
// packages the build wrote, type-checks each TypeScript server's, job's
// and worker's package and the implementation each imports (D51,
// amended; D52, D53), bundles each one some environment places on Workers
// with its bundle.ts --check, as `stack deploy` bundles it (D64), and
// builds each site with its build script, as `stack deploy` does, so a
// site that does not build fails the pull request (D55). For the Rust
// ones it
// sets up the Rust release tools.env pins before the build, which brings
// the output root's Cargo lockfile up to date with it, refuses a lockfile
// git does not track or the build changed, and checks each one's crate,
// with the implementation it depends on, frozen to the lockfile (D57,
// D65). For a Go or TypeScript one over a database whose tables' fields
// are behaviors, in a checkout of the behaviors' core (D103), it stages
// the core's static archive before the Go compiles, unless it installed a
// release's archives, which hold it, and builds the checkout's
// @superschematic/rules before it installs the workspace. For a
// TypeScript one over a database that gives a Formulas field its source
// (#1314), it builds the @superschematic/formulas the naming file places,
// the evaluator the entrypoint settles such a field with, before that
// install too.
func (g github) check() job {
	st := g.req.Stack
	goModules := g.deployables(registry.APILanguageGo)
	tsPackages := g.deployables(registry.APILanguageTypeScript)
	rustCrates := g.deployables(registry.APILanguageRust)
	sites := slices.Sorted(maps.Keys(st.Sites))
	workspace := len(tsPackages) > 0 || len(sites) > 0
	steps := append([]step{g.checkout()}, g.install())
	var services []jobService
	if len(st.QueryServices) > 0 {
		steps = append(steps, g.installMigrate())
		needsPG, needsVec := false, false
		for _, qs := range st.QueryServices {
			if qs.Postgres {
				needsPG = true
				if qs.NeedsVectors {
					needsVec = true
				}
			}
		}
		if needsPG {
			image := local.DefaultPostgresImage
			if needsVec {
				image = local.DefaultVectorPostgresImage
			}
			services = append(services, jobService{
				id:    "postgres",
				image: image,
				env: [][2]string{
					{"POSTGRES_USER", "postgres"},
					{"POSTGRES_PASSWORD", "postgres"},
					{"POSTGRES_DB", "postgres"},
				},
				ports:   []string{"5432:5432"},
				options: "--health-cmd pg_isready --health-interval 10s --health-timeout 5s --health-retries 5",
			})
		}
	}
	if len(goModules) > 0 && g.req.Version != "" {
		steps = append(steps, g.archives())
	}
	if len(goModules) > 0 {
		steps = append(steps, step{
			name: "Set up Go",
			uses: &actionSetupGo,
			with: [][2]string{{"go-version", servergen.GoVersion}, {"cache", "false"}},
		})
	}
	rulesGo := g.req.Version == "" && linksRules(goModules, st.RulesGo)
	rulesTypeScript := linksRules(tsPackages, st.RulesTypeScript)
	formulasTypeScript := linksRules(tsPackages, st.FormulasTypeScript)
	binaries := g.binaries()
	craneliftRust := (len(rustCrates) > 0 || len(binaries) > 0) && g.req.Options.RustCodegen == registry.CIRustCodegenCranelift
	if len(rustCrates) > 0 || rulesGo || rulesTypeScript {
		if craneliftRust {
			steps = append(steps, setupRustCranelift())
		} else {
			steps = append(steps, setupRust())
		}
	}
	packages := g.packages()
	if workspace && st.PackageManager != registry.PackageManagerBun {
		packages = append([]step{setupBun()}, packages...)
	}
	steps = append(steps, packages...)
	steps = append(steps, g.build(), g.checkWarnings(), g.workflowCurrent(GitHubWorkflow(st.Name)))
	if g.queue {
		steps = append(steps, g.workflowCurrent(GitHubQueueWorkflow(st.Name)))
	}
	for _, qs := range st.QueryServices {
		steps = append(steps, g.verifyQueries(qs))
	}
	if rulesGo {
		steps = append(steps, rulesArchive(st.RulesCheckout))
	}
	for _, m := range goModules {
		steps = append(steps, step{
			name: "Compile " + string(m.kind) + " " + m.name,
			dir:  path.Join(st.OutputRoot, "server", st.Name, m.name),
			run:  goBuild,
		})
	}
	if rulesTypeScript {
		steps = append(steps, rulesTypeScriptPackage(st.RulesCheckout))
	}
	if formulasTypeScript {
		steps = append(steps, formulasTypeScriptPackage(st.FormulasPackage))
	}
	if workspace {
		steps = append(steps, g.typeScriptWorkspace())
	}
	if len(tsPackages) > 0 {
		for _, p := range tsPackages {
			steps = append(steps, step{
				name: "Type-check " + string(p.kind) + " " + p.name,
				dir:  path.Join(st.OutputRoot, "server", st.Name, p.name),
				run:  typeCheck,
			})
		}
		for _, p := range g.bundled() {
			steps = append(steps, step{
				name: "Bundle " + string(p.kind) + " " + p.name + " for Workers",
				dir:  path.Join(st.OutputRoot, "server", st.Name, p.name),
				run:  bundleCheck,
			})
		}
		for _, service := range slices.Sorted(maps.Keys(st.TypeScriptImplementations)) {
			steps = append(steps, step{
				name: "Type-check the implementation of " + service,
				dir:  st.TypeScriptImplementations[service],
				run:  typeCheck,
			})
		}
	}
	if len(rustCrates) > 0 {
		steps = append(steps, g.rustLockfile())
		for _, c := range rustCrates {
			steps = append(steps, g.rustCheckStep(
				"Compile "+string(c.kind)+" "+c.name,
				path.Join(st.OutputRoot, "server", st.Name, c.name),
			))
		}
	}
	// An environment that builds as one binary (D116): the plans its
	// releases recorded are committed and as they were recorded, and its
	// crate compiles, frozen to the lockfile, with nothing carried.
	for _, environment := range binaries {
		steps = append(steps, g.recordedPlans(environment), g.rustCheckStep(
			"Compile the binary of "+environment,
			path.Join(st.OutputRoot, servergen.EmbeddedRoot, st.Name, environment),
		))
	}
	for _, site := range sites {
		steps = append(steps, step{
			name: "Build site " + site,
			dir:  st.Sites[site].Dir,
			run:  "bun run " + st.Sites[site].Build,
		})
	}
	return job{id: "check", name: "check", cond: notClosed, services: services, steps: steps}
}

// ciQueriesPostgresURL is the connection string of the check job's Postgres
// service container, used by `superschematic queries verify`.
const ciQueriesPostgresURL = "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable"

// verifyQueries verifies a DB service's declared queries against Postgres
// and/or SQLite and fails if queries.lock is missing or drifted.
func (g github) verifyQueries(qs registry.CIQueryService) step {
	lock := path.Join(qs.Dir, queryverify.LockFile)
	qDir := shellWord(qs.Dir)
	qLock := shellWord(lock)
	cmd := g.cli + " queries verify " + qDir
	var env [][2]string
	if qs.Postgres {
		env = [][2]string{{"SUPERSCHEMATIC_QUERIES_DATABASE_URL", ciQueriesPostgresURL}}
	}
	return step{
		name: "Verify queries of " + qs.Name,
		env:  env,
		run: strings.Join([]string{
			cmd,
			fmt.Sprintf("if ! git ls-files --error-unmatch -- %s >/dev/null 2>&1; then", qLock),
			fmt.Sprintf(`  echo "::error file=%s::%s is not committed; run %s and commit %s" && exit 1`, lock, lock, cmd, lock),
			"fi",
			fmt.Sprintf("git diff --exit-code -- %s || {", qLock),
			fmt.Sprintf(`  echo "::error file=%s::%s does not match what queries verify wrote; run %s and commit %s" && exit 1`, lock, lock, cmd, lock),
			"}",
		}, "\n"),
	}
}

// bundleCheck bundles a server, job or worker some environment places on a
// platform whose artifact is a bundle, Cloudflare Workers, as a deploy
// does, into a temporary directory, and fails on what a Worker cannot run:
// a node: import, Bun's global, or a WebAssembly module other than
// superscalar's (docs/stack-model.md, section 18.5, D64).
const bundleCheck = "bun bundle.ts --check"

// goBuild compiles the entrypoint module of a Go server, job or worker,
// with the implementation it imports, and writes no binary: the deploy
// builds the image.
const goBuild = "go build -mod=mod -o /dev/null ."

// rustCheck compiles the crate of a Rust server, job or worker and every
// crate it depends on, the implementations among them, frozen to the
// workspace's lockfile.
const rustCheck = "cargo check --locked"

// rustCheckStep compiles a Rust server, job, worker, or binary crate in the
// check job. When outputs.ci.github.rustCodegen is "cranelift", it runs on the
// opt-in pinned nightly with rustc-codegen-cranelift-preview enabled for dev
// profile codegen; production builds and Dockerfiles remain on stable LLVM.
func (g github) rustCheckStep(name, dir string) step {
	if g.req.Options.RustCodegen == registry.CIRustCodegenCranelift {
		return step{
			name: name,
			dir:  dir,
			env: [][2]string{
				{"CARGO_UNSTABLE_CODEGEN_BACKEND", "true"},
				{"CARGO_PROFILE_DEV_CODEGEN_BACKEND", "cranelift"},
				{"CARGO_PROFILE_DEV_DEBUG", "0"},
			},
			run: fmt.Sprintf("cargo +%s check --locked", servergen.RustCraneliftNightly),
		}
	}
	return step{name: name, dir: dir, run: rustCheck}
}

// setupRust installs the Rust release tools.env pins,
// servergen.RustVersion, the one a Rust server's image builds with, as the
// default toolchain: the build's cargo update --workspace and the
// compiles run on it (D57). The runner's rustup installs it.
func setupRust() step {
	v := servergen.RustVersion
	return step{name: "Set up Rust", run: fmt.Sprintf("rustup toolchain install %s --profile minimal\nrustup default %s", v, v)}
}

// setupRustCranelift installs stable Rust as the default toolchain (for
// cargo update --workspace, wasm32, and static archives) alongside the opt-in
// pinned nightly carrying rustc-codegen-cranelift-preview for check's Rust
// compile steps.
func setupRustCranelift() step {
	v := servergen.RustVersion
	n := servergen.RustCraneliftNightly
	return step{
		name: "Set up Rust",
		run: fmt.Sprintf(
			"rustup toolchain install %s --profile minimal\nrustup default %s\nrustup toolchain install %s --profile minimal --component rustc-codegen-cranelift-preview",
			v, v, n,
		),
	}
}

// workflowCurrent checks that the committed workflow file matches what
// the build wrote (D47): the stack's, or its queue workflow (#673). The
// build writes a copy under the output root and installs it into
// installDir when that directory exists, so a workflow git does not track
// is not committed, one the build changed is stale, and one whose build
// copy is missing or differs was left behind when outputs.ci.github was
// removed or moved.
func (g github) workflowCurrent(file string) step {
	st := g.req.Stack
	installed := path.Join(g.installDir(), file)
	generated := path.Join(st.OutputRoot, "ci", st.Name, GitHubRenderer, file)
	qInstalled := shellWord(installed)
	qGenerated := shellWord(generated)
	buildCmd := g.cli + " build-all"
	if st.ServicesRoot != "" {
		buildCmd += " " + st.ServicesRoot
	}
	fix := fmt.Sprintf("build every service (%s), which writes %s, and commit it", buildCmd, installed)
	return step{
		name: "Check the workflow " + installed,
		run: strings.Join([]string{
			fmt.Sprintf("if ! git ls-files --error-unmatch -- %s >/dev/null 2>&1; then", qInstalled),
			fmt.Sprintf(`  echo "::error file=%s::%s is not committed; %s" && exit 1`, installed, installed, fix),
			"fi",
			fmt.Sprintf("git diff --quiet -- %s || {", qInstalled),
			fmt.Sprintf(`  echo "::error file=%s::%s does not match what the build wrote; %s" && git --no-pager diff -- %s && exit 1`, installed, installed, fix, qInstalled),
			"}",
			fmt.Sprintf("if [ ! -f %s ]; then", qGenerated),
			fmt.Sprintf(`  echo "::error file=%s::the build did not write %s; if outputs.ci.github was removed, remove %s, or %s" && exit 1`, installed, generated, installed, fix),
			"fi",
			fmt.Sprintf("diff -u -- %s %s || {", qInstalled, qGenerated),
			fmt.Sprintf(`  echo "::error file=%s::%s does not match %s; if outputs.ci.github.install moved, remove %s and commit the new workflow, or %s" && exit 1`, installed, installed, generated, installed, fix),
			"}",
		}, "\n"),
	}
}

// rustLockfile checks the output root's Cargo lockfile, which the project
// commits (D57). The build brings it up to date with cargo update
// --workspace, so a lockfile the build changed was stale, and one git does
// not track is missing; the compiles after it build frozen to it.
func (g github) rustLockfile() step {
	out := g.req.Stack.OutputRoot
	lock := path.Join(out, servergen.RustLockfileName)
	fix := fmt.Sprintf("build every service (%s build-all), which brings %s up to date, and commit it", g.cli, lock)
	return step{
		name: "Check the Rust workspace's lockfile " + lock,
		dir:  out,
		run: strings.Join([]string{
			"if ! git ls-files --error-unmatch Cargo.lock >/dev/null 2>&1; then",
			fmt.Sprintf(`  echo "::error file=%s::%s is not committed; %s" && exit 1`, lock, lock, fix),
			"fi",
			"git diff --quiet -- Cargo.lock || {",
			fmt.Sprintf(`  echo "::error file=%s::%s does not match the crates the build wrote; %s" && git --no-pager diff -- Cargo.lock && exit 1`, lock, lock, fix),
			"}",
		}, "\n"),
	}
}

// binaries are the stack's environments that build as one binary (D116),
// in declaration order.
func (g github) binaries() []string {
	var names []string
	for _, env := range g.req.Environments {
		if env.Environment.IsBinary() {
			names = append(names, env.Environment.Environment)
		}
	}
	return names
}

// recordedPlans checks the plans the releases of environment recorded, in
// the Stack service's plans/<environment>/ (D116), which the project
// commits as it commits its lockfiles: a binary carries every one, so an
// install is taken forward from whichever it applied last. A plan git
// does not track would be carried by this machine's builds alone, and one
// that differs from what is committed was changed after an install may
// have applied it, as D102 holds a projection's stamp. The build before
// it refuses a chain a binary cannot carry: a plan missing, or one whose
// hash is not its content's.
func (g github) recordedPlans(environment string) step {
	st := g.req.Stack
	plans := path.Join(embeddedPlansDir, environment)
	where := path.Join(st.Dir, plans)
	return step{
		name: "Check the recorded plans of " + environment,
		dir:  st.Dir,
		run: strings.Join([]string{
			fmt.Sprintf(`untracked="$(git ls-files --others --exclude-standard -- %s)"`, plans),
			`if [ -n "$untracked" ]; then`,
			fmt.Sprintf(`  echo "::error::%s holds a recorded plan that is not committed; commit what %s stack build %s --release wrote" && echo "$untracked" && exit 1`, where, g.cli, environment),
			"fi",
			fmt.Sprintf("git diff --quiet -- %s || {", plans),
			fmt.Sprintf(`  echo "::error::a recorded plan under %s differs from the one committed; a recorded plan is never changed, since an install may have applied it: restore it, and record the change as the next plan with %s stack build %s --release" && git --no-pager diff --stat -- %s && exit 1`, where, g.cli, environment, plans),
			"}",
		}, "\n"),
	}
}

// embeddedPlansDir is the directory of a Stack service that holds the
// plans its releases recorded (internal/embedded's PlansDir).
const embeddedPlansDir = "plans"

// typeCheck type-checks a TypeScript package with the compiler its
// manifest depends on, which the workspace's install linked into it, and
// never with one bunx would download.
const typeCheck = "bun x --no-install tsc --noEmit -p tsconfig.json"

// typeScriptWorkspace installs the output root's Bun workspace from its
// lockfile, which the project commits (D51, amended). A frozen install
// fails on a lockfile that does not match the workspace's manifests, but
// installs without one, so the step refuses a missing lockfile itself.
func (g github) typeScriptWorkspace() step {
	out := g.req.Stack.OutputRoot
	lock := path.Join(out, "bun.lock")
	fix := fmt.Sprintf("build every service, run bun install in %s and commit %s", out, lock)
	return step{
		name: "Install the TypeScript workspace from " + lock,
		dir:  out,
		run: strings.Join([]string{
			"if [ ! -f bun.lock ]; then",
			fmt.Sprintf(`  echo "::error file=%s::%s is not committed; %s" && exit 1`, lock, lock, fix),
			"fi",
			"bun install --frozen-lockfile || {",
			fmt.Sprintf(`  echo "::error file=%s::%s does not match the packages the build wrote; %s" && exit 1`, lock, lock, fix),
			"}",
		}, "\n"),
	}
}

// plan is the job that plans env on a pull request from the repository,
// as planner: levels 5 and 6.
func (g github) plan(env registry.CIEnvironment) (job, error) {
	e := env.Environment
	steps, in, err := g.cloudSetup(env, registry.CIPlanner)
	if err != nil {
		return job{}, err
	}
	steps = append(steps, step{name: "Plan " + e.Environment, env: in.env, run: g.stackCommand("plan", e.Environment, g.acknowledgments())})
	return job{
		id:          "plan-" + jobID(e.Environment),
		name:        "plan " + e.Environment,
		needs:       "[check, prepare]",
		cond:        strings.Join([]string{onPullRequest, notClosed, sameRepository}, " && "),
		cloud:       in.idToken,
		concurrency: fmt.Sprintf("%s-plan-%s-%s", g.req.Stack.Name, e.Environment, prNumber),
		steps:       steps,
	}, nil
}

// preview is the job that deploys the member of env, an environment with
// one parameter, for a pull request from the repository, as deployer, and
// destroys it when the pull request closes: level 7.
func (g github) preview(env registry.CIEnvironment) (job, error) {
	e := env.Environment
	steps, in, err := g.cloudSetup(env, registry.CIDeployer)
	if err != nil {
		return job{}, err
	}
	param := "--param " + e.Parameters[0] + "=" + prNumber
	steps = append(steps,
		step{name: "Deploy " + e.Environment + " for the pull request", cond: notClosed, env: in.env, run: g.stackCommand("deploy", e.Environment, param, g.acknowledgments())},
		step{name: "Destroy " + e.Environment + " for the pull request", cond: closed, env: in.env, run: g.stackCommand("destroy", e.Environment, param, "--yes")},
	)
	return job{
		id:    "preview-" + jobID(e.Environment),
		name:  "preview " + e.Environment,
		needs: "[check, prepare]",
		// check does not run when the pull request closes, and the
		// destroy must run all the same, with the documents prepare
		// evaluated.
		cond:        fmt.Sprintf("!cancelled() && %s && %s && needs.prepare.result == 'success' && (%s || needs.check.result == 'success')", onPullRequest, sameRepository, closed),
		cloud:       in.idToken,
		concurrency: fmt.Sprintf("%s-%s-%s", g.req.Stack.Name, e.Environment, prNumber),
		steps:       steps,
	}, nil
}

// deploy is the job that deploys env on a push to the branch, as deployer,
// after the job before it.
func (g github) deploy(env registry.CIEnvironment, after string) (job, error) {
	e := env.Environment
	steps, in, err := g.cloudSetup(env, registry.CIDeployer)
	if err != nil {
		return job{}, err
	}
	steps = append(steps, step{name: "Deploy " + e.Environment, env: in.env, run: g.stackCommand("deploy", e.Environment, g.acknowledgments())})
	return job{
		id:          "deploy-" + jobID(e.Environment),
		name:        "deploy " + e.Environment,
		needs:       "[" + after + ", prepare]",
		cond:        fmt.Sprintf("github.event_name != 'pull_request' && github.ref == 'refs/heads/%s'", g.branch),
		environment: e.Environment,
		cloud:       in.idToken,
		concurrency: g.req.Stack.Name + "-" + e.Environment,
		steps:       steps,
	}, nil
}

// cloudSetup is the steps a cloud job takes before its commands: the
// checkout, superschematic, the schemas root's packages, installed with
// none of their scripts, which the loader reads the types of, the
// provisioner's tools, the directory the prepare job wrote, and last the
// sign-in as role: a step, or the env the steps that run the stack's
// commands take. A cloud job runs no project code (D47, amended): the
// prepare job built, installed and evaluated it all with no identity
// token, which a job's `id-token: write` would give every one of its
// steps, and the stack commands take it with --prepared, starting no Bun,
// install or build. Only the stack commands read the credentials the
// sign-in leaves.
func (g github) cloudSetup(env registry.CIEnvironment, role registry.CIRole) ([]step, signedIn, error) {
	steps := []step{g.checkout(), g.install()}
	if role == registry.CIDeployer && env.Migrate {
		// The target migrates from the deploying machine (D64).
		steps = append(steps, g.installMigrate())
	}
	steps = append(steps, g.scriptlessPackages()...)
	for _, tool := range env.Tools {
		s, err := toolStep(tool)
		if err != nil {
			return nil, signedIn{}, fmt.Errorf("environment %s: %w", env.Environment.Environment, err)
		}
		steps = append(steps, s)
	}
	steps = append(steps, step{
		name: "Download what prepare made",
		uses: &actionDownload,
		with: [][2]string{{"name", preparedArtifact}, {"path", preparedDir}},
	})
	in, err := signIn(env.Identity(role), role)
	if err != nil {
		return nil, signedIn{}, fmt.Errorf("environment %s: %w", env.Environment.Environment, err)
	}
	if in.step != nil {
		steps = append(steps, *in.step)
	}
	return steps, in, nil
}

func (g github) checkout() step {
	return step{name: "Check out", uses: &actionCheckout}
}

// install downloads the release's tarball of the binary every job runs,
// superschematic or the superschematic-<extension> an app needs (cliOf),
// for the runner's platform, from the release page of superschematic's
// repository, checks it against the release's SHA256SUMS, unpacks it, puts
// the binary on PATH, and checks that it runs and reports the release. The
// release of the binary that wrote the workflow is the one it installs,
// whichever of the two wrote it: both are built from one commit. A
// checkout build is no release, so its install step fails, and says to
// render the workflow again with a released binary.
func (g github) install() step {
	v := g.req.Version
	if v == "" {
		return step{
			name: "Install " + g.cli,
			run:  fmt.Sprintf(`echo "A superschematic built from a checkout generated this workflow, and it names no release to install; generate this workflow again with a released %s" && exit 1`, g.cli),
		}
	}
	dist := release.CLIName(g.cli, v, runnerPlatform)
	return step{
		name: fmt.Sprintf("Install %s %s", g.cli, v),
		run: strings.Join([]string{
			"set -euo pipefail",
			`dir="$RUNNER_TEMP/superschematic"`,
			`mkdir -p "$dir"`,
			"release=" + strings.TrimSuffix(release.DownloadURL(v, ""), "/"),
			fmt.Sprintf(`curl -fsSL -o "$dir/%[1]s.tar.gz" "$release/%[1]s.tar.gz"`, dist),
			`curl -fsSL -o "$dir/SHA256SUMS" "$release/SHA256SUMS"`,
			`(cd "$dir" && sha256sum --check --ignore-missing SHA256SUMS)`,
			fmt.Sprintf(`tar -xzf "$dir/%s.tar.gz" -C "$dir"`, dist),
			fmt.Sprintf(`got="$("$dir/%s/%s" --version)"`, dist, g.cli),
			fmt.Sprintf(`[ "$got" = "%[1]s version %[2]s" ] || { echo "the release's %[1]s reports \"$got\", not %[1]s version %[2]s" && exit 1; }`, g.cli, v),
			fmt.Sprintf(`echo "$dir/%s" >> "$GITHUB_PATH"`, dist),
		}, "\n"),
	}
}

// installMigrate downloads the release's migration runner,
// superschematic-migrate, a tarball of its own beside the CLI's, checks
// it against the release's SHA256SUMS and puts it on PATH, where a target
// that migrates from the deploying machine finds it (D64). A checkout
// build is no release, so its step fails, as install's does.
func (g github) installMigrate() step {
	v := g.req.Version
	if v == "" {
		return step{
			name: "Install superschematic-migrate",
			run:  `echo "A superschematic built from a checkout generated this workflow, and it names no release of superschematic-migrate to install; generate this workflow again with a released superschematic" && exit 1`,
		}
	}
	dist := fmt.Sprintf("superschematic-migrate_%s_linux-x64", v)
	return step{
		name: "Install superschematic-migrate " + v,
		run: strings.Join([]string{
			"set -euo pipefail",
			`dir="$RUNNER_TEMP/superschematic-migrate"`,
			`mkdir -p "$dir"`,
			"release=" + strings.TrimSuffix(release.DownloadURL(v, ""), "/"),
			fmt.Sprintf(`curl -fsSL -o "$dir/%[1]s.tar.gz" "$release/%[1]s.tar.gz"`, dist),
			`curl -fsSL -o "$dir/SHA256SUMS" "$release/SHA256SUMS"`,
			`(cd "$dir" && sha256sum --check --ignore-missing SHA256SUMS)`,
			fmt.Sprintf(`tar -xzf "$dir/%s.tar.gz" -C "$dir"`, dist),
			fmt.Sprintf(`echo "$dir/%s" >> "$GITHUB_PATH"`, dist),
		}, "\n"),
	}
}

// archives downloads the release's static archives for the runner's
// platform, checks them against the digest the binary that wrote the
// workflow names, and points cgo's linker at them: a server links
// superscalar's archive, and the version graph's, through cgo (D3), and
// no module the module proxy serves carries them (D47, amended). A binary
// the release workflow did not build names no digest, so its step fails.
func (g github) archives() step {
	name := "Install the static archives"
	a, ok := g.req.Archives[runnerPlatform]
	if !ok {
		return step{
			name: name,
			run:  fmt.Sprintf(`echo "The superschematic %s that generated this workflow names no digest of its release's static archives for %s, as a binary its release workflow did not build; generate this workflow again with the release's own binary" && exit 1`, g.req.Version, runnerPlatform),
		}
	}
	return step{
		name: name,
		run: strings.Join([]string{
			"set -euo pipefail",
			`dir="$RUNNER_TEMP/superschematic-archives"`,
			`mkdir -p "$dir"`,
			fmt.Sprintf(`curl -fsSL -o "$dir/archives.tar.gz" %s`, a.URL),
			fmt.Sprintf(`echo "%s  $dir/archives.tar.gz" | sha256sum --check -`, a.SHA256),
			`tar -xzf "$dir/archives.tar.gz" -C "$dir" --strip-components=1`,
			`echo "CGO_LDFLAGS=-L$dir/lib" >> "$GITHUB_ENV"`,
		}, "\n"),
	}
}

// packages sets up the schemas root's package manager and installs its
// packages, as its lockfile says.
func (g github) packages() []step {
	root := g.req.Stack.SchemasRoot
	switch g.req.Stack.PackageManager {
	case registry.PackageManagerBun:
		return []step{
			setupBun(),
			{name: "Install the schemas root's packages", dir: root, run: "bun install --frozen-lockfile"},
		}
	case registry.PackageManagerNPM:
		return []step{
			setupNode(),
			{name: "Install the schemas root's packages", dir: root, run: "npm ci"},
		}
	}
	return nil
}

// scriptlessPackages installs the schemas root's packages as packages
// does, running none of their scripts: what a cloud job installs, which
// runs no project code (D47, amended).
func (g github) scriptlessPackages() []step {
	steps := g.packages()
	for i := range steps {
		if steps[i].run != "" {
			steps[i].name = "Install the schemas root's packages, running none of their scripts"
			steps[i].run += " --ignore-scripts"
		}
	}
	return steps
}

// prepare is the job that runs, with no credentials, all the project code
// the cloud jobs of environments need (D47, amended): it installs the
// schemas root's packages, builds every service, installs the output
// root's workspace when an environment builds a site or a bundle (after
// the packages of bundlePackages, D103, #1314), and runs
// `stack prepare` for the environments, which evaluates the sidecar
// documents, writes each image's build context, and builds each site and
// bundle, into a directory it uploads as an artifact. It holds no
// identity token and no secret. It runs on every event a cloud job runs
// on: on a pull request from the repository, its closing too when the
// stack has a preview, where it builds nothing and prepares the documents
// a destroy reads.
func (g github) prepare(environments []string, previews bool) job {
	st := g.req.Stack
	steps := []step{g.checkout(), g.install()}
	steps = append(steps, g.packages()...)
	bun := false
	for _, env := range g.req.Environments {
		if slices.Contains(environments, env.Environment.Environment) && buildsWithBun(env) {
			bun = true
		}
	}
	if bun && st.PackageManager != registry.PackageManagerBun {
		steps = append(steps, setupBun())
	}
	var builds []step
	builds = append(builds, g.buildSteps()...)
	builds = append(builds, g.bundlePackages(environments)...)
	if bun {
		builds = append(builds, g.typeScriptWorkspace())
	}
	args := append([]string{g.cli, "stack", "prepare"}, environments...)
	args = append(args, "--stack", st.Dir, "--dir", `"$RUNNER_TEMP/prepared"`)
	builds = append(builds, step{name: "Prepare " + strings.Join(environments, ", "), run: strings.Join(args, " ")})
	cond := fmt.Sprintf("github.event_name != 'pull_request' || (%s && %s)", notClosed, sameRepository)
	if previews {
		cond = fmt.Sprintf("github.event_name != 'pull_request' || %s", sameRepository)
		for i := range builds {
			builds[i].cond = notClosed
		}
		builds = append(builds, step{
			name: "Prepare the documents of " + strings.Join(environments, ", ") + " for the destroy",
			cond: closed,
			run:  strings.Join(append(args, "--no-build"), " "),
		})
	}
	steps = append(steps, builds...)
	steps = append(steps, step{
		name: "Upload what prepare made",
		uses: &actionUpload,
		// A day is enough for the jobs of the run, the only ones that
		// read it; a deploy whose reviewers approve it later fails to
		// download, and the run is started again.
		with: [][2]string{{"name", preparedArtifact}, {"path", preparedDir}, {"if-no-files-found", "error"}, {"retention-days", "1"}},
	})
	return job{id: "prepare", name: "prepare", cond: cond, steps: steps}
}

// bundlePackages are the packages the prepare job builds in the repository
// before it installs the workspace, for the servers, jobs and workers one
// of environments runs from a bundle, which `stack prepare` bundles on the
// runner: the behaviors' core's, for one of the stack's RulesTypeScript
// (D103), and the formula evaluator's, for one of its FormulasTypeScript
// (#1314). The workspace takes each from the checkout the naming file's
// [paths] names, whose dist/ no build has written, and the bundle holds
// its WebAssembly module. A deployable that runs from an image needs
// neither here: the image's build stage builds them.
func (g github) bundlePackages(environments []string) []step {
	st := g.req.Stack
	var bundles []deployable
	for _, env := range g.req.Environments {
		if !slices.Contains(environments, env.Environment.Environment) {
			continue
		}
		for _, d := range env.Environment.Deployables {
			if d.HasBundle() {
				bundles = append(bundles, deployable{d.Kind, d.Name})
			}
		}
	}
	var steps []step
	if linksRules(bundles, st.RulesTypeScript) {
		// buildSteps set Rust up for a stack with a Rust deployable.
		if len(g.deployables(registry.APILanguageRust)) == 0 {
			steps = append(steps, setupRust())
		}
		steps = append(steps, rulesTypeScriptPackage(st.RulesCheckout))
	}
	if linksRules(bundles, st.FormulasTypeScript) {
		steps = append(steps, formulasTypeScriptPackage(st.FormulasPackage))
	}
	return steps
}

// setupBun installs Bun at the release tools.env pins, the one a
// TypeScript server's image runs on, downloaded every time: setup-bun
// otherwise keeps the binary in the repository's Actions cache, which a
// job that runs the project's dependencies (check's, prepare's) can write,
// so a cloud job would run a binary they planted before it signs in (D47,
// amended).
func setupBun() step {
	return step{name: "Set up Bun", uses: &actionSetupBun, with: [][2]string{{"bun-version", servergen.BunVersion}, {"no-cache", "true"}}}
}

// NodeVersion is the Node.js release a job sets up for a project whose
// schemas root installs with npm: tools.env's NODE_VERSION, the release
// this repository's own CI runs Node on, which a test holds it to. A
// major release, as tools.env names it, which actions/setup-node resolves
// to its latest patch.
const NodeVersion = "24"

// setupNode installs Node.js at the release tools.env pins, so a job's
// npm ci runs on one release from run to run rather than whichever the
// current LTS is. It restores no package manager's cache, which setup-node
// otherwise does for a project that names its package manager, and which
// a job that runs the project's dependencies can write (D47, amended).
func setupNode() step {
	return step{name: "Set up Node.js", uses: &actionSetupNode, with: [][2]string{{"node-version", NodeVersion}, {"package-manager-cache", "false"}}}
}

// hasSite reports whether env deploys a static site, which `stack
// prepare` builds on the runner with Bun after a frozen install of the
// output root's workspace (D55; D47, amended): the prepare job sets up Bun
// and installs the workspace from the committed lockfile first. A job, a
// worker or a bucket needs nothing of the workflow: the deploy builds
// their images on the target, as a server's, and a bucket is a node of
// the graph.
func hasSite(env registry.CIEnvironment) bool {
	return slices.ContainsFunc(env.Environment.Deployables, func(d *ir.ResolvedDeployable) bool { return d.Kind == ir.DeployableSite })
}

// hasBundle reports whether env places a server, a job or a worker on a
// platform whose artifact is a bundle (D64), which `stack prepare` builds
// on the runner with `bun bundle.ts` after a frozen install of the output
// root's workspace, as it builds a site.
func hasBundle(env registry.CIEnvironment) bool {
	return slices.ContainsFunc(env.Environment.Deployables, func(d *ir.ResolvedDeployable) bool { return d.HasBundle() })
}

// buildsWithBun reports whether a deploy of env needs a site or a bundle
// built on the runner with Bun, so the prepare job sets up Bun and
// installs the workspace from the committed lockfile first.
func buildsWithBun(env registry.CIEnvironment) bool { return hasSite(env) || hasBundle(env) }

// bundled are the stack's servers, jobs and workers some environment
// places on a platform whose artifact is a bundle, each sorted by name in
// its kind, which check bundles as a deploy does (D64).
func (g github) bundled() []deployable {
	var out []deployable
	for _, kind := range []ir.DeployableKind{ir.DeployableServer, ir.DeployableJob, ir.DeployableWorker} {
		var names []string
		for _, env := range g.req.Environments {
			for _, d := range env.Environment.Deployables {
				if d.Kind == kind && d.HasBundle() && !slices.Contains(names, d.Name) {
					names = append(names, d.Name)
				}
			}
		}
		slices.Sort(names)
		for _, name := range names {
			out = append(out, deployable{kind, name})
		}
	}
	return out
}

// build builds every service of the services root, the stack's included,
// to the default output root: it resolves every environment and checks its
// graph, and writes each server's entrypoint and Dockerfile, which a
// deploy builds the server's image from.
func (g github) build() step {
	return step{name: "Build the services", run: g.cli + " build-all " + g.req.Stack.ServicesRoot}
}

// checkWarnings fails the pull request on a warning of the schemas that the
// schemas root's accepted-warnings.json does not accept: a build prints
// its warnings and goes on, and a job's log is not read when it passes. It
// runs after the build, so the packages the build scaffolds are there for
// the checks that read them.
func (g github) checkWarnings() step {
	run := g.cli + " check --strict"
	if g.req.Stack.ServicesRoot != "" {
		run += " " + g.req.Stack.ServicesRoot
	}
	return step{name: "Check the schemas, warnings included", run: run}
}

// buildSteps are the steps of a cloud job that builds the services before
// its command: the build, after the Rust release tools.env pins for a
// stack with a Rust server, job or worker, so the build's cargo update
// --workspace runs on the release check ran it on and leaves the lockfile
// check accepted as it is (D57). The runner's own cargo may be another
// release.
func (g github) buildSteps() []step {
	if len(g.deployables(registry.APILanguageRust)) == 0 {
		return []step{g.build()}
	}
	return []step{setupRust(), g.build()}
}

// stackCommand is one of the stack commands on the stack, which the job
// names since it runs from the repository root, reading what the prepare
// job made (D47, amended).
func (g github) stackCommand(command, environment string, flags ...string) string {
	args := append([]string{g.cli, "stack", command, environment, "--stack", g.req.Stack.Dir, preparedFlag}, flags...)
	return strings.Join(args, " ")
}

// acknowledgments is the flag that has a plan or a deploy read the
// migration hazards the repository acknowledges, from the directory beside
// the Stack service that a pull request edits and its review reads
// (#636): <stack>/acknowledgments/<environment>.json. The jobs check the
// repository out, so the deploy on a push reads the acknowledgments the
// merged pull request committed, and the plan on a pull request the ones
// it proposes. A missing file acknowledges nothing, so the gate refuses
// every hazard of the default classes until one is committed.
func (g github) acknowledgments() string {
	return "--acknowledgments " + path.Join(g.req.Stack.Dir, acknowledgmentsDir)
}

// acknowledgmentsDir is the directory of a Stack service that holds its
// environments' acknowledgments (internal/stackdeploy's
// AcknowledgmentsDir).
const acknowledgmentsDir = "acknowledgments"

// deployable is a server, job, worker, deriver or app of the stack whose
// entrypoint the build writes at server/<stack>/<name> under the output
// root: a Go module, a package of the output root's Bun workspace (D51,
// D52, D53, D146), or a crate of its Cargo workspace (D57, D65, D78). It
// is its kind and name.
type deployable struct {
	kind ir.DeployableKind
	name string
}

// deployables are the stack's servers in language, then its jobs, then
// its workers, then its derivers (D146), then its apps (D78), each sorted
// by name. No environment changes them.
func (g github) deployables(language string) []deployable {
	var out []deployable
	for _, kind := range []ir.DeployableKind{ir.DeployableServer, ir.DeployableJob, ir.DeployableWorker, ir.DeployableDeriver, ir.DeployableApp} {
		for _, name := range g.deployablesIn(kind, language) {
			out = append(out, deployable{kind, name})
		}
	}
	return out
}

// deployablesIn are the stack's deployables of kind in language, sorted.
func (g github) deployablesIn(kind ir.DeployableKind, language string) []string {
	var names []string
	for _, env := range g.req.Environments {
		for _, d := range env.Environment.Deployables {
			if d.Kind == kind && d.Language == language && !slices.Contains(names, d.Name) {
				names = append(names, d.Name)
			}
		}
	}
	slices.Sort(names)
	return names
}

// toolStep installs a provisioner's tool.
func toolStep(tool registry.CLITool) (step, error) {
	switch tool.Name {
	case pulumiTool:
		return step{name: "Install the pulumi CLI", uses: &actionPulumi, with: [][2]string{{"pulumi-version", tool.Version}}}, nil
	}
	return step{}, fmt.Errorf("the %s CI renderer has no step that installs tool %s", GitHubRenderer, tool.Name)
}

// signIn is how a job signs in as role with identity: Workload Identity
// Federation's step, which asks GitHub for an identity token, or a
// Cloudflare token and the state's passphrase, which the env of the steps
// that run the stack's commands reads from the workflow's secrets with no
// action (D64).
func signIn(identity *registry.CIIdentity, role registry.CIRole) (signedIn, error) {
	switch identity.Kind {
	case gcpWorkloadIdentity:
		provider, account := identity.Fields["provider"], identity.Fields["account"]
		if provider == "" || account == "" {
			return signedIn{}, fmt.Errorf("a %s identity needs a provider and an account", identity.Kind)
		}
		return signedIn{idToken: true, step: &step{
			name: "Sign in to Google Cloud as " + string(role),
			uses: &actionGoogleAuth,
			with: [][2]string{{"workload_identity_provider", provider}, {"service_account", account}},
		}}, nil
	case cloudflareAPIToken:
		token, passphrase := identity.Fields["token"], identity.Fields["passphrase"]
		if !secretName.MatchString(token) || !secretName.MatchString(passphrase) {
			return signedIn{}, fmt.Errorf("a %s identity needs a token and a passphrase, each the name of a GitHub Actions secret, not %q and %q", identity.Kind, token, passphrase)
		}
		env := [][2]string{
			{"CLOUDFLARE_API_TOKEN", "${{ secrets." + token + " }}"},
			{"PULUMI_CONFIG_PASSPHRASE", "${{ secrets." + passphrase + " }}"},
		}
		// A field env.<VARIABLE> sets that variable from the secret it
		// names: a deploy job's origin connection string of a database on
		// Hyperdrive, which its migrations read (D92).
		var vars []string
		for field := range identity.Fields {
			if strings.HasPrefix(field, "env.") {
				vars = append(vars, field)
			}
		}
		slices.Sort(vars)
		for _, field := range vars {
			name, secret := strings.TrimPrefix(field, "env."), identity.Fields[field]
			if !secretName.MatchString(name) || !secretName.MatchString(secret) {
				return signedIn{}, fmt.Errorf("a %s identity's %s sets a variable from a GitHub Actions secret, each named in upper case, not %q from %q", identity.Kind, field, name, secret)
			}
			env = append(env, [2]string{name, "${{ secrets." + secret + " }}"})
		}
		return signedIn{env: env}, nil
	}
	return signedIn{}, fmt.Errorf("the %s CI renderer cannot sign in with a CI identity of kind %q", GitHubRenderer, identity.Kind)
}

// jobID is an environment's name as a job id: lower case, words joined by
// hyphens, and nothing a job id may not hold.
func jobID(name string) string {
	var b strings.Builder
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			if i > 0 && b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				prev := name[i-1]
				if prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9' {
					b.WriteByte('-')
				}
			}
			b.WriteRune(r - 'A' + 'a')
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (j job) write(w *yamlWriter) {
	w.line(1, j.id+":")
	w.line(2, "name: "+scalar(j.name))
	if j.needs != "" {
		w.line(2, "needs: "+j.needs)
	}
	if j.cond != "" {
		w.line(2, "if: "+scalar(j.cond))
	}
	w.line(2, "runs-on: ubuntu-latest")
	if j.environment != "" {
		w.line(2, "environment: "+scalar(j.environment))
	}
	if j.cloud {
		w.line(2, "permissions:")
		w.line(3, "contents: read")
		w.line(3, "id-token: write")
	}
	if j.concurrency != "" {
		w.line(2, "concurrency:")
		w.line(3, "group: "+scalar(j.concurrency))
		w.line(3, "cancel-in-progress: false")
	}
	if len(j.services) > 0 {
		w.line(2, "services:")
		for _, svc := range j.services {
			w.line(3, svc.id+":")
			w.line(4, "image: "+scalar(svc.image))
			if len(svc.env) > 0 {
				w.line(4, "env:")
				for _, kv := range svc.env {
					w.line(5, kv[0]+": "+scalar(kv[1]))
				}
			}
			if len(svc.ports) > 0 {
				w.line(4, "ports:")
				for _, p := range svc.ports {
					w.line(5, "- "+scalar(p))
				}
			}
			if svc.options != "" {
				w.line(4, "options: "+scalar(svc.options))
			}
		}
	}
	w.line(2, "steps:")
	for _, s := range j.steps {
		s.write(w)
	}
}

func (s step) write(w *yamlWriter) {
	w.line(3, "- name: "+scalar(s.name))
	if s.id != "" {
		w.line(4, "id: "+s.id)
	}
	if s.cond != "" {
		w.line(4, "if: "+scalar(s.cond))
	}
	if s.uses != nil {
		w.line(4, "uses: "+s.uses.String())
	}
	if s.dir != "" {
		w.line(4, "working-directory: "+scalar(s.dir))
	}
	if len(s.with) > 0 {
		w.line(4, "with:")
		for _, kv := range s.with {
			w.line(5, kv[0]+": "+scalar(kv[1]))
		}
	}
	if len(s.env) > 0 {
		w.line(4, "env:")
		for _, kv := range s.env {
			w.line(5, kv[0]+": "+scalar(kv[1]))
		}
	}
	if s.shell != "" {
		w.line(4, "shell: "+s.shell)
	}
	switch {
	case strings.Contains(s.run, "\n") && blockSafe(s.run):
		w.line(4, "run: |")
		for _, l := range strings.Split(s.run, "\n") {
			w.line(5, l)
		}
	case s.run != "":
		w.line(4, "run: "+scalar(s.run))
	}
}

// yamlWriter writes the workflow line by line, two spaces an indent.
type yamlWriter struct{ b bytes.Buffer }

func (w *yamlWriter) line(indent int, s string) {
	w.b.WriteString(strings.Repeat("  ", indent))
	w.b.WriteString(s)
	w.b.WriteByte('\n')
}

func (w *yamlWriter) blank() { w.b.WriteByte('\n') }

func (w *yamlWriter) bytes() []byte { return w.b.Bytes() }

// commentWidth is the column a comment wraps at.
const commentWidth = 76

// comment writes text as comment lines.
func (w *yamlWriter) comment(indent int, text string) {
	for _, l := range wrap(text, commentWidth-2*indent-2) {
		w.line(indent, "# "+l)
	}
}

// item writes text as a comment list item, its later lines indented under
// its first.
func (w *yamlWriter) item(indent int, text string) {
	for i, l := range wrap(text, commentWidth-2*indent-4) {
		prefix := "# - "
		if i > 0 {
			prefix = "#   "
		}
		w.line(indent, prefix+l)
	}
}

// wrap breaks text into lines of at most width runes at spaces; a word
// longer than width gets a line of its own.
func wrap(text string, width int) []string {
	var lines []string
	var cur string
	for _, word := range strings.Fields(text) {
		switch {
		case cur == "":
			cur = word
		case len(cur)+1+len(word) <= width:
			cur += " " + word
		default:
			lines = append(lines, cur)
			cur = word
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

// plainUnsafe matches what a plain YAML scalar may not hold: a leading
// indicator, a leading or trailing space, ": " or " #", a trailing colon,
// or a character YAML does not print: a control character, DEL, a C1
// control, a byte-order mark, or a line or paragraph separator, which
// YAML 1.1 reads as a line break.
var plainUnsafe = regexp.MustCompile("^[-?:,\\[\\]{}#&*!|>'\"%@` 0-9.+]|[ :]$|: | #|" + unprintable)

// unprintable is the characters YAML does not print, which only a
// double-quoted scalar holds, escaped.
const unprintable = "[\\x00-\\x1f\\x7f-\\x{9f}\\x{2028}\\x{2029}\\x{feff}\\x{fffe}\\x{ffff}]"

// blockUnsafe matches a run a literal block scalar does not hold as it
// is: a character YAML does not print other than a line feed or a tab,
// or a first line that begins with a space, which reads as the block's
// indentation.
var blockUnsafe = regexp.MustCompile(`[\x00-\x08\x0b-\x1f\x7f-\x{9f}\x{2028}\x{2029}\x{feff}\x{fffe}\x{ffff}]|^ `)

// blockSafe reports whether run reads back as itself from a literal block
// scalar, "run: |" and its lines.
func blockSafe(run string) bool {
	return !blockUnsafe.MatchString(run)
}

// yamlKeywords are the plain scalars YAML reads as something other than a
// string.
var yamlKeywords = []string{"true", "false", "yes", "no", "on", "off", "y", "n", "null", "~"}

// scalar writes s as a plain YAML scalar when one reads back as s, else
// double-quoted. A scalar that begins with a digit is quoted, so a version
// stays a string.
func scalar(s string) string {
	if s != "" && !plainUnsafe.MatchString(s) && !slices.Contains(yamlKeywords, strings.ToLower(s)) {
		return s
	}
	return quoted(s)
}

// quoted writes s as a double-quoted YAML scalar, which JSON's string
// syntax is. JSON leaves DEL, the C1 controls and the byte-order mark as
// they are, which YAML does not print, so those are escaped too.
func quoted(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return unprintableEscaper.ReplaceAllStringFunc(strings.TrimSuffix(b.String(), "\n"), func(r string) string {
		return fmt.Sprintf(`\u%04x`, []rune(r)[0])
	})
}

// unprintableEscaper matches what JSON writes as it is and YAML does not
// print.
var unprintableEscaper = regexp.MustCompile(`[\x7f-\x{9f}\x{feff}\x{fffe}\x{ffff}]`)
