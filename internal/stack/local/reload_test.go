package local_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// Reload applies an edit to an environment that runs (reload.go): what
// stack dev --watch does with what a rebuild resolved. The fake machine
// here writes a binary for each go build, whose bytes code names, and
// keeps the model each database records.

// watched is a fixture whose provisioner runs with Watch.
type watched struct {
	*fixture
	out *lockedOutput

	// code is what go build writes as each binary, by its base name, v1
	// for one it does not hold.
	code map[string]string
	// fails is the binary whose go build fails.
	fails string
	// models are the models the databases record, by DB service.
	models map[string][]byte
	// migrate, when set, answers the migration runner's commands, and
	// scripts counts what sql ran (reload_migrate_test.go).
	migrate func(local.Command) ([]byte, error)
	scripts int
}

// watchStack applies env of s with Watch, and supervises it until the test
// ends.
func watchStack(t *testing.T, s *ir.Stack, services []stack.Service, env string, before ...func(*watched)) *watched {
	t.Helper()
	w := &watched{fixture: newFixtureWith(t, s, services, env), out: &lockedOutput{}, code: map[string]string{}, models: map[string][]byte{}}
	w.req.RepositoryRoot = filepath.Dir(w.schemasRoot)
	w.prov.SetOutput(w.out)
	w.prov.SetWatch(true)
	w.runner.rules = w.runningContainers("postgres:16-alpine")
	if env == "Pinned" {
		w.runner.rules = w.runningContainers("postgres:17-alpine")
	}
	w.runner.answer = w.answer
	for _, f := range before {
		f(w)
	}
	if err := w.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stop := w.prov.Supervise(ctx, w.req)
	t.Cleanup(func() {
		cancel()
		stop()
	})
	return w
}

func (w *watched) answer(cmd local.Command) ([]byte, error) {
	flag := func(name string) string {
		if i := slices.Index(cmd.Args, name); i >= 0 && i+1 < len(cmd.Args) {
			return cmd.Args[i+1]
		}
		return ""
	}
	switch {
	case cmd.Path == "/bin/go":
		binary := flag("-o")
		name := filepath.Base(binary)
		if name == w.fails {
			return nil, &local.RunError{Command: cmd.String(), Err: errors.New("exit status 1"), Stderr: "./service.go:3:5: undefined: y"}
		}
		code := w.code[name]
		if code == "" {
			code = "v1"
		}
		if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
			return nil, err
		}
		// go build writes a new file in place of the one there.
		if err := os.Remove(binary); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		return nil, os.WriteFile(binary, []byte(name+" "+code), 0o755)
	case cmd.Path == "/bin/superschematic-migrate" && w.migrate != nil:
		return w.migrate(cmd)
	case cmd.Path == "/bin/superschematic-migrate" && slices.Contains(cmd.Args, "--json"):
		return []byte("{}"), nil
	case cmd.Path == "/bin/superschematic-migrate" && cmd.Args[0] == "status":
		model := w.models[flag("--service")]
		if model == nil {
			return nil, &local.RunError{Command: cmd.String(), Err: errors.New("exit status 1"), Stderr: "service " + flag("--service") + " has no applied model"}
		}
		return model, nil
	case cmd.Path == "/bin/superschematic-migrate" && cmd.Args[0] == "apply":
		data, err := os.ReadFile(flag("--plan"))
		if err != nil {
			return nil, err
		}
		var plan sqlmigrate.Plan
		if err := json.Unmarshal(data, &plan); err != nil {
			return nil, err
		}
		w.models[plan.Service] = plan.ToModel
	}
	return nil, nil
}

