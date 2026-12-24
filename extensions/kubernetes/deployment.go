package kubernetes

import (
	"encoding/json"
	"fmt"
	"path"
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
	// containerPort is the port every server listens on, which the
	// container's PORT passes to its entrypoint (section 8.1).
	containerPort = 8080

	// servicePort is the port a server's Service takes its callers'
	// requests on, so its address needs none.
	servicePort = 80

	// The paths of the entrypoint's health checks (section 8.1):
	// readinessPath answers 200 while every database the server connects
	// to answers, and 503 while it drains; livenessPath answers 200 while
	// the process runs.
	readinessPath = "/readyz"
	livenessPath  = "/healthz"

	// The startup probe asks readinessPath every startupPeriod seconds and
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

	// tokenLifetime is the lifetime, in seconds, of the projected service
	// account token a caller sends (section 9.2): ten minutes, the least
	// Kubernetes issues. The kubelet replaces it at 80% of that, and the
	// caller's source reads the file again each minute.
	tokenLifetime = 600

	// callsTokenDir holds a caller's projected tokens, one directory per
	// callee: `<callsTokenDir>/<callee>/token`.
	callsTokenDir = "/var/run/secrets/superschematic.dev/calls"

	// secretKey is the key of a Kubernetes Secret that holds a secret
	// field's value, or a derived field's secret member's.
	secretKey = "value"
)

// The labels every resource of a deployable carries. nameLabel, the
// deployable's name in the environment, alone selects its pods.
const (
	nameLabel      = "app.kubernetes.io/name"
	partOfLabel    = "app.kubernetes.io/part-of"
	managedByLabel = "app.kubernetes.io/managed-by"
	managedBy      = "superschematic"
)

// deploymentName names a deployable's resources, its Deployment or
// CronJob, its Service, ServiceAccount and pods, after the deployable:
// `shop-api`, or `shop-api-pr` and the pr under a parameter.
func deploymentName(ctx registry.PlatformContext) any {
	return resname.Suffixed(ctx.Environment, kebab(ctx.Deployable.Name), "-")
}

// deploymentAddress is the server's Service's in-cluster DNS name, where
// every caller in the cluster reaches it, on servicePort:
// `http://shop-api.shop.svc.cluster.local`.
func deploymentAddress(ctx registry.PlatformContext) any {
	v := valuesOf(ctx.Environment)
	return resname.Join("http://", ctx.Deployable.ResourceName, ".", v.namespace, ".svc.", v.clusterDomain)
}

// selector is the labels that select a deployable's pods.
func selector(d ir.ResolvedDeployable) map[string]any {
	return map[string]any{nameLabel: d.ResourceName}
}

// labels are the labels of each resource a deployable owns.
func labels(env registry.StackEnvironment, d ir.ResolvedDeployable) map[string]any {
	return map[string]any{
		nameLabel:      d.ResourceName,
		partOfLabel:    kebab(env.Stack),
		managedByLabel: managedBy,
	}
}

// imageRepository is the registry path of a deployable's image, which the
// deploy pins to a digest (section 11.2): `<imageRepository>/<stack>/<deployable>`.
func imageRepository(v values, stack, deployable string) string {
	return v.imageRepository + "/" + kebab(stack) + "/" + kebab(deployable)
}

// secretName is the name of the Kubernetes Secret that holds a stack
// secret's value, under the key secretKey: the stack and the secret's id,
// `shop-payments-secrets-stripe-key`. The cluster's operator creates it in
// the environment's namespace (section 21.5).
func secretName(stack, secret string) string {
	return kebab(stack) + "-" + kebab(secret)
}

// lowerDeployment lowers a server to what lowerPod makes of it, a
// ServiceAccount and its pods' template, and:
//
//   - a Deployment of the pods, whose container listens on containerPort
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
		container["startupProbe"] = probe(readinessPath, startupPeriod, startupFailures)
		container["readinessProbe"] = probe(readinessPath, readinessPeriod, readyFailures)
		container["livenessProbe"] = probe(livenessPath, livenessPeriod, livenessFailures)
	})
}

// lowerServing lowers what serves HTTP on containerPort, a server or an
// app (what names it in an error), as lowerDeployment says, with the
// probes probes sets on its container.
func lowerServing(ctx registry.PlatformContext, what string, probes func(container map[string]any)) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	if d.Exposed && env.Domain != "" {
		return registry.Lowered{}, registry.Unrealizable("%s %s is exposed under the domain %s, whose host, certificate and records the kubernetes target does not make yet (#634); expose it without a domain, through its LoadBalancer Service", what, d.Name, env.Domain)
	}
	out, p, err := lowerPod(ctx, []any{map[string]any{"name": "PORT", "value": fmt.Sprint(containerPort)}})
	if err != nil {
		return registry.Lowered{}, err
	}
	add := func(res ...*ir.Resource) { out.Resources = append(out.Resources, res...) }
	p.container["ports"] = []any{map[string]any{"name": "http", "containerPort": containerPort, "protocol": "TCP"}}
	probes(p.container)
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
			"ports":    []any{map[string]any{"name": "http", "port": servicePort, "targetPort": "http", "protocol": "TCP"}},
		},
	}})
	add(ingressPolicy(env, v, d, d.Exposed))
	return out, nil
}

