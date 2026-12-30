package stack

import (
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The APIs of other stacks an environment calls (ir.StackUse;
// docs/stack-model.md, section 9.2). A service an environment's `uses`
// names has no deployable here, so no connector joins its caller to it: the
// core composes the edge's value from the entry, and the caller's platform
// gives the service credential.

// externalConnector is the connector environment.json names for an edge to
// an API outside the stack, which no registered connector serves.
const externalConnector = "external"

// connectExternal gives an edge to an API outside the stack its value: the
// address, the entry's `url` or an output of the other stack, and for an
// http edge whose entry names an audience, the service credential for it.
// An entry with no audience derives no credential, whichever address it
// has: the audience the callee's platform gives it is the other stack's to
// know, and an output that stack may not have written fails the deploy.
func (r *resolver) connectExternal(e *edge) (registry.Connected, bool) {
	service := e.res.Service.Name
	ext, ok := r.externalServices[service]
	if !ok {
		r.fail(CodeLowering, "edge %s references external service %s, which no uses entry provides", e.res.ID, service)
		return registry.Connected{}, false
	}
	var out registry.Connected
	var url any = ext.use.URL
	if ext.use.URL == "" {
		nodeID := "external." + ext.alias + "." + service
		exportKey := "exports.service." + service + ".address"
		if e.res.Kind == ir.EdgeSite {
			exportKey = "exports.service." + service + ".publicAddress"
		}
		out.Resources = []*ir.Resource{{
			ID:             nodeID,
			Type:           "superschematic:stack:ExternalService",
			Phase:          ir.PhaseInfrastructure,
			ExternalStack:  ext.alias,
			ExternalOutput: exportKey,
		}}
		url = ir.Output{Resource: nodeID, Name: "address"}
	}
	if e.res.Kind == ir.EdgeSite {
		if ext.use.Audience != "" && !r.serverCalls(ext.alias) {
			r.fail(CodeUnrealizable, "environment %s sets audience on uses.%s, whose services only sites call, such as %s, which calls %s; a browser sends no service credential, so remove audience", r.envName(), ext.alias, e.from.res.Name, service)
			return registry.Connected{}, false
		}
		out.Value = ir.SiteEndpoint{URL: url}
		return out, true
	}
	endpoint := ir.ServiceEndpoint{URL: url}
	if ext.use.Audience != "" {
		if give := e.from.platform.ExternalCredential; give != nil {
			endpoint.Credential = give(r.platformContext(e.from), ext.use.Audience)
		}
		if endpoint.Credential == nil {
			r.fail(CodeUnrealizable, "environment %s sets audience on uses.%s for the calls %s %s makes to %s, but platform %s makes no service credential for an API outside the stack; remove audience, and the calls carry none", r.envName(), ext.alias, e.from.res.Kind, e.from.res.Name, service, e.from.platform.Name)
			return registry.Connected{}, false
		}
	}
	out.Value = endpoint
	return out, true
}

// serverCalls reports whether a deployable that runs code calls a service
// of the `uses` entry alias.
func (r *resolver) serverCalls(alias string) bool {
	for _, e := range r.edges {
		if e.to == nil && e.res.Kind == ir.EdgeHTTP && r.externalServices[e.res.Service.Name].alias == alias {
			return true
		}
	}
	return false
}
