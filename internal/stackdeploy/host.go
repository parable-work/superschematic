package stackdeploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// HostOptions configures a host-control operation (`stack host status`,
// `restart`, `uninstall`).
type HostOptions struct {
	Options

	// Deployable names a single managed host deployable, or "" for HostStatus
	// to inspect every managed host deployable in the environment.
	Deployable string
}

// HostLogsOptions configures `stack host logs`.
type HostLogsOptions struct {
	HostOptions

	// Lines is the number of trailing log lines to retrieve (defaults to 100).
	Lines int

	// Output receives the fetched logs.
	Output io.Writer
}

// HostStatus queries the runtime status of one or all managed BYO host
// deployables in the environment.
func HostStatus(ctx context.Context, o HostOptions) ([]*registry.HostServiceStatus, error) {
	s, err := open(o.Options)
	if err != nil {
		return nil, err
	}
	deps, err := s.hostDeployables(o.Deployable, true)
	if err != nil {
		return nil, err
	}
	var out []*registry.HostServiceStatus
	for _, dep := range deps {
		deployer, err := s.hostDeployerFor(dep)
		if err != nil {
			return nil, err
		}
		st, err := deployer.HostStatus(ctx, s.run, *dep)
		if err != nil {
			return nil, fmt.Errorf("host status for %s (%s): %w", dep.Name, dep.Host.Host, err)
		}
		if st != nil {
			out = append(out, st)
		}
	}
	return out, nil
}

// HostLogs fetches trailing service logs from one managed BYO host deployable.
func HostLogs(ctx context.Context, o HostLogsOptions) error {
	s, err := open(o.Options)
	if err != nil {
		return err
	}
	deps, err := s.hostDeployables(o.Deployable, false)
	if err != nil {
		return err
	}
	dep := deps[0]
	deployer, err := s.hostDeployerFor(dep)
	if err != nil {
		return err
	}
	lines := o.Lines
	if lines <= 0 {
		lines = 100
	}
	logs, err := deployer.HostLogs(ctx, s.run, *dep, lines)
	if err != nil {
		return err
	}
	if o.Output != nil && logs != "" {
		if _, err := io.WriteString(o.Output, logs); err != nil {
			return err
		}
	}
	return nil
}

// RestartHost restarts one managed BYO host deployable's OS service.
func RestartHost(ctx context.Context, o HostOptions) error {
	s, err := open(o.Options)
	if err != nil {
		return err
	}
	deps, err := s.hostDeployables(o.Deployable, false)
	if err != nil {
		return err
	}
	dep := deps[0]
	deployer, err := s.hostDeployerFor(dep)
	if err != nil {
		return err
	}
	return deployer.RestartHost(ctx, s.run, *dep)
}

// UninstallHost stops and removes one managed BYO host deployable's OS service.
func UninstallHost(ctx context.Context, o HostOptions) error {
	s, err := open(o.Options)
	if err != nil {
		return err
	}
	deps, err := s.hostDeployables(o.Deployable, false)
	if err != nil {
		return err
	}
	dep := deps[0]
	deployer, err := s.hostDeployerFor(dep)
	if err != nil {
		return err
	}
	return deployer.UninstallHost(ctx, s.run, *dep)
}

func (s *session) hostDeployables(name string, allowAll bool) ([]*ir.ResolvedDeployable, error) {
	if name != "" {
		dep := s.env.Deployable(name)
		if dep == nil {
			return nil, fmt.Errorf("environment %s has no deployable named %s", s.env.Environment, name)
		}
		if !dep.HasHost() || dep.Host == nil {
			return nil, fmt.Errorf("deployable %s on %s is not a managed host deployable", dep.Name, dep.Platform)
		}
		return []*ir.ResolvedDeployable{dep}, nil
	}
	if !allowAll {
		return nil, fmt.Errorf("name a managed host deployable")
	}
	var out []*ir.ResolvedDeployable
	for _, dep := range s.env.Deployables {
		if dep.HasHost() && dep.Host != nil {
			out = append(out, dep)
		}
	}
	return out, nil
}

func (s *session) hostDeployerFor(dep *ir.ResolvedDeployable) (registry.HostDeployer, error) {
	platform, ok := s.reg.Platform(dep.Platform)
	if !ok || platform.HostDeployer == nil {
		return nil, fmt.Errorf("deployable %s runs on platform %s, which registers no HostDeployer", dep.Name, dep.Platform)
	}
	return platform.HostDeployer, nil
}