// edit resolves env of s again, as the stack's build does after an edit,
// and returns the request that reloads it.
func (w *watched) edit(t *testing.T, s *ir.Stack, services []stack.Service) registry.ProvisionRequest {
	t.Helper()
	data, err := stack.Marshal(resolveIn(t, assemble(t), w.schemasRoot, s, services, w.env.Environment))
	if err != nil {
		t.Fatal(err)
	}
	env, err := stack.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range env.Deployables {
		if d.Kind.RunsCode() {
			if err := os.MkdirAll(filepath.Join(w.req.OutputRoot, local.ModulePath(env.Stack, d.Name)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	req := w.req
	req.Environment = env
	return req
}

// writeModel writes the model the edit's build gives service.
func (w *watched) writeModel(t *testing.T, service string, model *sqlmigrate.Model) {
	t.Helper()
	data, err := model.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.req.Dir, local.ModelsDir, service+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// reload reloads req, which must succeed, and returns what it did with the
// command lines it ran.
func (w *watched) reload(t *testing.T, req registry.ProvisionRequest) (*local.Reloaded, []string) {
	t.Helper()
	w.forget()
	did, err := w.prov.Reload(context.Background(), req)
	if err != nil {
		t.Fatalf("Reload: %v\n%s", err, w.out)
	}
	return did, w.runner.lines(w.req.Dir)
}

func (w *watched) forget() {
	w.runner.mu.Lock()
	defer w.runner.mu.Unlock()
	w.runner.commands = nil
}

// running are the base names of the processes that run, in start order.
func (w *watched) running() []string {
	w.runner.mu.Lock()
	defer w.runner.mu.Unlock()
	var names []string
	for _, p := range w.runner.started {
		select {
		case <-p.done:
		default:
			names = append(names, filepath.Base(p.cmd.Path))
		}
	}
	return names
}

// process is the last process started from a binary named name.
func (w *watched) process(t *testing.T, name string) *fakeProcess {
	t.Helper()
	w.runner.mu.Lock()
	defer w.runner.mu.Unlock()
	for _, p := range slices.Backward(w.runner.started) {
		if filepath.Base(p.cmd.Path) == name {
			return p
		}
	}
	t.Fatalf("no process runs %s", name)
	return nil
}

func wantReloaded(t *testing.T, got *local.Reloaded, want local.Reloaded) {
	t.Helper()
	if fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", want) {
		t.Errorf("Reload did %+v, want %+v", *got, want)
	}
}

// builds are the lines every reload of the shop runs first.
var builds = []string{
	"/bin/go build -o DIR/bin/shop-api .",
	"/bin/go build -o DIR/bin/orders .",
	"/bin/go build -o DIR/bin/shop-orders-fulfil-orders .",
	"/bin/go build -o DIR/bin/shop-orders-ship-orders .",
}

// TestReloadKeepsWhatTheEditLeft: a reload that changes no process's code
// and no environment builds everything, and stops, starts and migrates
// nothing.
func TestReloadKeepsWhatTheEditLeft(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev")
	before := w.running()
	did, lines := w.reload(t, w.edit(t, shop(), stacktest.AcmeShop()))
	wantReloaded(t, did, local.Reloaded{Kept: 4})
	if !slices.Equal(lines, builds) {
		t.Errorf("the reload ran:\n%s\nwant the builds alone", strings.Join(lines, "\n"))
	}
	if after := w.running(); !slices.Equal(after, before) || len(after) != 3 {
		t.Errorf("after the reload %v run, want %v", after, before)
	}
	for _, cmd := range w.runner.commands {
		if cmd.Path == "/bin/go" && (!strings.HasSuffix(envValue(cmd.Env, "GOFLAGS"), "-mod=mod -buildvcs=false") || !cmd.Group) {
			t.Errorf("go build ran with GOFLAGS=%q, Group %v; want no version control stamp, in a group of its own", envValue(cmd.Env, "GOFLAGS"), cmd.Group)
		}
	}
}

// TestReloadRestartsTheEditedServerAlone: an edit to shop-api's code stops
// and starts shop-api, and Orders, which calls it, keeps running.
func TestReloadRestartsTheEditedServerAlone(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev")
	api, orders := w.process(t, "shop-api"), w.process(t, "orders")
	w.code["shop-api"] = "v2"
	did, lines := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-api"}, Kept: 3})
	if want := append(slices.Clone(builds), "DIR/bin/shop-api"); !slices.Equal(lines, want) {
		t.Errorf("the reload ran:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if !api.stopped || orders.stopped {
		t.Errorf("shop-api stopped %v and Orders %v, want shop-api alone", api.stopped, orders.stopped)
	}
	// The next reload starts from what this one did.
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Kept: 4})
}

// TestReloadThatDoesNotBuildChangesNothing: a go build that fails, after
// another wrote a new binary, leaves every process running and the
// database as it is, and the fix reloads both.
func TestReloadThatDoesNotBuildChangesNothing(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev")
	before := w.running()
	w.writeModel(t, "shop-db", vectorModel(t, "02-add-column-and-index.plan.json", "shop-db"))
	w.code["shop-api"], w.fails = "v2", "orders"
	w.forget()
	did, err := w.prov.Reload(context.Background(), w.req)
	if err == nil || !strings.Contains(err.Error(), "build server Orders") || !strings.Contains(err.Error(), "undefined: y") {
		t.Fatalf("Reload = %v, want the compiler's error for Orders", err)
	}
	wantReloaded(t, did, local.Reloaded{})
	if lines := w.runner.lines(w.req.Dir); !slices.Equal(lines, builds[:2]) {
		t.Errorf("the reload ran:\n%s\nwant the builds up to the one that failed", strings.Join(lines, "\n"))
	}
	if after := w.running(); !slices.Equal(after, before) {
		t.Errorf("after the reload %v run, want %v", after, before)
	}
	w.fails = ""
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Migrated: []string{"shop-db"}, Restarted: []string{"shop-api"}, Kept: 3})
}

// TestReloadReadsEnvironments: a setting and a secret are what a process
// runs with, so an edit to either restarts the processes that read it, and
// a secret with no value fails before anything is built.
func TestReloadReadsEnvironments(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev")
	edited := shop()
	edited.Environment("Dev").Settings[0].Env["FULFILLMENT_REGION"] = ir.EnvValue{Value: "eu"}
	did, _ := w.reload(t, w.edit(t, edited, stacktest.AcmeShop()))
	// shop-orders' worker and its job take its API's config.
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"Orders", "shop-orders-fulfil-orders"}, Jobs: []string{shipOrders}, Kept: 1})
	if got := envValue(w.process(t, "orders").cmd.Env, "FULFILLMENT_REGION"); got != "eu" {
		t.Errorf("Orders runs with FULFILLMENT_REGION=%q, want the edit's", got)
	}

	secrets := filepath.Join(stateDir(w.fixture), local.SecretsFile)
	if err := local.WriteSecret(secrets, "PaymentsSecrets.STRIPE_KEY", "sk_test_456"); err != nil {
		t.Fatal(err)
	}
	req := w.edit(t, edited, stacktest.AcmeShop())
	did, _ = w.reload(t, req)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-api", "Orders", "shop-orders-fulfil-orders"}, Jobs: []string{shipOrders}})

	before := w.running()
	if err := os.WriteFile(secrets, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.forget()
	if _, err := w.prov.Reload(context.Background(), req); err == nil || !strings.Contains(err.Error(), "no value for secret PaymentsSecrets.STRIPE_KEY") {
		t.Errorf("Reload without the secret = %v", err)
	}
	if lines := w.runner.lines(w.req.Dir); len(lines) != 0 {
		t.Errorf("Reload without the secret ran %v", lines)
	}
	if after := w.running(); !slices.Equal(after, before) {
		t.Errorf("after the reload %v run, want %v", after, before)
	}
}

