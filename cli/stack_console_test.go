package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/console"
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
	stop, err := serveConsole(context.Background(), output.Tee(&out), port, env, nil, prov, req, output)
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

	if _, err := serveConsole(context.Background(), io.Discard, port, env, nil, prov, req, nil); err == nil || !strings.Contains(err.Error(), "listen on 127.0.0.1:"+strconv.Itoa(port)) {
		t.Errorf("a second console on the port: %v", err)
	}
	// stack dev runs on without a console that cannot start, and says so.
	var notServed bytes.Buffer
	startConsole(context.Background(), &notServed, port, env, nil, prov, req, nil)()
	if got := notServed.String(); !strings.Contains(got, "Console: not served (listen on 127.0.0.1:"+strconv.Itoa(port)) || !strings.Contains(got, "the environment runs without it") {
		t.Errorf("a console that cannot start printed %q", got)
	}
	stop()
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
