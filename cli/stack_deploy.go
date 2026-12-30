package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/generator/cigen"
	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack"
	"github.com/parable-work/superschematic/internal/stack/local"
	"github.com/parable-work/superschematic/internal/stackdeploy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The cloud half of the `stack` commands (docs/stack-model.md, sections
// 7.3, 11.1 and 11.2): bootstrap, secrets set, plan, deploy, destroy and
// outputs. Each resolves one environment of a stack from its schemas, as
// the stack generator does, and hands it to internal/stackdeploy, which
// drives the environment's target and provisioner.

func init() {
	registerStackCommands(
		newStackBootstrapCmd,
		newStackSecretsCmd,
		newStackPlanCmd,
		newStackBuildCmd,
		newStackDeployCmd,
		newStackDestroyCmd,
		newStackOutputsCmd,
		newStackStatusCmd,
		newStackUnlockCmd,
	)
}

// newStackSecretsCmd groups `secrets set`.
func newStackSecretsCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Enter the values of an environment's secrets",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newStackSecretsSetCmd(a))
	return cmd
}

// stackFlags are the flags every cloud stack command shares. outputRoot
// is a command's own --out, the output root a build wrote (stack run's);
// empty is <schemas-root>/dist.
type stackFlags struct {
	stackDir   string
	namingPath string
	programDir string
	params     []string
	outputRoot string
	// prepared is --prepared, the directory `stack prepare` wrote.
	prepared string
}

// register adds the shared flags; a command that runs one run of an
// environment takes --param too.
func (f *stackFlags) register(cmd *cobra.Command, run bool) {
	cmd.Flags().StringVar(&f.stackDir, "stack", "", stackFlagUsage)
	addNamingFlag(cmd, &f.namingPath, "(default <stack>/../../superschematic.toml)")
	cmd.Flags().StringVar(&f.programDir, "program-dir", "", "render the provisioner's program here (default <schemas-root>/dist/program/<stack>/<environment>)")
	if run {
		cmd.Flags().StringArrayVar(&f.params, "param", nil, "a parameter's value for this run of a parameterized environment: <name>=<value> (repeatable)")
	}
}

// registerPrepared adds --prepared, which plan, build, deploy, destroy,
// outputs, status and unlock take (D47, amended).
func (f *stackFlags) registerPrepared(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.prepared, "prepared", "", "the directory stack prepare wrote: read the sidecar documents, build contexts, sites and bundles from it, and run no project code (no Bun, no install, no build)")
}

// gateFlags are the hazard gate's flags, which plan and deploy share.
type gateFlags struct {
	failOn          []string
	allow           []string
	acknowledgments string
}

func (g *gateFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringSliceVar(&g.failOn, "fail-on", []string{"all"}, "hazard classes that stop the deploy unless --allow names each hazard (comma-separated; all for every class, none for no gate)")
	cmd.Flags().StringArrayVar(&g.allow, "allow", nil, "a hazard id to acknowledge, as the plan lists it (repeatable)")
	cmd.Flags().StringVar(&g.acknowledgments, "acknowledgments", "", "a directory of acknowledgments the repository commits, <stack>/"+stackdeploy.AcknowledgmentsDir+" in the generated CI: acknowledge the hazards its <environment>.json names, and refuse one that matches no hazard of the plans")
}

// acknowledge reads the acknowledgments of c's environment into g, when
// --acknowledgments names a directory.
func (g *gateFlags) acknowledge(gate *stackdeploy.Gate, c *deployContext) error {
	if g.acknowledgments == "" {
		return nil
	}
	var environments []string
	for _, e := range c.stack.Environments {
		environments = append(environments, e.Name)
	}
	acks, file, err := stackdeploy.ReadAcknowledgments(g.acknowledgments, c.env.Environment, environments)
	if err != nil {
		return err
	}
	gate.Acknowledged, gate.File = acks, file
	return nil
}

func (g *gateFlags) gate() (stackdeploy.Gate, error) {
	if len(g.failOn) == 1 && g.failOn[0] == "none" {
		return stackdeploy.Gate{FailOn: []string{}, Allow: g.allow}, nil
	}
	classes, err := parseHazardClasses(g.failOn)
	if err != nil {
		return stackdeploy.Gate{}, err
	}
	failOn := []string{}
	for _, class := range classes {
		failOn = append(failOn, string(class))
	}
	return stackdeploy.Gate{FailOn: failOn, Allow: g.allow}, nil
}

// deployContext is one stack command's environment, resolved from the
// schemas, with what loaded it. The project is the one stack dev opens
// (openStackProject). The environment is resolved here rather than read
// from the build's environment.json (stackProject.environment), so a plan
// needs no build and never reads a stale environment, and the schemas
// version beside it loads the DB models the migration plans need.
type deployContext struct {
	project  *stackProject
	reg      *registry.Registry
	schema   *ir.Schema
	env      *ir.ResolvedEnvironment
	version  *schemaVersion
	services []stack.Service
	dir      string
	cleanup  []func()

	// stack and config are the stack's declaration and its service's
	// config, and schemasRoot the canonical checkout it resolves in.
	stack       *ir.Stack
	config      *schemaconfig.SchemaConfig
	schemasRoot string

	// prepared is what `stack prepare` wrote, when --prepared names it:
	// the sidecar documents load from it, and a deploy's or a build's
	// contexts, sites and bundles come from it (D47, amended).
	prepared *stackdeploy.Prepared
}

// checkAppExtensions refuses, as the stack's build does (D78), a stack
// with an app that needs an extension this binary does not link: a
// command that builds its deployables' images, stack build, deploy and
// prepare, would build the app's from an entrypoint this binary never
// wrote, or from a stale one an earlier build left.
func checkAppExtensions(reg *registry.Registry, st *ir.Stack, services []stack.Service) error {
	apps, err := stack.Apps(stack.Input{Stack: st, Services: services})
	if err != nil {
		return err
	}
	var linked []string
	if reg != nil {
		linked = reg.Extensions()
	}
	return stack.CheckAppExtensions(apps, linked)
}

func (c *deployContext) close() {
	for i := len(c.cleanup) - 1; i >= 0; i-- {
		c.cleanup[i]()
	}
}

// openDeployContext opens the stack, resolves the environment named
// environment, and names the program directory. A local environment runs
// with `stack dev`, so only a command that serves one, secrets set,
// passes allowLocal.
func openDeployContext(cmd *cobra.Command, a *app, flags *stackFlags, environment string, allowLocal bool) (*deployContext, error) {
	p, err := openStackProject(cmd, a, flags.stackDir, flags.outputRoot, flags.namingPath)
	if err != nil {
		return nil, err
	}
	version, err := openSchemaVersion(p.servicesRoot, p.names, p.reg)
	if err != nil {
		return nil, err
	}
	c := &deployContext{project: p, reg: p.reg, version: version, cleanup: []func(){version.close}}
	fail := func(err error) (*deployContext, error) {
		c.close()
		return nil, err
	}
	if flags.prepared != "" {
		if c.prepared, err = stackdeploy.ReadPrepared(flags.prepared); err != nil {
			return fail(err)
		}
		if err := c.prepared.CheckProvenance(stackdeploy.CIProvenance()); err != nil {
			return fail(err)
		}
		version.replay(c.prepared, p.repositoryRoot())
	}
	schema, cfg, st, services, err := version.stack(p)
	if err != nil {
		return fail(err)
	}
	if c.prepared != nil {
		if err := c.prepared.CheckFor(st.Name, environment, false); err != nil {
			return fail(err)
		}
	}
	c.schema, c.services = schema, services
	if !stackHasEnvironment(st, environment) {
		var known []string
		for _, e := range st.Environments {
			known = append(known, e.Name)
		}
		return fail(fmt.Errorf("stack %s has no environment %s (its environments: %s)", st.Name, environment, strings.Join(known, ", ")))
	}
	// The checkout is the build's, so a local environment resolves here
	// with the containers and ports stack dev runs it with.
	schemasRoot, err := stack.CanonicalSchemasRoot(p.schemasRoot)
	if err != nil {
		return fail(err)
	}
	if c.env, err = stack.Resolve(p.reg, stack.Input{Stack: st, Services: c.services, Environment: environment, SchemasRoot: schemasRoot}); err != nil {
		return fail(err)
	}
	c.stack, c.config, c.schemasRoot = st, cfg, schemasRoot
	if c.env.Target == local.Target && !allowLocal {
		return fail(fmt.Errorf("environment %s is on the %s target, which `stack %s` does not deploy: run it with `superschematic stack dev --environment %s`",
			environment, local.Target, cmd.Name(), environment))
	}
	if err := refuseBinary(cmd, c.env); err != nil {
		return fail(err)
	}
	c.dir = flags.programDir
	if c.dir == "" {
		c.dir = programDir(p.outputRoot, st.Name, environment)
	}
	return c, nil
}

