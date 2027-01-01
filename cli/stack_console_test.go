package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// statusProvisioner is a provisioner that reads a DB service's migration
// status and its rows, runs a queue document and a job, and lists a job's
// runs, as the local one does, and records the request it was given.
type statusProvisioner struct {
	registry.Provisioner
	mu      sync.Mutex
	req     registry.ProvisionRequest
	service string
	asked   []string
}

func (p *statusProvisioner) record(req registry.ProvisionRequest, service, what string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.req, p.service = req, service
	p.asked = append(p.asked, what)
}

func (p *statusProvisioner) MigrationStatus(_ context.Context, req registry.ProvisionRequest, service string) ([]byte, error) {
	p.record(req, service, "status")
	return []byte(`{"version":1,"service":"` + service + `","recorded":false}`), nil
}

func (p *statusProvisioner) Read(_ context.Context, req registry.ProvisionRequest, service string, _ []byte) ([]byte, error) {
	p.record(req, service, "read")
	return []byte(`{"version":1,"service":"` + service + `","rows":[]}`), nil
}

func (p *statusProvisioner) Queue(_ context.Context, req registry.ProvisionRequest, service string, _ []byte) ([]byte, error) {
	p.record(req, service, "queue")
	return nil, errors.New("no queue here")
}

func (p *statusProvisioner) RunJobFor(_ context.Context, req registry.ProvisionRequest, job, asker string) error {
	p.record(req, job, "run "+asker)
	return nil
}

func (p *statusProvisioner) JobRuns(_ registry.ProvisionRequest, job string) []local.JobRun {
	return []local.JobRun{{Job: job, Trigger: local.JobTriggerSchedule, Outcome: local.JobSucceeded, StartedAt: "2026-12-07T10:00:00Z", Tries: 1}}
}

func (p *statusProvisioner) askedFor() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...)
}

