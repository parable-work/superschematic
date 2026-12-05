// Package stackdeploy is the cloud half of the `stack` commands
// (docs/stack-model.md, sections 7.3, 11.1 and 11.2): bootstrap, secrets
// set, plan, deploy, destroy and outputs. It is target-neutral. It maps a
// resolved environment's deploy order onto the seams its target and
// provisioner register (internal/registry): the provisioner applies each
// step's resources, the target's migration runner runs each database's
// migration between them, its secret store holds secret values and its
// state store the deploy manifest.
//
// Each step of the deploy order is one targeted update of the
// provisioner's program: infrastructure, the migrations' expand steps, the
// servers wave by wave, callees first, the contract steps, and exposure.
// Migrations run between updates, outside the resource graph, since their
// plans depend on what the manifest records and the graph is a pure
// function of the schemas (D45).
package stackdeploy

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// Options is what every operation reads.
type Options struct {
	// Registry is the assembled registry, with the environment's target
	// and provisioner.
	Registry *registry.Registry

	// Run is the environment and its parameters' values.
	Run registry.Run

	// Dir is where the provisioner's program is rendered.
	Dir string

	// Log receives progress. No secret value is ever written to it.
	Log io.Writer
}

// session is one operation's view of the run: its target and provisioner.
type session struct {
	reg    *registry.Registry
	run    registry.Run
	env    *ir.ResolvedEnvironment
	target registry.TargetSpec
	prov   registry.Provisioner
	dir    string
	log    io.Writer

	// installed is set once the operation ran the frozen install of the
	// Bun workspace that a site's or a bundle's build needs first.
	installed bool

	// guests holds, by deployable, the target that serves a deployable of
	// a guest provider (ir.GuestProvider, D63, issue #643), and guestEnvs,
	// by provider, the credentials its target's seams read, once read.
	guests    map[string]guest
	guestEnvs map[string]map[string]string
}

// guest is a guest provider of the run and the target whose seams serve
// its deployables.
type guest struct {
	provider *ir.GuestProvider
	target   registry.TargetSpec
}

// open opens a session over a run, whose parameters it checks.
func open(o Options) (*session, error) {
	if err := o.Run.Check(); err != nil {
		return nil, err
	}
	return openEnvironment(o)
}

// openEnvironment opens a session over an environment, for an operation
// that is not a run's, such as bootstrap and `secrets set`: it reads no
// parameter values.
func openEnvironment(o Options) (*session, error) {
	if o.Registry == nil {
		return nil, fmt.Errorf("stack: no registry")
	}
	env := o.Run.Environment
	if env == nil {
		return nil, fmt.Errorf("stack: no environment")
	}
	target, ok := o.Registry.Target(env.Target)
	if !ok {
		return nil, fmt.Errorf("environment %s has target %s, which this binary does not link (registered targets: %v)", env.Environment, env.Target, o.Registry.Targets())
	}
	s := &session{reg: o.Registry, run: o.Run, env: env, target: target, dir: o.Dir, log: o.Log}
	if s.log == nil {
		s.log = io.Discard
	}
	if env.Provisioner != "" {
		spec, ok := o.Registry.Provisioner(env.Provisioner)
		if !ok {
			return nil, fmt.Errorf("environment %s is applied by provisioner %s, which this binary does not link", env.Environment, env.Provisioner)
		}
		s.prov = spec.Provisioner
	}
	for _, g := range env.Guests {
		if g == nil || g.Target == "" {
			// A provider no target serves, such as a private network's
			// hosts, leans on the environment's target, whose secret
			// store holds what its deployables read.
			continue
		}
		target, ok := o.Registry.Target(g.Target)
		if !ok {
			return nil, fmt.Errorf("environment %s places %s on provider %s, whose target %s this binary does not link (registered targets: %v)", env.Environment, strings.Join(g.Deployables, ", "), g.Provider, g.Target, o.Registry.Targets())
		}
		if s.guests == nil {
			s.guests = map[string]guest{}
		}
		for _, name := range g.Deployables {
			s.guests[name] = guest{provider: g, target: target}
		}
	}
	return s, nil
}

// targetOf returns the target whose deploy seams serve deployable name:
// its guest provider's target for a deployable of a guest (D63, issue
// #643), and the environment's target otherwise.
func (s *session) targetOf(name string) registry.TargetSpec {
	if g, ok := s.guests[name]; ok {
		return g.target
	}
	return s.target
}