// environmentsOn resolves every environment of the stack on target, in
// declaration order: the environments bootstrap scopes the CI's
// identities by (D69).
func (c *deployContext) environmentsOn(target string) ([]*ir.ResolvedEnvironment, error) {
	var out []*ir.ResolvedEnvironment
	for _, e := range c.stack.Environments {
		env := c.env
		if e.Name != c.env.Environment {
			var err error
			if env, err = stack.Resolve(c.reg, stack.Input{Stack: c.stack, Services: c.services, Environment: e.Name, SchemasRoot: c.schemasRoot}); err != nil {
				return nil, err
			}
		}
		if env.Target == target {
			out = append(out, env)
		}
	}
	return out, nil
}

// warnConflicts writes a warning for each environment of the stack that
// could not be deployed beside c's (stack.Conflicts), on w. An environment
// that does not resolve is passed over: this command is not about it, and
// the build and check report it.
func (c *deployContext) warnConflicts(w io.Writer) {
	for _, e := range c.stack.Environments {
		if e.Name == c.env.Environment {
			continue
		}
		other, err := stack.Resolve(c.reg, stack.Input{Stack: c.stack, Services: c.services, Environment: e.Name, SchemasRoot: c.schemasRoot})
		if err != nil {
			continue
		}
		for _, conflict := range stack.Conflicts(c.reg, []*ir.ResolvedEnvironment{c.env, other}) {
			_, _ = fmt.Fprintf(w, "warning: %s\n", conflict)
		}
	}
}

// ciGitHub is the branch the stack's generated GitHub Actions workflow
// deploys from, its outputs.ci.github branch or registry.DefaultCIBranch
// when it names none or has no workflow, and the workflow's path from
// the repository root: its install directory, cigen.GitHubDir unless set,
// and the file the renderer names after the stack (#646).
func (c *deployContext) ciGitHub() (branch, workflow string, err error) {
	outputs, err := registry.ParseOutputs(c.config.Outputs, c.reg)
	if err != nil {
		return "", "", err
	}
	opts := outputs.CI[cigen.GitHubRenderer]
	branch, dir := opts.Branch, opts.Install
	if branch == "" {
		branch = registry.DefaultCIBranch
	}
	if dir == "" {
		dir = cigen.GitHubDir
	}
	return branch, path.Join(filepath.ToSlash(dir), cigen.GitHubWorkflow(c.stack.Name)), nil
}

func stackHasEnvironment(st *ir.Stack, name string) bool {
	for _, e := range st.Environments {
		if e.Name == name {
			return true
		}
	}
	return false
}

// localSecretsStore is a local environment's secret store over the
// secrets.env stack dev reads (local.SecretsFile, local.WriteSecret). The
// local target registers no SecretStore: the file sits under the schemas
// root, which a registry does not know. So secrets set hands this one to
// the operation in the target's place.
type localSecretsStore struct {
	schemasRoot string
}

var _ registry.SecretStore = localSecretsStore{}

func (c *deployContext) localSecrets() localSecretsStore {
	return localSecretsStore{schemasRoot: c.project.schemasRoot}
}

func (s localSecretsStore) path(env *ir.ResolvedEnvironment) string {
	return filepath.Join(local.StateDir(s.schemasRoot, env.Stack, env.Environment), local.SecretsFile)
}

func (s localSecretsStore) Exists(_ context.Context, env *ir.ResolvedEnvironment, id string) (bool, error) {
	values, err := local.ReadSecrets(s.path(env))
	_, ok := values[id]
	return ok, err
}