// pod is what lowerPod makes of a deployable's pods: their template's
// metadata, their spec, and their one container, which each platform
// completes.
type pod struct {
	metadata  map[string]any
	spec      map[string]any
	container map[string]any
}

// template is the pods' template, as a Deployment's or a Job's spec holds
// it.
func (p pod) template() map[string]any {
	return map[string]any{"metadata": p.metadata, "spec": p.spec}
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
//     (secretMemberNode), and a projected service account token,
//     audience the callee, for each server it calls (tokenVolumes), which
//     the token-file credential its edge derives reads.
//
// A deployable whose name is no DNS label, or that joins a private
// network, is unrealizable here.
func lowerPod(ctx registry.PlatformContext, env []any) (registry.Lowered, pod, error) {
	d := ctx.Deployable
	stackEnv := ctx.Environment
	v := valuesOf(stackEnv)
	if base := kebab(d.Name); !dnsLabel(base) {
		return registry.Lowered{}, pod{}, registry.Unrealizable("%s %s: its name on kubernetes, %s, is no DNS label of at most %d characters that begins with a letter; rename the deployable", d.Kind, d.Name, base, labelMax)
	}
	if len(d.Networks) > 0 {
		return registry.Lowered{}, pod{}, registry.Unrealizable("%s %s joins a private network, which the kubernetes target does not attach yet (#634)", d.Kind, d.Name)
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

	envs := slices.Clone(env)
	podAnnotations := map[string]any{}
	verifiesCallers := false
	for _, b := range d.Bindings {
		switch b.Source {
		case ir.BindingLiteral, ir.BindingPeer:
			value, err := envValue(b.Value)
			if err != nil {
				return registry.Lowered{}, pod{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			envs = append(envs, map[string]any{"name": b.Field, "value": value})
		case ir.BindingParameter:
			envs = append(envs, map[string]any{"name": b.Field, "value": ir.Parameter(b.Parameter)})
		case ir.BindingSecret:
			envs = append(envs, map[string]any{"name": b.Field, "valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": secretName(stackEnv.Stack, b.Secret), "key": secretKey},
			}})
		case ir.BindingDerived:
			verifiesCallers = verifiesCallers || b.CallersOf != ""
			vars, err := ir.DerivedVariables(b.Field, b.Value)
			if err != nil {
				return registry.Lowered{}, pod{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			for _, variable := range vars {
				if !variable.Secret {
					envs = append(envs, map[string]any{"name": variable.Name, "value": variable.Value})
					continue
				}
				node, ref := secretMemberNode(stackEnv, v, d, variable)
				add(node)
				envs = append(envs, map[string]any{"name": variable.Name, "valueFrom": map[string]any{"secretKeyRef": ref}})
				// A new value rolls the pods out, since a pod reads its
				// environment once.
				podAnnotations["superschematic.dev/secret."+strings.ToLower(variable.Name)] = ir.Output{Resource: node.ID, Name: "metadata.resourceVersion"}
			}
		default:
			return registry.Lowered{}, pod{}, fmt.Errorf("binding %s has source %q", b.Field, b.Source)
		}
	}

	img := imageRepository(v, stackEnv.Stack, d.Name)
	if d.Prebuilt != nil && d.Prebuilt.Image != "" {
		img = d.Prebuilt.Image
	}
	container := map[string]any{
		"name":  string(d.Kind),
		"image": img,
		"resources": map[string]any{
			"requests": map[string]any{
				"cpu":    settingString(d.Settings, "cpu", defaultCPU),
				"memory": settingString(d.Settings, "memory", defaultMemory),
			},
			"limits": map[string]any{"memory": settingString(d.Settings, "memory", defaultMemory)},
		},
	}
	if d.Prebuilt != nil && len(d.Prebuilt.Command) > 0 {
		cmds := make([]any, len(d.Prebuilt.Command))
		for i, c := range d.Prebuilt.Command {
			cmds[i] = c
		}
		container["command"] = cmds
	}
	if d.Prebuilt != nil && len(d.Prebuilt.Args) > 0 {
		args := make([]any, len(d.Prebuilt.Args))
		for i, a := range d.Prebuilt.Args {
			args[i] = a
		}
		container["args"] = args
	}
	if len(envs) > 0 {
		container["env"] = envs
	}
	spec := map[string]any{
		"serviceAccountName": ir.Output{Resource: account, Name: "metadata.name"},
		"containers":         []any{container},
	}
	if verifiesCallers {
		// The callee fetches the cluster's keys with the pod's own token,
		// under the cluster's CA, both of which the kubelet mounts only
		// while this is on (section 21.4).
		spec["automountServiceAccountToken"] = true
	}
	volumes, mounts, err := tokenVolumes(d)
	if err != nil {
		return registry.Lowered{}, pod{}, err
	}
	if len(volumes) > 0 {
		spec["volumes"] = volumes
		container["volumeMounts"] = mounts
	}
	meta := map[string]any{"labels": labels(stackEnv, d)}
	if len(podAnnotations) > 0 {
		meta["annotations"] = podAnnotations
	}
	return out, pod{metadata: meta, spec: spec, container: container}, nil
}

// metadata is the metadata of a resource a deployable owns: its name, the
// environment's namespace and the deployable's labels.
func metadata(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, name any) map[string]any {
	return map[string]any{"name": name, "namespace": v.namespace, "labels": labels(env, d)}
}

// deploymentNode is a deployable's Deployment of replicas of its pods.
func deploymentNode(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, replicas any, p pod) *ir.Resource {
	return &ir.Resource{ID: d.Name + ".deployment", Type: TypeDeployment, Properties: map[string]any{
		"metadata": metadata(env, v, d, d.ResourceName),
		"spec": map[string]any{
			"replicas": replicas,
			"selector": map[string]any{"matchLabels": selector(d)},
			"template": p.template(),
		},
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

// tokenVolumes returns the projected service account token volumes of a
// server's token-file credentials, one per file, and their mounts: each
// token's audience is the callee's address, which the credential's
// endpoint names and the callee's callers field lists as its audience
// (connectHTTP), with a lifetime of tokenLifetime. Two edges to two APIs
// of one callee share its file.
func tokenVolumes(d ir.ResolvedDeployable) (volumes, mounts []any, err error) {
	seen := map[string]bool{}
	for _, b := range d.Bindings {
		if b.Source != ir.BindingDerived || b.CallersOf != "" || b.CORSOf != "" {
			continue
		}
		value, _ := b.Value.(map[string]any)
		credential, _ := value["credential"].(map[string]any)
		if credential["source"] != string(ir.CredentialTokenFile) {
			continue
		}
		file, ok := credential["tokenFile"].(string)
		if !ok || !path.IsAbs(file) {
			return nil, nil, fmt.Errorf("binding %s: a token-file credential's tokenFile is %v; want an absolute path", b.Field, credential["tokenFile"])
		}
		if seen[file] {
			continue
		}
		seen[file] = true
		dir := path.Dir(file)
		name := "calls-" + path.Base(dir)
		if len(name) > labelMax {
			name = strings.TrimRight(name[:labelMax], "-")
		}
		volumes = append(volumes, map[string]any{
			"name": name,
			"projected": map[string]any{"sources": []any{map[string]any{
				"serviceAccountToken": map[string]any{
					"audience":          value["url"],
					"expirationSeconds": tokenLifetime,
					"path":              path.Base(file),
				},
			}}},
		})
		mounts = append(mounts, map[string]any{"name": name, "mountPath": dir, "readOnly": true})
	}
	return volumes, mounts, nil
}

// secretMemberNode returns a server's Secret for the variable of one
// secret member of a derived field (ir.DerivedVariable.Secret), such as
// the generic connector's private key (D63), whose value references an
// output of another node, and the container's secretKeyRef to it. The
// value never reaches the graph or the program as a plain value: Pulumi
// passes the output to the Secret, and keeps it encrypted in the state.
// The Secret is named after the server and the variable, so each member
// of a parameterized environment has its own.
func secretMemberNode(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, variable ir.DerivedVariable) (*ir.Resource, map[string]any) {
	id := d.Name + ".secret." + variable.Name
	return &ir.Resource{
		ID:    id,
		Type:  TypeSecret,
		Phase: ir.PhaseInfrastructure,
		Properties: map[string]any{
			"metadata": map[string]any{
				"name":      resname.Join(d.ResourceName, "-", kebab(strings.ToLower(variable.Name))),
				"namespace": v.namespace,
				"labels":    labels(env, d),
			},
			"type":       "Opaque",
			"stringData": map[string]any{secretKey: variable.Value},
		},
	}, map[string]any{
		"name": ir.Output{Resource: id, Name: "metadata.name"},
		"key":  secretKey,
	}
}

// envValue is a literal binding's value as an environment variable's: a
// string or a reference as it is, a number or a boolean in its JSON form.
func envValue(v any) (any, error) {
	switch v := v.(type) {
	case string, ir.Parameter, ir.Output, ir.Concat:
		return v, nil
	default:
		data, err := json.Marshal(v)
		return string(data), err
	}
}

func settingString(settings map[string]any, key, def string) string {
	if s, ok := settings[key].(string); ok {
		return s
	}
	return def
}