// TestReloadFollowsTheStacksDeployables: a deployable the stack gains is
// built and started, and one it drops is stopped.
func TestReloadFollowsTheStacksDeployables(t *testing.T) {
	front := storefront()
	plain := storefront()
	plain.Deploy, plain.Expose = plain.Deploy[:len(plain.Deploy)-1], plain.Expose[:len(plain.Expose)-1]
	w := watchStack(t, plain, stacktest.AcmeShop(), "Dev")
	if slices.Contains(w.running(), "bun") {
		t.Fatal("the storefront runs before the stack deploys it")
	}
	did, lines := w.reload(t, w.edit(t, front, stacktest.AcmeShop()))
	wantReloaded(t, did, local.Reloaded{Started: []string{"shop-storefront"}, Kept: 4})
	if !slices.Contains(lines, "/bin/bun install") || !slices.Contains(w.running(), "bun") {
		t.Errorf("the reload ran:\n%s\nwant the workspace installed and the storefront started", strings.Join(lines, "\n"))
	}
	bun := w.process(t, "bun")
	did, _ = w.reload(t, w.edit(t, plain, stacktest.AcmeShop()))
	wantReloaded(t, did, local.Reloaded{Stopped: []string{"shop-storefront"}, Kept: 4})
	if !bun.stopped {
		t.Error("the storefront runs on, though the stack dropped it")
	}
}

// TestReloadSwapsPorts: two servers that trade ports are both stopped
// before either starts, so neither finds its port taken.
func TestReloadSwapsPorts(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Pinned")
	// The fake machine's servers listen on their ports until they stop.
	w.runner.mu.Lock()
	w.runner.listens = map[string]bool{"shop-api": true, "orders": true}
	w.runner.mu.Unlock()
	edited := shop()
	settings := edited.Environment("Pinned").Settings
	settings[0].Values["port"], settings[1].Values["port"] = float64(8081), float64(8080)
	did, _ := w.reload(t, w.edit(t, edited, stacktest.AcmeShop()))
	if !slices.Equal(did.Restarted, []string{"shop-api", "Orders", "shop-orders-fulfil-orders"}) {
		t.Errorf("Reload restarted %v, want both servers and the worker that calls shop-api", did.Restarted)
	}
	if got := envValue(w.process(t, "shop-api").cmd.Env, "PORT"); got != "8081" {
		t.Errorf("shop-api listens on %s, want 8081", got)
	}
}

// TestReloadStartsAnExitedServer: a process that exits is named and the
// rest run on; the next reload starts it again, its code as it was.
func TestReloadStartsAnExitedServer(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev")
	w.process(t, "shop-api").exit(errors.New("exit status 2"))
	waitFor(t, w.out, "server shop-api exited: exit status 2; the next edit starts it again")
	if w.process(t, "orders").stopped {
		t.Error("Orders was stopped as shop-api exited")
	}
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Started: []string{"shop-api"}, Kept: 3})
}