func (s localSecretsStore) List(_ context.Context, env *ir.ResolvedEnvironment) ([]string, error) {
	values, err := local.ReadSecrets(s.path(env))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, secret := range env.Secrets {
		if _, ok := values[secret.ID]; ok {
			ids = append(ids, secret.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (s localSecretsStore) Set(_ context.Context, env *ir.ResolvedEnvironment, id string, value []byte) error {
	if _, err := local.EnsureStateDir(s.schemasRoot, env.Stack, env.Environment); err != nil {
		return err
	}
	return local.WriteSecret(s.path(env), id, string(value))
}

func (s localSecretsStore) Get(_ context.Context, env *ir.ResolvedEnvironment, id string) ([]byte, error) {
	values, err := local.ReadSecrets(s.path(env))
	if err != nil {
		return nil, err
	}
	value, ok := values[id]
	if !ok {
		return nil, fmt.Errorf("secret %s has no value", id)
	}
	return []byte(value), nil
}

// parseParams reads --param values.
func parseParams(values []string) (map[string]string, error) {
	params := map[string]string{}
	for _, value := range values {
		name, v, ok := strings.Cut(value, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("--param %q: want <name>=<value>", value)
		}
		if _, dup := params[name]; dup {
			return nil, fmt.Errorf("--param names %s twice", name)
		}
		params[name] = v
	}
	return params, nil
}

// options returns the operations' options over the run --param names.
func (c *deployContext) options(cmd *cobra.Command, params map[string]string) stackdeploy.Options {
	return stackdeploy.Options{
		Registry: c.reg,
		Run:      registry.Run{Environment: c.env, Parameters: params},
		Dir:      c.dir,
		Log:      cmd.ErrOrStderr(),
	}
}

// sources says where the stack's build wrote each server's Dockerfile, and
// every image's build context: the repository root, the parent of the
// schemas root, or the naming file's [paths] build_context
// (docs/stack-model.md, section 8.2). Each site's package is under the
// parent of the schemas root, which the naming file's
// [implementation_paths] are relative to (D55).
//
// With --prepared, the contexts, sites and bundles are the ones `stack
// prepare` wrote for the environment, and nothing builds here (D47,
// amended).
func (c *deployContext) sources() (*stackdeploy.Sources, error) {
	if c.prepared != nil {
		if err := c.prepared.CheckFor(c.stack.Name, c.env.Environment, true); err != nil {
			return nil, err
		}
		return &stackdeploy.Sources{Prepared: c.prepared}, nil
	}
	return c.project.sources(), nil
}

// sources says where the project's build wrote, and where its repository
// and its sites' packages are.
func (p *stackProject) sources() *stackdeploy.Sources {
	return &stackdeploy.Sources{
		OutputRoot:         p.outputRoot,
		RepositoryRoot:     p.names.BuildContext(p.repositoryRoot()),
		ImplementationRoot: p.repositoryRoot(),
	}
}

// repositoryRoot is the parent of the schemas root: the root a site's
// package and the naming file's [implementation_paths] are relative to,
// and a prepared document's sources (D47, amended).
func (p *stackProject) repositoryRoot() string { return filepath.Dir(p.schemasRoot) }

// digests returns the IR digest of each service the stack reaches:
// `sha256:` and the hex SHA-256 of the IR's canonical JSON.
func (c *deployContext) digests() (map[string]string, error) {
	out := map[string]string{}
	for _, svc := range c.services {
		schema, _, err := c.version.load(svc.Name)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(schema)
		if err != nil {
			return nil, err
		}
		canonical, err := ir.CanonicalJSON(raw)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(canonical)
		out[svc.Name] = "sha256:" + hex.EncodeToString(sum[:])
	}
	return out, nil
}

// planner plans a DB service's migration from a recorded model to the
// schema now, with the readers of the schemas root as the readers after
// the rollout. The recorded model has no services beside it, so there
// are no readers before it (D27).
func (c *deployContext) planner() stackdeploy.Planner {
	return func(service, dialect string, from json.RawMessage) (*stackdeploy.DatabasePlan, error) {
		d := sqlmigrate.Dialect(dialect)
		if err := c.version.requireDialect(service, d); err != nil {
			return nil, err
		}
		to, err := c.version.model(service, d)
		if err != nil {
			return nil, err
		}
		var fromModel *sqlmigrate.Model
		if len(from) > 0 {
			fromModel = &sqlmigrate.Model{}
			decoder := json.NewDecoder(bytes.NewReader(from))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(fromModel); err != nil {
				return nil, fmt.Errorf("the model the deploy manifest records for %s: %w", service, err)
			}
		}
		reads, err := c.version.reads(service, to)
		if err != nil {
			return nil, err
		}
		plan, err := sqlmigrate.Diff(fromModel, to, sqlmigrate.Options{ReadersAfter: reads})
		if err != nil {
			return nil, err
		}
		return stackdeploy.PlanOf(plan)
	}
}

// --- bootstrap ---

func newStackBootstrapCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	var repository string
	var github bool
	cmd := &cobra.Command{
		Use:   "bootstrap <environment>",
		Short: "Prepare the cloud project an environment deploys to",
		Long: `bootstrap prepares the cloud project an environment deploys to, with an
owner's credentials (application default credentials on gcp), and is safe
to run again. The environment's target does the work: on gcp it enables
the APIs, creates the state bucket and its KMS key, applies the Artifact
Registry repository, the deployer and planner accounts and Workload
Identity Federation for the GitHub repository the git remote names, and
creates the secret of each platform credential the environment needs.
Each account admits only the generated CI's jobs that sign in as it, by
the stack's environments in the project and its CI branch: run bootstrap
again after adding an environment to a project or changing the branch.

Then it records what only the cloud knows in the stack's schema: on gcp,
the project's number, as projectNumber in the gcp values of the
environment that sets project, which the generated CI's identity needs.
It writes the value when the schema has none or holds another, leaves the
file alone when it matches, and prints a line for each. A TypeScript
schema changes in that property alone; for a JSON or YAML schema it
prints the property to add.

On cloudflare it verifies the token in CLOUDFLARE_API_TOKEN, creates the R2
buckets that hold the state and bootstrap's own state, generates each one's
passphrase on the first run and prints it once, or checks the ones in
PULUMI_CONFIG_PASSPHRASE and SUPERSCHEMATIC_BOOTSTRAP_PASSPHRASE, finds or
creates the account's Secrets Store, and applies the deployer, planner and
preview account tokens. With --github it sets the tokens the
environment's jobs read and the state's passphrase as the repository's
GitHub Actions secrets through gh, at the scopes the generated workflow
reads them from; without gh, it prints the commands to run and each token
once. No CI job gets the bootstrap's passphrase. It records
workersSubdomain and secretsStoreId beside accountId.

Last, it asks for each credential that has no value, without echoing it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := openDeployContext(cmd, a, flags, args[0], false)
			if err != nil {
				return err
			}
			defer c.close()
			if !cmd.Flags().Changed("repository") {
				repository = gitHubRepository(cmd.Context(), filepath.Dir(c.version.servicesRoot))
			}
			envs, err := c.environmentsOn(c.env.Target)
			if err != nil {
				return err
			}
			branch, workflow, err := c.ciGitHub()
			if err != nil {
				return err
			}
			recorded, err := stackdeploy.Bootstrap(cmd.Context(), stackdeploy.BootstrapOptions{
				Options:      c.options(cmd, nil),
				Repository:   repository,
				Branch:       branch,
				Workflow:     workflow,
				Environments: envs,
				Prompter:     terminalPrompter(cmd),
				Source:       &stackdeploy.SchemaSource{Schema: c.schema, Dir: c.project.dir, EditTypeScript: editTypeScript},
				GitHub:       github,
				Reveal:       cmd.OutOrStdout(),
			})
			// A value recorded before a credential's prompt failed is
			// in the schema all the same, so its line is printed.
			for _, r := range recorded {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), r)
			}
			return err
		},
	}
	flags.register(cmd, false)
	cmd.Flags().StringVar(&repository, "repository", "", "the GitHub repository the CI runs in, owner/name (default: read from the git remote origin)")
	cmd.Flags().BoolVar(&github, "github", false, "store what the generated CI signs in with as the repository's GitHub Actions secrets, through gh: the cloudflare target's tokens and passphrase")
	return cmd
}

// editTypeScript is the TypeScript reader's edit of an environment's
// value, which bootstrap records the values its target returns with
// (D47). The CLI hands it in so that internal/stackdeploy, and the stack
// package extensions import, never link the compiler.
func editTypeScript(fileName string, src []byte, v stackdeploy.EnvironmentValue) ([]byte, string, bool, error) {
	return tsreader.SetEnvironmentValue(fileName, src, tsreader.EnvironmentValue(v))
}

// gitHubRepositoryPattern reads owner/name from a GitHub remote URL, over
// HTTPS or SSH.
var gitHubRepositoryPattern = regexp.MustCompile(`^(?:https://(?:[^@/]+@)?github\.com/|git@github\.com:|ssh://git@github\.com/)([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// gitHubRepository returns the GitHub repository the git remote origin of
// dir names, or "" when there is none.
func gitHubRepository(ctx context.Context, dir string) string {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return parseGitHubRemote(strings.TrimSpace(string(out)))
}

func parseGitHubRemote(url string) string {
	if m := gitHubRepositoryPattern.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

// --- secrets set ---

func newStackSecretsSetCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	var fromStdin bool
	var valueFile string
	cmd := &cobra.Command{
		Use:   "set <environment> [Type.FIELD]",
		Short: "Enter the value of each secret of an environment that has none, or of the one named",
		Long: `set asks for the value of every secret of the environment that has none,
and every platform credential, without echoing it, and stores each in the
target's secret store (Secret Manager on gcp). Name one secret, by the
type that declares it and its field (PaymentsSecrets.STRIPE_KEY), to set
it whether or not it has a value. A value is never written to a file.

Without a terminal, give one named secret's value with --from-stdin, which
reads it from standard input, or --value-file, which reads it from a file;
a platform credential is named by its secret. Exactly one trailing newline
(\n or \r\n) is stripped from it, and the rest is stored as it is; an empty
value is refused. No argument takes a value, since the shell's history and
the process list would show it.

  pass show stripe-key | superschematic stack secrets set Staging PaymentsSecrets.STRIPE_KEY --from-stdin

An application secret's storage is created by the deploy's infrastructure
step, so on a fresh environment run stack deploy first: it stops for the
values it lacks, and asks for them when it runs at a terminal.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			prompter, err := secretValuePrompter(cmd, args, fromStdin, valueFile)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, flags, args[0], true)
			if err != nil {
				return err
			}
			defer c.close()
			var store registry.SecretStore
			if c.env.Target == local.Target {
				store = c.localSecrets()
			}
			only := ""
			if len(args) == 2 {
				only = args[1]
			}
			stored, err := stackdeploy.SetSecrets(cmd.Context(), stackdeploy.SecretsOptions{
				Options:  c.options(cmd, nil),
				Only:     only,
				Prompter: prompter,
				Store:    store,
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "stored %d secret value(s) of %s\n", len(stored), args[0])
			return err
		},
	}
	flags.register(cmd, false)
	cmd.Flags().BoolVar(&fromStdin, "from-stdin", false, "read the named secret's value from standard input, less one trailing newline")
	cmd.Flags().StringVar(&valueFile, "value-file", "", "read the named secret's value from this file, less one trailing newline")
	cmd.MarkFlagsMutuallyExclusive("from-stdin", "value-file")
	return cmd
}

// secretValuePrompter is what secrets set takes its values from: the one
// value --from-stdin or --value-file gives, for the one secret args names,
// or the terminal. No error it returns holds a value.
func secretValuePrompter(cmd *cobra.Command, args []string, fromStdin bool, valueFile string) (stackdeploy.Prompter, error) {
	fromFile := cmd.Flags().Changed("value-file")
	if !fromStdin && !fromFile {
		if p := terminalPrompter(cmd); p != nil {
			return p, nil
		}
		return nil, errors.New("stack secrets set asks for each value at a terminal, and stdin is not one; name one secret and give its value with --from-stdin or --value-file <path>")
	}
	flag := "--from-stdin"
	if fromFile {
		flag = "--value-file"
	}
	if len(args) != 2 {
		return nil, fmt.Errorf("%s gives the value of one secret: name it after the environment, as in `stack secrets set %s PaymentsSecrets.STRIPE_KEY %s`", flag, args[0], flag)
	}
	var data []byte
	var err error
	if fromFile {
		if data, err = os.ReadFile(valueFile); err != nil {
			return nil, fmt.Errorf("--value-file: %w", err)
		}
	} else {
		if isTerminal(cmd.InOrStdin()) {
			return nil, errors.New("--from-stdin reads a value piped to it, and stdin is a terminal, which would show it: leave the flag out to be asked with the echo off")
		}
		if data, err = io.ReadAll(cmd.InOrStdin()); err != nil {
			return nil, fmt.Errorf("--from-stdin: %w", err)
		}
	}
	value := trimNewline(data)
	if len(value) == 0 {
		return nil, fmt.Errorf("%s gives an empty value for %s; nothing was stored", flag, args[1])
	}
	return givenValue(value), nil
}

// trimNewline is data without the one line ending it ends with, \n or
// \r\n, which echo and an editor add. A second one is part of the value.
func trimNewline(data []byte) []byte {
	if line, ok := bytes.CutSuffix(data, []byte("\n")); ok {
		return bytes.TrimSuffix(line, []byte("\r"))
	}
	return data
}

// givenValue answers a prompt with the value a flag gave, and shows
// nothing.
type givenValue []byte

func (v givenValue) Secret(string) ([]byte, error) { return v, nil }

// --- plan ---

func newStackPlanCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	gate := &gateFlags{}
	var images, sites, bundles []string
	var out, format string
	cmd := &cobra.Command{
		Use:   "plan <environment>",
		Short: "Show what a deploy of an environment would change, and its migration plans",
		Long: `plan shows what stack deploy would do, and changes nothing: the
provisioner's plan of every resource, with each server's image the deploy
manifest records or --image names pinned, and the migration plan of each
database from the schema the manifest records (D27). It builds nothing: a
server whose platform runs a bundle is planned with the bundle the
manifest records or --bundle names, which it fetches from the target and
places beside the program (D64). It also lists the secrets with no value,
the servers with no image or bundle yet, and, for a domain no DNS
platform holds, the records to create by hand. The read-only planner
account runs it in CI.

With --fail-on, which is every hazard class by default, it exits 1 after
printing when a plan has a hazard no --allow names and no acknowledgment
of --acknowledgments acknowledges, or when an acknowledgment matches no
hazard of the plans, as stack deploy refuses them. --out writes the plan
as JSON; stack deploy --expect checks that it runs the same migration
plans.

--acknowledgments names the directory a pull request keeps its
acknowledgments in, <stack>/acknowledgments in the generated CI: its
<environment>.json lists each hazard the review accepted, by DB service,
hazard id and the hash of the model the plan moves the service to, with
why it is safe. A missing file or directory acknowledges nothing.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != "text" && format != "json" {
				return fmt.Errorf("--format %q: want text or json", format)
			}
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			imgs, err := stackdeploy.ParseImages(images)
			if err != nil {
				return err
			}
			files, err := stackdeploy.ParseSites(sites)
			if err != nil {
				return err
			}
			bundled, err := stackdeploy.ParseBundles(bundles)
			if err != nil {
				return err
			}
			g, err := gate.gate()
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, flags, args[0], false)
			if err != nil {
				return err
			}
			defer c.close()
			c.warnConflicts(cmd.ErrOrStderr())
			if err := gate.acknowledge(&g, c); err != nil {
				return err
			}
			// What --prepared names was checked as stack prepare wrote it.
			var src *stackdeploy.Sources
			if c.prepared == nil {
				src = c.project.sources()
			}
			result, err := stackdeploy.Plan(cmd.Context(), stackdeploy.PlanOptions{
				Options: c.options(cmd, params),
				Images:  imgs,
				Sites:   files,
				Bundles: bundled,
				Planner: c.planner(),
				Gate:    g,
				Sources: src,
			})
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(result, "", "  ")
			if err != nil {
				return err
			}
			data = append(data, '\n')
			if out != "" {
				if err := os.WriteFile(out, data, 0o644); err != nil {
					return fmt.Errorf("writing --out: %w", err)
				}
			}
			w := cmd.OutOrStdout()
			if format == "json" {
				_, err = w.Write(data)
			} else {
				err = writePlanText(w, args[0], result)
			}
			if err != nil {
				return err
			}
			var refused []error
			if len(result.Unmatched) > 0 {
				refused = append(refused, &stackdeploy.AcknowledgmentsError{File: g.File, Problems: result.Unmatched})
			}
			if len(result.Unallowed) > 0 {
				refused = append(refused, &stackdeploy.HazardsError{Hazards: result.Unallowed, File: g.File})
			}
			return errors.Join(refused...)
		},
	}
	flags.register(cmd, true)
	flags.registerPrepared(cmd)
	gate.register(cmd)
	cmd.Flags().StringArrayVar(&images, "image", nil, "a server's or job's image: <deployable>=<repository>@sha256:<digest> (repeatable)")
	cmd.Flags().StringArrayVar(&sites, "site", nil, "the files a site serves: <site>=sha256:<digest> (repeatable)")
	cmd.Flags().StringArrayVar(&bundles, "bundle", nil, "the bundle a server, job or worker runs, published before: <deployable>=sha256:<digest> (repeatable)")
	cmd.Flags().StringVar(&out, "out", "", "write the plan as JSON to this file, for stack deploy --expect")
	cmd.Flags().StringVar(&format, "format", "text", "print the plan as text or json")
	return cmd
}

// writePlanText prints a plan for a person.
func writePlanText(w io.Writer, environment string, r *stackdeploy.PlanResult) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Plan of %s\n\nResources: %d change(s)\n", r.Run, len(r.Changes))
	for _, c := range r.Changes {
		fmt.Fprintf(&b, "  %-8s %s\n", c.Action, c.Resource)
	}
	if len(r.Pending) > 0 {
		b.WriteString("\nMigration phases a failed deploy left part-way, which the deploy finishes first:\n")
		for _, p := range r.Pending {
			fmt.Fprintf(&b, "  %s on %s: the %s phase of plan %s\n", p.Service, p.Database, p.Phase, p.Plan)
		}
	}
	for _, p := range r.Databases {
		fmt.Fprintf(&b, "\nMigration of %s on database %s: %d expand, %d contract step(s), plan %s\n", p.Service, p.Database, p.ExpandSteps, p.ContractSteps, p.Hash)
		if p.ExpandSteps+p.ContractSteps > 0 && p.Text != "" {
			for _, line := range strings.Split(strings.TrimRight(p.Text, "\n"), "\n") {
				fmt.Fprintf(&b, "  %s\n", line)
			}
		}
	}
	if len(r.Unallowed) > 0 {
		b.WriteString("\nHazards nothing acknowledges:\n")
		for _, h := range r.Unallowed {
			fmt.Fprintf(&b, "  %s of %s, moving it to model %s\n    %s\n", h.ID, h.Service, h.To, h.Reason)
		}
	}
	if len(r.Unmatched) > 0 {
		b.WriteString("\nAcknowledgments that match no hazard of the plans:\n")
		for _, p := range r.Unmatched {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}
	if len(r.Jobs) > 0 {
		fmt.Fprintf(&b, "\nJobs the deploy runs once after the rollout, before the contract phase: %s\n", strings.Join(r.Jobs, ", "))
	}
	if len(r.ExternalCallers) > 0 {
		b.WriteString("\nCallers from outside the stack, which the environment's settings admit:\n")
		for _, c := range r.ExternalCallers {
			fmt.Fprintf(&b, "  %s calls %s on %s as %s, vouched for by %s", c.Name, c.API, c.Server, c.Subject, c.Issuer)
			if len(c.Serves) > 0 {
				fmt.Fprintf(&b, ", as a server of %s", strings.Join(c.Serves, ", "))
			}
			b.WriteString("\n")
		}
	}
	if len(r.ExternalCalls) > 0 {
		b.WriteString("\nCalls to APIs outside the stack, which the environment's uses name:\n")
		for _, c := range r.ExternalCalls {
			at := c.URL
			if at == "" {
				at = fmt.Sprintf("%s of stack %s", c.Environment, c.Stack)
			}
			fmt.Fprintf(&b, "  %s calls %s at %s, ", c.Caller, c.API, at)
			if c.Audience != "" {
				fmt.Fprintf(&b, "with a service credential for %s\n", c.Audience)
			} else {
				fmt.Fprintf(&b, "with no service credential, since uses.%s names no audience\n", c.Use)
			}
		}
	}
	if len(r.Unpinned) > 0 {
		fmt.Fprintf(&b, "\nServers and jobs with no image yet, planned at their repository: %s (deploy builds them, or takes them with --image)\n", strings.Join(r.Unpinned, ", "))
	}
	if m := r.MissingSources; m != nil {
		fmt.Fprintf(&b, "\nThis checkout cannot build the images of %s, so a deploy from it stops before it changes anything. It lacks superscalar's sources, which a checkout staged with --prebuilt does not have:\n", strings.Join(m.Deployables, ", "))
		for _, p := range m.Paths {
			fmt.Fprintf(&b, "  %s\n", p)
		}
		fmt.Fprintf(&b, "Run `%s` before the deploy, or give each image with --image.\n", m.Fix)
	}
	if len(r.Unpublished) > 0 {
		fmt.Fprintf(&b, "\nSites with no files yet, planned with no digest: %s (deploy builds them, or takes them with --site)\n", strings.Join(r.Unpublished, ", "))
	}
	if len(r.Unbundled) > 0 {
		fmt.Fprintf(&b, "\nServers and jobs with no bundle yet, planned with no digest: %s (deploy builds them, or takes them with --bundle)\n", strings.Join(r.Unbundled, ", "))
	}
	if len(r.MissingSecrets) > 0 {
		fmt.Fprintf(&b, "\nSecrets with no value: %s (stack secrets set %s)\n", strings.Join(r.MissingSecrets, ", "), environment)
	}
	if r.Lock != nil {
		fmt.Fprintf(&b, "\nThe deploy lock of %s is held by %s: the plan may change when it ends.\n", r.Run, r.Lock)
	}
	if len(r.ManualRecords) > 0 {
		b.WriteString("\nNo DNS platform holds the domain; create these records by hand:\n")
		for _, rec := range r.ManualRecords {
			name, _ := json.Marshal(rec.Name)
			value, _ := json.Marshal(rec.Value)
			fmt.Fprintf(&b, "  %s %s %s\n", name, rec.Type, value)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// --- build ---

func newStackBuildCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	var deployables, servers []string
	var force bool
	var out, format string
	binary := &binaryBuildFlags{}
	cmd := &cobra.Command{
		Use:   "build <environment>",
		Short: "Build the images of an environment's servers and jobs, and its sites' files, without deploying them",
		Long: `build builds, through the environment's target (Cloud Build on gcp), the
image of each server and job whose build context changed since the image
the deploy manifest records, as stack deploy would, and deploys nothing.
Each Go or TypeScript server, job and worker builds from the Dockerfile
superschematic build-all writes at <output-root>/server/<stack>/<deployable>/,
with the repository root as its context, cut down by the
Dockerfile.dockerignore beside it.

Each site builds with its package's build script after a frozen install of
the Bun workspace, and its files go up where the target serves sites from,
under their digest, when they differ from the ones it serves; they serve
nothing until a deploy takes them (docs/stack-model.md, section 8.10).
Each server, job or worker whose platform runs a bundle builds with bun
bundle.ts in its package, after the same install, and the target keeps
its files under their digest when they differ from the ones it runs
(section 18.5).

It prints each image as a stack deploy --image flag, each site's files as
a --site flag and each bundle as a --bundle flag; --format json prints the
result, and --out writes it to a file. --deployable builds the servers,
jobs and sites it names only, and --force builds one whose context or
files did not change. A build writes no deploy manifest. A stack with an
app that needs an extension this binary does not link is refused, as
build-all refuses it: run the binary that links it (D78).

An environment that builds as one binary, as one on the embedded target
does (D116), is built otherwise: build builds the stack and every service
it reaches, runs the site's build, plans the step each database's SQLite
file takes from the model the last recorded plan ends at to the schema's
model, writes the plans and the site's files into the environment's crate
at <output-root>/embedded/<stack>/<environment>/, builds it with cargo
build --release --locked in the output root's Cargo workspace, and prints
the binary's path, alone, on its standard output. The binary carries
every recorded plan of each database, and migrates its files with them as
it starts. --release records the step, numbered, in the Stack service's
plans/<environment>/<db>/, to commit, and refuses one with a hazard no
--allow names; without it the binary carries the step and nothing is
recorded.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != "text" && format != "json" {
				return fmt.Errorf("--format %q: want text or json", format)
			}
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, flags, args[0], false)
			if err != nil {
				return err
			}
			defer c.close()
			if err := checkAppExtensions(c.reg, c.stack, c.services); err != nil {
				return err
			}
			if c.env.IsBinary() {
				return c.buildBinary(cmd, binary)
			}
			if binary.used(cmd) {
				return fmt.Errorf("--release, --fail-on and --allow are for an environment that builds as one binary (D116), and environment %s, on the %s target, builds none", args[0], c.env.Target)
			}
			src, err := c.sources()
			if err != nil {
				return err
			}
			result, err := stackdeploy.Build(cmd.Context(), stackdeploy.BuildOptions{
				Options:     c.options(cmd, params),
				Sources:     *src,
				Deployables: append(slices.Clone(deployables), servers...),
				Force:       force,
			})
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(result, "", "  ")
			if err != nil {
				return err
			}
			data = append(data, '\n')
			if out != "" {
				if err := os.WriteFile(out, data, 0o644); err != nil {
					return fmt.Errorf("writing --out: %w", err)
				}
			}
			w := cmd.OutOrStdout()
			if format == "json" {
				_, err = w.Write(data)
				return err
			}
			for _, flag := range result.ImageFlags() {
				if _, err := fmt.Fprintf(w, "--image %s\n", flag); err != nil {
					return err
				}
			}
			for _, flag := range result.SiteFlags() {
				if _, err := fmt.Fprintf(w, "--site %s\n", flag); err != nil {
					return err
				}
			}
			for _, flag := range result.BundleFlags() {
				if _, err := fmt.Fprintf(w, "--bundle %s\n", flag); err != nil {
					return err
				}
			}
			return nil
		},
	}
	flags.register(cmd, true)
	flags.registerPrepared(cmd)
	cmd.Flags().StringArrayVar(&deployables, "deployable", nil, "build this server, job or site only (repeatable)")
	cmd.Flags().StringArrayVar(&servers, "server", nil, "build this server only (repeatable); --deployable takes a job too")
	cmd.Flags().BoolVar(&force, "force", false, "build a server or job whose context did not change")
	cmd.Flags().StringVar(&out, "out", "", "write the result as JSON to this file")
	cmd.Flags().StringVar(&format, "format", "text", "print --image flags (text) or the result as json")
	binary.register(cmd)
	return cmd
}

// --- deploy ---

func newStackDeployCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	gate := &gateFlags{}
	var images, sites, bundles []string
	var expect string
	var noBuild bool
	var repo, commit, releaseVersion string
	cmd := &cobra.Command{
		Use:   "deploy <environment>",
		Short: "Deploy an environment in deploy order",
		Long: `deploy applies an environment in the order its resolution gives
(docs/stack-model.md, section 5.3): the infrastructure; the expand phase
of each database's migration, planned from the schema the deploy manifest
records; the servers and jobs, callees first, each wave once the platform
reports it ready; each job the environment runs on every deploy (its
settings' onDeploy), once, waiting for it and failing the deploy when its
last try fails; the contract phases; exposure. Then it writes the deploy
manifest to the target's state: the resolved environment, the IR digest of
each service, the image of each server and job and each database's schema.

Each server's and job's image is given by digest with --image, or built
through the target (Cloud Build on gcp) from the Dockerfile superschematic
build-all wrote for it when its build context changed since the image the
manifest records, or kept from the manifest. Each site builds with its
package's build script, and its files go up under their digest when they
are new, with its config for the run, before its wave points it at them;
--site serves files a deploy or a build published before, which rolls a
site back. A server, job or worker whose platform runs a bundle builds
with bun bundle.ts in its package, and its files are kept under their
digest when they are new; --bundle runs a bundle a deploy or a build
published before, fetched from the target, which rolls it back (D64). The
builds run before anything changes. --no-build builds nothing. A stack
with an app that needs an extension this binary does not link is refused
unless --no-build, as build-all refuses it (D78). Every secret needs a value before the first step after
infrastructure; at a terminal, deploy asks for each one missing. A
migration hazard of a --fail-on class stops the deploy unless --allow
names it or an acknowledgment in --acknowledgments acknowledges it, and
--expect refuses migration plans other than the ones stack plan --out
wrote. An acknowledgment holds for the move it names, the DB service's
plan to one model: one whose model is not the plan's, or whose hazard the
plan does not have, is refused, so it is removed rather than left to
acknowledge a later hazard of its id.

A rollout that fails runs no contract step: the manifest records the
schema between the phases, and the next deploy plans from it.

A deploy holds the run's deploy lock, in the target's state, from before
it reads the manifest until it ends, whether it succeeds or fails: a
second deploy or a destroy of the run meanwhile fails at once, naming who
holds the lock and since when. Ctrl-C stops the step under way, records
the failure and releases the lock; a second Ctrl-C ends the process. A
deploy whose process was killed leaves its lock, which stack unlock
removes.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			imgs, err := stackdeploy.ParseImages(images)
			if err != nil {
				return err
			}
			files, err := stackdeploy.ParseSites(sites)
			if err != nil {
				return err
			}
			bundled, err := stackdeploy.ParseBundles(bundles)
			if err != nil {
				return err
			}
			g, err := gate.gate()
			if err != nil {
				return err
			}
			var expected map[string]string
			if expect != "" {
				data, err := os.ReadFile(expect)
				if err != nil {
					return fmt.Errorf("--expect: %w", err)
				}
				var shown stackdeploy.PlanResult
				if err := json.Unmarshal(data, &shown); err != nil {
					return fmt.Errorf("--expect %s: not a plan stack plan --out wrote: %w", expect, err)
				}
				expected = shown.Expected()
			}
			c, err := openDeployContext(cmd, a, flags, args[0], false)
			if err != nil {
				return err
			}
			defer c.close()
			c.warnConflicts(cmd.ErrOrStderr())
			if err := gate.acknowledge(&g, c); err != nil {
				return err
			}
			digests, err := c.digests()
			if err != nil {
				return err
			}
			var src *stackdeploy.Sources
			if !noBuild {
				if err := checkAppExtensions(c.reg, c.stack, c.services); err != nil {
					return err
				}
				if src, err = c.sources(); err != nil {
					return err
				}
			}
			ctx, stop := interruptible(cmd)
			defer stop()
			m, err := stackdeploy.Deploy(ctx, stackdeploy.DeployOptions{
				Options:    c.options(cmd, params),
				Images:     imgs,
				Sites:      files,
				Bundles:    bundled,
				Sources:    src,
				Planner:    c.planner(),
				Services:   digests,
				Provenance: c.provenance(ctx, repo, commit, releaseVersion),
				Gate:       g,
				Expected:   expected,
				Prompter:   terminalPrompter(cmd),
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "deployed %s\n", m.Run)
			return err
		},
	}
	flags.register(cmd, true)
	flags.registerPrepared(cmd)
	gate.register(cmd)
	cmd.Flags().StringArrayVar(&images, "image", nil, "a server's or job's image: <deployable>=<repository>@sha256:<digest> (repeatable)")
	cmd.Flags().StringArrayVar(&sites, "site", nil, "the files a site serves, published before: <site>=sha256:<digest> (repeatable)")
	cmd.Flags().StringArrayVar(&bundles, "bundle", nil, "the bundle a server, job or worker runs, published before: <deployable>=sha256:<digest> (repeatable)")
	cmd.Flags().StringVar(&expect, "expect", "", "a plan stack plan --out wrote: refuse migration plans other than its")
	cmd.Flags().BoolVar(&noBuild, "no-build", false, "build no image, no site and no bundle: take each from --image, --site, --bundle or the manifest")
	cmd.Flags().StringVar(&repo, "repo", "", "source repository URL recorded in the deploy manifest's provenance (default: git origin remote when in a git checkout)")
	cmd.Flags().StringVar(&commit, "commit", "", "source git commit SHA recorded in the deploy manifest's provenance (default: git HEAD when in a git checkout)")
	cmd.Flags().StringVar(&releaseVersion, "release-version", "", "release version label recorded in the deploy manifest's provenance")
	return cmd
}

// --- destroy ---

func newStackDestroyCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	var yes bool
	cmd := &cobra.Command{
		Use:   "destroy <environment>",
		Short: "Remove every resource of a run of an environment, and its deploy manifest",
		Long: `destroy removes every resource the provisioner applied for the run, and
its deploy manifest. It asks for the run's name at a terminal, unless
--yes. A database's data goes with it, unless its platform protects it
(deletion protection on a production Cloud SQL instance). It holds the
run's deploy lock while it runs, as a deploy does.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, flags, args[0], false)
			if err != nil {
				return err
			}
			defer c.close()
			o := c.options(cmd, params)
			if err := o.Run.Check(); err != nil {
				return err
			}
			if !yes {
				if err := confirmDestroy(cmd, o.Run.Name()); err != nil {
					return err
				}
			}
			ctx, stop := interruptible(cmd)
			defer stop()
			if err := stackdeploy.Destroy(ctx, o); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "destroyed %s\n", o.Run.Name())
			return err
		},
	}
	flags.register(cmd, true)
	flags.registerPrepared(cmd)
	cmd.Flags().BoolVar(&yes, "yes", false, "destroy without asking")
	return cmd
}

// confirmDestroy asks for the run's name at a terminal.
func confirmDestroy(cmd *cobra.Command, run string) error {
	if !isTerminal(cmd.InOrStdin()) {
		return fmt.Errorf("destroy asks for the run's name at a terminal, and stdin is not one: pass --yes to destroy %s", run)
	}
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Type %s to destroy every resource of it: ", run); err != nil {
		return err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(line) != run {
		return errors.New("destroy: the name did not match; nothing was destroyed")
	}
	return nil
}

// interruptible returns the command's context, which the first SIGINT or
// SIGTERM cancels, so a deploy or a destroy stops its step, records the
// failure and releases the run's deploy lock (D46, amended); a second
// signal ends the process at once.
func interruptible(cmd *cobra.Command) (context.Context, func()) {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx, stop
}

// --- unlock ---

func newStackUnlockCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	var yes bool
	cmd := &cobra.Command{
		Use:   "unlock <environment>",
		Short: "Remove the deploy lock a deploy or a destroy of a run left",
		Long: `unlock removes the deploy lock of a run (D46, amended). A deploy and a
destroy hold the run's lock, in the target's state, from before they read
the deploy manifest until they end, whether they succeed or fail, and a
second deploy of the run while one holds it fails at once, naming who
holds it and since when. A deploy whose process died, or a CI job that was
killed, leaves its lock; unlock removes it.

It shows the lock and asks for the run's name at a terminal, unless --yes.
Remove a lock only once the deploy that holds it no longer runs: two
deploys at once can leave the run's resources, its migrations and its
manifest out of step. It removes the lock it showed and no other, so a
lock another deploy took meanwhile stays.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, flags, args[0], false)
			if err != nil {
				return err
			}
			defer c.close()
			o := c.options(cmd, params)
			if err := o.Run.Check(); err != nil {
				return err
			}
			var confirm func(registry.DeployLock) (bool, error)
			if !yes {
				confirm = func(lock registry.DeployLock) (bool, error) { return confirmUnlock(cmd, o.Run.Name(), lock) }
			}
			removed, err := stackdeploy.Unlock(cmd.Context(), stackdeploy.UnlockOptions{Options: o, Confirm: confirm})
			if err != nil {
				return err
			}
			if removed == nil {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "no deploy holds the lock of %s\n", o.Run.Name())
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "unlocked %s\n", o.Run.Name())
			return err
		},
	}
	flags.register(cmd, true)
	flags.registerPrepared(cmd)
	cmd.Flags().BoolVar(&yes, "yes", false, "remove the lock without asking")
	return cmd
}

// confirmUnlock shows the lock and asks for the run's name at a terminal.
func confirmUnlock(cmd *cobra.Command, run string, lock registry.DeployLock) (bool, error) {
	if !isTerminal(cmd.InOrStdin()) {
		return false, fmt.Errorf("the deploy lock of %s is held by %s; unlock asks for the run's name at a terminal, and stdin is not one: pass --yes to remove it", run, lock)
	}
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "The deploy lock of %s is held by %s.\n"+
		"Remove it only once that %s no longer runs. Type %s to remove it: ", run, lock, lock.Operation, run); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if strings.TrimSpace(line) != run {
		return false, errors.New("unlock: the name did not match; the lock stays")
	}
	return true, nil
}

// --- outputs ---

func newStackOutputsCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	var out string
	cmd := &cobra.Command{
		Use:   "outputs <environment>",
		Short: "Print the outputs file of a run's applied resources",
		Long: `outputs prints the run's outputs file, the outputs.json the bindings
generator reads (docs/stack-model.md, section 6.6): a JSON object with the
format's version, the stack, the environment, the run's parameter values
and, under "resources", the outputs the provisioner reads from the run's
applied resources, by node ID and output name, leaving out secret ones.
--out writes the same file to a path in place of stdout.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, flags, args[0], false)
			if err != nil {
				return err
			}
			defer c.close()
			outputs, err := stackdeploy.Outputs(cmd.Context(), c.options(cmd, params))
			if err != nil {
				return err
			}
			data, err := outputs.Marshal()
			if err != nil {
				return err
			}
			if out != "" {
				return os.WriteFile(out, data, 0o644)
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}
	flags.register(cmd, true)
	flags.registerPrepared(cmd)
	cmd.Flags().StringVar(&out, "out", "", "write the outputs file to this path in place of stdout")
	return cmd
}

// --- status ---

func newStackStatusCmd(a *app) *cobra.Command {
	flags := &stackFlags{}
	var format, out string
	var includeOutputs bool
	cmd := &cobra.Command{
		Use:   "status <environment>",
		Short: "Read the live deploy manifest and lock status of an environment run",
		Long: `status reads the run's current deploy manifest and deploy lock from the
target's state store without acquiring a lock or mutating any cloud resource.
With --format json, it prints a machine-readable status document including
provenance (source commit, release version, and imported bundle pins),
running image/site/bundle/host digests, database migration status, and lock
state. Pass --outputs to also fetch outputs.json from the provisioner.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != "text" && format != "json" {
				return fmt.Errorf("--format %q: want text or json", format)
			}
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, flags, args[0], false)
			if err != nil {
				return err
			}
			defer c.close()
			result, err := stackdeploy.ReadStatus(cmd.Context(), stackdeploy.StatusOptions{
				Options:        c.options(cmd, params),
				IncludeOutputs: includeOutputs,
			})
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(result, "", "  ")
			if err != nil {
				return err
			}
			data = append(data, '\n')
			if out != "" {
				if err := os.WriteFile(out, data, 0o644); err != nil {
					return fmt.Errorf("writing --out: %w", err)
				}
			}
			w := cmd.OutOrStdout()
			if format == "json" {
				_, err = w.Write(data)
				return err
			}
			return writeStatusText(w, result)
		},
	}
	flags.register(cmd, true)
	flags.registerPrepared(cmd)
	cmd.Flags().StringVar(&format, "format", "text", "print the status as text or json")
	cmd.Flags().StringVar(&out, "out", "", "write the status JSON to this path")
	cmd.Flags().BoolVar(&includeOutputs, "outputs", false, "also read applied outputs.json from the provisioner")
	return cmd
}

