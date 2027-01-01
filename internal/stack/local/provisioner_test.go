package local_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// fakeRunner stands in for the machine. It records every command, answers
// each from a rule, starts fake processes, and answers readiness probes.
type fakeRunner struct {
	mu       sync.Mutex
	commands []local.Command
	started  []*fakeProcess

	// rules answer Run: the first rule whose prefix the command line
	// starts with answers it; a command no rule answers succeeds with no
	// output.
	rules []rule
	// answer, when set, answers a command no rule does.
	answer func(local.Command) ([]byte, error)
	// missing are the executables LookPath does not find.
	missing []string
	// inUse are the ports something listens on.
	inUse []int

	// portChecks are the ports PortInUse checked, and dials the ones
	// Listens dialed, in order.
	portChecks, dials []int
	// notReady is how many probes of a URL answer 503 first.
	notReady int
	probes   map[string]int
	// buckets are the buckets the storage emulator holds; posts are the
	// requests that created them.
	buckets []string
	posts   []string
	// exitOnStart makes every process exit as it starts.
	exitOnStart bool
	// exits, by the base name of a binary, are how its next processes
	// exit, one each, as soon as they start; a process with none left
	// runs until it is stopped.
	exits map[string][]error
	// listens, by the base name of a binary, are the processes that
	// listen on the port in their PORT while they run, as an app does
	// (D78).
	listens map[string]bool
}

type rule struct {
	prefix string
	// times limits the rule to its first n matches; zero is every match.
	times  int
	used   int
	out    string
	stderr string
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	if slices.Contains(f.missing, name) {
		return "", errors.New("executable file not found in $PATH")
	}
	return "/bin/" + name, nil
}

func (f *fakeRunner) Run(_ context.Context, cmd local.Command) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, cmd)
	line := cmd.String()
	for i := range f.rules {
		r := &f.rules[i]
		if !strings.HasPrefix(line, r.prefix) || (r.times > 0 && r.used >= r.times) {
			continue
		}
		r.used++
		if cmd.Stdout != nil && r.out != "" {
			_, _ = cmd.Stdout.Write([]byte(r.out))
		}
		if r.stderr != "" {
			return []byte(r.out), &local.RunError{Command: line, Err: errors.New("exit status 1"), Stderr: r.stderr}
		}
		return []byte(r.out), nil
	}
	if f.answer != nil {
		return f.answer(cmd)
	}
	return nil, nil
}

func (f *fakeRunner) Start(cmd local.Command) (local.Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, cmd)
	p := &fakeProcess{cmd: cmd, done: make(chan struct{})}
	f.started = append(f.started, p)
	_, _ = fmt.Fprintf(cmd.Stdout, "listening on %s\n", envValue(cmd.Env, "PORT"))
	_, _ = cmd.Stderr.Write([]byte("a line with no end"))
	if f.exitOnStart {
		p.exit(errors.New("exit status 2"))
	}
	if exits := f.exits[filepath.Base(cmd.Path)]; len(exits) > 0 {
		f.exits[filepath.Base(cmd.Path)] = exits[1:]
		p.exit(exits[0])
	}
	return p, nil
}

func (f *fakeRunner) Get(_ context.Context, url string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.probes == nil {
		f.probes = map[string]int{}
	}
	// A bucket on the storage emulator exists once it is created, or
	// when the emulator kept it from an earlier run. Looking for one is no
	// readiness probe.
	if _, name, ok := strings.Cut(url, local.StorageReadinessPath+"/"); ok {
		if slices.Contains(f.buckets, name) {
			return 200, nil
		}
		return 404, nil
	}
	f.probes[url]++
	// As net/http does, a worker's readiness, which is no URL, fails.
	if !strings.HasPrefix(url, "http://") {
		return 0, fmt.Errorf("Get %q: unsupported protocol scheme", url)
	}
	if f.probes[url] <= f.notReady {
		return 503, nil
	}
	return 200, nil
}

func (f *fakeRunner) Post(_ context.Context, url string, body []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, "POST "+url+" "+string(body))
	var bucket struct{ Name string }
	if err := json.Unmarshal(body, &bucket); err != nil {
		return 400, nil
	}
	f.buckets = append(f.buckets, bucket.Name)
	return 200, nil
}

func (f *fakeRunner) PortInUse(port int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.portChecks = append(f.portChecks, port)
	return f.answers(port)
}

func (f *fakeRunner) Listens(port int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials = append(f.dials, port)
	return f.answers(port)
}

// answers reports whether port is in inUse, or a process of listens
// listens on it.
func (f *fakeRunner) answers(port int) bool {
	for _, p := range f.started {
		if !f.listens[filepath.Base(p.cmd.Path)] || envValue(p.cmd.Env, "PORT") != strconv.Itoa(port) {
			continue
		}
		select {
		case <-p.done:
		default:
			return true
		}
	}
	return slices.Contains(f.inUse, port)
}

// lines returns each command line Run or Start got, the program's
// directory written as DIR.
func (f *fakeRunner) lines(dir string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, cmd := range f.commands {
		out = append(out, strings.ReplaceAll(cmd.String(), dir, "DIR"))
	}
	return out
}

// fakeProcess is a process fakeRunner started.
type fakeProcess struct {
	cmd     local.Command
	once    sync.Once
	done    chan struct{}
	err     error
	stopped bool
}

func (p *fakeProcess) exit(err error) {
	p.once.Do(func() {
		p.err = err
		close(p.done)
	})
}

func (p *fakeProcess) Done() <-chan struct{} { return p.done }
func (p *fakeProcess) Err() error            { <-p.done; return p.err }
func (p *fakeProcess) Stop(time.Duration) error {
	p.stopped = true
	p.exit(nil)
	return nil
}

// envValue is name's value in env: the last, as os/exec keeps it.
func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			value = v
		}
	}
	return value
}

// fixture is a local environment resolved in a checkout of its own, with
// its program rendered, a model written for each hosted DB schema, an
// entrypoint module directory per server, and a secrets file in the
// checkout's state directory. pgName and stName are the names of its
// containers, which the checkout's discriminator names (D30, amended).
type fixture struct {
	env         *ir.ResolvedEnvironment
	req         registry.ProvisionRequest
	runner      *fakeRunner
	prov        *local.Provisioner
	out         *bytes.Buffer
	schemasRoot string
	checkout    string
	pgPort      int
	stPort      int
	apiPort     int
	ordPort     int
	pgName      string
	stName      string
}

// ledgerModel is the model the runner's compiler vectors start from,
// renamed to the service given: a DB schema with one table.
func ledgerModel(t *testing.T, service string) *sqlmigrate.Model {
	t.Helper()
	return vectorModel(t, "01-create.plan.json", service)
}

// vectorModel is the model a plan of the runner's `columns` compiler
// vectors ends at, renamed to the service given.
func vectorModel(t *testing.T, plan, service string) *sqlmigrate.Model {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "runtime", "migrate", "testdata", "plans", "columns", plan))
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		ToModel sqlmigrate.Model `json:"toModel"`
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	vector.ToModel.Service = service
	return &vector.ToModel
}

func newFixture(t *testing.T, envName string) *fixture {
	t.Helper()
	return newFixtureOf(t, shop(), envName)
}

// newFixtureOf is newFixture of the stack s, whose TypeScript servers, if
// any, the output root's Bun workspace holds.
func newFixtureOf(t *testing.T, s *ir.Stack, envName string) *fixture {
	t.Helper()
	return newFixtureWith(t, s, stacktest.AcmeShop(), envName)
}