// TestReloadOutlivesAServerThatDoesNotStart: a server that exits as it
// starts is the reload's error, the later waves still follow the edit, and
// the next reload tries it again.
func TestReloadOutlivesAServerThatDoesNotStart(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev")
	w.code["shop-api"], w.code["orders"] = "v2", "v2"
	w.runner.exits = map[string][]error{"shop-api": {errors.New("exit status 1")}}
	did, err := w.prov.Reload(context.Background(), w.req)
	if err == nil || !strings.Contains(err.Error(), "server shop-api exited before it was ready: exit status 1") {
		t.Fatalf("Reload = %v, want shop-api's exit", err)
	}
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"Orders"}, Failed: []string{"shop-api"}, Kept: 2})
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Started: []string{"shop-api"}, Kept: 3})
	if strings.Contains(w.out.String(), "server shop-api exited: ") {
		t.Errorf("an exit the reload returned was printed too:\n%s", w.out)
	}
}

// TestReloadHoldsAMigrationThatDeletesData: a reload whose migration drops
// a column applies nothing, stops nothing and says what it held; undoing
// the edit reloads, and so does one that only adds.
func TestReloadHoldsAMigrationThatDeletesData(t *testing.T) {
	full, dropped := vectorModel(t, "03-rename-column.plan.json", "shop-db"), vectorModel(t, "04-drop-column.plan.json", "shop-db")
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev", func(w *watched) { w.writeModel(t, "shop-db", full) })
	before := w.running()
	program, err := os.ReadFile(filepath.Join(w.req.Dir, local.ProgramFile))
	if err != nil {
		t.Fatal(err)
	}

	w.writeModel(t, "shop-db", dropped)
	w.code["shop-api"] = "v2"
	edited := shop()
	edited.Environment("Dev").Settings[0].Env["FULFILLMENT_REGION"] = ir.EnvValue{Value: "eu"}
	w.forget()
	did, err := w.prov.Reload(context.Background(), w.edit(t, edited, stacktest.AcmeShop()))
	var held *local.HeldError
	if !errors.As(err, &held) || len(held.Hazards) != 1 {
		t.Fatalf("Reload = %v, want it held for one step", err)
	}
	if h := held.Hazards[0]; h.Service != "shop-db" || !strings.HasPrefix(h.ID, "destructive:") || h.Reason == "" || !strings.Contains(err.Error(), h.ID) {
		t.Errorf("held for %+v", h)
	}
	wantReloaded(t, did, local.Reloaded{})
	for _, line := range w.runner.lines(w.req.Dir) {
		if strings.Contains(line, "superschematic-migrate apply") || strings.HasPrefix(line, "DIR/bin/") {
			t.Errorf("a held reload ran %s", line)
		}
	}
	if after := w.running(); !slices.Equal(after, before) {
		t.Errorf("after the held reload %v run, want %v", after, before)
	}
	if now, err := os.ReadFile(filepath.Join(w.req.Dir, local.ProgramFile)); err != nil || string(now) != string(program) {
		t.Errorf("a held reload rendered its program (%v)", err)
	}

	// Undone, nothing is left to do but the edit to the code.
	w.writeModel(t, "shop-db", full)
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-api"}, Kept: 3})
}

// TestReloadMigratesAnAddedColumn: a column the edit adds is migrated, the
// servers it did not change run on, and the next reload asks the database
// nothing.
func TestReloadMigratesAnAddedColumn(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev")
	w.writeModel(t, "shop-db", vectorModel(t, "02-add-column-and-index.plan.json", "shop-db"))
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Migrated: []string{"shop-db"}, Kept: 4})
	if len(w.models["shop-db"]) == 0 {
		t.Error("the database records no model")
	}
	did, lines := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Kept: 4})
	if !slices.Equal(lines, builds) {
		t.Errorf("the next reload ran:\n%s\nwant the builds alone", strings.Join(lines, "\n"))
	}
}

