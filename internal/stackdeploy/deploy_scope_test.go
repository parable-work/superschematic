package stackdeploy_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/stackdeploy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

type scopedProvisioner struct {
	registry.Provisioner
	runs []*provisionRun
}

func (*scopedProvisioner) Name() string { return "scoped" }
func (p *scopedProvisioner) Register(r *registry.Registry) error {
	return r.RegisterProvisioner(registry.ProvisionerSpec{Name: p.Name(), Extension: p.Name(), Provisioner: p})
}

func (p *scopedProvisioner) ForDeploy() registry.Provisioner {
	run := &provisionRun{Provisioner: p.Provisioner}
	p.runs = append(p.runs, run)
	return run
}

type provisionRun struct {
	registry.Provisioner
	steps, reads int
}

func (p *provisionRun) Apply(ctx context.Context, req registry.ProvisionRequest, step ir.DeployStep) error {
	p.steps++
	return p.Provisioner.Apply(ctx, req, step)
}

func (p *provisionRun) Outputs(ctx context.Context, req registry.ProvisionRequest) (map[string]map[string]any, error) {
	p.reads++
	return p.Provisioner.Outputs(ctx, req)
}

func TestDeployScopesProvisionerAcrossSteps(t *testing.T) {
	ext := &stacktest.Extension{Provisioner: &stacktest.FakeProvisioner{}, Migrations: &stacktest.FakeMigrations{ReadOutputs: true}}
	provider := &scopedProvisioner{Provisioner: ext.Provisioner}
	reg, err := generator.Assemble(registry.DefaultNaming(), ext, provider)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{reg: reg, ext: ext, log: &bytes.Buffer{}}
	env := f.env(t, "Staging")
	env.Provisioner = provider.Name()
	f.ready(t, env)
	for _, n := range []int{1, 2} {
		if _, err := stackdeploy.Deploy(t.Context(), deployOptions(f, t, env, nil, &planner{to: n}, images(n))); err != nil {
			t.Fatal(err)
		}
	}
	if len(provider.runs) != 2 {
		t.Fatalf("got %d scopes for two deploys", len(provider.runs))
	}
	for i, run := range provider.runs {
		if run.steps != 4 || run.reads != i+1 {
			t.Errorf("deploy %d used scope for %d steps and %d output reads", i+1, run.steps, run.reads)
		}
	}
}