// newFixtureWith is newFixtureOf over services.
func newFixtureWith(t *testing.T, s *ir.Stack, services []stack.Service, envName string) *fixture {
	t.Helper()
	root := t.TempDir()
	schemasRoot := filepath.Join(root, "schemas")
	resolved := resolveIn(t, assemble(t), schemasRoot, s, services, envName)
	data, err := stack.Marshal(resolved)
	if err != nil {
		t.Fatal(err)
	}
	env, err := stack.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "program")
	outputRoot := filepath.Join(root, "dist")
	for _, d := range env.Deployables {
		if d.Kind.RunsCode() {
			if err := os.MkdirAll(filepath.Join(outputRoot, local.ModulePath(env.Stack, d.Name)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(outputRoot, "package.json"), []byte(`{"name": "@acme/workspace", "private": true, "workspaces": ["server/*/*"]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	model, err := ledgerModel(t, "shop-db").CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, local.ModelsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, local.ModelsDir, "shop-db.json"), model, 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir, err := local.EnsureStateDir(schemasRoot, env.Stack, env.Environment)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WriteSecret(filepath.Join(stateDir, local.SecretsFile), "PaymentsSecrets.STRIPE_KEY", "sk_test_123"); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	out := new(bytes.Buffer)
	senv := registry.StackEnvironment{Stack: env.Stack, Name: env.Environment, Values: env.Values, SchemasRoot: schemasRoot}
	checkout := local.Checkout(schemasRoot, env.Stack, env.Environment)
	// The containers' published ports take connections once they run.
	runner.inUse = []int{local.PostgresPort(senv), local.StoragePort(senv)}
	prov := &local.Provisioner{Runner: runner, Out: out, ReadyTimeout: time.Second, PollInterval: time.Millisecond}
	if err := prov.Render(env, dir); err != nil {
		t.Fatal(err)
	}
	// The port of a server of the shop, or 0 for a stack without it.
	port := func(name string) int {
		if d := env.Deployable(name); d != nil {
			return local.ServerPort(senv, *d)
		}
		return 0
	}
	return &fixture{
		env:         env,
		req:         registry.ProvisionRequest{Environment: env, Dir: dir, OutputRoot: outputRoot, Backend: local.StateBackend(stateDir)},
		runner:      runner,
		prov:        prov,
		out:         out,
		schemasRoot: schemasRoot,
		checkout:    checkout,
		pgPort:      local.PostgresPort(senv),
		stPort:      local.StoragePort(senv),
		apiPort:     port("shop-api"),
		ordPort:     port("Orders"),
		pgName:      local.ContainerName(env.Stack, env.Environment, checkout),
		stName:      local.StorageContainerName(env.Stack, env.Environment, checkout),
	}
}

// senv is the environment as the platforms saw it when they resolved it.
func (f *fixture) senv() registry.StackEnvironment {
	return registry.StackEnvironment{Stack: f.env.Stack, Name: f.env.Environment, Values: f.env.Values, SchemasRoot: f.schemasRoot}
}

// keys applies the environment's key pairs alone, as its infrastructure
// step would.
func (f *fixture) keys(t *testing.T) {
	t.Helper()
	var ids []string
	for _, res := range f.env.Resources.Resources {
		if res.Type == local.TypeKeyPair {
			ids = append(ids, res.ID)
		}
	}
	if err := f.prov.Apply(context.Background(), f.req, ir.DeployStep{Step: ir.StepInfrastructure, Resources: ids}); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) applyAll(t *testing.T) error {
	t.Helper()
	for _, step := range f.env.DeployOrder {
		if err := f.prov.Apply(context.Background(), f.req, *step); err != nil {
			return err
		}
	}
	return nil
}

const (
	inspectPrefix = "/bin/docker container inspect --format"
	migrateStatus = "/bin/superschematic-migrate status --service shop-db --model"
	planStatus    = "/bin/superschematic-migrate status --service shop-db --json"
)

// inspectOf is the line that inspects the container named name.
func inspectOf(name string) string {
	return inspectPrefix + " {{.State.Running}}|{{.Config.Image}}|{{json .HostConfig.PortBindings}} " + name
}

// runningContainers are the rules that answer an inspect of Dev's or
// Pinned's two containers, each running its image on its port: Postgres
// on pgImage, and the storage emulator (D54).
func (f *fixture) runningContainers(pgImage string) []rule {
	return []rule{
		{prefix: inspectOf(f.pgName), out: fmt.Sprintf(`true|%s|{"5432/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}`+"\n", pgImage, f.pgPort)},
		{prefix: inspectOf(f.stName), out: fmt.Sprintf(`true|%s|{"4443/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}`+"\n", local.DefaultStorageImage, f.stPort)},
	}
}

// listContainers is the line that lists the containers of the fixture's
// environment, to find the ones an older superschematic named for no
// checkout.
func (f *fixture) listContainers() string {
	return "/bin/docker container ls --all --filter label=superschematic.stack=" + f.env.Stack +
		" --filter label=superschematic.environment=" + f.env.Environment + ` --format {{.Names}}|{{.State}}|{{.Label "superschematic.checkout"}}`
}

// TestApplyFromNothing applies Dev to a machine with no container: it
// creates the Postgres container and the storage emulator's, waits for
// each, creates the database and the bucket, plans the migration from an
// empty database and applies both phases, builds each server, starts it
// with its resolved environment, callees first, and waits until each is
// ready. Destroy stops the callers first, then the containers.
func TestApplyFromNothing(t *testing.T) {
	// The developer's shell turns trace export on for every process, and
	// names no deployable alike (D67).
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment.name=Dev")
	t.Setenv("OTEL_SERVICE_NAME", "everything")
	f := newFixture(t, "Dev")
	f.runner.notReady = 1
	f.runner.rules = []rule{
		{prefix: inspectPrefix, stderr: "Error response from daemon: No such container: " + f.pgName},
		{prefix: "/bin/docker exec " + f.pgName + " pg_isready", times: 1, stderr: "no response"},
		{prefix: migrateStatus, stderr: "superschematic-migrate: service shop-db has no applied model"},
		{prefix: "/bin/superschematic-migrate apply", out: "applied 2 steps\n"},
	}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}

	dir := f.req.Dir
	url := local.DatabaseURL(f.pgPort, "shop_db")
	checkout := f.checkout
	want := []string{
		inspectOf(f.pgName),
		fmt.Sprintf("/bin/docker run --detach --name %s --label superschematic.checkout=%s --label superschematic.environment=Dev --label superschematic.stack=shop-stack --env POSTGRES_HOST_AUTH_METHOD=trust --publish 127.0.0.1:%d:5432 postgres:16-alpine", f.pgName, checkout, f.pgPort),
		inspectOf(f.stName),
		fmt.Sprintf("/bin/docker run --detach --name %[3]s --label superschematic.checkout=%[4]s --label superschematic.environment=Dev --label superschematic.stack=shop-stack --publish 127.0.0.1:%[1]d:4443 %[2]s -scheme http -host 0.0.0.0 -port 4443 -backend filesystem -filesystem-root /storage -public-host 127.0.0.1:%[1]d -external-url http://127.0.0.1:%[1]d", f.stPort, local.DefaultStorageImage, f.stName, checkout),
		// It looks for a container an older superschematic named for no
		// checkout, of which there is none (D30, amended).
		f.listContainers(),
		"/bin/docker exec " + f.pgName + " pg_isready --host 127.0.0.1 --port 5432 --username postgres --quiet",
		"/bin/docker exec " + f.pgName + " pg_isready --host 127.0.0.1 --port 5432 --username postgres --quiet",
		"/bin/docker exec " + f.pgName + " psql --host 127.0.0.1 --port 5432 --username postgres --dbname postgres --tuples-only --no-align --command SELECT 1 FROM pg_database WHERE datname = 'shop_db'",
		"/bin/docker exec " + f.pgName + " createdb --host 127.0.0.1 --port 5432 --username postgres shop_db",
		migrateStatus + " --database-url " + url,
		"/bin/superschematic-migrate apply --plan DIR/migrations/shop-db.plan.json --phase all --database-url " + url,
		"/bin/go build -o DIR/bin/shop-api .",
		"DIR/bin/shop-api",
		// shop-orders' worker builds and starts with Orders, in the
		// rollout after its callee, a process with no port (D53).
		"/bin/go build -o DIR/bin/orders .",
		"/bin/go build -o DIR/bin/shop-orders-fulfil-orders .",
		"DIR/bin/orders",
		"DIR/bin/shop-orders-fulfil-orders",
		// shop-orders' job builds in the rollout after its callee, and
		// runs only on its schedule (D52).
		"/bin/go build -o DIR/bin/shop-orders-ship-orders .",
	}
	if got := f.runner.lines(dir); !slices.Equal(got, want) {
		t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The plan the runner applied starts from an empty database.
	data, err := os.ReadFile(filepath.Join(dir, local.MigrationsDir, "shop-db.plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan sqlmigrate.Plan
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Service != "shop-db" || plan.From != "" || len(plan.Steps) == 0 {
		t.Errorf("plan: service %s from %q with %d steps, want shop-db from an empty database", plan.Service, plan.From, len(plan.Steps))
	}

	// Each server builds in its module and runs with its resolved
	// environment: literals, the secret's value, each derived variable and
	// PORT.
	for _, cmd := range f.runner.commands {
		if strings.HasSuffix(cmd.Path, "/go") {
			if !strings.HasPrefix(cmd.Dir, f.req.OutputRoot+string(filepath.Separator)+"server") || envValue(cmd.Env, "GOWORK") != "off" ||
				!strings.HasSuffix(envValue(cmd.Env, "GOFLAGS"), "-mod=mod") {
				t.Errorf("go build in %s with GOWORK=%q GOFLAGS=%q, want the module under the output root with GOWORK=off and -mod=mod",
					cmd.Dir, envValue(cmd.Env, "GOWORK"), envValue(cmd.Env, "GOFLAGS"))
			}
		}
	}
	if len(f.runner.started) != 3 {
		t.Fatalf("started %d processes, want 3", len(f.runner.started))
	}
	api, orders, worker := f.runner.started[0].cmd.Env, f.runner.started[1].cmd.Env, f.runner.started[2].cmd.Env
	for _, env := range [][]string{api, orders, worker} {
		if envValue(env, "OTEL_EXPORTER_OTLP_ENDPOINT") != "http://127.0.0.1:4318" || envValue(env, "OTEL_RESOURCE_ATTRIBUTES") != "deployment.environment.name=Dev" {
			t.Errorf("a process does not inherit the shell's OpenTelemetry variables: %v", env)
		}
		if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "OTEL_SERVICE_NAME=") }) {
			t.Errorf("a process inherits OTEL_SERVICE_NAME, which would name every deployable alike: %v", env)
		}
	}
	// The worker takes its API's config and its own edges, and the
	// concurrency its platform sets, and listens on no port (D53).
	for name, want := range map[string]string{
		"PORT":                 "",
		"WORKER_CONCURRENCY":   "4",
		"FULFILLMENT_REGION":   "us",
		"STRIPE_KEY":           "sk_test_123",
		"SHOP_DB_DATABASE_URL": url,
		"SHOP_API_SERVICE_URL": local.ServerURL(f.apiPort),
	} {
		if got := envValue(worker, name); got != want {
			t.Errorf("the worker's %s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{
		"PORT":                 fmt.Sprint(f.apiPort),
		"LOG_LEVEL":            "info",
		"STRIPE_KEY":           "sk_test_123",
		"SHOP_DB_DATABASE_URL": url,
	} {
		if got := envValue(api, name); got != want {
			t.Errorf("shop-api %s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{
		"PORT":                 fmt.Sprint(f.ordPort),
		"FULFILLMENT_REGION":   "us",
		"MAX_LINE_ITEMS":       "50",
		"STRIPE_KEY":           "sk_test_123",
		"SHOP_DB_DATABASE_URL": url,
		"SHOP_API_SERVICE_URL": local.ServerURL(f.apiPort),
	} {
		if got := envValue(orders, name); got != want {
			t.Errorf("Orders %s = %q, want %q", name, got, want)
		}
	}
	if envValue(api, "SHOP_API_SERVICE_URL") != "" {
		t.Error("shop-api got Orders' SHOP_API_SERVICE_URL")
	}
	checkServiceCredential(t, f, api, orders)

	// shop-api's bucket is created on the emulator through its JSON API,
	// and shop-api reaches it there (D54).
	storage := local.StorageURL(f.stPort)
	if want := []string{"POST " + storage + `/storage/v1/b?project=local {"name":"shop-media"}`}; !slices.Equal(f.runner.posts, want) {
		t.Errorf("posts = %v, want %v", f.runner.posts, want)
	}
	if got, want := envValue(api, "SHOP_MEDIA_BUCKET_NAME")+" "+envValue(api, "SHOP_MEDIA_BUCKET_ENDPOINT"), "shop-media "+storage; got != want {
		t.Errorf("shop-api's bucket = %s, want %s", got, want)
	}
	if envValue(orders, "SHOP_MEDIA_BUCKET_NAME") != "" {
		t.Error("Orders got shop-api's bucket")
	}

	// Each process's lines reach the output prefixed with its name, and
	// the migration runner's with the schema it migrates.
	for _, want := range []string{
		fmt.Sprintf("[shop-api] listening on %d\n", f.apiPort),
		fmt.Sprintf("[Orders] listening on %d\n", f.ordPort),
		"[migrate shop-db] applied 2 steps\n",
		"migrate contract: shop-db ran its contract steps with its expand steps",
		"Orders is ready at " + local.ServerURL(f.ordPort),
		"start worker shop-orders-fulfil-orders",
		"worker shop-orders-fulfil-orders is running",
	} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, f.out)
		}
	}

	outputs, err := f.prov.Outputs(context.Background(), f.req)
	if err != nil {
		t.Fatal(err)
	}
	if got := outputs["shop-api.process"]["url"]; got != local.ServerURL(f.apiPort) {
		t.Errorf("shop-api url output = %v", got)
	}
	if got := outputs["shop-media.bucket"]; got["name"] != "shop-media" || got["endpoint"] != local.StorageURL(f.stPort) {
		t.Errorf("shop-media's outputs = %v", got)
	}

	// Destroy stops Orders, then shop-api, then the containers, which keep
	// their data; the unfinished stderr lines are flushed.
	f.runner.commands = nil
	f.runner.rules = f.runningContainers("postgres:16-alpine")
	if err := f.prov.Destroy(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
	if !f.runner.started[0].stopped || !f.runner.started[1].stopped || !f.runner.started[2].stopped {
		t.Error("Destroy left a server or the worker running")
	}
	if _, ok := outputs["shop-orders-fulfil-orders.process"]; ok {
		t.Error("the worker's process has outputs; it has no port and no URL")
	}
	if got := f.runner.lines(dir); len(got) != 4 || got[1] != "/bin/docker stop "+f.pgName || got[3] != "/bin/docker stop "+f.stName {
		t.Errorf("Destroy ran %v", got)
	}
	out := f.out.String()
	if i, j := strings.Index(out, "stop Orders"), strings.Index(out, "stop shop-api"); i < 0 || j < i {
		t.Errorf("Destroy did not stop Orders before shop-api:\n%s", out)
	}
	if !strings.Contains(out, "[shop-api] a line with no end\n") {
		t.Errorf("an unfinished line was not flushed:\n%s", out)
	}
}

// TestGoBuildsTakeTheRequestsBuildEnv: the request's BuildEnv, stack dev's
// CGO_LDFLAGS pointing at the release's static archives (D47, amended),
// reaches every go build of a server, a worker and a job, over the
// provisioner's own CGO_LDFLAGS, and no process it starts. A build gets
// childenv's environment: none of the provisioner's credentials, a scratch
// home, and Go's own module path kept.
func TestGoBuildsTakeTheRequestsBuildEnv(t *testing.T) {
	t.Setenv("CGO_LDFLAGS", "-L/mine")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/creds/gcp.json")
	t.Setenv("GOPATH", "/gopath")
	home, _ := os.UserHomeDir()
	f := newFixture(t, "Dev")
	f.runner.rules = []rule{
		{prefix: inspectPrefix, stderr: "Error response from daemon: No such container: " + f.pgName},
		{prefix: migrateStatus, stderr: "superschematic-migrate: service shop-db has no applied model"},
		{prefix: "/bin/superschematic-migrate apply", out: "applied 2 steps\n"},
	}
	f.req.BuildEnv = map[string]string{"CGO_LDFLAGS": "-L/mine -L/cache/archives/lib"}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}
	builds := 0
	for _, cmd := range f.runner.commands {
		if strings.HasSuffix(cmd.Path, "/go") {
			builds++
			if got := envValue(cmd.Env, "CGO_LDFLAGS"); got != "-L/mine -L/cache/archives/lib" {
				t.Errorf("go build in %s with CGO_LDFLAGS=%q, want the request's", cmd.Dir, got)
			}
			if got := envValue(cmd.Env, "GOOGLE_APPLICATION_CREDENTIALS"); got != "" {
				t.Errorf("go build in %s got GOOGLE_APPLICATION_CREDENTIALS=%s, a credential", cmd.Dir, got)
			}
			if got := envValue(cmd.Env, "GOPATH"); got != "/gopath" {
				t.Errorf("go build in %s with GOPATH=%q, want the user's /gopath", cmd.Dir, got)
			}
			if got := envValue(cmd.Env, "HOME"); got == "" || got == home {
				t.Errorf("go build in %s with HOME=%q, want a scratch home", cmd.Dir, got)
			}
		}
	}
	if builds != 4 {
		t.Errorf("%d go builds, want the two servers', the worker's and the job's", builds)
	}
	for _, s := range f.runner.started {
		if got := envValue(s.cmd.Env, "CGO_LDFLAGS"); got != "" {
			t.Errorf("%s runs with CGO_LDFLAGS=%q, which only its build takes", s.cmd.Path, got)
		}
	}
}

// TestApplyRunsATypeScriptServer applies Dev of the shop with its
// TypeScript storefront: the Go servers build as before, and the
// storefront's wave installs the output root's Bun workspace once, then
// runs its entrypoint's main.ts on Bun in its module, with its resolved
// environment. Applying the wave again restarts the storefront without a
// second install.
func TestApplyRunsATypeScriptServer(t *testing.T) {
	// The install runs the dependencies' scripts: it gets none of the
	// credentials this process holds, and a scratch home (childenv).
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/creds/gcp.json")
	t.Setenv("CLOUDFLARE_API_TOKEN", "cf-token")
	f := newFixtureOf(t, storefront(), "Dev")
	f.runner.rules = []rule{
		{prefix: inspectPrefix, stderr: "Error response from daemon: No such container: " + f.pgName},
		{prefix: migrateStatus, stderr: "superschematic-migrate: service shop-db has no applied model"},
	}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}
	port := local.ServerPort(f.senv(), *f.env.Deployable("shop-storefront"))
	module := filepath.Join(f.req.OutputRoot, local.ModulePath(f.env.Stack, "shop-storefront"))
	var installs []local.Command
	var bun *fakeProcess
	for _, cmd := range f.runner.commands {
		if cmd.Path == "/bin/bun" && len(cmd.Args) > 0 && cmd.Args[0] == "install" {
			installs = append(installs, cmd)
		}
	}
	for _, p := range f.runner.started {
		if p.cmd.Path == "/bin/bun" {
			bun = p
		}
	}
	if len(installs) != 1 || installs[0].Dir != f.req.OutputRoot || strings.Join(installs[0].Args, " ") != "install" {
		t.Errorf("bun install ran %+v, want once, in the output root", installs)
	} else {
		for _, name := range []string{"GOOGLE_APPLICATION_CREDENTIALS", "CLOUDFLARE_API_TOKEN"} {
			if got := envValue(installs[0].Env, name); got != "" {
				t.Errorf("bun install got %s=%s, a credential", name, got)
			}
		}
		if home, _ := os.UserHomeDir(); envValue(installs[0].Env, "HOME") == "" || envValue(installs[0].Env, "HOME") == home {
			t.Errorf("bun install's HOME is %q, want a scratch home", envValue(installs[0].Env, "HOME"))
		}
	}
	if bun == nil || strings.Join(bun.cmd.Args, " ") != local.TypeScriptEntrypoint || bun.cmd.Dir != module {
		t.Fatalf("the storefront started as %+v, want bun main.ts in %s", bun, module)
	}
	if got := envValue(bun.cmd.Env, "PORT"); got != fmt.Sprint(port) {
		t.Errorf("the storefront's PORT = %q, want %d", got, port)
	}
	if envValue(bun.cmd.Env, "SHOP_DB_DATABASE_URL") != "" {
		t.Error("the storefront got another server's database")
	}
	for _, line := range f.runner.lines(f.req.Dir) {
		if strings.Contains(line, "go build") && strings.Contains(line, "storefront") {
			t.Errorf("the storefront was built with go: %s", line)
		}
	}
	for _, want := range []string{
		"install the TypeScript workspace: bun install in " + f.req.OutputRoot,
		fmt.Sprintf("[shop-storefront] listening on %d\n", port),
		"shop-storefront is ready at " + local.ServerURL(port),
	} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, f.out)
		}
	}

	for _, step := range f.env.DeployOrder {
		if step.Step == ir.StepRollout && slices.Contains(step.Resources, "shop-storefront.process") {
			if err := f.prov.Apply(context.Background(), f.req, *step); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !bun.stopped {
		t.Error("applying the storefront's wave again did not restart it")
	}
	count := 0
	for _, cmd := range f.runner.commands {
		if cmd.Path == "/bin/bun" && len(cmd.Args) > 0 && cmd.Args[0] == "install" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("bun install ran %d times, want once", count)
	}
	f.runner.rules = []rule{{prefix: inspectPrefix, stderr: "Error: No such object: " + f.pgName}}
	if err := f.prov.Destroy(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
}

// TestApplyInstallsAPartialWorkspaceWithoutSaving: an output root built
// for one stack leaves out the implementations whose packages it lacks
// (D51, amended), and its install runs with --no-save, so it keeps the
// lockfile, which pins the whole workspace, as it is.
func TestApplyInstallsAPartialWorkspaceWithoutSaving(t *testing.T) {
	f := newFixtureOf(t, storefront(), "Dev")
	f.runner.rules = []rule{
		{prefix: inspectPrefix, stderr: "Error response from daemon: No such container: " + f.pgName},
		{prefix: migrateStatus, stderr: "superschematic-migrate: service shop-db has no applied model"},
	}
	manifest := `{"name": "@acme/workspace", "private": true, "workspaces": ["server/*/*", "../typescript/*", "!../typescript/shop-wishlist", "!../web/shop-web"]}` + "\n"
	if err := os.WriteFile(filepath.Join(f.req.OutputRoot, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}
	var installs []string
	for _, cmd := range f.runner.commands {
		if cmd.Path == "/bin/bun" && len(cmd.Args) > 0 && cmd.Args[0] == "install" {
			installs = append(installs, strings.Join(cmd.Args, " "))
		}
	}
	if len(installs) != 1 || installs[0] != "install --no-save" {
		t.Errorf("bun ran %q, want install --no-save once", installs)
	}
	want := "install the TypeScript workspace: bun install --no-save in " + f.req.OutputRoot + ", which leaves out ../typescript/shop-wishlist, ../web/shop-web, whose packages this output root lacks, and keeps its lockfile as it is"
	if !strings.Contains(f.out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, f.out)
	}
	f.runner.rules = []rule{{prefix: inspectPrefix, stderr: "Error: No such object: " + f.pgName}}
	if err := f.prov.Destroy(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
}

// TestApplyRefusesATypeScriptServerItCannotRun: without bun on PATH, or
// with no Bun workspace at the output root, the storefront's wave fails
// and says why.
func TestApplyRefusesATypeScriptServerItCannotRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *fixture)
		want  string
	}{
		{
			name:  "no bun",
			setup: func(t *testing.T, f *fixture) { f.runner.missing = []string{"bun"} },
			want:  "bun is not on PATH; the local target runs each TypeScript server on Bun",
		},
		{
			name: "no workspace",
			setup: func(t *testing.T, f *fixture) {
				if err := os.Remove(filepath.Join(f.req.OutputRoot, "package.json")); err != nil {
					t.Fatal(err)
				}
			},
			want: "no Bun workspace at",
		},
		{
			name: "an install that fails",
			setup: func(t *testing.T, f *fixture) {
				f.runner.rules = []rule{{prefix: "/bin/bun install", stderr: "error: lockfile had changes"}}
			},
			want: "install the TypeScript workspace at",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixtureOf(t, storefront(), "Dev")
			f.keys(t)
			tc.setup(t, f)
			var err error
			for _, step := range f.env.DeployOrder {
				if step.Step == ir.StepRollout && slices.Contains(step.Resources, "shop-storefront.process") {
					err = f.prov.Apply(context.Background(), f.req, *step)
				}
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want an error containing %q", err, tc.want)
			}
			_ = f.prov.Destroy(context.Background(), f.req)
		})
	}
}

