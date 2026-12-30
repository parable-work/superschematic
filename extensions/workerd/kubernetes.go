package workerd

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

const clusterLabelKey = "superschematic.dev/workerd-cluster"

// Kubernetes lowering for `workerd` deployables (#1086):
//
// Emits pinned Pulumi `kubernetes` resources:
//   - Shared ServiceAccount (with optional workload-identity annotations for S3/GCS)
//   - Per-deployable Deployment running the workerd image with downward-API
//     `POD_IP` wired into `--cluster-addr $(POD_IP):7000` and
//     `--cluster-advertise $(POD_IP):7000` in cluster mode, `/readyz`
//     startup+readiness probes, `/healthz` liveness probe,
//     `WORKERD_CLUSTER_BUCKET`, `WORKERD_CLUSTER_KEY` (from Secret), and this
//     deployable's `WORKERD_SECRET_*` env vars (least-privilege Secrets),
//     with the D1 admin hook's token on a server that binds a D1 database
//   - Per-deployable HTTP Service (`ClusterIP`, or `LoadBalancer` only when exposed)
//   - Per-deployable HTTP NetworkPolicy enforcing `public-only-if-exposed`
//   - In cluster mode, shared headless cluster Service (`clusterIP: "None"`,
//     port 7000) and strict NetworkPolicy allowing port 7000 strictly between
//     pods of the same workerd cluster
func lowerKubernetesRuntime(ctx registry.PlatformContext, v envValues) (registry.Lowered, error) {
	env := ctx.Environment
	d := ctx.Deployable
	k8s := v.kubernetes
	clusterName := composedServiceName(env)
	depName := kebab(d.Name)
	ns := k8s.namespace

	podLabels := map[string]any{
		"app.kubernetes.io/name":       depName,
		"app.kubernetes.io/part-of":    kebab(env.Stack),
		"app.kubernetes.io/managed-by": "superschematic",
		clusterLabelKey:                clusterName,
	}
	podSelector := map[string]any{
		"app.kubernetes.io/name": depName,
	}
	clusterLabels := map[string]any{
		"app.kubernetes.io/name":       clusterName,
		"app.kubernetes.io/part-of":    kebab(env.Stack),
		"app.kubernetes.io/managed-by": "superschematic",
		clusterLabelKey:                clusterName,
	}
	clusterSelector := map[string]any{
		clusterLabelKey: clusterName,
	}

	var secrets []string
	var envVars []any

	for _, b := range d.Bindings {
		if b.Source == ir.BindingSecret && b.Secret != "" && !slices.Contains(secrets, b.Secret) {
			secrets = append(secrets, b.Secret)
		}
	}
	if v.telemetry != nil && v.telemetry.headersSecret != "" && !slices.Contains(secrets, v.telemetry.headersSecret) {
		secrets = append(secrets, v.telemetry.headersSecret)
	}
	if v.mode == ModeCluster && v.cluster != nil && v.cluster.keySecret != "" {
		if !slices.Contains(secrets, v.cluster.keySecret) {
			secrets = append(secrets, v.cluster.keySecret)
		}
	}
	slices.Sort(secrets)

	args := []any{
		"serve",
		"--experimental",
		"/app/wrangler.jsonc",
		"--data-dir",
		"/data",
		"--socket-addr",
		fmt.Sprintf("http=*:%d", v.port),
	}

	if v.mode == ModeCluster && v.cluster != nil {
		// Downward API POD_IP guarantees a private cluster pod IPv4 address.
		envVars = append(envVars,
			map[string]any{
				"name": "POD_IP",
				"valueFrom": map[string]any{
					"fieldRef": map[string]any{
						"fieldPath": "status.podIP",
					},
				},
			},
			map[string]any{
				"name":  "WORKERD_CLUSTER_BUCKET",
				"value": v.cluster.bucket,
			},
			map[string]any{
				"name": "WORKERD_CLUSTER_KEY",
				"valueFrom": map[string]any{
					"secretKeyRef": map[string]any{
						"name": secretK8sName(env.Stack, v.cluster.keySecret),
						"key":  "value",
					},
				},
			},
		)
		clusterAddr := fmt.Sprintf("$(POD_IP):%d", v.cluster.port)
		args = append(args, "--cluster-addr", clusterAddr, "--cluster-advertise", clusterAddr)
	}

	for _, sec := range secrets {
		if v.mode == ModeCluster && v.cluster != nil && sec == v.cluster.keySecret {
			continue
		}
		envVars = append(envVars, map[string]any{
			"name": workerdconfig.SecretEnvVar(sec),
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{
					"name": secretK8sName(env.Stack, sec),
					"key":  "value",
				},
			},
		})
	}

	// The D1 admin hook's token (migrations.go), from a Secret the operator
	// may create: without it the pod starts and the hook answers 404. It is
	// not among the environment's secrets, which a deploy checks have a
	// value.
	if d.Kind == ir.DeployableServer && slices.ContainsFunc(d.Bindings, bindsD1) {
		envVars = append(envVars, map[string]any{
			"name": workerdconfig.SecretEnvVar(workerdconfig.MigrateTokenSecret),
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{
					"name":     secretK8sName(env.Stack, workerdconfig.MigrateTokenSecret),
					"key":      "value",
					"optional": true,
				},
			},
		})
	}

	ports := []any{
		map[string]any{"name": "http", "containerPort": v.port, "protocol": "TCP"},
	}
	if v.mode == ModeCluster && v.cluster != nil {
		ports = append(ports, map[string]any{"name": "cluster", "containerPort": v.cluster.port, "protocol": "TCP"})
	}

	imageRef := fmt.Sprintf("%s/%s/%s:latest", k8s.imageRepository, kebab(env.Stack), kebab(env.Name))

	saMeta := map[string]any{
		"name":      clusterName,
		"namespace": ns,
		"labels":    clusterLabels,
	}
	if len(k8s.serviceAccountAnnotations) > 0 {
		saMeta["annotations"] = sortedStringMap(k8s.serviceAccountAnnotations)
	}

	container := map[string]any{
		"name":  "workerd",
		"image": imageRef,
		"args":  args,
		"ports": ports,
		"resources": map[string]any{
			"requests": map[string]any{"cpu": k8s.cpu, "memory": k8s.memory},
			"limits":   map[string]any{"memory": k8s.memory},
		},
		"startupProbe": map[string]any{
			"httpGet":          map[string]any{"path": "/readyz", "port": v.port},
			"periodSeconds":    5,
			"failureThreshold": 24,
			"timeoutSeconds":   4,
		},
		"readinessProbe": map[string]any{
			"httpGet":          map[string]any{"path": "/readyz", "port": v.port},
			"periodSeconds":    5,
			"failureThreshold": 2,
			"timeoutSeconds":   4,
		},
		"livenessProbe": map[string]any{
			"httpGet":          map[string]any{"path": "/healthz", "port": v.port},
			"periodSeconds":    15,
			"failureThreshold": 3,
			"timeoutSeconds":   4,
		},
	}
	if len(envVars) > 0 {
		container["env"] = envVars
	}

	isPublic := d.Exposed || d.Kind == ir.DeployableSite
	serviceType := "ClusterIP"
	if isPublic {
		serviceType = "LoadBalancer"
	}

	resources := []*ir.Resource{
		{
			ID:    clusterName + ".serviceaccount",
			Type:  kubernetes.TypeServiceAccount,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"metadata": saMeta,
			},
		},
		{
			ID:   d.Name + ".deployment",
			Type: kubernetes.TypeDeployment,
			Properties: map[string]any{
				"metadata": map[string]any{
					"name":      depName,
					"namespace": ns,
					"labels":    podLabels,
				},
				"spec": map[string]any{
					"replicas": k8s.replicas,
					"selector": map[string]any{"matchLabels": podSelector},
					"template": map[string]any{
						"metadata": map[string]any{"labels": podLabels},
						"spec": map[string]any{
							"serviceAccountName": clusterName,
							"containers":         []any{container},
						},
					},
				},
			},
		},
	}

	if d.Kind == ir.DeployableServer || d.Kind == ir.DeployableSite {
		resources = append(resources, &ir.Resource{
			ID:   d.Name + ".service",
			Type: kubernetes.TypeService,
			Properties: map[string]any{
				"metadata": map[string]any{
					"name":      depName,
					"namespace": ns,
					"labels":    podLabels,
				},
				"spec": map[string]any{
					"type":     serviceType,
					"selector": podSelector,
					"ports": []any{
						map[string]any{"name": "http", "port": 80, "targetPort": v.port, "protocol": "TCP"},
					},
				},
			},
		})
		httpRule := map[string]any{
			"ports": []any{map[string]any{"protocol": "TCP", "port": v.port}},
		}
		if !isPublic {
			httpRule["from"] = []any{map[string]any{"podSelector": map[string]any{"matchLabels": clusterSelector}}}
		}
		resources = append(resources, &ir.Resource{
			ID:   d.Name + ".http-netpol",
			Type: kubernetes.TypeNetworkPolicy,
			Properties: map[string]any{
				"metadata": map[string]any{
					"name":      depName + "-http",
					"namespace": ns,
					"labels":    podLabels,
				},
				"spec": map[string]any{
					"podSelector": map[string]any{"matchLabels": podSelector},
					"policyTypes": []any{"Ingress"},
					"ingress":     []any{httpRule},
				},
			},
		})
	}

	if v.mode == ModeCluster && v.cluster != nil {
		// Shared headless Service and strict peer-to-peer NetworkPolicy on the
		// cluster port (default 7000).
		resources = append(resources,
			&ir.Resource{
				ID:    clusterName + ".cluster-service",
				Type:  kubernetes.TypeService,
				Phase: ir.PhaseInfrastructure,
				Properties: map[string]any{
					"metadata": map[string]any{
						"name":      clusterName + "-cluster",
						"namespace": ns,
						"labels":    clusterLabels,
					},
					"spec": map[string]any{
						"clusterIP": "None",
						"selector":  clusterSelector,
						"ports": []any{
							map[string]any{"name": "cluster", "port": v.cluster.port, "targetPort": v.cluster.port, "protocol": "TCP"},
						},
					},
				},
			},
			&ir.Resource{
				ID:    clusterName + ".cluster-netpol",
				Type:  kubernetes.TypeNetworkPolicy,
				Phase: ir.PhaseInfrastructure,
				Properties: map[string]any{
					"metadata": map[string]any{
						"name":      clusterName + "-cluster",
						"namespace": ns,
						"labels":    clusterLabels,
					},
					"spec": map[string]any{
						"podSelector": map[string]any{"matchLabels": clusterSelector},
						"policyTypes": []any{"Ingress"},
						"ingress": []any{
							map[string]any{
								"from": []any{
									map[string]any{"podSelector": map[string]any{"matchLabels": clusterSelector}},
								},
								"ports": []any{
									map[string]any{"protocol": "TCP", "port": v.cluster.port},
								},
							},
						},
					},
				},
			},
		)
	}

	return registry.Lowered{
		Resources: resources,
		Secrets:   secrets,
	}, nil
}

// bindsD1 reports whether a binding is a D1 database's (connectD1).
func bindsD1(b *ir.Binding) bool {
	value, _ := b.Value.(map[string]any)
	return b.Source == ir.BindingDerived && value["d1"] != nil
}
