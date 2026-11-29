package gcp

import (
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// The target's policy rules (section 5.2), each a check over the resolved
// environment and its resource graph. Resolution runs them last, after the
// graph validated, and refuses the environment on any finding.

// checkHighAvailability refuses, in an environment whose values set
// production, a Cloud SQL instance that is not regional, so a zone's
// outage does not take a production database down. A member of a
// parameterized environment inherits its instance and is not checked here.
func checkHighAvailability(env *ir.ResolvedEnvironment) []string {
	if env.Values["production"] != true {
		return nil
	}
	var out []string
	for _, res := range env.Resources.Resources {
		if res.Type != TypeInstance || res.Inherited {
			continue
		}
		settings, _ := res.Properties["settings"].(map[string]any)
		if settings["availabilityType"] != "REGIONAL" {
			out = append(out, fmt.Sprintf("Cloud SQL instance %s of %s is not highly available; a production database sets highAvailability: true", res.ID, strings.Join(res.Owners, ", ")))
		}
	}
	return out
}

// publicMembers are the IAM members that stand for anyone.
var publicMembers = []string{"allUsers", "allAuthenticatedUsers"}

// checkNothingPublic refuses anything that admits the public on behalf of
// a deployable that is not exposed, or of no deployable at all. A site is
// always exposed (D55), so its load balancer and its bucket's grant to
// allUsers pass:
//
//   - a Cloud Run service of an internal server that takes traffic from
//     outside, or whose invoker check is off. A server a site's origin
//     serves (D91) may take traffic from load balancers with its check
//     off, and nothing else from outside;
//   - a load balancer's address or forwarding rule;
//   - an IAM grant to allUsers or allAuthenticatedUsers;
//   - a Cloud SQL instance that authorizes connections from anywhere.
func checkNothingPublic(env *ir.ResolvedEnvironment) []string {
	exposed := func(res *ir.Resource) bool {
		return slices.ContainsFunc(res.Owners, func(owner string) bool {
			d := env.Deployable(owner)
			return d != nil && d.Exposed
		})
	}
	inOrigin := func(res *ir.Resource) bool {
		return slices.ContainsFunc(res.Owners, func(owner string) bool {
			d := env.Deployable(owner)
			return d != nil && len(d.Origins) > 0
		})
	}
	var out []string
	for _, res := range env.Resources.Resources {
		// Private network sidecars run on loopback inside the pod namespace and
		// must never expose ingress ports, even on an exposed service.
		out = append(out, checkSidecarPorts(res)...)
		if exposed(res) {
			continue
		}
		owners := strings.Join(res.Owners, ", ")
		switch res.Type {
		case TypeService:
			if ingress := res.Properties["ingress"]; inOrigin(res) {
				if ingress != ingressLoadBalancer {
					out = append(out, fmt.Sprintf("Cloud Run service %s of %s takes %v, but %s is reached through a site's origin alone, from its load balancer", res.ID, owners, ingress, owners))
				}
				continue
			} else if ingress != ingressInternal {
				out = append(out, fmt.Sprintf("Cloud Run service %s of %s takes %v, but %s is not exposed", res.ID, owners, ingress, owners))
			}
			if res.Properties["invokerIamDisabled"] == true {
				out = append(out, fmt.Sprintf("Cloud Run service %s of %s admits callers without the invoker check, but %s is not exposed", res.ID, owners, owners))
			}
		case TypeGlobalAddress, TypeForwardingRule:
			out = append(out, fmt.Sprintf("load balancer %s of %s is public, but %s is not an exposed server", res.ID, owners, owners))
		case TypeInstance:
			settings, _ := res.Properties["settings"].(map[string]any)
			ip, _ := settings["ipConfiguration"].(map[string]any)
			networks, _ := ip["authorizedNetworks"].([]any)
			for _, n := range networks {
				if network, _ := n.(map[string]any); network["value"] == "0.0.0.0/0" {
					out = append(out, fmt.Sprintf("Cloud SQL instance %s of %s authorizes connections from 0.0.0.0/0", res.ID, owners))
				}
			}
		}
		if member, ok := res.Properties["member"].(string); ok && slices.Contains(publicMembers, member) {
			out = append(out, fmt.Sprintf("%s grants %v to %s on behalf of %s, which is not an exposed server", res.ID, res.Properties["role"], member, owners))
		}
		members, _ := res.Properties["members"].([]any)
		for _, m := range members {
			if member, ok := m.(string); ok && slices.Contains(publicMembers, member) {
				out = append(out, fmt.Sprintf("%s grants %v to %s on behalf of %s, which is not an exposed server", res.ID, res.Properties["role"], member, owners))
			}
		}
	}
	return out
}

// checkSidecarPorts refuses any private network sidecar container that opens
// ingress ports on a Cloud Run service, job, or worker pool.
func checkSidecarPorts(res *ir.Resource) []string {
	var containers []any
	switch res.Type {
	case TypeService, TypeWorkerPool:
		tmpl, _ := res.Properties["template"].(map[string]any)
		containers, _ = tmpl["containers"].([]any)
	case TypeJob:
		outer, _ := res.Properties["template"].(map[string]any)
		inner, _ := outer["template"].(map[string]any)
		containers, _ = inner["containers"].([]any)
	default:
		return nil
	}
	var out []string
	for _, item := range containers {
		c, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := c["name"].(string)
		if !strings.HasPrefix(name, "net-") {
			continue
		}
		ports, has := c["ports"]
		if !has || ports == nil {
			continue
		}
		if list, ok := ports.([]any); ok && len(list) == 0 {
			continue
		}
		if m, ok := ports.(map[string]any); ok && len(m) == 0 {
			continue
		}
		out = append(out, fmt.Sprintf("Cloud Run %s %s sidecar container %s opens ingress ports, which private network sidecars must not do", res.Type, res.ID, name))
	}
	return out
}