// TestReloadPlansEveryDatabaseFirst: of two databases, one whose migration
// adds and one whose drops a column, neither is migrated.
func TestReloadPlansEveryDatabaseFirst(t *testing.T) {
	services := stacktest.AcmeShop()
	auditDB := ir.ServiceRef{Name: "audit-db", Kind: ir.SchemaKindDB}
	services = append(services, stack.Service{Name: auditDB.Name, Kind: auditDB.Kind})
	for i := range services {
		if services[i].Name == "shop-api" {
			services[i].Dependencies = append(services[i].Dependencies, auditDB)
		}
	}
	s := shop()
	full, dropped := vectorModel(t, "03-rename-column.plan.json", "shop-db"), vectorModel(t, "04-drop-column.plan.json", "shop-db")
	w := watchStack(t, s, services, "Dev", func(w *watched) {
		w.writeModel(t, "shop-db", full)
		w.writeModel(t, "audit-db", ledgerModel(t, "audit-db"))
	})
	w.writeModel(t, "audit-db", vectorModel(t, "02-add-column-and-index.plan.json", "audit-db"))
	w.writeModel(t, "shop-db", dropped)
	w.forget()
	_, err := w.prov.Reload(context.Background(), w.req)
	var held *local.HeldError
	if !errors.As(err, &held) || held.Hazards[0].Service != "shop-db" {
		t.Fatalf("Reload = %v, want it held for shop-db", err)
	}
	planned := 0
	for _, line := range w.runner.lines(w.req.Dir) {
		if strings.Contains(line, "superschematic-migrate status") && strings.Contains(line, "--model") {
			planned++
		}
		if strings.Contains(line, "superschematic-migrate apply") {
			t.Errorf("a held reload ran %s", line)
		}
	}
	if planned != 2 {
		t.Errorf("the reload planned %d migrations, want both", planned)
	}
}

// TestReloadOfAMigrationThatFails: a migration the database refuses is the
// reload's error, and no process restarts.
func TestReloadOfAMigrationThatFails(t *testing.T) {
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev")
	before := w.running()
	w.code["shop-api"] = "v2"
	w.writeModel(t, "shop-db", vectorModel(t, "02-add-column-and-index.plan.json", "shop-db"))
	w.runner.rules = append(w.runner.rules, rule{prefix: "/bin/superschematic-migrate apply", times: 1, stderr: "column total holds nulls"})
	if _, err := w.prov.Reload(context.Background(), w.req); err == nil || !strings.Contains(err.Error(), "column total holds nulls") {
		t.Fatalf("Reload = %v, want the migration's error", err)
	}
	if after := w.running(); !slices.Equal(after, before) {
		t.Errorf("after the reload %v run, want %v", after, before)
	}
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Migrated: []string{"shop-db"}, Restarted: []string{"shop-api"}, Kept: 3})
}

// TestReloadReplacesAnEditedJob: a job whose run goes on keeps it through
// an edit to another deployable; an edit to the job stops the run, and the
// next one due runs the new binary, from a path no later build writes.
func TestReloadReplacesAnEditedJob(t *testing.T) {
	clock := newFakeClock()
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Pinned", func(w *watched) { w.prov.Clock = clock })
	tickUntilRunStarts(t, clock, w.out, 1)
	run := w.awaitProcess(t, shipOrders, nil)
	w.code["shop-api"] = "v2"
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-api"}, Kept: 3})
	if run.stopped {
		t.Error("an edit to shop-api stopped the job's run")
	}

	w.code[shipOrders] = "v2"
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Jobs: []string{shipOrders}, Kept: 3})
	if !run.stopped {
		t.Error("an edit to the job left its run going")
	}
	tickUntilRunStarts(t, clock, w.out, 2)
	next := w.awaitProcess(t, shipOrders, run)

	// A later build that fails writes the job's binary all the same.
	w.code[shipOrders], w.fails = "v3", "orders"
	if _, err := w.prov.Reload(context.Background(), w.req); err == nil {
		t.Fatal("a reload whose build fails succeeded")
	}
	if code, err := os.ReadFile(next.cmd.Path); err != nil || string(code) != shipOrders+" v2" {
		t.Errorf("the job runs %q (%v), want the binary of the last reload", code, err)
	}
	if _, err := os.Stat(run.cmd.Path); !os.IsNotExist(err) {
		t.Errorf("the replaced job's binary is still at %s (%v)", run.cmd.Path, err)
	}
}

// awaitProcess waits for a process that runs a binary named name, other
// than one.
func (w *watched) awaitProcess(t *testing.T, name string, than *fakeProcess) *fakeProcess {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		w.runner.mu.Lock()
		for _, p := range slices.Backward(w.runner.started) {
			if filepath.Base(p.cmd.Path) == name && p != than {
				w.runner.mu.Unlock()
				return p
			}
		}
		w.runner.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no process runs %s:\n%s", name, w.out)
	return nil
}

