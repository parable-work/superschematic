package stackdeploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stackdeploy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

const sqliteRealTarget = "sqlite-real"

// recordedMigrateCall captures one invocation of MigrationRunner.Migrate.
type recordedMigrateCall struct {
	Database string
	Phase    ir.MigrationPhase
	Plans    []recordedMigratePlan
}

type recordedMigratePlan struct {
	Service string
	Steps   int
	Applied bool
}

// realSQLiteMigrations runs the real superschematic-migrate binary against
// per-service SQLite files while enforcing the same Steps > 0 gating as the
// gcp and cloudflare target migration runners.
type realSQLiteMigrations struct {
	mu     sync.Mutex
	binary string
	dir    string
	log    *stacktest.FakeProvisioner
	calls  []recordedMigrateCall
	fail   map[string]error
}

var _ registry.MigrationRunner = (*realSQLiteMigrations)(nil)

func (m *realSQLiteMigrations) dbPath(service string) string {
	return filepath.Join(m.dir, service+".db")
}

func (m *realSQLiteMigrations) Migrate(ctx context.Context, req registry.MigrationRequest) error {
	m.mu.Lock()
	call := recordedMigrateCall{Database: req.Database, Phase: req.Phase}
	var names []string
	for _, p := range req.Plans {
		call.Plans = append(call.Plans, recordedMigratePlan{
			Service: p.Service,
			Steps:   p.Steps,
			Applied: p.Steps > 0,
		})
		names = append(names, fmt.Sprintf("%s(%d)", p.Service, p.Steps))
	}
	m.calls = append(m.calls, call)
	failErr := m.fail[string(req.Phase)+" "+req.Database]
	m.mu.Unlock()

	if m.log != nil {
		m.log.Record("migrate %s %s: %s", req.Phase, req.Database, strings.Join(names, ", "))
	}
	if failErr != nil {
		return failErr
	}
	for _, plan := range req.Plans {
		// Mirror extensions/gcp and extensions/cloudflare: a plan handed with
		// zero steps in this phase is privilege-only and does not invoke
		// superschematic-migrate on the plan document.
		if plan.Steps == 0 {
			continue
		}
		if m.binary == "" {
			continue
		}
		planDir, err := os.MkdirTemp(m.dir, "plan-")
		if err != nil {
			return err
		}
		planFile := filepath.Join(planDir, plan.Service+".json")
		if err := os.WriteFile(planFile, plan.Plan, 0o600); err != nil {
			_ = os.RemoveAll(planDir)
			return err
		}
		cmd := exec.CommandContext(ctx, m.binary, "apply", "--plan", planFile, "--phase", string(req.Phase), "--database-url", m.dbPath(plan.Service))
		out, err := cmd.CombinedOutput()
		_ = os.RemoveAll(planDir)
		if err != nil {
			return fmt.Errorf("superschematic-migrate apply (%s, phase %s): %w\n%s", plan.Service, req.Phase, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func (m *realSQLiteMigrations) callsSince(from int) []recordedMigrateCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls[from:])
}

func (m *realSQLiteMigrations) status(t *testing.T, service string) string {
	t.Helper()
	out, err := exec.Command(m.binary, "status", "--service", service, "--database-url", m.dbPath(service)).CombinedOutput()
	if err != nil {
		t.Fatalf("superschematic-migrate status %s: %v\n%s", service, err, out)
	}
	return string(out)
}

// sqliteTargetExt registers sqliteRealTarget reusing stacktest's platforms and
// fake state/secret/provisioner seams with a custom MigrationRunner.
type sqliteTargetExt struct {
	ext        *stacktest.Extension
	migrations registry.MigrationRunner
}

func (sqliteTargetExt) Name() string { return "sqlite-real-ext" }

func (e sqliteTargetExt) Register(r *registry.Registry) error {
	return r.RegisterTarget(registry.TargetSpec{
		Name:      sqliteRealTarget,
		Extension: e.Name(),
		Platforms: map[ir.DeployableKind]string{
			ir.DeployableServer:      stacktest.RunPlatform,
			ir.DeployableDatabase:    stacktest.LitePlatform,
			ir.DeployableJob:         stacktest.JobPlatform,
			ir.DeployableSite:        stacktest.SitePlatform,
			ir.DeployableBucket:      stacktest.BucketPlatform,
			ir.DeployableWorker:      stacktest.WorkerPlatform,
			ir.DeployableDeriver:     stacktest.DeriverPlatform,
			ir.DeployableMemoryStore: stacktest.MemoryStorePlatform,
			ir.DeployableApp:         stacktest.AppPlatform,
		},
		Provisioner: stacktest.Provisioner,
		State:       e.ext.State,
		Secrets:     e.ext.Secrets,
		Migrations:  e.migrations,
	})
}

// buildMigrateBinary compiles runtime/migrate/go's superschematic-migrate
// binary into a temp dir so tests exercise the real runner on SQLite.
func buildMigrateBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "superschematic-migrate")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/superschematic-migrate")
	cmd.Dir = filepath.Join("..", "..", "runtime", "migrate", "go")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build superschematic-migrate: %v\n%s", err, out)
	}
	return bin
}

