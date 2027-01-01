package workerd

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

func serverAddress(ctx registry.PlatformContext) any { return bundleAddress(ctx) }

// bundleAddress is where the environment's own network reaches its bundle.
func bundleAddress(ctx registry.PlatformContext) string {
	v := valuesOf(ctx.Environment)
	if v.kubernetes != nil {
		return fmt.Sprintf("http://%s.%s.svc.%s", composedServiceName(ctx.Environment), v.kubernetes.namespace, v.kubernetes.clusterDomain)
	}
	if ctx.Environment.Domain != "" {
		return "https://" + ctx.Environment.Domain
	}
	return "http://127.0.0.1:" + strconv.Itoa(v.port)
}

// publicAddress is where a browser reaches the environment's bundle: its
// domain, whose proxy terminates TLS in front of the bundle. Without one it is
// the address the environment's own servers use, which on Kubernetes only the
// cluster resolves.
func publicAddress(ctx registry.PlatformContext) string {
	if ctx.Environment.Domain != "" {
		return "https://" + ctx.Environment.Domain
	}
	return bundleAddress(ctx)
}

// serverPublicAddress is where a caller outside the bundle reaches an exposed
// server: under its routePrefix, which the bundle takes off the path. A call
// inside the bundle goes to the server itself, so its Address has none.
func serverPublicAddress(ctx registry.PlatformContext) any {
	if !ctx.Deployable.Exposed {
		return nil
	}
	prefix, _ := ctx.Deployable.Settings["routePrefix"].(string)
	return publicAddress(ctx) + workerdconfig.RoutePrefix(prefix)
}

func siteAddress(ctx registry.PlatformContext) any {
	return serverAddress(ctx)
}

func sitePublicAddress(ctx registry.PlatformContext) any {
	return publicAddress(ctx)
}

func composedServiceName(env registry.StackEnvironment) string {
	return kebab(env.Stack) + "-" + kebab(env.Name) + "-workerd"
}

func postgresResourceID(deployable, service string) string {
	return deployable + ".postgres." + service
}

func postgresSecretID(d ir.ResolvedDeployable, service string) string {
	if s, ok := d.Settings["urlSecret"].(string); ok && s != "" {
		return s
	}
	return "Database." + ir.EnvName(service) + "_URL"
}

// postgresURLSecrets are the secrets that hold the connection strings of the
// environment's Postgres databases, by the ID of each database's node, whose
// url a binding to it references (connectPostgres).
func postgresURLSecrets(all []ir.ResolvedDeployable) map[string]string {
	out := map[string]string{}
	for _, d := range all {
		if d.Platform != Postgres {
			continue
		}
		for _, svc := range d.Services {
			out[postgresResourceID(d.Name, svc.Name)] = postgresSecretID(d, svc.Name)
		}
	}
	return out
}

// urlSecret is the secret, of postgresURLSecrets', whose value a derived
// variable's is; "" when the variable is no connection string.
func urlSecret(v ir.DerivedVariable, secrets map[string]string) string {
	ref, ok := v.Value.(ir.Output)
	if !ok {
		return ""
	}
	return secrets[ref.Resource]
}

func d1ResourceID(deployable, service string) string {
	return deployable + ".d1." + service
}

func lowerServer(ctx registry.PlatformContext) (registry.Lowered, error) {
	v := valuesOf(ctx.Environment)
	d := ctx.Deployable
	if v.kubernetes != nil {
		return lowerKubernetesRuntime(ctx, v)
	}
	bindings, secrets, err := workerBindings(d, v, postgresURLSecrets(ctx.Deployables))
	if err != nil {
		return registry.Lowered{}, err
	}
	serves := make([]string, len(d.Services))
	for i, s := range d.Services {
		serves[i] = s.Name
	}
	props := map[string]any{
		"name":              d.ResourceName,
		"kind":              "server",
		"mode":              v.mode,
		"isolateMode":       v.isolateMode,
		"compatibilityDate": v.compatDate,
		"port":              v.port,
		"exposed":           d.Exposed,
		"serves":            serves,
	}
	if len(bindings) > 0 {
		props["bindings"] = bindings
	}
	out := registry.Lowered{
		Resources: []*ir.Resource{{
			ID:         d.Name + ".worker",
			Type:       TypeWorker,
			Properties: props,
		}},
		Secrets: secrets,
	}
	if v.mode == ModeCluster && v.cluster != nil {
		clusterRes, clusterSecret := clusterResource(ctx.Environment, v)
		out.Resources = append(out.Resources, clusterRes)
		if clusterSecret != "" && !slices.Contains(out.Secrets, clusterSecret) {
			out.Secrets = append(out.Secrets, clusterSecret)
		}
	}
	return out, nil
}