// writeCrate writes the Cargo.toml of a Rust server's crate into its
// entrypoint module.
func (f *fixture) writeCrate(t *testing.T, server, manifest string) {
	t.Helper()
	path := filepath.Join(f.req.OutputRoot, local.ModulePath(f.env.Stack, server), "Cargo.toml")
	if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

// crate is a Cargo.toml whose package, and so whose binary, is name.
func crate(name string) string {
	return "[package]\nname = \"" + name + "\"\nversion = \"0.0.0\"\nedition = \"2021\"\n\n[workspace]\n"
}

// rollout applies each rollout step of the fixture's environment up to
// and including the one that starts id, and returns the first error.
func (f *fixture) rollout(t *testing.T, id string) error {
	t.Helper()
	for _, step := range f.env.DeployOrder {
		if step.Step != ir.StepRollout {
			continue
		}
		if err := f.prov.Apply(context.Background(), f.req, *step); err != nil {
			return err
		}
		if slices.Contains(step.Resources, id) {
			return nil
		}
	}
	t.Fatalf("no rollout step starts %s", id)
	return nil
}

// TestApplyRunsARustServer applies Dev of the shop with shop-api in Rust
// (D57): its wave builds its crate with cargo in its module, into the
// program directory's Cargo target directory, and runs the binary its
// Cargo.toml names from target/release with the environment a Go server
// gets, its database included; Orders still builds with go.
// Applying the wave again builds into the same target directory and
// restarts the server.
func TestApplyRunsARustServer(t *testing.T) {
	f := newFixtureWith(t, rustStack(), rustShop(), "Dev")
	f.writeCrate(t, "shop-api", crate("shop-api-server"))
	f.runner.rules = []rule{
		{prefix: inspectPrefix, stderr: "Error response from daemon: No such container: superschematic-rust-stack-dev-postgres"},
		{prefix: migrateStatus, stderr: "superschematic-migrate: service shop-db has no applied model"},
	}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}
	module := filepath.Join(f.req.OutputRoot, local.ModulePath(f.env.Stack, "shop-api"))
	target, err := filepath.Abs(filepath.Join(f.req.Dir, local.RustTargetDir))
	if err != nil {
		t.Fatal(err)
	}
	var cargo []local.Command
	for _, cmd := range f.runner.commands {
		if cmd.Path == "/bin/cargo" {
			cargo = append(cargo, cmd)
		}
	}
	want := "build --release --locked --quiet --target-dir " + target
	if len(cargo) != 1 || strings.Join(cargo[0].Args, " ") != want || cargo[0].Dir != module {
		t.Fatalf("cargo ran %+v, want once, %q in %s", cargo, want, module)
	}
	var api *fakeProcess
	for _, p := range f.runner.started {
		if strings.HasSuffix(p.cmd.Path, "shop-api-server") {
			api = p
		}
	}
	if binary := filepath.Join(target, "release", "shop-api-server"); api == nil || api.cmd.Path != binary || api.cmd.Dir != module {
		t.Fatalf("shop-api started as %+v, want %s in %s", api, binary, module)
	}
	if got := envValue(api.cmd.Env, "PORT"); got != fmt.Sprint(f.apiPort) {
		t.Errorf("shop-api's PORT = %q, want %d", got, f.apiPort)
	}
	for name, value := range map[string]string{
		"SHOP_DB_DATABASE_URL": local.DatabaseURL(f.pgPort, "shop_db"),
		"STRIPE_KEY":           "sk_test_123",
		"LOG_LEVEL":            "info",
	} {
		if got := envValue(api.cmd.Env, name); got != value {
			t.Errorf("shop-api's %s = %q, want %q", name, got, value)
		}
	}
	lines := f.runner.lines(f.req.Dir)
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "/bin/go build -o DIR/bin/orders") }) {
		t.Errorf("Orders was not built with go:\n%s", strings.Join(lines, "\n"))
	}
	for _, want := range []string{
		"build shop-api: cargo build --release --locked in server/rust-stack/shop-api",
		fmt.Sprintf("[shop-api] listening on %d\n", f.apiPort),
		"shop-api is ready at " + local.ServerURL(f.apiPort),
	} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, f.out)
		}
	}

	if err := f.rollout(t, "shop-api.process"); err != nil {
		t.Fatal(err)
	}
	if !api.stopped {
		t.Error("applying shop-api's wave again did not restart it")
	}
	count := 0
	for _, cmd := range f.runner.commands {
		if cmd.Path == "/bin/cargo" && strings.Join(cmd.Args, " ") == want {
			count++
		}
	}
	if count != 2 {
		t.Errorf("cargo built shop-api %d times into %s, want twice", count, target)
	}
	f.runner.rules = []rule{{prefix: inspectPrefix, stderr: "Error: No such object: superschematic-rust-stack-dev-postgres"}}
	if err := f.prov.Destroy(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
}