// guestOf returns the guest provider of deployable name, or nil for a
// deployable on the environment's target's own provider.
func (s *session) guestOf(name string) *ir.GuestProvider {
	if g, ok := s.guests[name]; ok {
		return g.provider
	}
	return nil
}

// runOf returns the run a seam of deployable name's target is called
// with: for a guest's deployable, the run with the guest provider's
// credentials in Env, read from the environment's secret store once per
// provider; for any other, the run (D63, issue #643).
func (s *session) runOf(ctx context.Context, name string) (registry.Run, error) {
	g := s.guestOf(name)
	if g == nil {
		return s.run, nil
	}
	env, ok := s.guestEnvs[g.Provider]
	if !ok {
		var creds []Credential
		for _, c := range g.Credentials {
			if c != nil {
				creds = append(creds, Credential{Secret: c.Secret, Env: c.Env, Config: c.Config, Description: c.Description})
			}
		}
		var err error
		if env, err = s.envOf(ctx, creds); err != nil {
			return registry.Run{}, err
		}
		if s.guestEnvs == nil {
			s.guestEnvs = map[string]map[string]string{}
		}
		s.guestEnvs[g.Provider] = env
	}
	run := s.run
	run.Env = maps.Clone(env)
	return run, nil
}

// requireDeploy refuses a target that does not deploy: one with no
// provisioner or no state store.
func (s *session) requireDeploy() error {
	if s.prov == nil {
		return fmt.Errorf("target %s names no provisioner, so environment %s does not deploy", s.target.Name, s.env.Environment)
	}
	if s.target.State == nil {
		return fmt.Errorf("target %s keeps no deploy state, so environment %s does not deploy", s.target.Name, s.env.Environment)
	}
	if s.dir == "" {
		return fmt.Errorf("stack: no directory to render the provisioner's program in")
	}
	return nil
}

func (s *session) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.log, format+"\n", args...)
}

// request renders env, which may be s.env with its images, sites and
// bundles pinned, places the files of place beside the program it rendered
// (placeArtifacts), and returns the provisioner's request over it: the
// target's state backend, and the environment's credentials.
func (s *session) request(ctx context.Context, env *ir.ResolvedEnvironment, place map[string]*ArtifactFiles) (registry.ProvisionRequest, error) {
	backend, err := s.target.State.Backend(ctx, env)
	if err != nil {
		return registry.ProvisionRequest{}, fmt.Errorf("the state backend of %s: %w", s.run.Name(), err)
	}
	creds, err := s.credentialEnv(ctx)
	if err != nil {
		return registry.ProvisionRequest{}, err
	}
	if err := s.prov.Render(env, s.dir); err != nil {
		return registry.ProvisionRequest{}, fmt.Errorf("render the program of %s: %w", s.run.Name(), err)
	}
	if err := placeArtifacts(s.dir, place); err != nil {
		return registry.ProvisionRequest{}, fmt.Errorf("the program of %s: %w", s.run.Name(), err)
	}
	return registry.ProvisionRequest{
		Environment: env,
		Parameters:  maps.Clone(s.run.Parameters),
		Dir:         s.dir,
		Backend:     backend,
		Env:         creds,
	}, nil
}

// Credential is a platform credential: a secret the provisioner hands a
// provider, such as a DNS platform's API token.
type Credential = registry.Credential

// CredentialsOf returns the platform credentials a run of env needs, in
// the order the environment names them: the credentials its DNS platform
// resolved into environment.json (`dns.credentials`, section 6.9), each
// private network platform's credentials (`networks[*].credentials`), and
// each guest provider's (`guests[*].credentials`, D63, issue #643).
// Bootstrap creates and asks for each, and plan, deploy, destroy and
// outputs hand each to the provisioner, which deploys every provider's
// nodes in one program. It is the one place the operations learn of them.
func CredentialsOf(env *ir.ResolvedEnvironment) []Credential {
	if env == nil {
		return nil
	}
	var out []Credential
	if env.DNS != nil {
		for _, c := range env.DNS.Credentials {
			if c != nil {
				out = append(out, Credential{Secret: c.Secret, Env: c.Env, Config: c.Config, Description: c.Description})
			}
		}
	}
	for _, net := range env.Networks {
		if net == nil {
			continue
		}
		for _, c := range net.Credentials {
			if c != nil {
				out = append(out, Credential{Secret: c.Secret, Env: c.Env, Config: c.Config, Description: c.Description})
			}
		}
	}
	for _, g := range env.Guests {
		if g == nil {
			continue
		}
		for _, c := range g.Credentials {
			if c != nil {
				out = append(out, Credential{Secret: c.Secret, Env: c.Env, Config: c.Config, Description: c.Description})
			}
		}
	}
	return out
}