// TestServeConsole serves the console, its pages and their API, on
// loopback at the port given, over the environment stack dev runs: it
// reads each database's migration status through the provisioner with
// stack dev's request, lists a job's runs and runs it as the console,
// serves the output stack dev printed, and stops when told.
func TestServeConsole(t *testing.T) {
	env := &ir.ResolvedEnvironment{
		Version: ir.ResolvedEnvironmentVersion, Stack: "shop-stack", Environment: "Dev", Target: local.Target,
		Deployables: []*ir.ResolvedDeployable{{Name: "shop-orders-ship-orders", Kind: ir.DeployableJob, Platform: "local.job",
			Job: &ir.ResolvedJob{API: "shop-orders", Name: "ShipOrders", TimeZone: "UTC", TimeoutSeconds: 60}}},
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	prov := &statusProvisioner{}
	req := registry.ProvisionRequest{Environment: env, Dir: "program"}
	var out bytes.Buffer
	output := console.NewOutputLog(0)
	served, err := serveConsole(context.Background(), output.Tee(&out), port, env, nil, consoleLive{prov: prov, req: req}, output)
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	if !strings.Contains(out.String(), "Console: "+base+"/ (its API under /api/; it retries and drops a queue's dead messages and runs a job)") {
		t.Errorf("stack dev printed %q", out.String())
	}
	resp, err := http.Get(base + "/api/jobs")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var jobs []console.Job
	if err := json.Unmarshal(body, &jobs); err != nil || resp.StatusCode != http.StatusOK || len(jobs) != 1 || jobs[0].Job != "ShipOrders" {
		t.Fatalf("GET /api/jobs: %d %s (%v)", resp.StatusCode, body, err)
	}
	live := consoleLive{prov: prov, req: req}
	if _, err := live.MigrationStatus(context.Background(), "shop-db"); err != nil || prov.service != "shop-db" || prov.req.Dir != "program" {
		t.Errorf("the console read %s with %+v: %v", prov.service, prov.req, err)
	}
	if _, err := live.Read(context.Background(), "shop-db", nil); err != nil || prov.service != "shop-db" {
		t.Errorf("the console read rows of %s: %v", prov.service, err)
	}
	if _, err := live.Queue(context.Background(), "shop-db", nil); err == nil || err.Error() != "no queue here" {
		t.Errorf("the console's queue operation: %v", err)
	}

	for path, want := range map[string]string{
		"/":                                      "<title>superschematic console</title>",
		"/api/jobs/shop-orders-ship-orders/runs": `"outcome": "succeeded"`,
		"/api/processes":                         `"process": "stack dev"`,
		"/api/processes/stack%20dev/output":      "Console: " + base,
	} {
		code, body := httpGet(t, base+path)
		if code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("GET %s: %d %s; want %q", path, code, body, want)
		}
	}
	run, err := http.NewRequest(http.MethodPost, base+"/api/jobs/shop-orders-ship-orders/run", nil)
	if err != nil {
		t.Fatal(err)
	}
	run.Header.Set(console.WriteHeader, console.WriteHeaderValue)
	resp, err = http.DefaultClient.Do(run)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("POST run: %d", resp.StatusCode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(prov.askedFor(), "run the console") {
		if time.Now().After(deadline) {
			t.Fatalf("the job did not run as the console: %v", prov.askedFor())
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := serveConsole(context.Background(), io.Discard, port, env, nil, consoleLive{prov: prov, req: req}, nil); err == nil || !strings.Contains(err.Error(), "listen on 127.0.0.1:"+strconv.Itoa(port)) {
		t.Errorf("a second console on the port: %v", err)
	}
	// stack dev runs on without a console that cannot start, and says so.
	var notServed bytes.Buffer
	startConsole(context.Background(), &notServed, port, env, nil, consoleLive{prov: prov, req: req}, nil)()
	if got := notServed.String(); !strings.Contains(got, "Console: not served (listen on 127.0.0.1:"+strconv.Itoa(port)) || !strings.Contains(got, "the environment runs without it") {
		t.Errorf("a console that cannot start printed %q", got)
	}
	served.stop()
	if _, err := http.Get(base + "/api/jobs"); err == nil {
		t.Error("the console answered after it stopped")
	}
}

// httpGet reads url and returns the answer's code and body.
func httpGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// TestConsolePortFollowsTheCheckout: without --console-port, stack dev
// serves the console on the port derived for the checkout, as its servers'
// are; --console-port names another, and 0 none.
func TestConsolePortFollowsTheCheckout(t *testing.T) {
	root := t.TempDir()
	canonical, err := stack.CanonicalSchemasRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	env := &ir.ResolvedEnvironment{Stack: "shop-stack", Environment: "Dev", Target: local.Target}
	for _, tc := range []struct {
		flags stackDevFlags
		want  int
	}{
		{stackDevFlags{}, local.ConsolePort(canonical, "shop-stack", "Dev")},
		{stackDevFlags{consolePort: 4100, consoleSet: true}, 4100},
		{stackDevFlags{consolePort: 0, consoleSet: true}, 0},
	} {
		if got, err := consolePort(&tc.flags, root, env); err != nil || got != tc.want {
			t.Errorf("consolePort(%+v) = %d, %v; want %d", tc.flags, got, err, tc.want)
		}
	}
	if local.ConsolePort(canonical, "shop-stack", "Dev") == 0 {
		t.Error("the derived port is 0, which serves no console")
	}
}

// TestStackDevRefusesAConsolePortOutOfRange refuses --console-port out of
// a port's range before it builds anything.
func TestStackDevRefusesAConsolePortOutOfRange(t *testing.T) {
	for _, port := range []string{"-1", "65536"} {
		var buf bytes.Buffer
		root := New(Config{})
		root.SetOut(&buf)
		root.SetErr(&buf)
		root.SetArgs([]string{"stack", "dev", t.TempDir(), "--console-port", port})
		err := root.Execute()
		if err == nil || err.Error() != "--console-port "+port+": name a port from 1 to 65535, or 0 to serve no console" {
			t.Errorf("--console-port %s: %v", port, err)
		}
	}
}

// fileRunner is the migration runner over a binary's SQLite files: it
// answers each run with out, and records the command lines it ran.
type fileRunner struct {
	local.Runner
	mu    sync.Mutex
	lines []string
	out   string
}

func (r *fileRunner) LookPath(name string) (string, error) { return "/bin/" + name, nil }

func (r *fileRunner) Run(_ context.Context, cmd local.Command) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, strings.Join(cmd.Args, " "))
	return []byte(r.out), nil
}

func (r *fileRunner) ran() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

// TestServeConsoleOverOneBinary serves the console over an environment
// that builds as one binary (D116), as stack dev does: it reads each
// database's migration status with the migration runner at the file the
// binary holds, keeps the binary's lines as its process's, retries and
// drops a queue's dead messages but runs no job, and says so.
func TestServeConsoleOverOneBinary(t *testing.T) {
	t.Setenv(local.MigrateEnv, "")
	env := &ir.ResolvedEnvironment{
		Version: ir.ResolvedEnvironmentVersion, Stack: "notes-stack", Environment: "Desktop", Target: "embedded",
		Deployables: []*ir.ResolvedDeployable{
			{Name: "notes-api", Kind: ir.DeployableServer, Platform: "embedded.server", Artifact: ir.ArtifactBinary,
				Services: []ir.ServiceRef{{Name: "notes-api"}}},
			{Name: "notes-db", Kind: ir.DeployableDatabase, Platform: "embedded.sqlite", Dialect: "sqlite",
				Services: []ir.ServiceRef{{Name: "notes-db"}}},
		},
	}
	hosted := map[string]console.Service{"notes-db": {Schema: &ir.Schema{}, Model: &sqlmigrate.Model{Version: 1, Dialect: sqlmigrate.SQLite, Service: "notes-db"}}}
	file := filepath.Join(t.TempDir(), "databases", "notes_db.sqlite")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &fileRunner{out: `{"version":1,"service":"notes-db","recorded":false}`}
	live := local.SQLiteFiles{Provisioner: &local.Provisioner{Runner: runner}, Environment: env, Files: map[string]string{"notes-db": file}}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	output := console.NewOutputLog(0)
	if _, err := io.WriteString(output.TeeProcess(io.Discard, console.BinaryProcess), "{\"msg\":\"worker started\"}\n"); err != nil {
		t.Fatal(err)
	}
	served, err := serveConsole(context.Background(), output.Tee(&out), port, env, hosted, live, output)
	if err != nil {
		t.Fatal(err)
	}
	defer served.stop()
	base := "http://" + listener.Addr().String()
	if !strings.Contains(out.String(), "Console: "+base+"/ (its API under /api/; it retries and drops a queue's dead messages, and runs no job)") {
		t.Errorf("stack dev printed %q", out.String())
	}
	if code, body := httpGet(t, base+"/api/databases/notes-db/migrations"); code != http.StatusOK || !strings.Contains(body, `"service": "notes-db"`) || strings.Contains(body, `"error"`) {
		t.Errorf("GET migrations: %d %s", code, body)
	}
	if got := runner.ran(); len(got) != 1 || got[0] != "status --service notes-db --json --database-url "+local.SQLiteURL(file) {
		t.Errorf("the runner ran %q", got)
	}
	for path, want := range map[string]string{
		"/api/processes":               `"process": "binary"`,
		"/api/processes/binary/output": `worker started`,
		"/api/deployables/notes-api":   `"process": "binary"`,
		"/api/environment":             `"writes": true`,
	} {
		if code, body := httpGet(t, base+path); code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("GET %s: %d %s; want %q", path, code, body, want)
		}
	}
}

// TestConsoleWrites says what the console changes, as far as what reads
// the environment runs it.
func TestConsoleWrites(t *testing.T) {
	open := &console.Environment{Writes: true}
	for _, tc := range []struct {
		env  *console.Environment
		live console.Live
		want string
	}{
		{open, consoleLive{}, "it retries and drops a queue's dead messages and runs a job"},
		{open, local.SQLiteFiles{}, "it retries and drops a queue's dead messages, and runs no job"},
		{&console.Environment{Production: true}, local.SQLiteFiles{}, "it changes nothing in a production environment"},
		{&console.Environment{}, workerdConsoleLive{}, "it changes nothing"},
	} {
		if got := consoleWrites(tc.env, tc.live); got != tc.want {
			t.Errorf("consoleWrites(%T) = %q; want %q", tc.live, got, tc.want)
		}
	}
}