// TestApplyRunsARustServerWithCraneliftCodegen verifies that opting into
// RustCodegen="cranelift" builds Rust deployables with nightly cg_clif in
// dev profile into target-cranelift, pins crypto/SIMD crates present in
// Cargo.lock back to LLVM, and never passes --release.
func TestApplyRunsARustServerWithCraneliftCodegen(t *testing.T) {
	t.Setenv("RUST_CRANELIFT_TOOLCHAIN", "")
	f := newFixtureWith(t, rustStack(), rustShop(), "Dev")
	f.prov.SetRustCodegen(local.RustCodegenCranelift)
	f.writeCrate(t, "shop-api", crate("shop-api-server"))
	lockContent := "[[package]]\nname = \"sha2\"\nversion = \"0.11.1\"\n\n[[package]]\nname = \"ring\"\nversion = \"0.17.14\"\n"
	if err := os.WriteFile(filepath.Join(f.req.OutputRoot, "Cargo.lock"), []byte(lockContent), 0o644); err != nil {
		t.Fatal(err)
	}
	f.runner.rules = []rule{
		{prefix: inspectPrefix, stderr: "Error response from daemon: No such container: superschematic-rust-stack-dev-postgres"},
		{prefix: migrateStatus, stderr: "superschematic-migrate: service shop-db has no applied model"},
	}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}
	module := filepath.Join(f.req.OutputRoot, local.ModulePath(f.env.Stack, "shop-api"))
	target, err := filepath.Abs(filepath.Join(f.req.Dir, local.RustCraneliftTargetDir))
	if err != nil {
		t.Fatal(err)
	}
	var cargo []local.Command
	for _, cmd := range f.runner.commands {
		if cmd.Path == "/bin/cargo" {
			cargo = append(cargo, cmd)
		}
	}
	if len(cargo) != 1 || cargo[0].Dir != module {
		t.Fatalf("cargo ran %+v, want once in %s", cargo, module)
	}
	gotArgs := strings.Join(cargo[0].Args, " ")
	wantArgs := strings.Join([]string{
		"+" + local.DefaultRustCraneliftNightly,
		"build", "--locked", "--quiet",
		"--target-dir", target,
		"-Zcodegen-backend",
		"--config", `profile.dev.package.ring.codegen-backend="llvm"`,
		"--config", `profile.dev.package.sha2.codegen-backend="llvm"`,
	}, " ")
	if gotArgs != wantArgs {
		t.Fatalf("cargo args =\n  %s\nwant:\n  %s", gotArgs, wantArgs)
	}
	if strings.Contains(gotArgs, "--release") {
		t.Fatalf("cranelift dev build must never pass --release: %s", gotArgs)
	}
	if got := envValue(cargo[0].Env, "CARGO_PROFILE_DEV_CODEGEN_BACKEND"); got != "cranelift" {
		t.Errorf("CARGO_PROFILE_DEV_CODEGEN_BACKEND = %q, want cranelift", got)
	}
	if got := envValue(cargo[0].Env, "CARGO_PROFILE_DEV_DEBUG"); got != "0" {
		t.Errorf("CARGO_PROFILE_DEV_DEBUG = %q, want 0", got)
	}
	var api *fakeProcess
	for _, p := range f.runner.started {
		if strings.HasSuffix(p.cmd.Path, "shop-api-server") {
			api = p
		}
	}
	if binary := filepath.Join(target, "debug", "shop-api-server"); api == nil || api.cmd.Path != binary {
		t.Fatalf("shop-api started as %+v, want %s", api, binary)
	}
	wantLog := fmt.Sprintf("build shop-api: cargo +%s build --locked (cranelift) in server/rust-stack/shop-api", local.DefaultRustCraneliftNightly)
	if !strings.Contains(f.out.String(), wantLog) {
		t.Errorf("output lacks %q:\n%s", wantLog, f.out)
	}
	f.runner.rules = []rule{{prefix: inspectPrefix, stderr: "Error: No such object: superschematic-rust-stack-dev-postgres"}}
	if err := f.prov.Destroy(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRustCodegen(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "", want: local.RustCodegenLLVM},
		{in: "llvm", want: local.RustCodegenLLVM},
		{in: "LLVM", want: local.RustCodegenLLVM},
		{in: "cranelift", want: local.RustCodegenCranelift},
		{in: "  Cranelift ", want: local.RustCodegenCranelift},
		{in: "gcc", wantErr: true},
	} {
		got, err := local.ValidateRustCodegen(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateRustCodegen(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("ValidateRustCodegen(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestApplyRefusesARustServerItCannotRun: without cargo on PATH, without a
// crate, with a build that fails, or with a crate whose binary cargo would
// not name alone, shop-api's wave fails and says why. A failed build's
// diagnostics are in the error.
func TestApplyRefusesARustServerItCannotRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		services []stack.Service
		setup    func(t *testing.T, f *fixture)
		want     string
	}{
		{
			name:  "no cargo",
			setup: func(t *testing.T, f *fixture) { f.runner.missing = []string{"cargo"} },
			want:  "cargo is not on PATH; the local target builds each Rust server, job and worker with cargo build",
		},
		{
			name:  "no crate",
			setup: func(t *testing.T, f *fixture) {},
			want:  "local: server shop-api: no Cargo.toml in ",
		},
		{
			name: "a build that fails",
			setup: func(t *testing.T, f *fixture) {
				f.writeCrate(t, "shop-api", crate("shop-api"))
				f.runner.rules = []rule{{prefix: "/bin/cargo build", stderr: "error[E0425]: cannot find value `pool` in this scope"}}
			},
			want: "local: build server shop-api: /bin/cargo build --release --locked --quiet --target-dir ",
		},
		{
			name: "two binaries",
			setup: func(t *testing.T, f *fixture) {
				f.writeCrate(t, "shop-api", crate("shop-api")+"\n[[bin]]\nname = \"a\"\npath = \"src/a.rs\"\n\n[[bin]]\nname = \"b\"\npath = \"src/b.rs\"\n")
			},
			want: "declares 2 binaries; a server's crate builds one",
		},
		{
			name: "a binary name cargo refuses",
			setup: func(t *testing.T, f *fixture) {
				f.writeCrate(t, "shop-api", crate("shop-api")+"\n[[bin]]\nname = \"api/../x\"\n")
			},
			want: `names no binary cargo builds: its [package] name, or its one [[bin]]'s, is "api/../x"`,
		},
		{
			name:     "two servers naming one binary",
			services: stacktest.InRust(stacktest.WithoutBuckets(stacktest.WithoutWorkers(stacktest.WithoutJobs(stacktest.AcmeShop()))), "shop-api", "shop-orders"),
			setup: func(t *testing.T, f *fixture) {
				f.writeCrate(t, "shop-api", crate("server"))
				f.writeCrate(t, "Orders", crate("server"))
			},
			want: "local: servers shop-api and Orders both build a binary named server into one Cargo target directory, target; name each crate's binary after its deployable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			services := tc.services
			if services == nil {
				services = rustShop()
			}
			f := newFixtureWith(t, rustStack(), services, "Dev")
			f.keys(t)
			tc.setup(t, f)
			err := f.rollout(t, "shop-api.process")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want an error containing %q", err, tc.want)
			}
			if tc.name == "a build that fails" && !strings.Contains(err.Error(), "error[E0425]: cannot find value `pool` in this scope") {
				t.Errorf("the error lacks the build's diagnostics: %v", err)
			}
			for _, p := range f.runner.started {
				if strings.Contains(p.cmd.Path, local.RustTargetDir) {
					t.Errorf("a Rust server started: %s", p.cmd.Path)
				}
			}
			_ = f.prov.Destroy(context.Background(), f.req)
		})
	}
}

