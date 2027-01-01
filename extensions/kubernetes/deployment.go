package kubernetes

import (
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// The Deployment platform (section 21.2): a server is a Deployment of its
// image, with a ServiceAccount of its own, behind a Service that gives it
// a stable in-cluster address, and a NetworkPolicy that admits no peer but
// the callers its edges name (connectHTTP). Its config reaches it as
// environment variables: a literal as its value, a parameter as a
// reference to it, a secret from the Kubernetes Secret the operator
// creates for it, a derived field as one variable per member of the value
// its edge's connector derived.

const (
	// ContainerPort is the port every server listens on, which the
	// container's PORT passes to its entrypoint (section 8.1).
	ContainerPort = 8080

	// ServicePort is the port a server's Service takes its callers'
	// requests on, so its address needs none.
	ServicePort = 80

	// The paths of the entrypoint's health checks (section 8.1):
	// ReadinessPath answers 200 while every database the server connects
	// to answers, and 503 while it drains; LivenessPath answers 200 while
	// the process runs.
	ReadinessPath = "/readyz"
	LivenessPath  = "/healthz"

	// The startup probe asks ReadinessPath every startupPeriod seconds and
	// fails the pod after startupFailures misses: two minutes to start.
	// The readiness probe then takes the pod out of its Service while it
	// drains, and the liveness probe restarts a process that stops
	// answering.
	startupPeriod    = 5
	startupFailures  = 24
	readinessPeriod  = 5
	readyFailures    = 2
	livenessPeriod   = 15
	livenessFailures = 3
	probeTimeout     = 4

	defaultReplicas = 1
	defaultCPU      = "500m"
	defaultMemory   = "512Mi"

	// TokenLifetime is the lifetime, in seconds, of the projected service
	// account token a caller sends (section 9.2): ten minutes, the least
	// Kubernetes issues. The kubelet replaces it at 80% of that, and the
	// caller's source reads the file again each minute.
	TokenLifetime = 600

	// CallsTokenDir holds a caller's projected tokens, one directory per
	// callee: `<CallsTokenDir>/<callee>/token`.
	CallsTokenDir = "/var/run/secrets/superschematic.dev/calls"

	// SecretKey is the key of a Kubernetes Secret that holds a secret
	// field's value, or a derived field's secret member's.
	SecretKey = "value"
)

// The labels every resource of a deployable carries. NameLabel, the
// deployable's name in the environment, alone selects its pods.
const (
	NameLabel      = "app.kubernetes.io/name"
	PartOfLabel    = "app.kubernetes.io/part-of"
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedBy      = "superschematic"
)

// deploymentName names a deployable's resources, its Deployment or
// CronJob, its Service, ServiceAccount and pods, after the deployable:
// `shop-api`, or `shop-api-pr` and the pr under a parameter.
func deploymentName(ctx registry.PlatformContext) any {
	return resname.Suffixed(ctx.Environment, kebab(ctx.Deployable.Name), "-")
}

// deploymentAddress is the server's Service's in-cluster DNS name, where
// every caller in the cluster reaches it, on ServicePort:
// `http://shop-api.shop.svc.cluster.local`.
func deploymentAddress(ctx registry.PlatformContext) any {
	v := valuesOf(ctx.Environment)
	return resname.Join("http://", ctx.Deployable.ResourceName, ".", v.namespace, ".svc.", v.clusterDomain)
}

// selector is the labels that select a deployable's pods.
func selector(d ir.ResolvedDeployable) map[string]any {
	return map[string]any{NameLabel: d.ResourceName}
}

// labels are the labels of each resource a deployable owns.
func labels(env registry.StackEnvironment, d ir.ResolvedDeployable) map[string]any {
	return Labels(d.ResourceName, kebab(env.Stack))
}

// imageRepository is the registry path of a deployable's image, which the
// deploy pins to a digest (section 11.2): `<imageRepository>/<stack>/<deployable>`.
func imageRepository(v values, stack, deployable string) string {
	return v.imageRepository + "/" + kebab(stack) + "/" + kebab(deployable)
}

// secretName is the name of the Kubernetes Secret that holds a stack
// secret's value, under the key SecretKey: the stack and the secret's id,
// `shop-payments-secrets-stripe-key`. The cluster's operator creates it in
// the environment's namespace (section 21.5).
func secretName(stack, secret string) string {
	return kebab(stack) + "-" + kebab(secret)
}

// lowerDeployment lowers a server to what lowerPod makes of it, a
// ServiceAccount and its pods' template, and:
//
//   - a Deployment of the pods, whose container listens on ContainerPort
//     with the entrypoint's health checks as its probes;
//   - a Service in front of its pods: ClusterIP, or LoadBalancer for an
//     exposed server, which takes traffic from outside the cluster;
//   - a NetworkPolicy that admits no peer to its pods, or every peer for
//     an exposed server; each http edge to it adds one that admits its
//     caller (connectHTTP).
//
// A server exposed under a domain, which needs a host and a certificate,
// is unrealizable here.
func lowerDeployment(ctx registry.PlatformContext) (registry.Lowered, error) {
	return lowerServing(ctx, "server", func(container map[string]any) {
		container["startupProbe"] = probe(ReadinessPath, startupPeriod, startupFailures)
		container["readinessProbe"] = probe(ReadinessPath, readinessPeriod, readyFailures)
		container["livenessProbe"] = probe(LivenessPath, livenessPeriod, livenessFailures)
	})
}

// lowerServing lowers what serves HTTP on ContainerPort, a server or an
// app (what names it in an error), as lowerDeployment says, with the
// probes probes sets on its container.
func lowerServing(ctx registry.PlatformContext, what string, probes func(container map[string]any)) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	if d.Exposed && env.Domain != "" {
		return registry.Lowered{}, registry.Unrealizable("%s %s is exposed under the domain %s, whose host, certificate and records the kubernetes target does not make yet (#634); expose it without a domain, through its LoadBalancer Service", what, d.Name, env.Domain)
	}
	out, p, err := lowerPod(ctx, []any{map[string]any{"name": "PORT", "value": fmt.Sprint(ContainerPort)}})
	if err != nil {
		return registry.Lowered{}, err
	}
	add := func(res ...*ir.Resource) { out.Resources = append(out.Resources, res...) }
	p.Container["ports"] = []any{map[string]any{"name": "http", "containerPort": ContainerPort, "protocol": "TCP"}}
	probes(p.Container)
	replicas := any(defaultReplicas)
	if n, ok := d.Settings["replicas"]; ok {
		replicas = n
	}
	add(deploymentNode(env, v, d, replicas, p))

	serviceType := "ClusterIP"
	if d.Exposed {
		serviceType = "LoadBalancer"
	}
	add(&ir.Resource{ID: d.Name + ".service", Type: TypeService, Properties: map[string]any{
		"metadata": metadata(env, v, d, d.ResourceName),
		"spec": map[string]any{
			"type":     serviceType,
			"selector": selector(d),
			"ports":    []any{map[string]any{"name": "http", "port": ServicePort, "targetPort": "http", "protocol": "TCP"}},
		},
	}})
	add(ingressPolicy(env, v, d, d.Exposed))
	return out, nil
}

