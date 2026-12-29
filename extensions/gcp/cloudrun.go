package gcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// The Cloud Run platform (section 7.2): a server is a Cloud Run service
// with a service account of its own, which every grant names. Its config
// reaches it as environment variables: a literal as its value, a secret as
// a reference to its Secret Manager secret, a derived field as one
// variable per member of the value its edge's connector derived.
// The job platform (cloudrunjob.go) lowers a job the same way, to a Cloud
// Run job (D52), and the worker platform (cloudrunworker.go) a worker, to
// a Cloud Run worker pool (D53).

// The ingress settings a service takes.
const (
	ingressInternal     = "INGRESS_TRAFFIC_INTERNAL_ONLY"
	ingressLoadBalancer = "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER"
	ingressAll          = "INGRESS_TRAFFIC_ALL"
)

// serviceName names a server's service, and its service account, after
// the deployable: `shop-api`, or `shop-api-pr123` under a parameter, with
// the environment's name after the deployable's under resourceNames. A
// job's, a worker's and every other workload's Cloud Run resource is
// named the same way (workloadName).
func serviceName(ctx registry.PlatformContext) any {
	name, _ := workloadName(ctx.Environment, ctx.Deployable)
	return name
}

// workloadName is the name of a workload's Cloud Run resource and the id
// of its service account, and whether it was shortened. A default
// deployable's name, which its API's name makes, with its class's for a
// job, a worker, a deriver or an app, and its database's for a runner, is
// shortened to the account id's 30 characters when longer (D97). A
// declared deployable's is the author's, and kept: checkLength refuses it
// when too long, naming the deployable to rename. With the environment's
// name after it (resourceScope) the name is no longer the author's alone,
// and is shortened as a default one's is.
func workloadName(env registry.StackEnvironment, d ir.ResolvedDeployable) (any, bool) {
	if d.Declared && resourceScope(env) == "" {
		return resname.Suffixed(env, kebab(d.Name), "-"), false
	}
	return named(env, kebab(d.Name), "-", accountIDMax)
}

// siteName names a site's bucket's suffix, its load balancer's nodes and
// its host after the deployable, as serviceName names a server, but
// unshortened: a site has no service account, and the names it makes
// have limits of their own (lowerSite). With the environment's name after
// it (resourceScope) it is shortened to siteNameMax, and its host is not
// named by it (hostName).
func siteName(ctx registry.PlatformContext) any {
	if resourceScope(ctx.Environment) != "" {
		name, _ := named(ctx.Environment, kebab(ctx.Deployable.Name), "-", siteNameMax)
		return name
	}
	return resname.Suffixed(ctx.Environment, kebab(ctx.Deployable.Name), "-")
}

// serviceAddress is the service's run.app URL. Every caller reaches a
// server there, through the VPC (see lowerService), exposed or not.
func serviceAddress(ctx registry.PlatformContext) any {
	return ir.Output{Resource: ctx.Deployable.Name + ".service", Name: "uri"}
}

// servicePublicAddress is where a browser reaches an exposed server
// (D55): under a domain, `https://` and its host there, the only address
// whose traffic its ingress takes (lowerService); without one, its run.app
// URL. A server that is not exposed has none.
func servicePublicAddress(ctx registry.PlatformContext) any {
	d := ctx.Deployable
	switch {
	case !d.Exposed:
		return nil
	case ctx.Environment.Domain != "":
		return resname.Join("https://", hostName(ctx.Environment, d), ".", ctx.Environment.Domain)
	}
	return serviceAddress(ctx)
}

// lowerService lowers a server to:
//
//   - what a server and a job share (lowerWorkload): a service account,
//     the trace agent role for it when it exports traces to Cloud Trace
//     (telemetry.go), a Secret Manager secret and an accessor
//     grant per secret binding, and the Cloud SQL volume and VPC egress
//     its edges need;
//   - the Cloud Run service, whose CPU is allocated only while it handles
//     a request unless the server's settings keep it allocated
//     (cpuAlwaysAllocated). An internal server takes internal traffic
//     only and keeps Cloud Run's invoker check, which admits the callers
//     its edges grant. An exposed one turns the check off, since browsers
//     call it, and with a domain takes traffic from the load balancer
//     only; without one, the run.app URL is its public address. One that
//     only a site's origin serves (D91) turns the check off too and takes
//     traffic from load balancers only, the site's among them. Every
//     service lists its full resource name as a custom audience, the
//     audience of its callers' ID tokens (serviceAudience).
//   - for an exposed server under a domain, a load balancer and a
//     certificate for its host, and the DNS records they need
//     (exposureNodes).
func lowerService(ctx registry.PlatformContext) (registry.Lowered, error) {
	return lowerRunService(ctx, entrypointProbes)
}

