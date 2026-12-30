package workerd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
)

// checkClusterOptIn enforces safe opt-in and valid object-storage schemes for
// workerd cluster mode (#1086):
//   - `mode: "cluster"` requires `experimentalCluster: true` and `cluster.bucket`
//   - `cluster.bucket` must use `s3://` or `gs://` (Azure Blob Storage is unsupported by workerd)
//   - `cluster` configuration is refused when `mode` is not `"cluster"`
func checkClusterOptIn(env *ir.ResolvedEnvironment) []string {
	v := valuesFromMap(env.Values)
	var out []string
	if v.mode == ModeCluster {
		if v.isolateMode == IsolateModeMulti {
			out = append(out, fmt.Sprintf("environment %s combines workerd.mode = %q with workerd.isolateMode = %q; bucket-backed clustering requires isolateMode: %q (wrangler.jsonc)", env.Environment, ModeCluster, IsolateModeMulti, IsolateModeComposed))
		}
		if !v.experimentalCluster {
			out = append(out, fmt.Sprintf("environment %s sets workerd.mode = %q without workerd.experimentalCluster = true; clustered workerd is experimental and requires explicit opt-in", env.Environment, ModeCluster))
		}
		if v.cluster == nil || strings.TrimSpace(v.cluster.bucket) == "" {
			out = append(out, fmt.Sprintf("environment %s sets workerd.mode = %q without workerd.cluster.bucket; set an s3:// or gs:// bucket URL supporting conditional writes", env.Environment, ModeCluster))
		} else if !strings.HasPrefix(v.cluster.bucket, "s3://") && !strings.HasPrefix(v.cluster.bucket, "gs://") {
			out = append(out, fmt.Sprintf("environment %s sets workerd.cluster.bucket = %q; workerd clustering supports only s3:// (S3/R2/MinIO) or gs:// (Google Cloud Storage) buckets with conditional writes", env.Environment, v.cluster.bucket))
		}
	} else if v.cluster != nil {
		out = append(out, fmt.Sprintf("environment %s configures workerd.cluster while workerd.mode is %q; set mode: %q and experimentalCluster: true to enable clustering", env.Environment, v.mode, ModeCluster))
	}
	return out
}

// checkNoKVOrCFQueues refuses Cloudflare KV or Cloudflare Queues bindings on
// the workerd target (unsupported in workerd cluster mode; superschematic uses
// SQL-table queues + Workflows + SQLite Durable Objects instead).
func checkNoKVOrCFQueues(env *ir.ResolvedEnvironment) []string {
	if env.Resources == nil {
		return nil
	}
	var out []string
	for _, res := range env.Resources.Resources {
		if res == nil {
			continue
		}
		lowerType := strings.ToLower(res.Type)
		if strings.Contains(lowerType, "workerskv") || strings.Contains(lowerType, "queue") {
			out = append(out, fmt.Sprintf("resource %s has type %s, which is not supported by the self-hosted workerd target (use D1/MemoryStore and SQL-table queues instead)", res.ID, res.Type))
		}
		bindings, _ := res.Properties["bindings"].([]any)
		for _, raw := range bindings {
			m, _ := raw.(map[string]any)
			bt, _ := m["type"].(string)
			if bt == "kv_namespace" || bt == "queue" {
				out = append(out, fmt.Sprintf("resource %s binds %q of type %q, which is not supported by the self-hosted workerd target", res.ID, m["name"], bt))
			}
		}
	}
	return out
}