// TestReloadRunsAnEditedDeployJobAgain: a job that runs on every deploy
// runs again after an edit to it, and not after an edit to another
// deployable or to its schedule.
func TestReloadRunsAnEditedDeployJobAgain(t *testing.T) {
	s := stacktest.WithJobOnDeploy(shop(), "Pinned")
	w := watchStack(t, s, stacktest.AcmeShop(), "Pinned", func(w *watched) {
		w.runner.exits = map[string][]error{shipOrders: {nil, nil, nil, nil}}
	})
	runs := func() int { return strings.Count(w.out.String(), "start the run after the rollout, try 1 of 2") }
	if runs() != 1 {
		t.Fatalf("the start ran the job %d times, want once:\n%s", runs(), w.out)
	}
	w.code["shop-api"] = "v2"
	w.reload(t, w.req)
	rescheduled := stacktest.WithJobOnDeploy(shop(), "Pinned")
	for _, settings := range rescheduled.Environment("Pinned").Settings {
		if settings.Schedule != "" {
			settings.Schedule = "0 * * * *"
		}
	}
	req := w.edit(t, rescheduled, stacktest.AcmeShop())
	did, _ := w.reload(t, req)
	wantReloaded(t, did, local.Reloaded{Jobs: []string{shipOrders}, Kept: 3})
	if runs() != 1 {
		t.Errorf("edits to shop-api and to the schedule ran the job again:\n%s", w.out)
	}
	w.code[shipOrders] = "v2"
	w.reload(t, req)
	deadline := time.Now().Add(5 * time.Second)
	for runs() != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("an edit to the job ran it %d times in all, want 2:\n%s", runs(), w.out)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestReloadOfATypeScriptServer: a TypeScript server has no binary, so
// what it runs is the files of its entrypoint and of the packages it links:
// an edit to its implementation restarts it alone, and one to a test
// beside it restarts nothing.
func TestReloadOfATypeScriptServer(t *testing.T) {
	var impl string
	w := watchStack(t, storefront(), stacktest.AcmeShop(), "Dev", func(w *watched) {
		root := filepath.Dir(w.schemasRoot)
		impl = filepath.Join(root, "typescript", "shop-storefront")
		shared := filepath.Join(root, "typescript", "money")
		module := filepath.Join(w.req.OutputRoot, local.ModulePath(w.env.Stack, "shop-storefront"))
		for path, content := range map[string]string{
			filepath.Join(w.req.OutputRoot, "package.json"): `{"name": "@acme/workspace", "workspaces": ["server/*/*", "../typescript/*"]}`,
			filepath.Join(module, "package.json"):           `{"name": "server", "dependencies": {"@acme/storefront": "workspace:*", "hono": "4.0.0"}}`,
			filepath.Join(module, "main.ts"):                "import '@acme/storefront'",
			filepath.Join(impl, "package.json"):             `{"name": "@acme/storefront", "dependencies": {"@acme/money": "workspace:*"}}`,
			filepath.Join(impl, "src", "index.ts"):          "export {}",
			filepath.Join(shared, "package.json"):           `{"name": "@acme/money"}`,
			filepath.Join(shared, "index.ts"):               "export const cents = 100",
		} {
			writeSource(t, path, content)
		}
	})
	writeSource(t, filepath.Join(impl, "src", "index.test.ts"), "test")
	writeSource(t, filepath.Join(impl, "node_modules", "hono", "index.js"), "installed")
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Kept: 5})
	writeSource(t, filepath.Join(impl, "src", "index.ts"), "export const edited = true")
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-storefront"}, Kept: 4})
	writeSource(t, filepath.Join(filepath.Dir(impl), "money", "index.ts"), "export const cents = 1000")
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-storefront"}, Kept: 4})
}