// entrypointProbes are the entrypoint's health checks (section 8.1): an
// instance takes traffic once /readyz answers, so a revision whose
// databases do not answer never serves, and one whose process stops
// answering /healthz is restarted. /healthz answers while the instance
// drains, so a drain is never cut short.
func entrypointProbes(container map[string]any) {
	container["startupProbe"] = map[string]any{
		"httpGet":          map[string]any{"path": readinessPath, "port": containerPort},
		"periodSeconds":    startupPeriod,
		"timeoutSeconds":   startupTimeout,
		"failureThreshold": startupFailures,
	}
	container["livenessProbe"] = map[string]any{
		"httpGet":          map[string]any{"path": livenessPath, "port": containerPort},
		"periodSeconds":    livenessPeriod,
		"timeoutSeconds":   livenessTimeout,
		"failureThreshold": livenessFailures,
	}
}

// lowerRunService lowers a server or an app (D78) to its Cloud Run
// service, as lowerService says, with the health checks probes sets on
// its container.
func lowerRunService(ctx registry.PlatformContext, probes func(container map[string]any)) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	out, w, err := lowerWorkload(ctx)
	if err != nil {
		return registry.Lowered{}, err
	}
	add := func(res ...*ir.Resource) { out.Resources = append(out.Resources, res...) }

	container, template := w.container, w.template
	container["ports"] = map[string]any{"containerPort": containerPort}
	probes(container)
	// Cloud Run allocates a service's CPU only while it handles a request,
	// and bills its instances for that time and their starts and stops,
	// unless the service sets its resources, as every one here does
	// (lowerWorkload): then cpuIdle must say so, or each instance keeps its
	// CPU and is billed for its whole life. A server that works between
	// requests keeps its CPU with cpuAlwaysAllocated. Cloud Run returns no
	// cpuIdle for false, so that server leaves it out, as a service without
	// a minimum leaves out minInstanceCount. A job's task always has its
	// CPU and takes no cpuIdle.
	if always, _ := d.Settings["cpuAlwaysAllocated"].(bool); !always {
		for _, item := range w.containers() {
			if c, ok := item.(map[string]any); ok {
				if resources, ok := c["resources"].(map[string]any); ok {
					resources["cpuIdle"] = true
				}
			}
		}
	}
	// Cloud Run returns no minInstanceCount for a service without a
	// minimum, so a 0 in the template would differ from the service on
	// every preview: a minimum goes in only when it is above 0.
	scaling := map[string]any{}
	if n, ok := d.Settings["minInstances"]; ok && fmt.Sprint(n) != "0" {
		scaling["minInstanceCount"] = n
	}
	if n, ok := d.Settings["maxInstances"]; ok {
		scaling["maxInstanceCount"] = n
	}
	if len(scaling) > 0 {
		template["scaling"] = scaling
	}
	if n, ok := d.Settings["concurrency"]; ok {
		template["maxInstanceRequestConcurrency"] = n
	} else if d.Subscribable {
		// SSE subscription streams stay open for minutes; raise default
		// concurrency so active streams do not exhaust instance slots (#696).
		template["maxInstanceRequestConcurrency"] = 250
	}
	if d.Subscribable {
		// Long-lived SSE subscription streams need a request timeout longer
		// than Cloud Run's default 300s (#696).
		timeoutSec := max(3600, d.MaxSubscriptionLifetimeSeconds+60)
		template["timeout"] = fmt.Sprintf("%ds", timeoutSec)
	}
	template["containers"] = w.containers()

	// A server that a site's origin serves (D91) and the stack does not
	// expose takes traffic from load balancers alone, the site's among
	// them, whose requests carry no ID token: its invoker check is off,
	// and its run.app URL is not public.
	origin := len(d.Origins) > 0
	ingress := ingressInternal
	switch {
	case d.Exposed && env.Domain != "", !d.Exposed && origin:
		ingress = ingressLoadBalancer
	case d.Exposed:
		ingress = ingressAll
	}
	add(&ir.Resource{ID: d.Name + ".service", Type: TypeService, Properties: w.labeled(map[string]any{
		"project":            v.project,
		"location":           v.region,
		"name":               d.ResourceName,
		"ingress":            ingress,
		"invokerIamDisabled": d.Exposed || origin,
		"customAudiences":    []any{serviceAudience(v, d.ResourceName)},
		"deletionProtection": false,
		"template":           template,
	})})
	if !d.Exposed && !origin {
		add(externalInvokers(v, d)...)
	}
	if d.Exposed && env.Domain != "" {
		nodes, records := exposureNodes(env, v, d)
		add(nodes...)
		out.Records = records
	}
	return out, nil
}

