package gke

import (
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
)

// checkPublicOnlyIfExposed refuses LoadBalancer Services or Gateway HTTPRoutes
// owned by a deployable that is not exposed.
func checkPublicOnlyIfExposed(env *ir.ResolvedEnvironment) []string {
	exposed := map[string]bool{}
	for _, d := range env.Deployables {
		if d.Exposed {
			exposed[d.Name] = true
		}
	}
	anyExposed := func(owners []string) bool {
		return slices.ContainsFunc(owners, func(o string) bool { return exposed[o] })
	}
	var out []string
	for _, res := range env.Resources.Resources {
		if anyExposed(res.Owners) {
			continue
		}
		if res.Type == kubernetes.TypeService {
			if spec, ok := res.Properties["spec"].(map[string]any); ok && spec["type"] == "LoadBalancer" {
				out = append(out, fmt.Sprintf("%s: LoadBalancer Service created for a deployable that is not exposed", res.ID))
			}
		}
		if res.Type == TypeHTTPRoute {
			out = append(out, fmt.Sprintf("%s: Gateway HTTPRoute created for a deployable that is not exposed", res.ID))
		}
		if res.Type == TypeConfigGroup {
			if objs, ok := res.Properties["objs"].([]any); ok {
				for _, raw := range objs {
					if obj, ok := raw.(map[string]any); ok && obj["kind"] == "HTTPRoute" {
						out = append(out, fmt.Sprintf("%s: Gateway HTTPRoute created for a deployable that is not exposed", res.ID))
					}
				}
			}
		}
	}
	return out
}

// checkNoWildcardRBAC refuses wildcard ("*") verbs or resources in Role or
// ClusterRole manifests so every GKE deployable stays least-privilege.
func checkNoWildcardRBAC(env *ir.ResolvedEnvironment) []string {
	var out []string
	for _, res := range env.Resources.Resources {
		if res.Type != TypeRole && res.Type != TypeClusterRole {
			continue
		}
		rules, ok := res.Properties["rules"].([]any)
		if !ok {
			continue
		}
		for i, raw := range rules {
			rule, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			for _, field := range []string{"resources", "verbs"} {
				list, _ := rule[field].([]any)
				for _, item := range list {
					if s, _ := item.(string); s == "*" {
						out = append(out, fmt.Sprintf("%s: rule[%d].%s uses wildcard \"*\"; list explicit resources and verbs", res.ID, i, field))
					}
				}
			}
		}
	}
	return out
}

// checkProductionHA enforces HA Cloud SQL instances when gke values set production: true.
func checkProductionHA(env *ir.ResolvedEnvironment) []string {
	prod, _ := env.Values["production"].(bool)
	if !prod {
		return nil
	}
	var out []string
	for _, res := range env.Resources.Resources {
		if res.Type != gcp.TypeInstance {
			continue
		}
		settings, _ := res.Properties["settings"].(map[string]any)
		if avail, _ := settings["availabilityType"].(string); avail != "REGIONAL" {
			out = append(out, fmt.Sprintf("%s: production GKE environment requires REGIONAL (highAvailability: true) Cloud SQL instance", res.ID))
		}
	}
	return out
}

// checkConfigMapOwners refuses, in a parameterized environment, a workload
// that names a ConfigMap another workload's configMaps setting makes. The
// member's is named under its parameters, which only its own workload's
// references follow (configMapNames), so this one would read the parent's
// or none.
func checkConfigMapOwners(env *ir.ResolvedEnvironment) []string {
	if len(env.Parameters) == 0 {
		return nil
	}
	runs := func(d *ir.ResolvedDeployable) bool { return isEnabled(*d) && (d.App == nil || d.App.Enabled) }
	owners := map[string]string{}
	for _, d := range env.Deployables {
		if runs(d) {
			for name := range inlineConfigMaps(d.Settings) {
				owners[name] = d.Name
			}
		}
	}
	var out []string
	for _, d := range env.Deployables {
		if !runs(d) {
			continue
		}
		own := inlineConfigMaps(d.Settings)
		for _, name := range slices.Sorted(maps.Keys(configMapReferences(d.Settings))) {
			if owner := owners[name]; owner != "" && !own[name] {
				out = append(out, fmt.Sprintf("%s: reads ConfigMap %s, which the configMaps setting of %s makes; in a parameterized environment only %s can read it, so give %s one of its own, under another name, in its configMaps", d.Name, name, owner, owner, d.Name))
			}
		}
	}
	return out
}