// sqliteModel builds a SQLite sqlmigrate.Model for service with table item
// holding id plus the listed nullable TEXT columns.
func sqliteModel(service string, cols ...string) *sqlmigrate.Model {
	columns := []*sqlmigrate.Column{{Name: "id", Type: "TEXT"}}
	for _, col := range cols {
		columns = append(columns, &sqlmigrate.Column{Name: col, Type: "TEXT", Nullable: true, Origin: "Item." + col})
	}
	return &sqlmigrate.Model{
		Version: sqlmigrate.ModelVersion,
		Dialect: sqlmigrate.SQLite,
		Service: service,
		Tables: []*sqlmigrate.Table{{
			Name:       "item",
			Kind:       sqlmigrate.TableEntity,
			Origin:     "Item",
			Columns:    columns,
			PrimaryKey: &sqlmigrate.Constraint{Name: "item_pkey", Columns: []string{"id"}},
		}},
	}
}

func sqliteModelHash(t *testing.T, service string, cols ...string) string {
	t.Helper()
	h, err := sqliteModel(service, cols...).Hash()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// sqlitePlanner plans each DB service against its target column list using
// sqlmigrate.Diff.
type sqlitePlanner struct {
	mu      sync.Mutex
	targets map[string][]string
	plans   []*stackdeploy.DatabasePlan
}

func (p *sqlitePlanner) plan(service, dialect string, from json.RawMessage) (*stackdeploy.DatabasePlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if dialect != "sqlite" {
		return nil, fmt.Errorf("unexpected dialect %s", dialect)
	}
	var fromModel *sqlmigrate.Model
	if len(from) > 0 {
		fromModel = &sqlmigrate.Model{}
		if err := json.Unmarshal(from, fromModel); err != nil {
			return nil, err
		}
	}
	cols, ok := p.targets[service]
	if !ok {
		return nil, fmt.Errorf("no target model configured for %s", service)
	}
	plan, err := sqlmigrate.Diff(fromModel, sqliteModel(service, cols...), sqlmigrate.Options{})
	if err != nil {
		return nil, err
	}
	dp, err := stackdeploy.PlanOf(plan)
	if err != nil {
		return nil, err
	}
	p.plans = append(p.plans, dp)
	return dp, nil
}

type sqliteFixture struct {
	reg    *registry.Registry
	ext    *stacktest.Extension
	runner *realSQLiteMigrations
	log    *bytes.Buffer
}

func newSQLiteFixture(t *testing.T, binary string) *sqliteFixture {
	t.Helper()
	ext := &stacktest.Extension{}
	runner := &realSQLiteMigrations{binary: binary, dir: t.TempDir()}
	reg, err := generator.Assemble(registry.DefaultNaming(), ext, sqliteTargetExt{ext: ext, migrations: runner})
	if err != nil {
		t.Fatal(err)
	}
	runner.log = ext.Provisioner
	return &sqliteFixture{reg: reg, ext: ext, runner: runner, log: &bytes.Buffer{}}
}

func (f *sqliteFixture) singleServiceEnv(t *testing.T, withWorker bool) *ir.ResolvedEnvironment {
	t.Helper()
	dbRef := ir.ServiceRef{Name: "app-db", Kind: ir.SchemaKindDB}
	apiRef := ir.ServiceRef{Name: "app-api", Kind: ir.SchemaKindAPI}
	api := stack.Service{
		Name:         "app-api",
		Kind:         ir.SchemaKindAPI,
		Language:     registry.APILanguageGo,
		Dependencies: []ir.ServiceRef{dbRef},
		Operations:   []stack.Operation{{Name: "Items.list"}},
	}
	db := stack.Service{
		Name:     "app-db",
		Kind:     ir.SchemaKindDB,
		Dialects: []string{registry.SQLDialectSQLite},
	}
	if withWorker {
		db.Queues = []string{"Work"}
		api.Workers = []ir.Worker{{Name: "Process", Queue: "Work", Concurrency: 1}}
	}
	s := &ir.Stack{
		Name:   "app-stack",
		Deploy: []ir.ServiceRef{apiRef},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: sqliteRealTarget,
		}},
	}
	env, err := stack.Resolve(f.reg, stack.Input{Stack: s, Services: []stack.Service{db, api}, Environment: "Staging"})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func (f *sqliteFixture) mixedServicesEnv(t *testing.T) *ir.ResolvedEnvironment {
	t.Helper()
	alphaDB := ir.ServiceRef{Name: "alpha-db", Kind: ir.SchemaKindDB}
	betaDB := ir.ServiceRef{Name: "beta-db", Kind: ir.SchemaKindDB}
	alphaAPI := ir.ServiceRef{Name: "alpha-api", Kind: ir.SchemaKindAPI}
	betaAPI := ir.ServiceRef{Name: "beta-api", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "mixed-stack",
		Deploy: []ir.ServiceRef{alphaAPI, betaAPI},
		Deployables: []*ir.DeployableDecl{{
			Name:  "shared-db",
			Kind:  ir.DeployableDatabase,
			Hosts: []ir.ServiceRef{alphaDB, betaDB},
		}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: sqliteRealTarget,
		}},
	}
	services := []stack.Service{
		{Name: "alpha-db", Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectSQLite}},
		{Name: "beta-db", Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectSQLite}},
		{Name: "alpha-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Dependencies: []ir.ServiceRef{alphaDB}, Operations: []stack.Operation{{Name: "Alpha.list"}}},
		{Name: "beta-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Dependencies: []ir.ServiceRef{betaDB}, Operations: []stack.Operation{{Name: "Beta.list"}}},
	}
	env, err := stack.Resolve(f.reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func (f *sqliteFixture) deployOpts(t *testing.T, env *ir.ResolvedEnvironment, p *sqlitePlanner, imgs map[string]string) stackdeploy.DeployOptions {
	t.Helper()
	return stackdeploy.DeployOptions{
		Options: stackdeploy.Options{
			Registry: f.reg,
			Run:      registry.Run{Environment: env},
			Dir:      t.TempDir(),
			Log:      f.log,
		},
		Images:  imgs,
		Planner: p.plan,
		Gate:    stackdeploy.Gate{FailOn: []string{}},
		Now:     fixedNow,
	}
}

func assertSQLiteStatus(t *testing.T, r *realSQLiteMigrations, service, wantModel, wantPlanLine string) {
	t.Helper()
	got := r.status(t, service)
	if !strings.Contains(got, "applied model:    "+wantModel) {
		t.Errorf("%s status lacks applied model %s:\n%s", service, wantModel, got)
	}
	if !strings.Contains(got, "plan in progress: "+wantPlanLine) {
		t.Errorf("%s status lacks plan line %q:\n%s", service, wantPlanLine, got)
	}
}

// TestDeployZeroExpandContractUnit covers standalone 0-expand / N-contract
// plans (both !changed and changed), true no-op plans, mixed-service databases
// with partial failures, and finishPending recovery without compiling the
// external runner binary.
func TestDeployZeroExpandContractUnit(t *testing.T) {
	ctx := context.Background()

	t.Run("standalone 0-expand contract with unchanged and changed servers", func(t *testing.T) {
		f := newSQLiteFixture(t, "")
		env := f.singleServiceEnv(t, false)
		p := &sqlitePlanner{targets: map[string][]string{"app-db": {"name", "legacy"}}}
		imgs := map[string]string{"app-api": image("app-api", 1)}

		if _, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs)); err != nil {
			t.Fatal(err)
		}

		// Drop legacy only: 0 expand steps, 1 contract step, !changed.
		p.targets["app-db"] = []string{"name"}
		n := len(f.runner.callsSince(0))
		m, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
		if err != nil {
			t.Fatal(err)
		}
		calls := f.runner.callsSince(n)
		if len(calls) != 1 || calls[0].Phase != "all" || len(calls[0].Plans) != 1 || calls[0].Plans[0].Steps != 1 {
			t.Fatalf("0-expand contract (!changed) calls = %+v, want single phase=all call with Steps=1", calls)
		}
		if got, want := m.Databases["app-db"]["app-db"].Hash, sqliteModelHash(t, "app-db", "name"); got != want {
			t.Errorf("manifest model = %s, want %s", got, want)
		}

		// Drop name (0 expand, 1 contract) while adding a worker (changed == true):
		// expand runs with Steps=0 for privileges, then contract runs with Phase="all"
		// and Steps=1.
		envWithWorker := f.singleServiceEnv(t, true)
		p.targets["app-db"] = nil
		imgsWithWorker := map[string]string{
			"app-api":         image("app-api", 2),
			"app-api-process": image("app-api-process", 2),
		}
		n = len(f.runner.callsSince(0))
		m, err = stackdeploy.Deploy(ctx, f.deployOpts(t, envWithWorker, p, imgsWithWorker))
		if err != nil {
			t.Fatal(err)
		}
		calls = f.runner.callsSince(n)
		if len(calls) != 2 ||
			calls[0].Phase != ir.MigrationExpand || calls[0].Plans[0].Steps != 0 ||
			calls[1].Phase != "all" || calls[1].Plans[0].Steps != 1 {
			t.Fatalf("0-expand contract (changed) calls = %+v, want [expand(Steps=0), all(Steps=1)]", calls)
		}
		if got, want := m.Databases["app-db"]["app-db"].Hash, sqliteModelHash(t, "app-db"); got != want {
			t.Errorf("manifest model = %s, want %s", got, want)
		}

		// True no-op deploy (0 expand, 0 contract, !changed) invokes no runner.
		n = len(f.runner.callsSince(0))
		if _, err := stackdeploy.Deploy(ctx, f.deployOpts(t, envWithWorker, p, imgsWithWorker)); err != nil {
			t.Fatal(err)
		}
		if got := f.runner.callsSince(n); len(got) != 0 {
			t.Errorf("true no-op deploy ran migrations: %+v", got)
		}
	})

	t.Run("mixed-service database splits contract and all phases and recovers partial failures", func(t *testing.T) {
		f := newSQLiteFixture(t, "")
		env := f.mixedServicesEnv(t)
		p := &sqlitePlanner{targets: map[string][]string{
			"alpha-db": {"name"},
			"beta-db":  {"name", "legacy"},
		}}
		imgs := map[string]string{
			"alpha-api": image("alpha-api", 1),
			"beta-api":  image("beta-api", 1),
		}
		if _, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs)); err != nil {
			t.Fatal(err)
		}

		// alpha-db: rename name->title (1 expand, 1 contract).
		// beta-db: drop legacy (0 expand, 1 contract).
		p.targets["alpha-db"] = []string{"title"}
		p.targets["beta-db"] = []string{"name"}

		// Fail the "all" batch while the "contract" batch succeeds.
		f.runner.fail = map[string]error{"all shared-db": errors.New("beta contract failed")}
		n := len(f.runner.callsSince(0))
		m, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
		if err == nil || !strings.Contains(err.Error(), "beta contract failed") {
			t.Fatalf("deploy = %v, want beta contract failure", err)
		}
		calls := f.runner.callsSince(n)
		if len(calls) != 3 ||
			calls[0].Phase != ir.MigrationExpand || len(calls[0].Plans) != 1 || calls[0].Plans[0].Service != "alpha-db" ||
			calls[1].Phase != ir.MigrationContract || len(calls[1].Plans) != 1 || calls[1].Plans[0].Service != "alpha-db" ||
			calls[2].Phase != "all" || len(calls[2].Plans) != 1 || calls[2].Plans[0].Service != "beta-db" {
			t.Fatalf("mixed deploy calls = %+v", calls)
		}
		if alpha := m.Databases["shared-db"]["alpha-db"]; alpha.Hash != sqliteModelHash(t, "alpha-db", "title") || alpha.Pending != nil {
			t.Errorf("alpha-db after contract succeeded: hash=%s pending=%+v", alpha.Hash, alpha.Pending)
		}
		beta := m.Databases["shared-db"]["beta-db"]
		if beta.Pending == nil || beta.Pending.Phase != ir.MigrationContract {
			t.Fatalf("beta-db pending = %+v, want Pending.Phase == contract", beta.Pending)
		}

		// Retry: finishPending finishes beta-db using runner phase "all", then skips new migrations.
		f.runner.fail = nil
		n = len(f.runner.callsSince(0))
		m, err = stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
		if err != nil {
			t.Fatal(err)
		}
		calls = f.runner.callsSince(n)
		if len(calls) != 1 || calls[0].Phase != "all" || len(calls[0].Plans) != 1 || calls[0].Plans[0].Service != "beta-db" || calls[0].Plans[0].Steps != 1 {
			t.Fatalf("retry calls = %+v, want single finishPending phase=all for beta-db", calls)
		}
		if beta := m.Databases["shared-db"]["beta-db"]; beta.Hash != sqliteModelHash(t, "beta-db", "name") || beta.Pending != nil {
			t.Errorf("beta-db after retry: hash=%s pending=%+v", beta.Hash, beta.Pending)
		}

		// Now test the reverse failure order: "contract" batch fails before "all" batch runs.
		p.targets["alpha-db"] = []string{"heading"} // 1 expand (add heading), 1 contract (drop title)
		p.targets["beta-db"] = nil                  // 0 expand, 1 contract (drop name)
		f.runner.fail = map[string]error{"contract shared-db": errors.New("alpha contract failed")}
		n = len(f.runner.callsSince(0))
		m, err = stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
		if err == nil || !strings.Contains(err.Error(), "alpha contract failed") {
			t.Fatalf("deploy = %v, want alpha contract failure", err)
		}
		calls = f.runner.callsSince(n)
		if len(calls) != 2 || calls[0].Phase != ir.MigrationExpand || calls[1].Phase != ir.MigrationContract {
			t.Fatalf("failed contract batch calls = %+v, want expand then failing contract (no all call yet)", calls)
		}
		if m.Databases["shared-db"]["alpha-db"].Pending == nil || m.Databases["shared-db"]["alpha-db"].Pending.Phase != ir.MigrationContract {
			t.Errorf("alpha-db pending = %+v, want contract", m.Databases["shared-db"]["alpha-db"].Pending)
		}
		if m.Databases["shared-db"]["beta-db"].Pending != nil || m.Databases["shared-db"]["beta-db"].Hash != sqliteModelHash(t, "beta-db", "name") {
			t.Errorf("beta-db should remain uncontracted with no pending: %+v", m.Databases["shared-db"]["beta-db"])
		}

		// Next deploy finishes alpha-db's pending contract (Phase="contract"), then runs beta-db's 0-expand contract (Phase="all").
		f.runner.fail = nil
		n = len(f.runner.callsSince(0))
		m, err = stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
		if err != nil {
			t.Fatal(err)
		}
		calls = f.runner.callsSince(n)
		if len(calls) != 2 ||
			calls[0].Phase != ir.MigrationContract || calls[0].Plans[0].Service != "alpha-db" ||
			calls[1].Phase != "all" || calls[1].Plans[0].Service != "beta-db" {
			t.Fatalf("recovery calls = %+v, want [contract(alpha-db), all(beta-db)]", calls)
		}
		if m.Databases["shared-db"]["alpha-db"].Hash != sqliteModelHash(t, "alpha-db", "heading") ||
			m.Databases["shared-db"]["beta-db"].Hash != sqliteModelHash(t, "beta-db") {
			t.Errorf("final manifest hashes: alpha=%s beta=%s", m.Databases["shared-db"]["alpha-db"].Hash, m.Databases["shared-db"]["beta-db"].Hash)
		}
	})
}