// checkPublicOnlyIfExposed enforces the `public-only-if-exposed` invariant on
// any lowered Kubernetes Services and NetworkPolicies, including guaranteeing
// that the cluster peer NetworkPolicy (port 7000) never admits external peers.
func checkPublicOnlyIfExposed(env *ir.ResolvedEnvironment) []string {
	if env.Resources == nil {
		return nil
	}
	exposed := func(res *ir.Resource) bool {
		return slices.ContainsFunc(res.Owners, func(owner string) bool {
			d := env.Deployable(owner)
			return d != nil && (d.Exposed || d.Kind == ir.DeployableSite)
		})
	}
	var out []string
	for _, res := range env.Resources.Resources {
		if res == nil {
			continue
		}
		owners := strings.Join(res.Owners, ", ")
		spec, _ := res.Properties["spec"].(map[string]any)
		switch res.Type {
		case kubernetes.TypeService:
			if exposed(res) {
				continue
			}
			if t := spec["type"]; t == "LoadBalancer" || t == "NodePort" {
				out = append(out, fmt.Sprintf("Service %s of %s is of type %v, which takes traffic from outside the cluster, but %s is not exposed", res.ID, owners, t, owners))
			}
			if ips, ok := spec["externalIPs"].([]any); ok && len(ips) > 0 {
				out = append(out, fmt.Sprintf("Service %s of %s has external IPs, but %s is not exposed", res.ID, owners, owners))
			}
		case kubernetes.TypeNetworkPolicy:
			isClusterPolicy := strings.HasSuffix(res.ID, ".cluster-netpol")
			if !isClusterPolicy && exposed(res) {
				continue
			}
			rules, _ := spec["ingress"].([]any)
			for i, rule := range rules {
				r, _ := rule.(map[string]any)
				if peers, ok := r["from"].([]any); !ok || len(peers) == 0 {
					if isClusterPolicy {
						out = append(out, fmt.Sprintf("NetworkPolicy %s admits every peer on the internal workerd cluster port; cluster traffic must be restricted to cluster replicas only", res.ID))
					} else {
						out = append(out, fmt.Sprintf("NetworkPolicy %s of %s admits every peer in its ingress rule %d, but %s is not exposed", res.ID, owners, i, owners))
					}
				}
			}
		}
	}
	return out
}

// checkNoUntrustedSandbox enforces the explicit non-goal from #1086: workerd
// is not a hardened multi-tenant sandbox for untrusted code execution without a
// VM/OS boundary, so binding an `agent-runs` local/workerd sandbox provider on
// a workerd deployable is refused.
func checkNoUntrustedSandbox(env *ir.ResolvedEnvironment) []string {
	var out []string
	for _, d := range env.Deployables {
		if d.Platform != Server && d.Platform != Cron && d.Platform != Drainer {
			continue
		}
		for _, p := range d.Providers {
			if strings.EqualFold(p.Slot, "SANDBOX") && (strings.Contains(strings.ToLower(p.Provider), "workerd") || strings.Contains(strings.ToLower(p.Provider), "local-sandbox")) {
				out = append(out, fmt.Sprintf("deployable %s binds SANDBOX to %q on the workerd target; workerd is not a hardened untrusted-code sandbox (run untrusted agent sandboxes in a VM/container sandbox provider)", d.Name, p.Provider))
			}
		}
	}
	return out
}

// checkOneSite refuses more than one Site in a composed workerd environment.
func checkOneSite(env *ir.ResolvedEnvironment) []string {
	var sites []string
	for _, d := range env.Deployables {
		if d.Kind == ir.DeployableSite && d.Platform == Site {
			sites = append(sites, d.Name)
		}
	}
	if len(sites) <= 1 {
		return nil
	}
	return []string{fmt.Sprintf("environment %s declares %d sites (%s), but a composed workerd bundle serves one site origin", env.Environment, len(sites), strings.Join(sites, ", "))}
}

// checkSingleReplica refuses more than one replica of a single-mode
// environment on Kubernetes that keeps state: each workerd would hold
// databases of its own, and fire every schedule.
func checkSingleReplica(env *ir.ResolvedEnvironment) []string {
	v := valuesFromMap(env.Values)
	if v.kubernetes == nil || v.kubernetes.replicas <= 1 || v.mode == ModeCluster {
		return nil
	}
	deployables := make([]ir.ResolvedDeployable, len(env.Deployables))
	for i, d := range env.Deployables {
		deployables[i] = *d
	}
	if !keepsState(deployables) {
		return nil
	}
	return []string{fmt.Sprintf("environment %s sets workerd.kubernetes.replicas = %d with workerd.mode = %q, and it keeps D1 databases, buckets, memory stores or workflows on disk, which replicas do not share; run one replica, or set mode: %q", env.Environment, v.kubernetes.replicas, v.mode, ModeCluster)}
}