func writeSource(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestReloadAppliesNewInfrastructure: a bucket the edit adds brings its
// container and its bucket before the servers that reach it restart, and
// Destroy stops the container once another edit dropped it.
func TestReloadAppliesNewInfrastructure(t *testing.T) {
	without := stacktest.AcmeShop()
	for i := range without {
		without[i].Buckets = nil
	}
	w := watchStack(t, shop(), without, "Dev")
	if len(w.runner.posts) != 0 {
		t.Fatalf("the shop without its bucket created %v", w.runner.posts)
	}
	did, _ := w.reload(t, w.edit(t, shop(), stacktest.AcmeShop()))
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-api"}, Kept: 3})
	if len(w.runner.posts) != 1 {
		t.Errorf("the reload created %v, want the bucket", w.runner.posts)
	}
	last := w.edit(t, shop(), without)
	did, _ = w.reload(t, last)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-api"}, Kept: 3})
	w.forget()
	if err := w.prov.Destroy(context.Background(), last); err != nil {
		t.Fatal(err)
	}
	if lines := w.runner.lines(w.req.Dir); !slices.Contains(lines, "/bin/docker stop "+w.stName) {
		t.Errorf("Destroy ran %v, want the dropped bucket's container stopped", lines)
	}
	if left := w.running(); len(left) != 0 {
		t.Errorf("after Destroy %v run", left)
	}
}

// watchSite runs the shop with Watch and its site, shop-web, which is
// built, or runs its dev server. A build writes the page of the package, and
// then fails when the page is broken; builds counts them.
func watchSite(t *testing.T, dev bool, builds *int, before ...func(*watched)) *watched {
	t.Helper()
	s, services := stacktest.WithSite(shop()), stacktest.SiteShop()
	env := s.Environment("Dev")
	env.Settings = append(env.Settings, &ir.DeployableSettings{Of: stacktest.Of(stacktest.ShopWeb), Values: map[string]any{"port": float64(freePort(t))}})
	if dev {
		services[len(services)-1].Site.Dev = &ir.SiteDevConfig{Command: "dev"}
	}
	w := watchStack(t, s, services, "Dev", append(before, func(w *watched) {
		writeSource(t, filepath.Join(w.req.RepositoryRoot, "web", "shop-web", "package.json"), `{"name": "shop-web"}`)
		w.editPage(t, "v1")
		w.runner.answer = func(cmd local.Command) ([]byte, error) {
			if cmd.Path != "/bin/bun" || cmd.Args[0] != "run" {
				return w.answer(cmd)
			}
			*builds++
			page, err := os.ReadFile(filepath.Join(cmd.Dir, "index.html"))
			if err != nil {
				return nil, err
			}
			writeSource(t, filepath.Join(cmd.Dir, "dist", "index.html"), "built from "+string(page))
			if string(page) == "broken" {
				return nil, &local.RunError{Command: cmd.String(), Err: errors.New("exit status 1"), Stderr: "src/app.ts: no such export"}
			}
			return nil, nil
		}
	})...)
	t.Cleanup(func() { _ = w.prov.Destroy(context.Background(), w.req) })
	return w
}

// editPage writes the page of shop-web's package.
func (w *watched) editPage(t *testing.T, page string) {
	t.Helper()
	writeSource(t, filepath.Join(w.req.RepositoryRoot, "web", "shop-web", "index.html"), page)
}

// serves checks the page shop-web serves, and that staged builds of it are
// kept beside the one it serves.
func (w *watched) serves(t *testing.T, page string, staged int) {
	t.Helper()
	if got := httpBody(t, w.env.Deployable("shop-web").PublicAddress.(string)); got != page {
		t.Errorf("the site serves %q, want %q", got, page)
	}
	copies, err := os.ReadDir(filepath.Join(w.req.Dir, "sites", "shop-web"))
	if err != nil || len(copies) != 1+staged {
		t.Errorf("shop-web has %d builds kept (%v), want %d", len(copies), err, 1+staged)
	}
}

// TestReloadKeepsTheSiteOfAnEditThatDoesNotApply: a build that fails once it
// wrote, a held migration and one that fails each leave the site as the
// environment serves it, from its first start on. What a held edit built is
// not built again while the edit is held, and the edit undone has nothing
// to build.
func TestReloadKeepsTheSiteOfAnEditThatDoesNotApply(t *testing.T) {
	full, dropped := vectorModel(t, "03-rename-column.plan.json", "shop-db"), vectorModel(t, "04-drop-column.plan.json", "shop-db")
	builds := 0
	w := watchSite(t, false, &builds, func(w *watched) { w.writeModel(t, "shop-db", full) })
	w.serves(t, "built from v1", 0)
	stops := func(want any, built, staged int) {
		t.Helper()
		if _, err := w.prov.Reload(context.Background(), w.req); !errors.As(err, want) {
			t.Fatalf("Reload = %v, want a %T", err, want)
		}
		w.serves(t, "built from v1", staged)
		if builds != built {
			t.Errorf("the site was built %d times, want %d", builds, built)
		}
	}
	undone := func(built int) {
		t.Helper()
		w.editPage(t, "v1")
		w.writeModel(t, "shop-db", full)
		did, _ := w.reload(t, w.req)
		wantReloaded(t, did, local.Reloaded{Kept: 5})
		w.serves(t, "built from v1", 0)
		if builds != built {
			t.Errorf("the site was built %d times, want %d", builds, built)
		}
	}

	w.editPage(t, "broken")
	stops(new(*local.RunError), 2, 0)
	undone(2)

	w.editPage(t, "v2")
	w.writeModel(t, "shop-db", dropped)
	stops(new(*local.HeldError), 3, 1)
	stops(new(*local.HeldError), 3, 1)
	undone(3)

	w.editPage(t, "v3")
	noted := vectorModel(t, "03-rename-column.plan.json", "shop-db")
	withColumn("note", true)(noted)
	w.writeModel(t, "shop-db", noted)
	w.runner.rules = append(w.runner.rules, rule{prefix: "/bin/superschematic-migrate apply", times: 1, stderr: "column total holds nulls"})
	stops(new(*local.MigrationError), 4, 1)
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Migrated: []string{"shop-db"}, Restarted: []string{"shop-web"}, Kept: 4})
	w.serves(t, "built from v3", 0)
	if builds != 4 {
		t.Errorf("the site was built %d times, want what the edit that failed built", builds)
	}

	if err := w.prov.Destroy(context.Background(), w.req); err != nil {
		t.Fatal(err)
	}
	if copies, err := os.ReadDir(filepath.Join(w.req.Dir, "sites", "shop-web")); err != nil || len(copies) != 0 {
		t.Errorf("%d builds are kept once the environment stopped (%v)", len(copies), err)
	}
}