func lowerCron(ctx registry.PlatformContext) (registry.Lowered, error) {
	v := valuesOf(ctx.Environment)
	d := ctx.Deployable
	if d.Job == nil {
		return registry.Lowered{}, fmt.Errorf("workerd: job %s has no job spec", d.Name)
	}
	if v.kubernetes != nil {
		return lowerKubernetesRuntime(ctx, v)
	}
	bindings, secrets, err := workerBindings(d, v, postgresURLSecrets(ctx.Deployables))
	if err != nil {
		return registry.Lowered{}, err
	}
	props := map[string]any{
		"name":              d.ResourceName,
		"kind":              "job",
		"mode":              v.mode,
		"compatibilityDate": v.compatDate,
		"port":              v.port,
		"workflowClass":     ir.JobRunClass,
	}
	if d.Job.Schedule != "" {
		props["schedule"] = d.Job.Schedule
	}
	if len(bindings) > 0 {
		props["bindings"] = bindings
	}
	return registry.Lowered{
		Resources: []*ir.Resource{{
			ID:         d.Name + ".job",
			Type:       TypeWorker,
			Properties: props,
		}},
		Secrets: secrets,
	}, nil
}

func lowerDrainer(ctx registry.PlatformContext) (registry.Lowered, error) {
	v := valuesOf(ctx.Environment)
	d := ctx.Deployable
	if d.Worker == nil {
		return registry.Lowered{}, fmt.Errorf("workerd: worker %s has no worker spec", d.Name)
	}
	if drainerOff(d) {
		return registry.Lowered{}, nil
	}
	if v.kubernetes != nil {
		return lowerKubernetesRuntime(ctx, v)
	}
	bindings, secrets, err := workerBindings(d, v, postgresURLSecrets(ctx.Deployables))
	if err != nil {
		return registry.Lowered{}, err
	}
	queues := d.Worker.Queues
	if len(queues) == 0 && d.Worker.Queue != "" {
		queues = []string{d.Worker.Queue}
	}
	props := map[string]any{
		"name":              d.ResourceName,
		"kind":              "worker",
		"mode":              v.mode,
		"compatibilityDate": v.compatDate,
		"port":              v.port,
		"schedule":          "* * * * *",
		"workflowClass":     ir.QueueWakeClass,
		"queues":            queues,
	}
	if len(bindings) > 0 {
		props["bindings"] = bindings
	}
	return registry.Lowered{
		Resources: []*ir.Resource{{
			ID:         d.Name + ".drainer",
			Type:       TypeWorker,
			Properties: props,
		}},
		Secrets: secrets,
	}, nil
}

// drainerOff reports whether the environment runs no instance of a worker.
func drainerOff(d ir.ResolvedDeployable) bool {
	return d.Worker != nil && d.Worker.Instances == 0 && !d.Worker.Scales()
}

func lowerD1(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	var out registry.Lowered
	for _, svc := range d.Services {
		out.Resources = append(out.Resources, &ir.Resource{
			ID:    d1ResourceID(d.Name, svc.Name),
			Type:  TypeD1Database,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"name":       kebab(svc.Name),
				"service":    svc.Name,
				"databaseId": kebab(ctx.Environment.Stack) + "-" + kebab(ctx.Environment.Name) + "-" + kebab(svc.Name),
			},
		})
	}
	return out, nil
}

func lowerPostgres(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	var out registry.Lowered
	for _, svc := range d.Services {
		secretID := postgresSecretID(d, svc.Name)
		out.Resources = append(out.Resources, &ir.Resource{
			ID:    postgresResourceID(d.Name, svc.Name),
			Type:  TypePostgresDB,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"name":      kebab(svc.Name),
				"service":   svc.Name,
				"urlSecret": secretID,
			},
		})
		if !slices.Contains(out.Secrets, secretID) {
			out.Secrets = append(out.Secrets, secretID)
		}
	}
	return out, nil
}

func lowerR2(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	name, _ := d.ResourceName.(string)
	service := d.Name
	if len(d.Services) == 1 {
		service = d.Services[0].Name
	}
	return registry.Lowered{
		Resources: []*ir.Resource{{
			ID:    d.Name + ".r2",
			Type:  TypeR2Bucket,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"name":    name,
				"service": service,
			},
		}},
	}, nil
}

func lowerMemoryStore(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	name, _ := d.ResourceName.(string)
	service := d.Name
	if len(d.Services) == 1 {
		service = d.Services[0].Name
	}
	return registry.Lowered{
		Resources: []*ir.Resource{{
			ID:    d.Name + ".memorystore",
			Type:  TypeMemoryStore,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"name":       name,
				"service":    service,
				"className":  MemoryStoreClass,
				"scriptName": MemoryStoreScript,
			},
		}},
	}, nil
}