// TestApplyAgain applies Dev to a machine where the containers run, the
// database holds the model already and the emulator keeps the bucket:
// nothing is created, and the migration is up to date.
func TestApplyAgain(t *testing.T) {
	f := newFixture(t, "Dev")
	model, err := ledgerModel(t, "shop-db").CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	f.runner.rules = append(f.runningContainers("postgres:16-alpine"),
		rule{prefix: "/bin/docker exec " + f.pgName + " psql", out: "1\n"},
		rule{prefix: migrateStatus, out: string(model) + "\n"},
		rule{prefix: planStatus, out: "{}\n"},
	)
	f.runner.buckets = []string{"shop-media"}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}
	for _, line := range f.runner.lines(f.req.Dir) {
		for _, refused := range []string{"docker run", "docker start", "createdb", "migrate apply"} {
			if strings.Contains(line, refused) {
				t.Errorf("ran %s", line)
			}
		}
	}
	if !strings.Contains(f.out.String(), "migrate shop-db: up to date") || !strings.Contains(f.out.String(), "bucket shop-media exists") {
		t.Errorf("output lacks the up-to-date migration or the bucket kept:\n%s", f.out)
	}
	if len(f.runner.posts) > 0 {
		t.Errorf("created %v, which the emulator keeps", f.runner.posts)
	}

	// Applying a wave again restarts its server.
	rollout := f.env.DeployOrder[2]
	if err := f.prov.Apply(context.Background(), f.req, *rollout); err != nil {
		t.Fatal(err)
	}
	if len(f.runner.started) != 4 || !f.runner.started[0].stopped {
		t.Errorf("applying wave 1 again did not restart shop-api")
	}
	if err := f.prov.Purge(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
	lines := f.runner.lines(f.req.Dir)
	if got, want := strings.Join(lines[len(lines)-3:], "\n"), "/bin/docker rm --force --volumes "+f.pgName+"\n"+
		inspectOf(f.stName)+"\n"+
		"/bin/docker rm --force --volumes "+f.stName; got != want {
		t.Errorf("Purge ran\n%s\nwant\n%s", got, want)
	}
}