// TestReloadOfASite: a built site is built and served again when its
// package changes, and only then; one that runs its dev server is left to
// it, and is started again once the dev server exits.
func TestReloadOfASite(t *testing.T) {
	t.Run("built", func(t *testing.T) {
		builds := 0
		w := watchSite(t, false, &builds)
		did, _ := w.reload(t, w.req)
		wantReloaded(t, did, local.Reloaded{Kept: 5})
		if builds != 1 {
			t.Errorf("the site was built %d times, want once", builds)
		}
		w.editPage(t, "v2")
		did, _ = w.reload(t, w.req)
		wantReloaded(t, did, local.Reloaded{Restarted: []string{"shop-web"}, Kept: 4})
		w.serves(t, "built from v2", 0)
	})
	t.Run("dev server", func(t *testing.T) {
		builds := 0
		w := watchSite(t, true, &builds)
		w.editPage(t, "v2")
		did, _ := w.reload(t, w.req)
		wantReloaded(t, did, local.Reloaded{Kept: 5})
		dev := w.process(t, "bun")
		if dev.stopped || builds != 0 {
			t.Errorf("an edit to the site stopped its dev server (%v) or built it (%d times)", dev.stopped, builds)
		}
		dev.exit(errors.New("exit status 1"))
		waitFor(t, w.out, "site shop-web's dev server exited: exit status 1; the next edit starts it again")
		did, _ = w.reload(t, w.req)
		wantReloaded(t, did, local.Reloaded{Started: []string{"shop-web"}, Kept: 4})
	})
}

// TestReloadOfATopcoatApp: an app's next asset bundle is staged beside the
// one it runs from, which a reload that builds the same bytes leaves in
// place, and takes its place as the app restarts.
func TestReloadOfATopcoatApp(t *testing.T) {
	const entrypoint = "rust-orders-stack-" + backofficeApp + "-app"
	asset := "v1"
	var built string
	w := watchStack(t, rustOrdersStack(), appShop(), "Dev", func(w *watched) {
		w.writeRustOrders(t)
		w.writeCrate(t, backofficeApp, binCrate(entrypoint, backofficeApp))
		writeSource(t, filepath.Join(w.req.OutputRoot, "Cargo.lock"), topcoatLock(entrypoint, true))
		target, err := filepath.Abs(filepath.Join(w.req.Dir, local.RustTargetDir))
		if err != nil {
			t.Fatal(err)
		}
		built = filepath.Join(target, "release", backofficeApp)
		w.runner.listens = map[string]bool{backofficeApp: true}
		w.runner.answer = func(cmd local.Command) ([]byte, error) {
			switch cmd.Path {
			case "/bin/cargo":
				for _, name := range []string{backofficeApp, "orders", fulfilOrders, shipOrders} {
					writeSource(t, filepath.Join(filepath.Dir(built), name), name+" v1")
				}
			case "/bin/" + local.TopcoatCLI:
				out := cmd.Args[slices.Index(cmd.Args, "--out")+1]
				writeSource(t, filepath.Join(out, "app.css"), asset)
			}
			return w.answer(cmd)
		}
	})
	app := w.process(t, backofficeApp)
	bundle := filepath.Join(filepath.Dir(app.cmd.Path), "assets", "app.css")
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Kept: 5})
	if got, err := os.ReadFile(bundle); err != nil || string(got) != "v1" {
		t.Errorf("the app's asset = %q (%v), want the first bundle's", got, err)
	}
	asset = "v2"
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{backofficeApp}, Kept: 4})
	if got, err := os.ReadFile(bundle); err != nil || string(got) != "v2" {
		t.Errorf("the restarted app's asset = %q (%v), want the edit's", got, err)
	}
	if again := w.process(t, backofficeApp); again.cmd.Path != app.cmd.Path || !app.stopped {
		t.Errorf("the app restarted from %s, want %s, its first process stopped (%v)", again.cmd.Path, app.cmd.Path, app.stopped)
	}
}

// TestReloadRefuses: an environment applied without Watch, and the workerd
// runtime.
func TestReloadRefuses(t *testing.T) {
	f := newFixture(t, "Dev")
	if _, err := f.prov.Reload(context.Background(), f.req); err == nil || !strings.Contains(err.Error(), "without Watch") {
		t.Errorf("Reload without Watch = %v", err)
	}
	f.prov.SetWatch(true)
	f.prov.SetRuntime(local.RuntimeWorkerd)
	if _, err := f.prov.Reload(context.Background(), f.req); err == nil || !strings.Contains(err.Error(), "the workerd runtime") {
		t.Errorf("Reload on workerd = %v", err)
	}
}
