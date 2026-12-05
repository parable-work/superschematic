package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
)

// statusProvisioner is a provisioner that reads a DB service's migration
// status, as the local one does, and records the request it was given.
type statusProvisioner struct {
	registry.Provisioner
	req     registry.ProvisionRequest
	service string
}

func (p *statusProvisioner) MigrationStatus(_ context.Context, req registry.ProvisionRequest, service string) ([]byte, error) {
	p.req, p.service = req, service
	return []byte(`{"version":1,"service":"` + service + `","recorded":false}`), nil
}

// TestServeConsole serves the console's API on loopback at the port
// given, over the environment stack dev runs, reads each database's
// migration status through the provisioner with stack dev's request,
// and stops when told.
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
	stop, err := serveConsole(context.Background(), &out, port, env, nil, prov, req)
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	if !strings.Contains(out.String(), "Console API: "+base+"/api/environment (read-only)") {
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
	if _, err := (consoleLive{reader: prov, req: req}).MigrationStatus(context.Background(), "shop-db"); err != nil || prov.service != "shop-db" || prov.req.Dir != "program" {
		t.Errorf("the console read %s with %+v: %v", prov.service, prov.req, err)
	}

	if _, err := serveConsole(context.Background(), io.Discard, port, env, nil, prov, req); err == nil || !strings.Contains(err.Error(), "--console-port") {
		t.Errorf("a second console on the port: %v", err)
	}
	stop()
	if _, err := http.Get(base + "/api/jobs"); err == nil {
		t.Error("the console answered after it stopped")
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
