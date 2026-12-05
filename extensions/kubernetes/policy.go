package kubernetes

import (
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// checkPublicOnlyIfExposed refuses, on behalf of a deployable that is not
// exposed or of no deployable at all, anything that admits traffic from
// outside the cluster or from every peer:
//
//   - a Service of type LoadBalancer or NodePort, or with external IPs;
//   - a NetworkPolicy with an ingress rule that names no peer, which
//     admits every one.
//
// An edge's NetworkPolicy names its caller, so it passes.
func checkPublicOnlyIfExposed(env *ir.ResolvedEnvironment) []string {
	exposed := func(res *ir.Resource) bool {
		return slices.ContainsFunc(res.Owners, func(owner string) bool {
			d := env.Deployable(owner)
			return d != nil && d.Exposed
		})
	}
	var out []string
	for _, res := range env.Resources.Resources {
		if exposed(res) {
			continue
		}
		owners := strings.Join(res.Owners, ", ")
		spec, _ := res.Properties["spec"].(map[string]any)
		switch res.Type {
		case TypeService:
			if t := spec["type"]; t == "LoadBalancer" || t == "NodePort" {
				out = append(out, fmt.Sprintf("Service %s of %s is of type %v, which takes traffic from outside the cluster, but %s is not exposed", res.ID, owners, t, owners))
			}
			if ips, ok := spec["externalIPs"].([]any); ok && len(ips) > 0 {
				out = append(out, fmt.Sprintf("Service %s of %s has external IPs, but %s is not exposed", res.ID, owners, owners))
			}
		case TypeNetworkPolicy:
			rules, _ := spec["ingress"].([]any)
			for i, rule := range rules {
				r, _ := rule.(map[string]any)
				if peers, ok := r["from"].([]any); !ok || len(peers) == 0 {
					out = append(out, fmt.Sprintf("NetworkPolicy %s of %s admits every peer in its ingress rule %d, but %s is not exposed", res.ID, owners, i, owners))
				}
			}
		}
	}
	return out
}