// lowerPod lowers what every deployable that runs an image takes, a
// server, an app, a job, a worker or a deriver alike:
//
//   - a ServiceAccount named after it, the identity its pods run as and
//     the subject of the projected tokens it sends the servers it calls,
//     annotated as its settings say (a cloud's workload identity binds it
//     there);
//   - its pods' template: its image, with env, then its config as
//     environment variables, each secret field read from the Secret of
//     its name, each derived secret member from a Secret of its own
//     (SecretMemberNode), and a projected service account token,
//     audience the callee, for each server it calls (TokenVolumes), which
//     the token-file credential its edge derives reads.
//
// A deployable whose name is no DNS label, or that joins a private
// network, is unrealizable here.
func lowerPod(ctx registry.PlatformContext, env []any) (registry.Lowered, Pod, error) {
	d := ctx.Deployable
	stackEnv := ctx.Environment
	v := valuesOf(stackEnv)
	if base := kebab(d.Name); !dnsLabel(base) {
		return registry.Lowered{}, Pod{}, registry.Unrealizable("%s %s: its name on kubernetes, %s, is no DNS label of at most %d characters that begins with a letter; rename the deployable", d.Kind, d.Name, base, labelMax)
	}
	if len(d.Networks) > 0 {
		return registry.Lowered{}, Pod{}, registry.Unrealizable("%s %s joins a private network, which the kubernetes target does not attach yet (#634)", d.Kind, d.Name)
	}
	var out registry.Lowered
	add := func(res ...*ir.Resource) { out.Resources = append(out.Resources, res...) }

	account := d.Name + ".account"
	accountMeta := metadata(stackEnv, v, d, d.ResourceName)
	if annotations, ok := d.Settings["serviceAccountAnnotations"].(map[string]any); ok && len(annotations) > 0 {
		accountMeta["annotations"] = annotations
	}
	add(&ir.Resource{ID: account, Type: TypeServiceAccount, Phase: ir.PhaseInfrastructure, Properties: map[string]any{
		"metadata": accountMeta,
	}})

	bound, err := BindingEnv(d.Bindings, func(id string) string {
		return secretName(stackEnv.Stack, id)
	}, func(variable ir.DerivedVariable) *ir.Resource {
		name := resname.Join(d.ResourceName, "-", kebab(strings.ToLower(variable.Name)))
		return SecretMemberNode(d.Name+".secret."+variable.Name, metadata(stackEnv, v, d, name), variable)
	})
	if err != nil {
		return registry.Lowered{}, Pod{}, err
	}
	add(bound.Secrets...)
	envs := append(slices.Clone(env), bound.Env...)

	container := MainContainer(string(d.Kind), imageRepository(v, stackEnv.Stack, d.Name), d.Prebuilt, envs)
	memory := settingString(d.Settings, "memory", defaultMemory)
	container["resources"] = map[string]any{
		"requests": map[string]any{
			"cpu":    settingString(d.Settings, "cpu", defaultCPU),
			"memory": memory,
		},
		"limits": map[string]any{"memory": memory},
	}
	spec := map[string]any{
		"serviceAccountName": ir.Output{Resource: account, Name: "metadata.name"},
		"containers":         []any{container},
	}
	if bound.VerifiesCallers {
		// The callee fetches the cluster's keys with the pod's own token,
		// under the cluster's CA, both of which the kubelet mounts only
		// while this is on (section 21.4).
		spec["automountServiceAccountToken"] = true
	}
	volumes, mounts, err := TokenVolumes(d, "calls-")
	if err != nil {
		return registry.Lowered{}, Pod{}, err
	}
	if len(volumes) > 0 {
		spec["volumes"] = volumes
		container["volumeMounts"] = mounts
	}
	meta := map[string]any{"labels": labels(stackEnv, d)}
	if len(bound.Annotations) > 0 {
		meta["annotations"] = bound.Annotations
	}
	return out, Pod{Metadata: meta, Spec: spec, Container: container}, nil
}