func writeStatusText(w io.Writer, r *stackdeploy.StatusResult) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Status of %s (%s / %s, target %s)\n", r.Run, r.Stack, r.Environment, r.Target)
	if !r.Deployed {
		b.WriteString("State: not deployed\n")
	} else {
		fmt.Fprintf(&b, "State: %s", r.Status)
		if r.Step != "" {
			fmt.Fprintf(&b, " (step: %s)", r.Step)
		}
		if r.Time != nil {
			fmt.Fprintf(&b, " at %s", r.Time.Format("2006-01-02T15:04:05Z"))
		}
		b.WriteByte('\n')
		if r.Error != "" {
			fmt.Fprintf(&b, "Error: %s\n", r.Error)
		}
	}
	if r.Provenance != nil {
		b.WriteString("\nProvenance:\n")
		if r.Provenance.Version != "" {
			fmt.Fprintf(&b, "  version: %s\n", r.Provenance.Version)
		}
		if r.Provenance.Commit != "" {
			fmt.Fprintf(&b, "  commit:  %s\n", r.Provenance.Commit)
		}
		if r.Provenance.Repo != "" {
			fmt.Fprintf(&b, "  repo:    %s\n", r.Provenance.Repo)
		}
		for _, alias := range slices.Sorted(maps.Keys(r.Provenance.Imports)) {
			imp := r.Provenance.Imports[alias]
			if imp == nil {
				continue
			}
			ref := imp.Tag
			if ref == "" {
				ref = imp.Rev
			}
			if ref == "" {
				ref = imp.Digest
			}
			fmt.Fprintf(&b, "  import %s: %s (%s)\n", alias, imp.Source, ref)
		}
	}
	if len(r.Images) > 0 {
		b.WriteString("\nImages:\n")
		for _, dep := range slices.Sorted(maps.Keys(r.Images)) {
			fmt.Fprintf(&b, "  %s: %s\n", dep, r.Images[dep])
		}
	}
	if len(r.Sites) > 0 {
		b.WriteString("\nSites:\n")
		for _, site := range slices.Sorted(maps.Keys(r.Sites)) {
			fmt.Fprintf(&b, "  %s: %s\n", site, r.Sites[site])
		}
	}
	if len(r.Bundles) > 0 {
		b.WriteString("\nBundles:\n")
		for _, dep := range slices.Sorted(maps.Keys(r.Bundles)) {
			fmt.Fprintf(&b, "  %s: %s\n", dep, r.Bundles[dep])
		}
	}
	if len(r.Hosts) > 0 {
		b.WriteString("\nHosts:\n")
		for _, dep := range slices.Sorted(maps.Keys(r.Hosts)) {
			fmt.Fprintf(&b, "  %s: %s\n", dep, r.Hosts[dep])
		}
	}
	if len(r.Databases) > 0 {
		b.WriteString("\nDatabases:\n")
		for _, db := range slices.Sorted(maps.Keys(r.Databases)) {
			for _, svc := range slices.Sorted(maps.Keys(r.Databases[db])) {
				ds := r.Databases[db][svc]
				if ds == nil {
					continue
				}
				fmt.Fprintf(&b, "  %s/%s (%s): %s", db, svc, ds.Dialect, ds.Hash)
				if ds.PendingPhase != "" {
					fmt.Fprintf(&b, " [pending %s %s]", ds.PendingPhase, ds.PendingPlanHash)
				}
				b.WriteByte('\n')
			}
		}
	}
	if r.Lock != nil {
		fmt.Fprintf(&b, "\nLock: held by %s\n", r.Lock)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// provenance builds deploy provenance from explicit flags, best-effort git
// metadata of the repository root, and active imported bundle locks.
func (c *deployContext) provenance(ctx context.Context, repo, commit, releaseVersion string) *stackdeploy.DeployProvenance {
	repoRoot := c.project.repositoryRoot()
	if repo == "" {
		repo = gitOriginURL(ctx, repoRoot)
	}
	if commit == "" {
		commit = gitHeadSHA(ctx, repoRoot)
	}
	impMap := map[string]*stackdeploy.ImportProvenance{}
	if c.project.imports != nil && len(c.project.imports.resolved) > 0 {
		for _, alias := range slices.Sorted(maps.Keys(c.project.imports.resolved)) {
			res := c.project.imports.resolved[alias]
			if res == nil {
				continue
			}
			entry := &stackdeploy.ImportProvenance{
				Kind:          res.Lock.Kind,
				Source:        res.Lock.Source,
				Tag:           res.Lock.Tag,
				Rev:           res.Lock.Rev,
				Digest:        res.Lock.Digest,
				ContentSHA256: res.Lock.ContentSHA256,
			}
			if res.Bundle != nil {
				if entry.Repo == "" {
					entry.Repo = res.Bundle.Source.Repo
				}
				if entry.Tag == "" {
					entry.Tag = res.Bundle.Source.Tag
				}
				if entry.Rev == "" {
					entry.Rev = res.Bundle.Source.Rev
				}
			}
			impMap[alias] = entry
		}
	} else if lf, err := imports.ReadLockFile(c.project.schemasRoot); err == nil && lf != nil {
		for _, alias := range slices.Sorted(maps.Keys(lf.Imports)) {
			le := lf.Imports[alias]
			impMap[alias] = &stackdeploy.ImportProvenance{
				Kind:          le.Kind,
				Source:        le.Source,
				Tag:           le.Tag,
				Rev:           le.Rev,
				Digest:        le.Digest,
				ContentSHA256: le.ContentSHA256,
			}
		}
	}
	p := &stackdeploy.DeployProvenance{
		Repo:    repo,
		Commit:  commit,
		Version: releaseVersion,
		Imports: impMap,
	}
	return p.Clone()
}

func gitOriginURL(ctx context.Context, dir string) string {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitHeadSHA(ctx context.Context, dir string) string {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// --- the terminal ---

// newPrompter makes the prompter a command asks for secret values with;
// a test replaces it.
var newPrompter = func(cmd *cobra.Command) stackdeploy.Prompter {
	in, ok := cmd.InOrStdin().(*os.File)
	if !ok || !isTerminal(in) {
		return nil
	}
	return &ttyPrompter{in: in, reader: bufio.NewReader(in), out: cmd.ErrOrStderr()}
}

// terminalPrompter returns the prompter over the command's terminal, or
// nil when stdin is not one.
func terminalPrompter(cmd *cobra.Command) stackdeploy.Prompter { return newPrompter(cmd) }

// isTerminal reports whether r is a terminal: a character device stty
// can read the settings of, which /dev/null is not.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok || runtime.GOOS == "windows" {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	cmd := exec.Command("stty", "-g")
	cmd.Stdin = f
	return cmd.Run() == nil
}

// ttyPrompter reads a line from the terminal with its echo turned off.
type ttyPrompter struct {
	in     *os.File
	reader *bufio.Reader
	out    io.Writer
}

func (p *ttyPrompter) Secret(prompt string) ([]byte, error) {
	if _, err := io.WriteString(p.out, prompt); err != nil {
		return nil, err
	}
	restore, err := hideInput(p.in)
	if err != nil {
		return nil, err
	}
	line, err := p.reader.ReadString('\n')
	restore()
	_, _ = io.WriteString(p.out, "\n")
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return []byte(strings.TrimRight(line, "\r\n")), nil
}

// hideInput turns the terminal's echo off with stty, and returns what
// turns it back on.
func hideInput(in *os.File) (restore func(), err error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("hidden input needs stty, which Windows lacks: enter secrets from a Unix terminal")
	}
	stty := func(arg string) error {
		cmd := exec.Command("stty", arg)
		cmd.Stdin = in
		return cmd.Run()
	}
	if err := stty("-echo"); err != nil {
		return nil, fmt.Errorf("turn the terminal's echo off: %w", err)
	}
	return func() { _ = stty("echo") }, nil
}