// deployHost rolls out a single managed BYO host deployable (ArtifactHost,
// such as `tailscale.host`) by resolving all its runtime env vars (including
// Secret<T> values from SecretStore and derived Pulumi outputs such as Ed25519
// keys) and invoking its platform's HostDeployer.
func (d *deploy) deployHost(ctx context.Context, dep *ir.ResolvedDeployable) (string, error) {
	if dep.Host == nil {
		return "", fmt.Errorf("deployable %s has artifact %q but no resolved host specification", dep.Name, dep.Artifact)
	}
	platform, ok := d.reg.Platform(dep.Platform)
	if !ok || platform.HostDeployer == nil {
		return "", fmt.Errorf("deployable %s runs on platform %s, which registers no HostDeployer", dep.Name, dep.Platform)
	}
	envMap, err := d.resolveHostEnv(ctx, dep)
	if err != nil {
		return "", fmt.Errorf("resolve host env for %s: %w", dep.Name, err)
	}
	var outRoot string
	if d.opts.Sources != nil {
		outRoot = d.opts.Sources.OutputRoot
	}
	res, err := platform.HostDeployer.DeployHost(ctx, registry.HostDeployRequest{
		Run:        d.run,
		Deployable: *dep,
		Host:       *dep.Host,
		Env:        envMap,
		OutputRoot: outRoot,
		Log:        d.log,
	})
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", nil
	}
	return res.Release, nil
}

// resolveHostEnv materializes every runtime environment variable of a managed
// host deployable. Secret<T> values come from the target's SecretStore and
// ir.Output references come from the provisioner's applied outputs (using
// SecretOutputReader for secret outputs like Ed25519 private keys).
func (d *deploy) resolveHostEnv(ctx context.Context, dep *ir.ResolvedDeployable) (map[string]string, error) {
	env := map[string]string{}
	if dep.Host != nil && dep.Host.Port > 0 {
		env["PORT"] = strconv.Itoa(dep.Host.Port)
	}

	var outputs map[string]map[string]any
	outputsLoaded := false
	loadOutputs := func() (map[string]map[string]any, error) {
		if !outputsLoaded {
			var err error
			outputs, err = d.prov.Outputs(ctx, d.req)
			if err != nil {
				return nil, fmt.Errorf("read provisioner outputs: %w", err)
			}
			outputsLoaded = true
		}
		return outputs, nil
	}

	resolveOutput := func(out ir.Output, secret bool) (string, error) {
		if secret {
			if reader, ok := d.prov.(registry.SecretOutputReader); ok {
				val, err := reader.SecretOutput(ctx, d.req, out)
				if err == nil {
					return val, nil
				}
			}
		}
		all, err := loadOutputs()
		if err != nil {
			return "", err
		}
		resOuts := all[out.Resource]
		if resOuts == nil {
			return "", fmt.Errorf("output %s.%s not found in provisioner state", out.Resource, out.Name)
		}
		v, ok := resOuts[out.Name]
		if !ok || v == nil {
			return "", fmt.Errorf("output %s.%s is missing from provisioner state", out.Resource, out.Name)
		}
		return hostEnvString(v)
	}

	var resolveValue func(v any, secret bool) (string, error)
	resolveValue = func(v any, secret bool) (string, error) {
		switch val := v.(type) {
		case string:
			return val, nil
		case ir.Parameter:
			p, ok := d.run.Parameters[string(val)]
			if !ok {
				return "", fmt.Errorf("parameter %s has no value", val)
			}
			return p, nil
		case ir.Output:
			return resolveOutput(val, secret)
		case ir.Concat:
			var b strings.Builder
			for _, part := range val {
				s, err := resolveValue(part, secret)
				if err != nil {
					return "", err
				}
				b.WriteString(s)
			}
			return b.String(), nil
		default:
			return hostEnvString(val)
		}
	}

	for _, b := range dep.Bindings {
		switch b.Source {
		case ir.BindingLiteral, ir.BindingPeer:
			s, err := resolveValue(b.Value, false)
			if err != nil {
				return nil, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			env[b.Field] = s
		case ir.BindingParameter:
			p, ok := d.run.Parameters[b.Parameter]
			if !ok {
				return nil, fmt.Errorf("binding %s: parameter %s has no value", b.Field, b.Parameter)
			}
			env[b.Field] = p
		case ir.BindingSecret:
			if d.targetOf(dep.Name).Secrets == nil {
				return nil, fmt.Errorf("binding %s: target %s has no SecretStore for secret %s", b.Field, d.targetOf(dep.Name).Name, b.Secret)
			}
			raw, err := d.targetOf(dep.Name).Secrets.Get(ctx, d.env, b.Secret)
			if err != nil {
				return nil, fmt.Errorf("binding %s (secret %s): %w", b.Field, b.Secret, err)
			}
			env[b.Field] = string(raw)
		case ir.BindingDerived:
			vars, err := ir.DerivedVariables(b.Field, b.Value)
			if err != nil {
				return nil, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			for _, variable := range vars {
				s, err := resolveValue(variable.Value, variable.Secret)
				if err != nil {
					return nil, fmt.Errorf("binding %s (%s): %w", b.Field, variable.Name, err)
				}
				env[variable.Name] = s
			}
		default:
			return nil, fmt.Errorf("binding %s has unsupported source %q", b.Field, b.Source)
		}
	}
	return env, nil
}

func hostEnvString(v any) (string, error) {
	if s, ok := v.(string); ok {
		return s, nil
	}
	data, err := json.Marshal(v)
	return string(data), err
}
