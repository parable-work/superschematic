package workerd

import (
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

const clusterLabelKey = "superschematic.dev/workerd-cluster"

// defaultStorage is the size of the disk a single-node environment keeps
// its data on, unless it sets kubernetes.storage.
const defaultStorage = "10Gi"

// Kubernetes lowering for `workerd` deployables (#1086).
//
// The environment's servers, jobs, workers and site are one bundle, which
// one image runs: its /readyz answers for every server, a call between two
// of them stays in the process, and each process fires every schedule. So
// the environment has one Deployment, and each deployable lowers to the same
// nodes, which resolution keeps once with all of them their owners:
//   - a ServiceAccount (with optional workload-identity annotations for S3/GCS)
//   - a Deployment running the image, with `/readyz` startup+readiness
//     probes, a `/healthz` liveness probe, and every deployable's
//     `WORKERD_SECRET_*` variables from Secrets, a Postgres database's
//     connection string among them, with the D1 admin hook's token when a
//     D1 database is bound. The image's own command starts
//     workerd; in cluster mode the pod adds the downward-API `POD_IP`, wired
//     into `--cluster-addr $(POD_IP):7000` and `--cluster-advertise
//     $(POD_IP):7000`, with `WORKERD_CLUSTER_BUCKET` and
//     `WORKERD_CLUSTER_KEY` (from a Secret)
//   - in single mode, a PersistentVolumeClaim for the state workerd keeps on
//     disk. One pod holds it: a rollout stops the old pod before it starts
//     the new one, and PolicySingleReplica refuses a second replica
//   - with a server or a site, an HTTP Service at the deployables' address
//     (`ClusterIP`, or `LoadBalancer` when one of them is exposed), and an
//     HTTP NetworkPolicy enforcing `public-only-if-exposed`. The bundle of an
//     environment with a public Service answers for its exposed servers alone
//   - in cluster mode, a headless cluster Service (`clusterIP: "None"`, port
//     7000) and a strict NetworkPolicy allowing port 7000 strictly between
//     the cluster's pods
func lowerKubernetesRuntime(ctx registry.PlatformContext, v envValues) (registry.Lowered, error) {
	env := ctx.Environment
	k8s := v.kubernetes
	name := composedServiceName(env)
	bundled := bundledDeployables(ctx.Deployables)
	urlSecrets := postgresURLSecrets(ctx.Deployables)
	bound, err := boundSecrets(bundled, v, urlSecrets)
	if err != nil {
		return registry.Lowered{}, err
	}
	// own are the secrets this deployable reads, which makes it one of their
	// readers; the pod takes every deployable's.
	own, err := boundSecrets([]ir.ResolvedDeployable{ctx.Deployable}, v, urlSecrets)
	if err != nil {
		return registry.Lowered{}, err
	}

	labels := map[string]any{
		"app.kubernetes.io/name":       name,
		"app.kubernetes.io/part-of":    kebab(env.Stack),
		"app.kubernetes.io/managed-by": "superschematic",
		clusterLabelKey:                name,
	}
	selector := map[string]any{clusterLabelKey: name}
	metadata := func(name string) map[string]any {
		return map[string]any{"name": name, "namespace": k8s.namespace, "labels": labels}
	}

	container := map[string]any{
		"name":  "workerd",
		"image": fmt.Sprintf("%s/%s/%s:latest", k8s.imageRepository, kebab(env.Stack), kebab(env.Name)),
		"resources": map[string]any{
			"requests": map[string]any{"cpu": k8s.cpu, "memory": k8s.memory},
			"limits":   map[string]any{"memory": k8s.memory},
		},
		"startupProbe":   httpProbe("/readyz", v.port, 5, 24),
		"readinessProbe": httpProbe("/readyz", v.port, 5, 2),
		"livenessProbe":  httpProbe("/healthz", v.port, 15, 3),
	}
	ports := []any{map[string]any{"name": "http", "containerPort": v.port, "protocol": "TCP"}}
	envVars := []any{}
	pod := map[string]any{
		"serviceAccountName": name,
		"containers":         []any{container},
	}
	spec := map[string]any{
		"replicas": k8s.replicas,
		"selector": map[string]any{"matchLabels": selector},
		"template": map[string]any{
			"metadata": map[string]any{"labels": labels},
			"spec":     pod,
		},
	}

	account := metadata(name)
	if len(k8s.serviceAccountAnnotations) > 0 {
		account["annotations"] = sortedStringMap(k8s.serviceAccountAnnotations)
	}
	resources := []*ir.Resource{
		{
			ID:         name + ".serviceaccount",
			Type:       kubernetes.TypeServiceAccount,
			Phase:      ir.PhaseInfrastructure,
			Properties: map[string]any{"metadata": account},
		},
		{
			ID:         name + ".deployment",
			Type:       kubernetes.TypeDeployment,
			Properties: map[string]any{"metadata": metadata(name), "spec": spec},
		},
	}

	clustered := v.mode == ModeCluster && v.cluster != nil
	if clustered {
		// Downward API POD_IP guarantees a private cluster pod IPv4 address.
		envVars = append(envVars,
			map[string]any{
				"name":      "POD_IP",
				"valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "status.podIP"}},
			},
			map[string]any{"name": "WORKERD_CLUSTER_BUCKET", "value": v.cluster.bucket},
			secretVar("WORKERD_CLUSTER_KEY", env.Stack, v.cluster.keySecret, false),
		)
		addr := fmt.Sprintf("$(POD_IP):%d", v.cluster.port)
		container["args"] = []any{"--cluster-addr", addr, "--cluster-advertise", addr}
		ports = append(ports, map[string]any{"name": "cluster", "containerPort": v.cluster.port, "protocol": "TCP"})
	} else if keepsState(ctx.Deployables) {
		claim := name + "-data"
		request := map[string]any{
			"accessModes": []any{"ReadWriteOnce"},
			"resources":   map[string]any{"requests": map[string]any{"storage": k8s.storage}},
		}
		if k8s.storageClass != "" {
			request["storageClassName"] = k8s.storageClass
		}
		resources = append(resources, &ir.Resource{
			ID:         name + ".data",
			Type:       kubernetes.TypeVolumeClaim,
			Phase:      ir.PhaseInfrastructure,
			Properties: map[string]any{"metadata": metadata(claim), "spec": request},
		})
		spec["strategy"] = map[string]any{"type": "Recreate"}
		// The volume is the image's user's to write.
		pod["securityContext"] = map[string]any{"fsGroup": workerdconfig.ImageUser}
		pod["volumes"] = []any{map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": claim}}}
		container["volumeMounts"] = dataMounts(v.isolateMode, readsURLSecret(bound, urlSecrets))
	}

	for _, id := range bound {
		if clustered && id == v.cluster.keySecret {
			continue
		}
		envVars = append(envVars, secretVar(workerdconfig.SecretEnvVar(id), env.Stack, id, false))
	}
	// The D1 admin hook's token (migrations.go), from a Secret the operator
	// may create: without it the pod starts and the hook refuses every
	// request. It is not among the environment's secrets, which a deploy
	// checks have a value.
	if slices.ContainsFunc(bundled, func(d ir.ResolvedDeployable) bool { return slices.ContainsFunc(d.Bindings, bindsD1) }) {
		variable := workerdconfig.SecretEnvVar(workerdconfig.MigrateTokenSecret)
		if v.isolateMode == IsolateModeMulti {
			variable = workerdconfig.MigrateTokenBinding
		}
		envVars = append(envVars, secretVar(variable, env.Stack, workerdconfig.MigrateTokenSecret, true))
	}
	container["ports"] = ports
	if len(envVars) > 0 {
		container["env"] = envVars
	}

	if slices.ContainsFunc(bundled, servesHTTP) {
		public := slices.ContainsFunc(bundled, isPublic)
		serviceType := "ClusterIP"
		httpRule := map[string]any{"ports": []any{map[string]any{"protocol": "TCP", "port": v.port}}}
		if public {
			serviceType = "LoadBalancer"
		} else {
			httpRule["from"] = []any{map[string]any{"podSelector": map[string]any{"matchLabels": selector}}}
		}
		resources = append(resources,
			&ir.Resource{
				ID:   name + ".service",
				Type: kubernetes.TypeService,
				Properties: map[string]any{
					"metadata": metadata(name),
					"spec": map[string]any{
						"type":     serviceType,
						"selector": selector,
						"ports":    []any{map[string]any{"name": "http", "port": 80, "targetPort": v.port, "protocol": "TCP"}},
					},
				},
			},
			&ir.Resource{
				ID:   name + ".http-netpol",
				Type: kubernetes.TypeNetworkPolicy,
				Properties: map[string]any{
					"metadata": metadata(name + "-http"),
					"spec": map[string]any{
						"podSelector": map[string]any{"matchLabels": selector},
						"policyTypes": []any{"Ingress"},
						"ingress":     []any{httpRule},
					},
				},
			},
		)
	}

	if clustered {
		// Headless Service and strict peer-to-peer NetworkPolicy on the
		// cluster port (default 7000).
		resources = append(resources,
			&ir.Resource{
				ID:    name + ".cluster-service",
				Type:  kubernetes.TypeService,
				Phase: ir.PhaseInfrastructure,
				Properties: map[string]any{
					"metadata": metadata(name + "-cluster"),
					"spec": map[string]any{
						"clusterIP": "None",
						"selector":  selector,
						"ports": []any{
							map[string]any{"name": "cluster", "port": v.cluster.port, "targetPort": v.cluster.port, "protocol": "TCP"},
						},
					},
				},
			},
			&ir.Resource{
				ID:    name + ".cluster-netpol",
				Type:  kubernetes.TypeNetworkPolicy,
				Phase: ir.PhaseInfrastructure,
				Properties: map[string]any{
					"metadata": metadata(name + "-cluster"),
					"spec": map[string]any{
						"podSelector": map[string]any{"matchLabels": selector},
						"policyTypes": []any{"Ingress"},
						"ingress": []any{map[string]any{
							"from":  []any{map[string]any{"podSelector": map[string]any{"matchLabels": selector}}},
							"ports": []any{map[string]any{"protocol": "TCP", "port": v.cluster.port}},
						}},
					},
				},
			},
		)
	}

	return registry.Lowered{Resources: resources, Secrets: own}, nil
}

// bundledDeployables are the deployables the environment's bundle runs: its
// servers, jobs, workers and site on this target, less a worker that is off.
func bundledDeployables(all []ir.ResolvedDeployable) []ir.ResolvedDeployable {
	var out []ir.ResolvedDeployable
	for _, d := range all {
		switch d.Platform {
		case Server, Cron, Site:
			out = append(out, d)
		case Drainer:
			if !drainerOff(d) {
				out = append(out, d)
			}
		}
	}
	return out
}

// keepsState reports whether workerd keeps state of the environment's on
// disk: a D1 database, a bucket, a memory store, or a job's or a worker's
// Workflow.
func keepsState(all []ir.ResolvedDeployable) bool {
	return slices.ContainsFunc(all, func(d ir.ResolvedDeployable) bool {
		switch d.Platform {
		case D1, R2, MemoryStore, Cron:
			return true
		case Drainer:
			return !drainerOff(d)
		}
		return false
	})
}

func servesHTTP(d ir.ResolvedDeployable) bool {
	return d.Kind == ir.DeployableServer || d.Kind == ir.DeployableSite
}

func isPublic(d ir.ResolvedDeployable) bool {
	return servesHTTP(d) && (d.Exposed || d.Kind == ir.DeployableSite)
}

// boundSecrets are the IDs, sorted, of the secrets deployables read, the ones
// that hold the connection strings of their Postgres databases among them
// (postgresURLSecrets), and of the ones the environment's telemetry and
// cluster do.
func boundSecrets(deployables []ir.ResolvedDeployable, v envValues, urlSecrets map[string]string) ([]string, error) {
	var out []string
	for _, d := range deployables {
		for _, b := range d.Bindings {
			switch b.Source {
			case ir.BindingSecret:
				if b.Secret != "" {
					out = append(out, b.Secret)
				}
			case ir.BindingDerived:
				vars, err := ir.DerivedVariables(b.Field, b.Value)
				if err != nil {
					return nil, fmt.Errorf("workerd: %s: binding %s: %w", d.Name, b.Field, err)
				}
				for _, dv := range vars {
					if secret := urlSecret(dv, urlSecrets); secret != "" {
						out = append(out, secret)
					}
				}
			}
		}
	}
	if v.telemetry != nil && v.telemetry.headersSecret != "" {
		out = append(out, v.telemetry.headersSecret)
	}
	if v.mode == ModeCluster && v.cluster != nil && v.cluster.keySecret != "" {
		out = append(out, v.cluster.keySecret)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// readsURLSecret reports whether one of the secrets holds a Postgres
// database's connection string.
func readsURLSecret(secrets []string, urlSecrets map[string]string) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(urlSecrets)), func(id string) bool { return slices.Contains(secrets, id) })
}

// secretVar is a container's variable read from the Secret that holds a
// stack secret.
func secretVar(variable, stack, id string, optional bool) map[string]any {
	ref := map[string]any{"name": secretK8sName(stack, id), "key": "value"}
	if optional {
		ref["optional"] = true
	}
	return map[string]any{"name": variable, "valueFrom": map[string]any{"secretKeyRef": ref}}
}

// dataMounts mounts the volume "data" where the image keeps its state. A
// composed bundle that reaches Postgres is configured by a workerd.capnp, as
// a multi-isolate one is, not a wrangler.jsonc: workerd then refuses to start
// without the directories of its disk services, and the kubelet makes each
// subPath. The composed one's are where workerd keeps the same data for a
// wrangler.jsonc, so the volume holds it through a change of the one to the
// other.
func dataMounts(isolateMode string, postgres bool) []any {
	mount := func(path, subPath string) any {
		out := map[string]any{"name": "data", "mountPath": path}
		if subPath != "" {
			out["subPath"] = subPath
		}
		return out
	}
	var out []any
	var dirs []string
	switch {
	case isolateMode == IsolateModeMulti:
		dirs = workerdconfig.IsolateDataDirs()
	case postgres:
		out = append(out, mount(workerdconfig.ImageIsolateDataDir, ""))
		dirs = workerdconfig.ComposedDataDirs()
	default:
		return []any{mount(workerdconfig.ImageDataDir, "")}
	}
	for _, dir := range dirs {
		out = append(out, mount(workerdconfig.ImageIsolateDataDir+"/"+dir, dir))
	}
	return out
}

func httpProbe(path string, port, period, failures int) map[string]any {
	return map[string]any{
		"httpGet":          map[string]any{"path": path, "port": port},
		"periodSeconds":    period,
		"failureThreshold": failures,
		"timeoutSeconds":   4,
	}
}

// bindsD1 reports whether a binding is a D1 database's (connectD1).
func bindsD1(b *ir.Binding) bool {
	value, _ := b.Value.(map[string]any)
	return b.Source == ir.BindingDerived && value["d1"] != nil
}