// TestContainersOfNoCheckout: where an older superschematic left the
// environment's containers under the names of no checkout, applying it
// runs the checkout's own and says how to remove each old one, running or
// not; a container of another checkout gets no word. Purge removes the
// checkout's containers alone (D30, amended).
func TestContainersOfNoCheckout(t *testing.T) {
	f := newFixture(t, "Dev")
	model, err := ledgerModel(t, "shop-db").CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	others := strings.Join([]string{
		"superschematic-shop-stack-dev-postgres|exited|",
		"superschematic-shop-stack-dev-storage|running|",
		"superschematic-shop-stack-dev-abcdef-postgres|running|abcdef",
		f.pgName + "|running|" + f.checkout,
		f.stName + "|running|" + f.checkout,
	}, "\n") + "\n"
	f.runner.rules = append(f.runningContainers("postgres:16-alpine"),
		rule{prefix: f.listContainers(), out: others},
		rule{prefix: "/bin/docker exec " + f.pgName + " psql", out: "1\n"},
		rule{prefix: migrateStatus, out: string(model) + "\n"},
		rule{prefix: planStatus, out: "{}\n"},
	)
	f.runner.buckets = []string{"shop-media"}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}
	out := f.out.String()
	for _, want := range []string{
		"container superschematic-shop-stack-dev-postgres of stack shop-stack environment Dev names no checkout: an older superschematic created it, and this checkout runs its own containers instead; docker rm --force --volumes superschematic-shop-stack-dev-postgres removes the old one and its data",
		"container superschematic-shop-stack-dev-storage of stack shop-stack environment Dev names no checkout: an older superschematic created it, and it still runs, maybe for another checkout's stack dev; this checkout runs its own containers, and once nothing uses the old one, docker rm --force --volumes superschematic-shop-stack-dev-storage removes it and its data",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, name := range []string{"superschematic-shop-stack-dev-abcdef-postgres", f.pgName + " of stack", f.stName + " of stack"} {
		if strings.Contains(out, "container "+name) {
			t.Errorf("output names %s, a checkout's container:\n%s", name, out)
		}
	}

	if err := f.prov.Purge(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
	var removed []string
	for _, line := range f.runner.lines(f.req.Dir) {
		if name, ok := strings.CutPrefix(line, "/bin/docker rm --force --volumes "); ok {
			removed = append(removed, name)
		}
	}
	if want := []string{f.pgName, f.stName}; !slices.Equal(removed, want) {
		t.Errorf("Purge removed %v, want the checkout's containers alone, %v", removed, want)
	}
}

// TestPlan: on a machine with nothing, Plan creates the containers, the
// database and the bucket, migrates, and starts each server.
func TestPlan(t *testing.T) {
	f := newFixture(t, "Dev")
	f.runner.rules = []rule{{prefix: inspectPrefix, stderr: "Error: No such object: " + f.pgName}}
	changes, err := f.prov.Plan(context.Background(), f.req)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range changes {
		got = append(got, c.Action+" "+c.Resource)
	}
	want := []string{
		"create postgres.container",
		"create storage.container",
		"create shop-db.database.shop-db",
		"migrate shop-db.database.shop-db",
		"create shop-media.bucket",
		"create Orders.calls.shop-api.key.a",
		"create Orders.calls.shop-api.key.b",
		"create shop-orders-fulfil-orders.calls.shop-api.key.a",
		"create shop-orders-fulfil-orders.calls.shop-api.key.b",
		"create shop-orders-ship-orders.calls.shop-api.key.a",
		"create shop-orders-ship-orders.calls.shop-api.key.b",
		"start shop-api.process",
		"start Orders.process",
		"start shop-orders-fulfil-orders.process",
		"build shop-orders-ship-orders.job",
	}
	if !slices.Equal(got, want) {
		t.Errorf("plan = %v, want %v", got, want)
	}
}

// TestApplyRefusals: what stops an apply, with the reason.
func TestApplyRefusals(t *testing.T) {
	steps := func(f *fixture, kinds ...ir.DeployStepKind) error {
		for _, step := range f.env.DeployOrder {
			if slices.Contains(kinds, step.Step) {
				if err := f.prov.Apply(context.Background(), f.req, *step); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *fixture)
		kinds []ir.DeployStepKind
		want  string
		// wantf, when set, gives want from the fixture.
		wantf func(f *fixture) string
	}{
		{
			name:  "no rendered program",
			setup: func(t *testing.T, f *fixture) { f.req.Dir = t.TempDir() },
			kinds: []ir.DeployStepKind{ir.StepInfrastructure},
			want:  "render environment Dev first",
		},
		{
			name: "a program of another environment",
			setup: func(t *testing.T, f *fixture) {
				f.env.Deployable("shop-api").Bindings[0].Value = "debug"
				f.env.Resources.Resource("shop-api.process").Properties["env"].([]any)[0].(map[string]any)["value"] = "debug"
			},
			kinds: []ir.DeployStepKind{ir.StepRollout},
			want:  "is not the program of environment Dev as it resolves now; render it again",
		},
		{
			name: "a container of another image",
			setup: func(t *testing.T, f *fixture) {
				f.runner.rules = []rule{{prefix: inspectPrefix, out: fmt.Sprintf(`true|postgres:15|{"5432/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}`, f.pgPort)}}
			},
			kinds: []ir.DeployStepKind{ir.StepInfrastructure},
			want:  "exists, but it runs postgres:15, not postgres:16-alpine",
		},
		{
			name:  "no docker",
			setup: func(t *testing.T, f *fixture) { f.runner.missing = []string{"docker"} },
			kinds: []ir.DeployStepKind{ir.StepInfrastructure},
			want:  "docker is not on PATH",
		},
		{
			name: "no migration runner",
			setup: func(t *testing.T, f *fixture) {
				t.Setenv(local.MigrateEnv, "")
				f.runner.missing = []string{local.MigrateBinary}
			},
			kinds: []ir.DeployStepKind{ir.StepMigrate},
			want:  "superschematic-migrate is not on PATH, and SUPERSCHEMATIC_MIGRATE names no runner",
		},
		{
			name: "no model",
			setup: func(t *testing.T, f *fixture) {
				if err := os.Remove(filepath.Join(f.req.Dir, local.ModelsDir, "shop-db.json")); err != nil {
					t.Fatal(err)
				}
			},
			kinds: []ir.DeployStepKind{ir.StepMigrate},
			want:  "migrate shop-db: no model to migrate to",
		},
		{
			name: "a missing secret",
			setup: func(t *testing.T, f *fixture) {
				dir, _ := strings.CutPrefix(f.req.Backend.URL, "file://")
				if err := os.Remove(filepath.Join(dir, local.SecretsFile)); err != nil {
					t.Fatal(err)
				}
			},
			kinds: []ir.DeployStepKind{ir.StepRollout},
			want:  "has no value for secret PaymentsSecrets.STRIPE_KEY: set each in",
		},
		{
			name: "no entrypoint module",
			setup: func(t *testing.T, f *fixture) {
				if err := os.RemoveAll(filepath.Join(f.req.OutputRoot, "server")); err != nil {
					t.Fatal(err)
				}
			},
			kinds: []ir.DeployStepKind{ir.StepRollout},
			want:  "server shop-api: no entrypoint module at",
		},
		{
			name:  "a port in use",
			setup: func(t *testing.T, f *fixture) { f.runner.inUse = append(f.runner.inUse, f.apiPort) },
			kinds: []ir.DeployStepKind{ir.StepRollout},
			wantf: func(f *fixture) string { return fmt.Sprintf("server shop-api: port %d is in use", f.apiPort) },
		},
		{
			name:  "a server that exits",
			setup: func(t *testing.T, f *fixture) { f.runner.exitOnStart = true },
			kinds: []ir.DeployStepKind{ir.StepRollout},
			want:  "server shop-api exited before it was ready: exit status 2",
		},
		{
			name:  "a server that never gets ready",
			setup: func(t *testing.T, f *fixture) { f.runner.notReady = 1 << 30 },
			kinds: []ir.DeployStepKind{ir.StepRollout},
			want:  "server shop-api is not ready at http://127.0.0.1:",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "Dev")
			if slices.Contains(tc.kinds, ir.StepRollout) {
				f.keys(t)
			}
			tc.setup(t, f)
			want := tc.want
			if tc.wantf != nil {
				want = tc.wantf(f)
			}
			err := steps(f, tc.kinds...)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v, want an error containing %q", err, want)
			}
			_ = f.prov.Destroy(context.Background(), f.req)
		})
	}
}

