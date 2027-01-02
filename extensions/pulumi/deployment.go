package pulumi

import (
	"context"
	"maps"

	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"github.com/parable-work/superschematic/registry"
)

// ForDeploy shares only the workspace and rendered program. No stack state
// or credentials are cached on the registered provisioner.
func (p *Provisioner) ForDeploy() registry.Provisioner {
	return &deployment{Provisioner: p}
}

var _ registry.DeployProvisioner = (*Provisioner)(nil)
var _ registry.SecretOutputReader = (*deployment)(nil)

type deployment struct {
	*Provisioner
	req    registry.ProvisionRequest
	opened *run
}

// open is lazy: a step with no resources must not create a stack. The
// deploy driver supplies a single immutable environment. Also check the
// stack identity and CLI inputs before reusing any credentials.
func (d *deployment) open(ctx context.Context, req registry.ProvisionRequest, create bool) (*run, error) {
	if d.opened != nil && d.req.Environment == req.Environment && d.req.Dir == req.Dir &&
		d.req.Backend.URL == req.Backend.URL && d.req.Backend.SecretsProvider == req.Backend.SecretsProvider &&
		maps.Equal(d.req.Parameters, req.Parameters) && maps.Equal(d.req.Env, req.Env) && maps.Equal(d.req.Backend.Env, req.Backend.Env) {
		return d.opened, d.opened.checkProgram(req.Dir)
	}
	r, err := d.Provisioner.open(ctx, req, create)
	if err != nil {
		return r, err
	}
	d.opened = r
	d.req = req
	d.req.Parameters = maps.Clone(req.Parameters)
	d.req.Env = maps.Clone(req.Env)
	d.req.Backend.Env = maps.Clone(req.Backend.Env)
	return r, nil
}

// stepRun holds the decrypted export only for the checks of one step.
// A parent stack may change independently, so its outputs have the same
// short lifetime. The next Apply always starts without either.
type stepRun struct {
	*run
	exported  *apitype.UntypedDeployment
	parentOut auto.OutputMap
}

func (s *stepRun) export(ctx context.Context) (apitype.UntypedDeployment, error) {
	if s.exported != nil {
		return *s.exported, nil
	}
	state, err := s.stack.Export(ctx)
	if err == nil {
		s.exported = &state
	}
	return state, err
}

func (s *stepRun) importState(ctx context.Context, state apitype.UntypedDeployment) error {
	// Even a refused import can leave changed state. Never infer the
	// exported contents from the deployment we attempted to import.
	s.exported = nil
	return s.stack.Import(ctx, state)
}