// TestDeployZeroExpandContractWithRealRunner verifies stackdeploy end-to-end
// against the real runtime/migrate/go superschematic-migrate binary on SQLite
// across every #863 scenario.
func TestDeployZeroExpandContractWithRealRunner(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: builds superschematic-migrate")
	}
	binary := buildMigrateBinary(t)
	ctx := context.Background()

	t.Run("standalone 0-expand contract plan", func(t *testing.T) {
		f := newSQLiteFixture(t, binary)
		env := f.singleServiceEnv(t, false)
		p := &sqlitePlanner{targets: map[string][]string{"app-db": {"name", "legacy"}}}
		imgs := map[string]string{"app-api": image("app-api", 1)}

		if _, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs)); err != nil {
			t.Fatal(err)
		}
		assertSQLiteStatus(t, f.runner, "app-db", sqliteModelHash(t, "app-db", "name", "legacy"), "none")

		// Drop legacy column: 0 expand steps, 1 contract step, !changed.
		p.targets["app-db"] = []string{"name"}
		n := len(f.runner.callsSince(0))
		provN := len(f.ext.Provisioner.Calls())
		m, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
		if err != nil {
			t.Fatalf("standalone 0-expand contract deploy failed: %v", err)
		}
		calls := f.runner.callsSince(n)
		if len(calls) != 1 || calls[0].Phase != "all" || calls[0].Plans[0].Steps != 1 {
			t.Fatalf("calls = %+v, want single phase=all call with Steps=1", calls)
		}
		provCalls := f.ext.Provisioner.Calls()[provN:]
		rolloutIdx := slices.IndexFunc(provCalls, func(c string) bool { return strings.HasPrefix(c, "apply rollout 1") })
		migrateIdx := slices.Index(provCalls, "migrate all app-db: app-db(1)")
		if rolloutIdx < 0 || migrateIdx < rolloutIdx {
			t.Fatalf("deploy order:\n%s\nwant migrate all after rollout 1", strings.Join(provCalls, "\n"))
		}
		wantV2 := sqliteModelHash(t, "app-db", "name")
		if m.Databases["app-db"]["app-db"].Hash != wantV2 {
			t.Errorf("manifest model = %s, want %s", m.Databases["app-db"]["app-db"].Hash, wantV2)
		}
		assertSQLiteStatus(t, f.runner, "app-db", wantV2, "none")

		// Drop name (0 expand, 1 contract) while adding a worker (changed == true).
		envWithWorker := f.singleServiceEnv(t, true)
		p.targets["app-db"] = nil
		imgsWithWorker := map[string]string{
			"app-api":         image("app-api", 2),
			"app-api-process": image("app-api-process", 2),
		}
		if _, err := stackdeploy.Deploy(ctx, f.deployOpts(t, envWithWorker, p, imgsWithWorker)); err != nil {
			t.Fatalf("0-expand contract with changed servers failed: %v", err)
		}
		assertSQLiteStatus(t, f.runner, "app-db", sqliteModelHash(t, "app-db"), "none")
	})

	t.Run("retry after failed rollout supersedes expanded plan", func(t *testing.T) {
		f := newSQLiteFixture(t, binary)
		env := f.singleServiceEnv(t, false)
		p := &sqlitePlanner{targets: map[string][]string{"app-db": {"name"}}}
		imgs := map[string]string{"app-api": image("app-api", 1)}

		if _, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs)); err != nil {
			t.Fatal(err)
		}

		// Deploy 2: rename name->title (1 expand, 1 contract); expand succeeds
		// in real SQLite DB, then rollout fails before contract.
		p.targets["app-db"] = []string{"title"}
		f.ext.Provisioner.Fail = map[string]error{"rollout 1": errors.New("app-api not ready")}
		m, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, map[string]string{"app-api": image("app-api", 2)}))
		if err == nil || !strings.Contains(err.Error(), "app-api not ready") {
			t.Fatalf("deploy 2 = %v, want rollout failure", err)
		}
		planA := p.plans[len(p.plans)-1]
		if planA.ExpandSteps != 1 || planA.ContractSteps != 1 {
			t.Fatalf("plan A steps = %d expand / %d contract, want 1/1", planA.ExpandSteps, planA.ContractSteps)
		}
		assertSQLiteStatus(t, f.runner, "app-db", planA.Expanded, planA.Hash+" (expand done; contract pending")
		if m.Databases["app-db"]["app-db"].Hash != planA.Expanded || m.Databases["app-db"]["app-db"].Pending != nil {
			t.Fatalf("manifest after failed rollout: %+v", m.Databases["app-db"]["app-db"])
		}

		// Deploy 3: retries target v2 -> plans 0-expand / 1-contract plan B from
		// planA.Expanded; runs --phase all after rollout, superseding plan A.
		f.ext.Provisioner.Fail = nil
		n := len(f.runner.callsSince(0))
		m, err = stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, map[string]string{"app-api": image("app-api", 2)}))
		if err != nil {
			t.Fatalf("deploy 3 after failed rollout failed: %v", err)
		}
		planB := p.plans[len(p.plans)-1]
		if planB.ExpandSteps != 0 || planB.ContractSteps != 1 {
			t.Fatalf("plan B steps = %d expand / %d contract, want 0/1", planB.ExpandSteps, planB.ContractSteps)
		}
		calls := f.runner.callsSince(n)
		if len(calls) != 1 || calls[0].Phase != "all" || calls[0].Plans[0].Steps != 1 {
			t.Fatalf("deploy 3 calls = %+v, want single phase=all call with Steps=1", calls)
		}
		wantV2 := sqliteModelHash(t, "app-db", "title")
		if m.Databases["app-db"]["app-db"].Hash != wantV2 || m.Status != stackdeploy.StatusDeployed {
			t.Errorf("manifest after deploy 3: status=%s hash=%s", m.Status, m.Databases["app-db"]["app-db"].Hash)
		}
		assertSQLiteStatus(t, f.runner, "app-db", wantV2, "none")
	})

	t.Run("finishPending recovers already-wedged contract-only manifest", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			priorExpandPlan bool
		}{
			{"after prior expanded plan A", true},
			{"standalone with no plan in progress", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newSQLiteFixture(t, binary)
				env := f.singleServiceEnv(t, false)
				p := &sqlitePlanner{targets: map[string][]string{"app-db": {"name", "legacy"}}}
				imgs := map[string]string{"app-api": image("app-api", 1)}

				m, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
				if err != nil {
					t.Fatal(err)
				}

				var wantCols []string
				if tc.priorExpandPlan {
					// Run plan A (add title, drop name & legacy) through expand, fail rollout.
					wantCols = []string{"title"}
					p.targets["app-db"] = wantCols
					f.ext.Provisioner.Fail = map[string]error{"rollout 1": errors.New("rollout failed")}
					m, err = stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
					if err == nil {
						t.Fatal("expected rollout failure")
					}
					f.ext.Provisioner.Fail = nil
				} else {
					wantCols = []string{"name"}
					p.targets["app-db"] = wantCols
				}

				// Synthesize the exact wedged manifest left by pre-fix #863:
				// applied.Pending = {Phase: contract, Plan: planB (0 expand, N contract)}.
				applied := m.Databases["app-db"]["app-db"]
				planB, err := p.plan("app-db", "sqlite", applied.Model)
				if err != nil {
					t.Fatal(err)
				}
				if planB.ExpandSteps != 0 || planB.ContractSteps == 0 {
					t.Fatalf("expected 0-expand / N-contract plan B, got %d/%d", planB.ExpandSteps, planB.ContractSteps)
				}
				planB.Database = "app-db"
				applied.Pending = &stackdeploy.PendingMigration{Phase: ir.MigrationContract, Plan: planB}
				m.Status = stackdeploy.StatusFailed
				m.Step = "migrate contract"
				data, err := m.Marshal()
				if err != nil {
					t.Fatal(err)
				}
				if err := f.ext.State.WriteManifest(ctx, registry.Run{Environment: env}, data); err != nil {
					t.Fatal(err)
				}

				// Next deploy must recover cleanly via finishPending using --phase all.
				n := len(f.runner.callsSince(0))
				m, err = stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
				if err != nil {
					t.Fatalf("deploy recovering wedged manifest failed: %v", err)
				}
				calls := f.runner.callsSince(n)
				if len(calls) != 1 || calls[0].Phase != "all" || calls[0].Plans[0].Steps != planB.ContractSteps {
					t.Fatalf("recovery calls = %+v, want single phase=all call with Steps=%d", calls, planB.ContractSteps)
				}
				wantHash := sqliteModelHash(t, "app-db", wantCols...)
				if m.Status != stackdeploy.StatusDeployed || m.Databases["app-db"]["app-db"].Pending != nil || m.Databases["app-db"]["app-db"].Hash != wantHash {
					t.Errorf("manifest after recovery: status=%s applied=%+v", m.Status, m.Databases["app-db"]["app-db"])
				}
				assertSQLiteStatus(t, f.runner, "app-db", wantHash, "none")
			})
		}
	})

	t.Run("mixed-service database runs contract and all phases cleanly", func(t *testing.T) {
		f := newSQLiteFixture(t, binary)
		env := f.mixedServicesEnv(t)
		p := &sqlitePlanner{targets: map[string][]string{
			"alpha-db": {"name"},
			"beta-db":  {"name", "legacy"},
		}}
		imgs := map[string]string{
			"alpha-api": image("alpha-api", 1),
			"beta-api":  image("beta-api", 1),
		}
		if _, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs)); err != nil {
			t.Fatal(err)
		}

		// Deploy 2: alpha-db has 1 expand + 1 contract; beta-db has 0 expand + 1 contract.
		p.targets["alpha-db"] = []string{"title"}
		p.targets["beta-db"] = []string{"name"}
		n := len(f.runner.callsSince(0))
		provN := len(f.ext.Provisioner.Calls())
		m, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs))
		if err != nil {
			t.Fatalf("mixed-service deploy failed: %v", err)
		}
		calls := f.runner.callsSince(n)
		if len(calls) != 3 ||
			calls[0].Phase != ir.MigrationExpand || len(calls[0].Plans) != 1 || calls[0].Plans[0].Service != "alpha-db" ||
			calls[1].Phase != ir.MigrationContract || len(calls[1].Plans) != 1 || calls[1].Plans[0].Service != "alpha-db" ||
			calls[2].Phase != "all" || len(calls[2].Plans) != 1 || calls[2].Plans[0].Service != "beta-db" {
			t.Fatalf("mixed-service calls = %+v", calls)
		}
		provCalls := f.ext.Provisioner.Calls()[provN:]
		expandIdx := slices.Index(provCalls, "migrate expand shared-db: alpha-db(1)")
		rolloutIdx := slices.IndexFunc(provCalls, func(c string) bool { return strings.HasPrefix(c, "apply rollout 1") })
		contractIdx := slices.Index(provCalls, "migrate contract shared-db: alpha-db(1)")
		allIdx := slices.Index(provCalls, "migrate all shared-db: beta-db(1)")
		if expandIdx < 0 || rolloutIdx < expandIdx || contractIdx < rolloutIdx || allIdx < contractIdx {
			t.Fatalf("mixed-service deploy order:\n%s\nwant expand -> rollout 1 -> contract -> all", strings.Join(provCalls, "\n"))
		}
		wantAlpha := sqliteModelHash(t, "alpha-db", "title")
		wantBeta := sqliteModelHash(t, "beta-db", "name")
		if m.Databases["shared-db"]["alpha-db"].Hash != wantAlpha || m.Databases["shared-db"]["beta-db"].Hash != wantBeta {
			t.Errorf("manifest hashes: alpha=%s (want %s), beta=%s (want %s)",
				m.Databases["shared-db"]["alpha-db"].Hash, wantAlpha,
				m.Databases["shared-db"]["beta-db"].Hash, wantBeta)
		}
		assertSQLiteStatus(t, f.runner, "alpha-db", wantAlpha, "none")
		assertSQLiteStatus(t, f.runner, "beta-db", wantBeta, "none")

		// Deploy 3: true no-op (0 expand, 0 contract, !changed) skips runner.
		n = len(f.runner.callsSince(0))
		if _, err := stackdeploy.Deploy(ctx, f.deployOpts(t, env, p, imgs)); err != nil {
			t.Fatalf("no-op deploy failed: %v", err)
		}
		if got := f.runner.callsSince(n); len(got) != 0 {
			t.Errorf("no-op deploy invoked runner: %+v", got)
		}
	})
}
