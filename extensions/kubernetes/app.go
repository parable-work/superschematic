package kubernetes

import (
	"fmt"

	"github.com/parable-work/superschematic/registry"
)

// The app platform (D78, section 21.2): an app is the project's own HTTP
// program over its API's Deps, which runs as a server does, as a
// Deployment of its image behind a Service, with a ServiceAccount of its
// own and a NetworkPolicy that admits no peer, or every peer when the
// stack exposes it (lowerServing). Its edges are its API's, connected by
// the app platform's connectors as a server's are; no deployable calls an
// app, so no edge admits a caller to it.

// appAddress is an app's Service's in-cluster address, as a server's
// (deploymentAddress), or none for an app the environment turns off,
// which has no Service.
func appAddress(ctx registry.PlatformContext) any {
	if app := ctx.Deployable.App; app == nil || !app.Enabled || !app.IsHTTP() {
		return nil
	}
	return deploymentAddress(ctx)
}

// lowerApp lowers an app as a server is lowered (lowerServing), with one
// difference: the app's program answers none of the entrypoint's health
// paths, so its probes ask the readiness path its `@app` declares
// (#654), or, when it declares none, its port:
//
//   - with a readiness path, a GET of it is the startup probe, on the
//     entrypoint's /readyz schedule, so a pod takes traffic once its
//     program says it is ready, and the readiness probe, so a pod whose
//     program answers otherwise leaves the Service until it answers 200
//     again. The liveness probe is a TCP connection to the port: a
//     program may answer the path with 503 while a database it reaches is
//     down, and the kubelet would restart a pod that waits for it;
//   - with none, each probe is a TCP connection to the port, which passes
//     once the program listens, whatever its pools reach.
//
// An app the environment turns off lowers to nothing, as on Cloudflare:
// no ServiceAccount, no Deployment and no Service, so nothing references
// its address, which it has none of.
func lowerApp(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	if d.App == nil {
		return registry.Lowered{}, fmt.Errorf("app %s has no run", d.Name)
	}
	if !d.App.Enabled {
		return registry.Lowered{}, nil
	}
	if !d.App.IsHTTP() {
		out, p, err := lowerPod(ctx, nil)
		if err != nil {
			return registry.Lowered{}, err
		}
		replicas := any(defaultReplicas)
		if n, ok := d.Settings["replicas"]; ok {
			replicas = n
		}
		out.Resources = append(out.Resources, deploymentNode(ctx.Environment, valuesOf(ctx.Environment), d, replicas, p))
		out.Resources = append(out.Resources, ingressPolicy(ctx.Environment, valuesOf(ctx.Environment), d, false))
		return out, nil
	}
	return lowerServing(ctx, "app", func(container map[string]any) {
		if path := d.App.Readiness; path != "" {
			container["startupProbe"] = probe(path, startupPeriod, startupFailures)
			container["readinessProbe"] = probe(path, readinessPeriod, readyFailures)
		} else {
			container["startupProbe"] = tcpProbe(startupPeriod, startupFailures)
			container["readinessProbe"] = tcpProbe(readinessPeriod, readyFailures)
		}
		container["livenessProbe"] = tcpProbe(livenessPeriod, livenessFailures)
	})
}

// tcpProbe is a TCP probe of the container's port.
func tcpProbe(period, failures int) map[string]any {
	return map[string]any{
		"tcpSocket":        map[string]any{"port": "http"},
		"periodSeconds":    period,
		"timeoutSeconds":   probeTimeout,
		"failureThreshold": failures,
	}
}
