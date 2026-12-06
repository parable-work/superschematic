package kubernetes

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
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

// deploymentName names a server's Deployment, Service, ServiceAccount and
// pods after the deployable: `shop-api`, or `shop-api-pr` and the pr under
// a parameter.
func deploymentName(ctx registry.PlatformContext) any {
	return suffixed(ctx.Environment, kebab(ctx.Deployable.Name), "-")
}

// deploymentAddress is the server's Service's in-cluster DNS name, where
// every caller in the cluster reaches it, on servicePort:
// `http://shop-api.shop.svc.cluster.local`.
func deploymentAddress(ctx registry.PlatformContext) any {
	v := valuesOf(ctx.Environment)
	return join("http://", ctx.Deployable.ResourceName, ".", v.namespace, ".svc.", v.clusterDomain)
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

// imageRepository is the registry path of a server's image, which the
// deploy pins to a digest (section 11.2): `<imageRepository>/<stack>/<server>`.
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

// lowerDeployment lowers a server to:
//
//   - a ServiceAccount named after it, the identity its pods run as and
//     the subject of the projected tokens it sends its callees, annotated
//     as its settings say (a cloud's workload identity binds it there);
//   - a Deployment of its image, with its config as environment
//     variables, each secret field read from the Secret of its name, each
//     derived secret member from a Secret of its own (secretMemberNodes),
//     and a projected service account token, audience the callee, for
//     each server it calls (tokenVolumes), which the token-file
//     credential its edge derives reads;
//   - a Service in front of its pods: ClusterIP, or LoadBalancer for an
//     exposed server, which takes traffic from outside the cluster;
//   - a NetworkPolicy that admits no peer to its pods, or every peer for
//     an exposed server; each http edge to it adds one that admits its
//     caller (connectHTTP).
//
// A server whose name is no DNS label, that joins a private network, or
// that is exposed under a domain, which needs a host and a certificate,
// is unrealizable here.
func lowerDeployment(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	if base := kebab(d.Name); !dnsLabel(base) {
		return registry.Lowered{}, registry.Unrealizable("server %s: its name on kubernetes, %s, is no DNS label of at most %d characters that begins with a letter; rename the deployable", d.Name, base, labelMax)
	}
	if len(d.Networks) > 0 {
		return registry.Lowered{}, registry.Unrealizable("server %s joins a private network, which the kubernetes target does not attach yet (#634)", d.Name)
	}
	if d.Exposed && env.Domain != "" {
		return registry.Lowered{}, registry.Unrealizable("server %s is exposed under the domain %s, whose host, certificate and records the kubernetes target does not make yet (#634); expose it without a domain, through its LoadBalancer Service", d.Name, env.Domain)
	}
	meta := func(name any) map[string]any {
		return map[string]any{"name": name, "namespace": v.namespace, "labels": labels(env, d)}
	}
	var out registry.Lowered
	add := func(res ...*ir.Resource) { out.Resources = append(out.Resources, res...) }

	account := d.Name + ".account"
	accountMeta := meta(d.ResourceName)
	if annotations, ok := d.Settings["serviceAccountAnnotations"].(map[string]any); ok && len(annotations) > 0 {
		accountMeta["annotations"] = annotations
	}
	add(&ir.Resource{ID: account, Type: TypeServiceAccount, Phase: ir.PhaseInfrastructure, Properties: map[string]any{
		"metadata": accountMeta,
	}})

	envs := []any{map[string]any{"name": "PORT", "value": fmt.Sprint(containerPort)}}
	podAnnotations := map[string]any{}
	verifiesCallers := false
	for _, b := range d.Bindings {
		switch b.Source {
		case ir.BindingLiteral, ir.BindingPeer:
			value, err := envValue(b.Value)
			if err != nil {
				return registry.Lowered{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			envs = append(envs, map[string]any{"name": b.Field, "value": value})
		case ir.BindingParameter:
			envs = append(envs, map[string]any{"name": b.Field, "value": ir.Parameter(b.Parameter)})
		case ir.BindingSecret:
			envs = append(envs, map[string]any{"name": b.Field, "valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": secretName(env.Stack, b.Secret), "key": secretKey},
			}})
		case ir.BindingDerived:
			verifiesCallers = verifiesCallers || b.CallersOf != ""
			vars, err := ir.DerivedVariables(b.Field, b.Value)
			if err != nil {
				return registry.Lowered{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			for _, variable := range vars {
				if !variable.Secret {
					envs = append(envs, map[string]any{"name": variable.Name, "value": variable.Value})
					continue
				}
				node, ref := secretMemberNode(env, v, d, variable)
				add(node)
				envs = append(envs, map[string]any{"name": variable.Name, "valueFrom": map[string]any{"secretKeyRef": ref}})
				// A new value rolls the pods out, since a pod reads its
				// environment once.
				podAnnotations["superschematic.dev/secret."+strings.ToLower(variable.Name)] = ir.Output{Resource: node.ID, Name: "metadata.resourceVersion"}
			}
		default:
			return registry.Lowered{}, fmt.Errorf("binding %s has source %q", b.Field, b.Source)
		}
	}

	container := map[string]any{
		"name":  "server",
		"image": imageRepository(v, env.Stack, d.Name),
		"ports": []any{map[string]any{"name": "http", "containerPort": containerPort, "protocol": "TCP"}},
		"env":   envs,
		"resources": map[string]any{
			"requests": map[string]any{
				"cpu":    settingString(d.Settings, "cpu", defaultCPU),
				"memory": settingString(d.Settings, "memory", defaultMemory),
			},
			"limits": map[string]any{"memory": settingString(d.Settings, "memory", defaultMemory)},
		},
		"startupProbe":   probe(readinessPath, startupPeriod, startupFailures),
		"readinessProbe": probe(readinessPath, readinessPeriod, readyFailures),
		"livenessProbe":  probe(livenessPath, livenessPeriod, livenessFailures),
	}
	podSpec := map[string]any{
		"serviceAccountName": ir.Output{Resource: account, Name: "metadata.name"},
		"containers":         []any{container},
	}
	if verifiesCallers {
		// The callee fetches the cluster's keys with the pod's own token,
		// under the cluster's CA, both of which the kubelet mounts only
		// while this is on (section 21.4).
		podSpec["automountServiceAccountToken"] = true
	}
	volumes, mounts, err := tokenVolumes(d)
	if err != nil {
		return registry.Lowered{}, err
	}
	if len(volumes) > 0 {
		podSpec["volumes"] = volumes
		container["volumeMounts"] = mounts
	}
	template := map[string]any{"labels": labels(env, d)}
	if len(podAnnotations) > 0 {
		template["annotations"] = podAnnotations
	}
	replicas := any(defaultReplicas)
	if n, ok := d.Settings["replicas"]; ok {
		replicas = n
	}
	add(&ir.Resource{ID: d.Name + ".deployment", Type: TypeDeployment, Properties: map[string]any{
		"metadata": meta(d.ResourceName),
		"spec": map[string]any{
			"replicas": replicas,
			"selector": map[string]any{"matchLabels": selector(d)},
			"template": map[string]any{"metadata": template, "spec": podSpec},
		},
	}})

	serviceType := "ClusterIP"
	if d.Exposed {
		serviceType = "LoadBalancer"
	}
	add(&ir.Resource{ID: d.Name + ".service", Type: TypeService, Properties: map[string]any{
		"metadata": meta(d.ResourceName),
		"spec": map[string]any{
			"type":     serviceType,
			"selector": selector(d),
			"ports":    []any{map[string]any{"name": "http", "port": servicePort, "targetPort": "http", "protocol": "TCP"}},
		},
	}})

	policy := map[string]any{
		"podSelector": map[string]any{"matchLabels": selector(d)},
		"policyTypes": []any{"Ingress"},
	}
	if d.Exposed {
		// One rule with no peer admits every peer, outside the cluster too.
		policy["ingress"] = []any{map[string]any{}}
	}
	add(&ir.Resource{ID: d.Name + ".ingress", Type: TypeNetworkPolicy, Phase: ir.PhaseInfrastructure, Properties: map[string]any{
		"metadata": meta(join(d.ResourceName, "-ingress")),
		"spec":     policy,
	}})
	return out, nil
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
				"name":      join(d.ResourceName, "-", kebab(strings.ToLower(variable.Name))),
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