// metadata is the metadata of a resource a deployable owns: its name, the
// environment's namespace and the deployable's labels.
func metadata(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, name any) map[string]any {
	return map[string]any{"name": name, "namespace": v.namespace, "labels": labels(env, d)}
}

// deploymentNode is a deployable's Deployment of replicas of its pods.
func deploymentNode(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, replicas any, p Pod) *ir.Resource {
	return &ir.Resource{ID: d.Name + ".deployment", Type: TypeDeployment, Properties: map[string]any{
		"metadata": metadata(env, v, d, d.ResourceName),
		"spec":     p.DeploymentSpec(replicas, selector(d)),
	}}
}

// ingressPolicy is a deployable's own NetworkPolicy, which admits no peer
// to its pods, or every peer when admitAll, for an exposed server. One
// rule with no peer admits every peer, outside the cluster too. It is
// infrastructure, so it is in place before the pods roll out.
func ingressPolicy(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, admitAll bool) *ir.Resource {
	policy := map[string]any{
		"podSelector": map[string]any{"matchLabels": selector(d)},
		"policyTypes": []any{"Ingress"},
	}
	if admitAll {
		policy["ingress"] = []any{map[string]any{}}
	}
	return &ir.Resource{ID: d.Name + ".ingress", Type: TypeNetworkPolicy, Phase: ir.PhaseInfrastructure, Properties: map[string]any{
		"metadata": metadata(env, v, d, resname.Join(d.ResourceName, "-ingress")),
		"spec":     policy,
	}}
}

// probe is an HTTP probe of the entrypoint's health check at path on the
// container's port.
func probe(path string, period, failures int) map[string]any {
	return map[string]any{
		"httpGet":          map[string]any{"path": path, "port": "http"},
		"periodSeconds":    period,
		"timeoutSeconds":   probeTimeout,
		"failureThreshold": failures,
	}
}

func settingString(settings map[string]any, key, def string) string {
	if s, ok := settings[key].(string); ok {
		return s
	}
	return def
}