// workload is what lowerWorkload makes of a server, a job or a worker for
// the Cloud Run resource that runs it: its one container, and the template
// that holds the container. A service's template is a revision's, a job's
// a task's and a worker pool's a revision's, which take the members here
// under the same names.
type workload struct {
	// container has the image, the resource limits, the environment and
	// the Cloud SQL mount; the platform adds what only its resource takes.
	container map[string]any

	// sidecars are private network companion containers attached to the
	// workload's pod namespace. Empty when the deployable joins no network.
	sidecars []any

	// template has the account the container runs as, the Cloud SQL
	// volume and the VPC egress; the platform adds the containers.
	template map[string]any

	// labels are the Cloud Run resource's: the deployable's whole name
	// when its name was shortened (D97), else none.
	labels map[string]any
}

// containers returns the workload's application container followed by any
// private network sidecars.
func (w workload) containers() []any {
	out := make([]any, 0, 1+len(w.sidecars))
	out = append(out, w.container)
	out = append(out, w.sidecars...)
	return out
}

const (
	defaultSidecarCPU    = "250m"
	defaultSidecarMemory = "128Mi"
)

// networkSidecarName returns a Cloud Run-valid container name for a private
// network sidecar (lowercase alphanumeric and hyphens, <= 63 characters).
func networkSidecarName(network string) string {
	name := "net-" + kebab(network)
	if len(name) > 63 {
		name = name[:63]
		for len(name) > 0 && name[len(name)-1] == '-' {
			name = name[:len(name)-1]
		}
	}
	return name
}

// labeled returns props, the Cloud Run resource's, with the workload's
// labels when it has any.
func (w workload) labeled(props map[string]any) map[string]any {
	if len(w.labels) > 0 {
		props["labels"] = w.labels
	}
	return props
}

