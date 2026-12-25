package rustrestgen

import (
	"github.com/parable-work/superschematic/internal/generator/apigen"
)

// Share links in a Rust API (#1360). The build says which operations a link
// with nobody signed in may call (FieldDef.OpenToLinks); each other route
// that needs a caller answers it 401. On a server whose database keeps share
// links a public route resolves the one a request carries, too: it may have
// ended, and it still opens its row.

// applyShareLinks says of info whether a share link alone may call it, and
// whether its route, which needs no caller, resolves one.
func (o *APIOutput) applyShareLinks(endpoint apigen.EndpointInfo, info *EndpointInfo) {
	info.OpenToLinks = info.RequiresAuth && endpoint.Operation != nil && endpoint.Operation.OpenToLinks
	info.ResolvesLink = o.ResolvesLinks && !info.RequiresAuth && !info.ServiceOnly() && info.WebhookProvider == ""
}

// ReadsCaller reports whether the route's checks establish a caller: it
// needs one, or it resolves the share link of whoever it lets in.
func (e EndpointInfo) ReadsCaller() bool { return e.RequiresAuth || e.ResolvesLink }

// CallerCheck is the runtime's function that runs the route's service step
// and establishes its caller, for a route served without axum's layers.
func (e EndpointInfo) CallerCheck() string {
	switch {
	case e.OpenToLinks:
		return "check_service_and_auth_open_to_links"
	case e.ResolvesLink:
		return "check_service_and_link"
	}
	return "check_service_and_auth"
}

// OperationsOpenToLinks are the operations a share link with nobody signed
// in may call, as <namespace>.<name>, which the MCP endpoint offers it.
func (o *APIOutput) OperationsOpenToLinks() []string {
	var out []string
	for _, endpoint := range o.AllEndpoints() {
		if endpoint.OpenToLinks || endpoint.ResolvesLink {
			out = append(out, endpoint.OperationKey())
		}
	}
	return out
}