// credentials returns the environment's credentials, each secret once.
func (s *session) credentials() []Credential {
	var out []Credential
	seen := map[string]bool{}
	for _, c := range CredentialsOf(s.env) {
		if !seen[c.Secret] {
			seen[c.Secret] = true
			out = append(out, c)
		}
	}
	return out
}

// credentialEnv reads each credential whose provider reads it from an
// environment variable, with the run's account.
func (s *session) credentialEnv(ctx context.Context) (map[string]string, error) {
	return s.envOf(ctx, s.credentials())
}

// envOf reads each of creds whose provider reads it from an environment
// variable from the environment's target's secret store.
func (s *session) envOf(ctx context.Context, creds []Credential) (map[string]string, error) {
	var out map[string]string
	for _, c := range creds {
		if c.Env == "" {
			continue
		}
		if s.target.Secrets == nil {
			return nil, fmt.Errorf("environment %s needs credential %s, and target %s stores no secrets", s.env.Environment, c.Secret, s.target.Name)
		}
		value, err := s.target.Secrets.Get(ctx, s.env, c.Secret)
		if err != nil {
			return nil, fmt.Errorf("read credential %s: run `stack bootstrap %s`, which asks for it: %w", c.Secret, s.env.Environment, err)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[c.Env] = string(value)
	}
	return out, nil
}

// secretStore is a target's secret store, named for messages.
type secretStore struct {
	target string
	store  registry.SecretStore
}

// storesOf returns the secret stores that hold secret: the store of each
// target that serves one of its readers, the environment's own first and
// then each guest's by target name (D63, issue #643). A Workers reader
// reads it from the guest target's store, a Cloud Run reader from the
// environment's. It refuses a reader whose target stores no secrets.
func (s *session) storesOf(secret *ir.StackSecret) ([]secretStore, error) {
	var out []secretStore
	seen := map[string]bool{}
	readers := secret.Readers
	if len(readers) == 0 {
		readers = []string{""}
	}
	for _, reader := range readers {
		target := s.target
		if reader != "" {
			target = s.targetOf(reader)
		}
		if seen[target.Name] {
			continue
		}
		seen[target.Name] = true
		if target.Secrets == nil {
			return nil, fmt.Errorf("environment %s has secret %s, read by %s, and target %s stores no secrets", s.env.Environment, secret.ID, strings.Join(secret.Readers, ", "), target.Name)
		}
		out = append(out, secretStore{target: target.Name, store: target.Secrets})
	}
	slices.SortStableFunc(out, func(a, b secretStore) int {
		switch {
		case a.target == b.target:
			return 0
		case a.target == s.target.Name:
			return -1
		case b.target == s.target.Name:
			return 1
		}
		return strings.Compare(a.target, b.target)
	})
	return out, nil
}

// secretExists reports whether every store that holds secret has a value
// of it.
func (s *session) secretExists(ctx context.Context, secret *ir.StackSecret) (bool, error) {
	stores, err := s.storesOf(secret)
	if err != nil {
		return false, err
	}
	for _, st := range stores {
		ok, err := st.store.Exists(ctx, s.env, secret.ID)
		if err != nil {
			return false, fmt.Errorf("secret %s in target %s: %w", secret.ID, st.target, err)
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// missingSecrets returns the environment's secrets that have no value in
// a store that holds them.
func (s *session) missingSecrets(ctx context.Context) ([]*ir.StackSecret, error) {
	if len(s.env.Secrets) == 0 {
		return nil, nil
	}
	var missing []*ir.StackSecret
	for _, secret := range s.env.Secrets {
		ok, err := s.secretExists(ctx, secret)
		if err != nil {
			return nil, err
		}
		if !ok {
			missing = append(missing, secret)
		}
	}
	return missing, nil
}

// stepName names a step in messages and the manifest: `infrastructure`,
// `migrate expand`, `rollout 2`, `exposure`.
func stepName(step *ir.DeployStep) string {
	switch {
	case step.Step == ir.StepMigrate:
		return "migrate " + string(step.Migration)
	case step.Wave > 0:
		return fmt.Sprintf("%s %d", step.Step, step.Wave)
	}
	return string(step.Step)
}
