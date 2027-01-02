package pulumi

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// recordingCLI runs the Automation API against a sequence of local snapshots.
// Each export can return a different deployment, including post-import state
// the caller could not reconstruct from the file it passed to import.
type recordingCLI struct {
	noCLI
	resources               []string
	calls, imports, updates []string
}

func (c *recordingCLI) Run(_ context.Context, _ string, _ io.Reader, _, _ []io.Writer, _ []string, args ...string) (string, string, int, error) {
	op := args[0]
	if op == "stack" || op == "config" {
		op = args[1]
	}
	switch op {
	case "output":
		return `{"grant.id":"applied","worker.id":""}`, "", 0, nil
	case "history":
		return "[]", "", 0, nil
	}
	c.calls = append(c.calls, op)
	switch op {
	case "export":
		if len(c.resources) == 0 {
			return "", "", 1, fmt.Errorf("unexpected export")
		}
		resources := c.resources[0]
		c.resources = c.resources[1:]
		return `{"version":3,"deployment":{"resources":[` + resources + `]}}`, "", 0, nil
	case "import":
		file := args[slices.Index(args, "--file")+1]
		data, err := os.ReadFile(file)
		if err != nil {
			return "", "", 1, err
		}
		c.imports = append(c.imports, string(data))
	case "up":
		c.updates = append(c.updates, strings.Join(args, " "))
	case "refresh", "select", "set-all":
	default:
		return "", "", 1, fmt.Errorf("unexpected command %v", args)
	}
	return "", "", 0, nil
}

func recordedDeployment(t *testing.T, cmd *recordingCLI) (*Provisioner, registry.ProvisionRequest) {
	t.Helper()
	p := &Provisioner{cmd: cmd, ProviderVersions: map[string]string{"gcp": "6.25.0"}}
	grant := memberNode("grant", "app", true)
	grant.Expires = true
	env := &ir.ResolvedEnvironment{
		Stack: "Shop", Environment: "Staging", Parameters: []string{"pr"},
		Resources:   &ir.ResourceGraph{Resources: []*ir.Resource{grant, memberNode("worker", "other", false)}},
		DeployOrder: []*ir.DeployStep{{Step: ir.StepInfrastructure, Resources: []string{"grant"}}, {Step: ir.StepExposure, Resources: []string{"worker"}}},
	}
	dir := t.TempDir()
	if err := p.Render(env, dir); err != nil {
		t.Fatal(err)
	}
	return p, registry.ProvisionRequest{Environment: env, Dir: dir, Parameters: map[string]string{"pr": "1"},
		Backend: registry.StateBackend{URL: "file://" + t.TempDir(), SecretsProvider: PassphraseProvider, Env: map[string]string{"TOKEN": "first"}}}
}

func TestOneWorkspacePerDeployment(t *testing.T) {
	ctx := t.Context()
	cmd := &recordingCLI{resources: []string{"", "", "", "", ""}}
	p, req := recordedDeployment(t, cmd)
	scoped := p.ForDeploy()
	if err := scoped.Apply(ctx, req, ir.DeployStep{}); err != nil || len(cmd.calls) != 0 {
		t.Fatalf("empty step opened a workspace: %v (%v)", cmd.calls, err)
	}
	first, second := *req.Environment.DeployOrder[0], *req.Environment.DeployOrder[1]
	if err := scoped.Apply(ctx, req, first); err != nil {
		t.Fatal(err)
	}
	out, err := scoped.Outputs(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, pending := out["worker"]; pending || out["grant"]["id"] != "applied" {
		t.Fatalf("outputs after infrastructure: %v", out)
	}
	if err := scoped.Apply(ctx, req, second); err != nil {
		t.Fatal(err)
	}
	// The first step checks hand-over, expiry, provider migration and
	// dependent orphans. The second needs a new snapshot after up.
	if got := strings.Join(cmd.calls, " "); got != "select set-all export up export up" {
		t.Fatalf("commands for two steps: %s", got)
	}
	// A fresh deploy always opens its own workspace. So does a request
	// whose backend credentials changed in place.
	other := p.ForDeploy()
	if err := other.Apply(ctx, req, first); err != nil {
		t.Fatal(err)
	}
	req.Backend.Env["TOKEN"] = "second"
	if err := other.Apply(ctx, req, first); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cmd.calls[6:], " "); got != "select set-all export up select set-all export up" {
		t.Fatalf("commands after new deploy and credentials: %s", got)
	}
	if err := os.WriteFile(filepath.Join(req.Dir, ProgramFile), []byte("name: replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := other.Apply(ctx, req, second); err == nil || !strings.Contains(err.Error(), "is not the program") {
		t.Fatalf("stale program accepted: %v", err)
	}
	if len(cmd.updates) != 4 {
		t.Fatal("stale program reached up")
	}
}

func TestApplyReexportsAfterEachStateChange(t *testing.T) {
	const pending = "urn:pulumi:staging::shop::gcp:example:Resource::pending"
	cmd := &recordingCLI{resources: []string{
		memberState("old", "app", ""),
		memberState("grant", "app", ""),
		`{"urn":"urn:pulumi:staging::shop::pulumi:providers:gcp::default_6_22_0","type":"pulumi:providers:gcp","id":"old-id","inputs":{"version":"6.22.0"}}`,
		`{"urn":"` + pending + `","type":"gcp:example:Resource","delete":true}`,
	}}
	p, req := recordedDeployment(t, cmd)
	if err := p.Apply(t.Context(), req, *req.Environment.DeployOrder[0]); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cmd.calls, " "); got != "select set-all export import export refresh export import export up" {
		t.Fatalf("commands: %s", got)
	}
	if len(cmd.imports) != 2 || !strings.Contains(cmd.imports[0], "::grant") || !strings.Contains(cmd.imports[1], "default_6_25_0") {
		t.Fatalf("imports: %v", cmd.imports)
	}
	if !strings.Contains(cmd.updates[0], pending) {
		t.Fatalf("targets missed the post-import pending delete: %v", cmd.updates)
	}
}