// TestWaitReportsAnExit: Wait returns nil once its context is done, and an
// error that names the server once a server exits.
func TestWaitReportsAnExit(t *testing.T) {
	f := newFixture(t, "Dev")
	f.keys(t)
	for _, step := range f.env.DeployOrder {
		if step.Step == ir.StepRollout {
			if err := f.prov.Apply(context.Background(), f.req, *step); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.prov.Wait(ctx, f.req); err != nil {
		t.Errorf("Wait after cancel = %v, want nil", err)
	}
	f.runner.started[1].exit(errors.New("exit status 1"))
	if err := f.prov.Wait(context.Background(), f.req); err == nil || !strings.Contains(err.Error(), "server Orders exited: exit status 1") {
		t.Errorf("Wait = %v, want Orders' exit", err)
	}
	f.runner.rules = []rule{{prefix: inspectPrefix, stderr: "Error: No such object: " + f.pgName}}
	if err := f.prov.Destroy(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
}

// TestSecretsFile: a secrets file round-trips values that need quoting,
// keeps the others when one is set, and its directory ignores itself.
func TestSecretsFile(t *testing.T) {
	root := t.TempDir()
	dir, err := local.EnsureStateDir(root, "shop-stack", "Dev")
	if err != nil {
		t.Fatal(err)
	}
	ignore, err := os.ReadFile(filepath.Join(root, local.StateRoot, ".gitignore"))
	if err != nil || !strings.Contains(string(ignore), "\n*\n") {
		t.Errorf(".gitignore = %q, %v; want one that ignores everything", ignore, err)
	}
	path := filepath.Join(dir, local.SecretsFile)
	values := map[string]string{
		"PaymentsSecrets.STRIPE_KEY": "sk_test_123",
		"Keys.PEM":                   "-----BEGIN KEY-----\nabc\n-----END KEY-----",
		"Keys.HASH":                  `a#b "c"`,
	}
	for id, value := range values {
		if err := local.WriteSecret(path, id, value); err != nil {
			t.Fatal(err)
		}
	}
	got, err := local.ReadSecrets(path)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range values {
		if got[id] != want {
			t.Errorf("%s = %q, want %q", id, got[id], want)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("secrets file mode = %v, want 0600", info.Mode().Perm())
	}
	if err := local.WriteSecret(path, "not an id", "x"); err == nil {
		t.Error("WriteSecret took a malformed ID")
	}
	if err := os.WriteFile(path, []byte("STRIPE_KEY=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := local.ReadSecrets(path); err == nil || !strings.Contains(err.Error(), ":1: want <Type>.<FIELD>=<value>") {
		t.Errorf("ReadSecrets of a bare field = %v", err)
	}
}

// checkServiceCredential checks the edge from Orders to shop-api: Orders
// signs with the private key the provisioner generated into the state
// directory, readable by its owner alone, whose public half is the key
// pair's output, and neither environment.json nor the program holds it.
// shop-api gets no key yet: its service-auth field is not defined.
func checkServiceCredential(t *testing.T, f *fixture, api, orders []string) {
	t.Helper()
	for name, want := range map[string]string{
		"SHOP_API_SERVICE_CREDENTIAL_SOURCE":   "signed-token",
		"SHOP_API_SERVICE_CREDENTIAL_ISSUER":   "Orders",
		"SHOP_API_SERVICE_CREDENTIAL_AUDIENCE": "shop-api",
	} {
		if got := envValue(orders, name); got != want {
			t.Errorf("Orders %s = %q, want %q", name, got, want)
		}
	}
	// The edge has two key slots (section 9.2): Orders holds both private
	// keys, each with the time its slot rotates, a's a period from now and
	// b's first half a period, and signs with a's, the younger; shop-api
	// accepts both public keys.
	if envValue(orders, "SHOP_API_SERVICE_CREDENTIAL_KEY") != "" {
		t.Error("Orders got one key beside its key slots")
	}
	outputs, err := f.prov.Outputs(context.Background(), f.req)
	if err != nil {
		t.Fatal(err)
	}
	stateDir, _ := strings.CutPrefix(f.req.Backend.URL, "file://")
	var privates []local.JWK
	rotates := map[string]time.Time{}
	for _, slot := range []string{"A", "B"} {
		id := "Orders.calls.shop-api.key." + strings.ToLower(slot)
		var private local.JWK
		if err := json.Unmarshal([]byte(envValue(orders, "SHOP_API_SERVICE_CREDENTIAL_SLOTS_"+slot+"_KEY")), &private); err != nil {
			t.Fatalf("Orders' key %s: %v", slot, err)
		}
		if private.D == "" || private.Kid != local.Thumbprint(private.X) {
			t.Errorf("Orders' key %s = %+v, want a private JWK whose kid is its thumbprint", slot, private)
		}
		privates = append(privates, private)
		at, err := time.Parse(time.RFC3339, envValue(orders, "SHOP_API_SERVICE_CREDENTIAL_SLOTS_"+slot+"_ROTATES"))
		if err != nil {
			t.Fatalf("Orders' key %s rotates: %v", slot, err)
		}
		rotates[slot] = at
		if got := fmt.Sprint(outputs[id]["rotates"]); got != local.FormatRotates(at) {
			t.Errorf("%s's rotates output = %s, want %s", id, got, local.FormatRotates(at))
		}
		for _, kv := range api {
			if strings.Contains(kv, private.D) {
				t.Errorf("shop-api got %s", kv)
			}
		}
		info, err := os.Stat(filepath.Join(stateDir, local.KeysDir, id+".jwk"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("key file mode = %v, want one readable by its owner alone", info.Mode().Perm())
		}

		var public local.JWK
		if err := json.Unmarshal([]byte(fmt.Sprint(outputs[id]["publicJwk"])), &public); err != nil {
			t.Fatalf("publicJwk output: %v", err)
		}
		if public.D != "" || public.X != private.X || public.Kid != private.Kid {
			t.Fatalf("publicJwk output = %+v, want the public half of Orders' key %s", public, slot)
		}
		seed, err := base64.RawURLEncoding.DecodeString(private.D)
		if err != nil {
			t.Fatal(err)
		}
		x, err := base64.RawURLEncoding.DecodeString(public.X)
		if err != nil {
			t.Fatal(err)
		}
		message := []byte("header.claims")
		if !ed25519.Verify(x, message, ed25519.Sign(ed25519.NewKeyFromSeed(seed), message)) {
			t.Errorf("the public key does not verify what Orders' private key %s signs", slot)
		}
	}
	if privates[0].X == privates[1].X {
		t.Error("the two key slots hold one key")
	}
	if got := rotates["A"].Sub(rotates["B"]); got != 90*24*time.Hour {
		t.Errorf("a rotates %v after b, want 90 days: the slots rotate half a period apart", got)
	}

	program, err := os.ReadFile(filepath.Join(f.req.Dir, local.ProgramFile))
	if err != nil {
		t.Fatal(err)
	}
	environment, err := stack.Marshal(f.env)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{local.ProgramFile: program, "environment.json": environment} {
		for _, private := range privates {
			if bytes.Contains(data, []byte(private.D)) {
				t.Errorf("%s holds a private key", name)
			}
		}
	}
}

// TestApplyLinksHTTPRuntimeIntoExternalPathProvider (#807): when a TypeScript
// API lists a runtime provider by a path outside the project whose package.json
// does not declare @superschematic/http-runtime, stack dev's InstallWorkspace
// links the workspace's installed runtime into the provider's node_modules
// after bun install so Bun resolves @superschematic/http-runtime/providers to
// the same runtime module instance the server runs.
func TestApplyLinksHTTPRuntimeIntoExternalPathProvider(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skipf("bun is not available: %v", err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Self-contained HTTP runtime package in a sibling directory, overridden
	// in the workspace root as a local checkout is, so bun install runs offline.
	runtimeCheckout := filepath.Join(root, "runtime-checkout")
	if err := os.MkdirAll(runtimeCheckout, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(runtimeCheckout, "package.json"), `{
  "name": "@superschematic/http-runtime",
  "version": "0.0.0",
  "type": "module",
  "exports": {
    ".": "./index.js",
    "./providers": "./providers.js"
  }
}
`)
	writeFile(filepath.Join(runtimeCheckout, "index.js"), "export const runtimeSeal = Symbol('http-runtime');\n")
	writeFile(filepath.Join(runtimeCheckout, "providers.js"), `import { runtimeSeal } from './index.js';
export { runtimeSeal };
export function defineProvider(def) { return def; }
`)

	// Path provider outside the project whose package.json omits
	// @superschematic/http-runtime, matching examples/runtime-providers/providers/text-preview.
	providerDir := filepath.Join(root, "external-providers", "text-preview")
	writeFile(filepath.Join(providerDir, "package.json"), `{
  "name": "@example-providers/text-preview",
  "version": "0.0.0",
  "private": true,
  "type": "module",
  "main": "./src/index.ts",
  "superschematic": {
    "provider": {
      "name": "text-preview",
      "implements": "files"
    }
  }
}
`)
	writeFile(filepath.Join(providerDir, "src", "index.ts"), `import { defineProvider, runtimeSeal } from '@superschematic/http-runtime/providers';

export default defineProvider({
  name: 'text-preview',
  implements: 'files',
  seal: runtimeSeal,
});
`)

	// Place a stale broken symlink in the provider's node_modules to verify
	// InstallWorkspace replaces it cleanly.
	staleLink := filepath.Join(providerDir, "node_modules", "@superschematic", "http-runtime")
	if err := os.MkdirAll(filepath.Dir(staleLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "stale-nonexistent-runtime"), staleLink); err != nil {
		t.Fatal(err)
	}

	// Project workspace under root/project/schemas/dist.
	stackName := fmt.Sprintf("local-path-provider-%d", os.Getpid())
	port := freePort(t)
	apiRef := ir.ServiceRef{Name: "notes-api", Kind: ir.SchemaKindAPI}
	services := []stack.Service{{
		Name:       "notes-api",
		Kind:       ir.SchemaKindAPI,
		Language:   registry.APILanguageTypeScript,
		Operations: []stack.Operation{{Name: "Notes.getHealth"}},
	}}
	st := &ir.Stack{
		Name:   stackName,
		Deploy: []ir.ServiceRef{apiRef},
		Environments: []*ir.Environment{{
			Name:     "Dev",
			Target:   local.Target,
			Settings: []*ir.DeployableSettings{{Of: ir.DeployableRef{Service: &apiRef}, Values: map[string]any{"port": float64(port)}}},
		}},
	}
	reg, err := generator.Assemble(registry.DefaultNaming())
	if err != nil {
		t.Fatal(err)
	}
	env, err := stack.Resolve(reg, stack.Input{Stack: st, Services: services, Environment: "Dev"})
	if err != nil {
		t.Fatal(err)
	}

	projectDir := filepath.Join(root, "project")
	outputRoot := filepath.Join(projectDir, "schemas", "dist")
	apiDir := filepath.Join(outputRoot, "api", "notes-api")
	serverDir := filepath.Join(outputRoot, local.ModulePath(stackName, "notes-api"))

	relFromAPI, err := filepath.Rel(apiDir, providerDir)
	if err != nil {
		t.Fatal(err)
	}
	relProviderFromOut, err := filepath.Rel(outputRoot, providerDir)
	if err != nil {
		t.Fatal(err)
	}
	relRuntimeFromOut, err := filepath.Rel(outputRoot, runtimeCheckout)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(filepath.Join(apiDir, "package.json"), `{
  "name": "@schemas/notes-api-api",
  "version": "1.0.0",
  "private": true,
  "type": "module",
  "main": "providers.ts",
  "peerDependencies": {
    "@superschematic/http-runtime": "*"
  }
}
`)
	writeFile(filepath.Join(apiDir, "providers.ts"), fmt.Sprintf(`import { runtimeSeal } from '@superschematic/http-runtime/providers';
import textPreviewProvider from '%s';

export { runtimeSeal, textPreviewProvider };
`, filepath.ToSlash(relFromAPI)))

	writeFile(filepath.Join(serverDir, "package.json"), `{
  "name": "@schemas/notes-api-server",
  "version": "1.0.0",
  "private": true,
  "type": "module",
  "dependencies": {
    "@schemas/notes-api-api": "workspace:*",
    "@superschematic/http-runtime": "*"
  }
}
`)
	writeFile(filepath.Join(serverDir, "main.ts"), `import { runtimeSeal } from '@superschematic/http-runtime/providers';
import { textPreviewProvider } from '@schemas/notes-api-api';

const port = Number(process.env.PORT);
const server = Bun.serve({
  hostname: '127.0.0.1',
  port,
  fetch(req) {
    const url = new URL(req.url);
    if (url.pathname === '/readyz') return new Response('ok');
    if (url.pathname === '/provider') {
      return Response.json({
        name: textPreviewProvider.name,
        sameRuntime: textPreviewProvider.seal === runtimeSeal,
      });
    }
    return new Response('not found', { status: 404 });
  },
});
process.on('SIGTERM', () => {
  server.stop(true);
  process.exit(0);
});
`)

	writeFile(filepath.Join(outputRoot, "package.json"), fmt.Sprintf(`{
  "name": "@schemas/workspace",
  "private": true,
  "workspaces": [
    "api/*",
    "server/*/*",
    %q
  ],
  "overrides": {
    "@superschematic/http-runtime": %q
  }
}
`, filepath.ToSlash(relProviderFromOut), "file:"+filepath.ToSlash(relRuntimeFromOut)))

	stateDir, err := local.EnsureStateDir(filepath.Join(projectDir, "schemas"), stackName, "Dev")
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	prov := &local.Provisioner{Out: out, ReadyTimeout: time.Minute}
	dir := filepath.Join(root, "program")
	req := registry.ProvisionRequest{Environment: env, Dir: dir, OutputRoot: outputRoot, Backend: local.StateBackend(stateDir)}
	t.Cleanup(func() {
		_ = prov.Destroy(context.Background(), req)
		if t.Failed() || testing.Verbose() {
			t.Logf("provisioner output:\n%s", out)
		}
	})
	if err := prov.Render(env, dir); err != nil {
		t.Fatal(err)
	}
	for _, step := range env.DeployOrder {
		if err := prov.Apply(context.Background(), req, *step); err != nil {
			t.Fatalf("Apply: %v\n%s", err, out)
		}
	}

	// Verify the provider's node_modules link points to the workspace's installed copy.
	serverRuntime, err := filepath.EvalSymlinks(filepath.Join(serverDir, "node_modules", "@superschematic", "http-runtime"))
	if err != nil {
		t.Fatalf("EvalSymlinks server runtime: %v", err)
	}
	providerRuntime, err := filepath.EvalSymlinks(staleLink)
	if err != nil {
		t.Fatalf("EvalSymlinks provider runtime: %v", err)
	}
	if providerRuntime != serverRuntime {
		t.Errorf("provider runtime resolved to %s, want workspace copy %s", providerRuntime, serverRuntime)
	}

	resp, err := http.Get(local.ServerURL(port) + "/provider")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Name        string `json:"name"`
		SameRuntime bool   `json:"sameRuntime"`
	}
	err = json.NewDecoder(resp.Body).Decode(&got)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "text-preview" || !got.SameRuntime {
		t.Errorf("server answered %+v, want {Name:text-preview SameRuntime:true}", got)
	}
}