func lowerSite(ctx registry.PlatformContext) (registry.Lowered, error) {
	v := valuesOf(ctx.Environment)
	d := ctx.Deployable
	if d.Site == nil {
		return registry.Lowered{}, fmt.Errorf("workerd: site %s has no site spec", d.Name)
	}
	if v.kubernetes != nil {
		return lowerKubernetesRuntime(ctx, v)
	}
	var origin []any
	for _, b := range d.Bindings {
		if d.Site.OriginAPI(b.Field) == nil {
			continue
		}
		origin = append(origin, map[string]any{
			"service": b.Field,
			"path":    ir.SiteDevAPIPrefix + b.Field,
		})
	}
	props := map[string]any{
		"name":   d.ResourceName,
		"dir":    d.Site.Dir,
		"build":  d.Site.Build,
		"output": d.Site.Output,
		"port":   v.port,
	}
	if d.Site.Fallback != "" {
		props["fallback"] = d.Site.Fallback
	}
	if len(origin) > 0 {
		props["origin"] = origin
	}
	return registry.Lowered{
		Resources: []*ir.Resource{{
			ID:         d.Name + ".site",
			Type:       TypeSite,
			Properties: props,
		}},
	}, nil
}

func clusterResource(env registry.StackEnvironment, v envValues) (*ir.Resource, string) {
	return &ir.Resource{
		ID:    "workerd.cluster",
		Type:  TypeCluster,
		Phase: ir.PhaseInfrastructure,
		Properties: map[string]any{
			"name":      composedServiceName(env),
			"bucket":    v.cluster.bucket,
			"port":      v.cluster.port,
			"keySecret": v.cluster.keySecret,
		},
	}, v.cluster.keySecret
}

// workerBindings are the bindings of a deployable's Worker, and the secrets
// they read. A Postgres connection string is a secret's value, of the ones
// urlSecrets gives by database node.
func workerBindings(d ir.ResolvedDeployable, v envValues, urlSecrets map[string]string) ([]any, []string, error) {
	var bindings []any
	var secrets []string
	for _, b := range d.Bindings {
		switch b.Source {
		case ir.BindingDerived:
			vars, err := ir.DerivedVariables(b.Field, b.Value)
			if err != nil {
				return nil, nil, fmt.Errorf("workerd: %s: binding %s: %w", d.Name, b.Field, err)
			}
			for _, dv := range vars {
				if secret := urlSecret(dv, urlSecrets); secret != "" {
					bindings = append(bindings, map[string]any{"name": dv.Name, "type": "secrets_store_secret", "secret": secret})
					if !slices.Contains(secrets, secret) {
						secrets = append(secrets, secret)
					}
					continue
				}
				bindings = append(bindings, map[string]any{"name": dv.Name, "type": "plain_text", "value": dv.Value})
			}
		case ir.BindingLiteral, ir.BindingPeer:
			bindings = append(bindings, map[string]any{"name": b.Field, "type": "plain_text", "value": b.Value})
		case ir.BindingParameter:
			bindings = append(bindings, map[string]any{"name": b.Field, "type": "plain_text", "value": ir.Parameter(b.Parameter)})
		case ir.BindingSecret:
			bindings = append(bindings, map[string]any{"name": b.Field, "type": "secrets_store_secret", "secret": b.Secret})
			if !slices.Contains(secrets, b.Secret) {
				secrets = append(secrets, b.Secret)
			}
		}
	}
	if v.telemetry != nil && v.telemetry.endpoint != "" {
		bindings = append(bindings, map[string]any{"name": "OTEL_EXPORTER_OTLP_ENDPOINT", "type": "plain_text", "value": v.telemetry.endpoint})
		if v.telemetry.sampleRatio != nil {
			bindings = append(bindings, map[string]any{"name": "OTEL_TRACES_SAMPLER_ARG", "type": "plain_text", "value": strconv.FormatFloat(*v.telemetry.sampleRatio, 'f', -1, 64)})
		}
		if v.telemetry.headersSecret != "" {
			bindings = append(bindings, map[string]any{"name": "OTEL_EXPORTER_OTLP_HEADERS", "type": "secrets_store_secret", "secret": v.telemetry.headersSecret})
			if !slices.Contains(secrets, v.telemetry.headersSecret) {
				secrets = append(secrets, v.telemetry.headersSecret)
			}
		}
	}
	slices.Sort(secrets)
	return bindings, secrets, nil
}

// sortedStringMap converts m to a map[string]any in deterministic key order.
func sortedStringMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out[k] = m[k]
	}
	return out
}

// secretK8sName returns a DNS-safe Kubernetes Secret name for stack + secretID.
func secretK8sName(stack, secretID string) string {
	return strings.Trim(kebab(stack)+"-"+kebab(secretID), "-")
}