// lowerWorkload lowers what a server, a job and a worker share (sections
// 7.2, 8.7 and 8.8, D52, D53):
//
//   - a service account named after the deployable (workloadName, whose
//     shortened name the Cloud Run resource's labels follow with the
//     whole, D97), and the trace agent role for it when it exports traces
//     to Cloud Trace (telemetry.go, D67, amended);
//   - a Secret Manager secret and an accessor grant per secret binding
//     (secretNodes);
//   - its config as the container's environment variables: a literal as
//     its value, a parameter as a reference to it, a secret as a reference
//     to its Secret Manager secret, a derived field as one variable per
//     member of the value its edge's connector derived, a secret member,
//     such as the generic connector's signing key, from a Secret Manager
//     secret of its own (secretMemberNodes, D63), and, when it exports
//     its traces, OpenTelemetry's variables (telemetryEnv);
//   - the wakes of the workers in drain mode its enqueues may leave a
//     message for (wakesEnv, D145);
//   - the image's repository path, which the deploy pins to a digest
//     (section 11.2), and the cpu and memory settings;
//   - the Cloud SQL volume, holding the instances its connections name,
//     mounted at /cloudsql, where Cloud Run puts each instance's socket:
//     a Rust entrypoint, whose language has no Cloud SQL connector, dials
//     it there as its IAM database user (section 7.4, D57);
//   - for a deployable that calls a server other than itself, or reaches a
//     memory store, Direct VPC egress through the environment's network
//     (networkNodes): a call to the callee's run.app URL from the VPC
//     counts as internal, which an internal server's ingress requires, and
//     a memory store's Private Service Connect endpoint is an address on
//     that network (D75).
func lowerWorkload(ctx registry.PlatformContext) (registry.Lowered, workload, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	if err := checkLength("the service account id of "+d.Name, d.ResourceName, 6, 30, renameOf(d)); err != nil {
		return registry.Lowered{}, workload{}, err
	}
	account := d.Name + ".account"
	member := ir.Output{Resource: account, Name: "member"}
	var out registry.Lowered
	add := func(res ...*ir.Resource) { out.Resources = append(out.Resources, res...) }
	add(&ir.Resource{ID: account, Type: TypeAccount, Phase: ir.PhaseInfrastructure, Properties: map[string]any{
		"project":     v.project,
		"accountId":   d.ResourceName,
		"displayName": fmt.Sprintf("%s %s %s %s", env.Stack, env.Name, d.Kind, d.Name),
	}})
	telemetry, err := telemetryOf(env, d)
	if err != nil {
		return registry.Lowered{}, workload{}, err
	}
	if telemetry != nil && telemetry.cloudTrace() {
		add(&ir.Resource{ID: d.Name + ".trace-agent", Type: TypeProjectIAMMember, Phase: ir.PhaseInfrastructure, Properties: map[string]any{
			"project": v.project,
			"role":    traceAgentRole,
			"member":  member,
		}})
	}

	var envs, instances []any
	for _, b := range d.Bindings {
		switch b.Source {
		case ir.BindingLiteral, ir.BindingPeer:
			value, err := envValue(b.Value)
			if err != nil {
				return registry.Lowered{}, workload{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			envs = append(envs, map[string]any{"name": b.Field, "value": value})
		case ir.BindingParameter:
			envs = append(envs, map[string]any{"name": b.Field, "value": ir.Parameter(b.Parameter)})
		case ir.BindingSecret:
			nodes, ref := secretNodes(env, v, d.Name, b.Secret, member)
			add(nodes...)
			envs = append(envs, map[string]any{"name": b.Field, "valueSource": map[string]any{
				"secretKeyRef": map[string]any{"secret": ref, "version": "latest"},
			}})
		case ir.BindingDerived:
			vars, err := ir.DerivedVariables(b.Field, b.Value)
			if err != nil {
				return registry.Lowered{}, workload{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			for _, variable := range vars {
				if variable.Secret {
					nodes, source := secretMemberNodes(env, v, d, variable, member)
					add(nodes...)
					envs = append(envs, map[string]any{"name": variable.Name, "valueSource": source})
					continue
				}
				envs = append(envs, map[string]any{"name": variable.Name, "value": variable.Value})
			}
			if instance := cloudSQLInstance(b.Value); instance != nil && !containsValue(instances, instance) {
				instances = append(instances, instance)
			}
		default:
			return registry.Lowered{}, workload{}, fmt.Errorf("binding %s has source %q", b.Field, b.Source)
		}
	}

	if telemetry != nil {
		vars, nodes, err := telemetryEnv(env, v, d, telemetry, member)
		if err != nil {
			return registry.Lowered{}, workload{}, err
		}
		add(nodes...)
		envs = append(envs, vars...)
		if telemetry.headersSecret != "" {
			out.Secrets = append(out.Secrets, telemetry.headersSecret)
		}
	}
	if wakes := wakesEnv(v, d); wakes != nil {
		envs = append(envs, wakes)
	}

	_, short := workloadName(env, d)
	img := imageRepository(v, env.Stack, d.Name)
	if d.Prebuilt != nil && d.Prebuilt.Image != "" {
		img = d.Prebuilt.Image
	}
	w := workload{
		labels: nameLabels(d, short),
		container: map[string]any{
			"image": img,
			"resources": map[string]any{"limits": map[string]any{
				"cpu":    settingString(d.Settings, "cpu", defaultCPU),
				"memory": settingString(d.Settings, "memory", defaultMemory),
			}},
		},
		template: map[string]any{
			"serviceAccount": ir.Output{Resource: account, Name: "email"},
		},
	}
	if d.Prebuilt != nil && len(d.Prebuilt.Command) > 0 {
		cmds := make([]any, len(d.Prebuilt.Command))
		for i, c := range d.Prebuilt.Command {
			cmds[i] = c
		}
		w.container["commands"] = cmds
	}
	if d.Prebuilt != nil && len(d.Prebuilt.Args) > 0 {
		args := make([]any, len(d.Prebuilt.Args))
		for i, a := range d.Prebuilt.Args {
			args[i] = a
		}
		w.container["args"] = args
	}
	if len(envs) > 0 {
		w.container["envs"] = envs
	}
	if len(instances) > 0 {
		w.template["volumes"] = []any{map[string]any{
			"name":             "cloudsql",
			"cloudSqlInstance": map[string]any{"instances": instances},
		}}
		w.container["volumeMounts"] = []any{map[string]any{"name": "cloudsql", "mountPath": "/cloudsql"}}
	}
	if callsAnother(d) || len(d.MemoryStores) > 0 {
		add(networkNodes(env, v)...)
		w.template["vpcAccess"] = map[string]any{
			"egress": "ALL_TRAFFIC",
			"networkInterfaces": []any{map[string]any{
				"network":    ir.Output{Resource: networkID, Name: "name"},
				"subnetwork": ir.Output{Resource: subnetID, Name: "name"},
			}},
		}
	}
	if len(d.Networks) > 0 {
		var sidecarNames []any
		for _, att := range d.Networks {
			if att.Mode != ir.NetworkModeSidecar {
				return registry.Lowered{}, workload{}, fmt.Errorf("deployable %s: gcp Cloud Run supports only %q network attachments, got %q for network %s", d.Name, ir.NetworkModeSidecar, att.Mode, att.Network)
			}
			if att.Runtime == nil || att.Runtime.Image == "" {
				return registry.Lowered{}, workload{}, fmt.Errorf("deployable %s: network %s attachment is missing a sidecar runtime image", d.Name, att.Network)
			}
			sidecarName := networkSidecarName(att.Network)
			sidecarNames = append(sidecarNames, sidecarName)

			var sidecarEnvs []any
			for _, k := range slices.Sorted(maps.Keys(att.Runtime.Env)) {
				val, err := sidecarEnvValue(att.Runtime.Env[k])
				if err != nil {
					return registry.Lowered{}, workload{}, fmt.Errorf("deployable %s: network %s env %s: %w", d.Name, att.Network, k, err)
				}
				sidecarEnvs = append(sidecarEnvs, map[string]any{"name": k, "value": val})
			}
			for _, ref := range att.Runtime.Secrets {
				if ref.Env == "" || ref.Value == nil {
					return registry.Lowered{}, workload{}, fmt.Errorf("deployable %s: network %s secret ref is missing env name or value", d.Name, att.Network)
				}
				nodes, source := networkSecretNodes(env, v, d, att.Network, ref.Env, ref.Value, member)
				add(nodes...)
				sidecarEnvs = append(sidecarEnvs, map[string]any{"name": ref.Env, "valueSource": source})
			}

			sidecar := map[string]any{
				"name":  sidecarName,
				"image": att.Runtime.Image,
				"resources": map[string]any{"limits": map[string]any{
					"cpu":    defaultSidecarCPU,
					"memory": defaultSidecarMemory,
				}},
			}
			if len(sidecarEnvs) > 0 {
				sidecar["envs"] = sidecarEnvs
			}
			if att.HealthPort > 0 {
				sidecar["startupProbe"] = map[string]any{
					"httpGet": map[string]any{
						"path": "/readyz",
						"port": att.HealthPort,
					},
					"initialDelaySeconds": 1,
					"periodSeconds":       2,
					"timeoutSeconds":      2,
					"failureThreshold":    30,
				}
			}
			w.sidecars = append(w.sidecars, sidecar)
		}
		w.container["name"] = "app"
		w.container["dependsOns"] = sidecarNames
	}
	return out, w, nil
}

// callsAnother reports whether a server calls an API another server
// serves. A call to an API it serves itself stays on loopback. A job or a
// worker serves its API alone and runs apart from every server (D52, D53),
// so it reaches each API its API calls over the network, the server of its
// own API's siblings included.
func callsAnother(d ir.ResolvedDeployable) bool {
	for _, call := range d.Calls {
		if !slices.ContainsFunc(d.Services, func(s ir.ServiceRef) bool { return s.Name == call.Name }) {
			return true
		}
	}
	return false
}

// cloudSQLInstance returns the instance connection name a derived
// database connection names, or nil for any other value.
func cloudSQLInstance(value any) any {
	m, _ := value.(map[string]any)
	c, _ := m["cloudSql"].(map[string]any)
	return c["instance"]
}

func containsValue(list []any, v any) bool {
	want, _ := json.Marshal(v)
	return slices.ContainsFunc(list, func(item any) bool {
		got, _ := json.Marshal(item)
		return string(got) == string(want)
	})
}

// envString is a literal binding's value as an environment variable's: a
// string as it is, a number or a boolean in its JSON form.
func envValue(v any) (any, error) {
	switch v := v.(type) {
	case string, ir.Parameter, ir.Output, ir.Concat:
		return v, nil
	default:
		data, err := json.Marshal(v)
		return string(data), err
	}
}

// sidecarEnvValue keeps string values and IR references (Output, Concat,
// Parameter, Config) as-is and formats scalar literals as strings for Cloud
// Run's string-typed env var values.
func sidecarEnvValue(v any) (any, error) {
	switch v.(type) {
	case string, ir.Output, ir.Concat, ir.Parameter, ir.Config:
		return v, nil
	default:
		return envValue(v)
	}
}

func settingString(settings map[string]any, key, def string) string {
	if s, ok := settings[key].(string); ok {
		return s
	}
	return def
}
