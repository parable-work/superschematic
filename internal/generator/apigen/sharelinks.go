package apigen

import (
	ir "github.com/parable-work/superschematic/ir"
)

// databaseSchema is the database the API's Deps hold, or nil.
func (o *APIOutput) databaseSchema() *ir.Schema {
	if o == nil || o.tables == nil || o.Deps.Database == "" {
		return nil
	}
	return o.tables.dependencies[o.Deps.Database]
}

// HasShareLinks reports whether the API's database keeps share links
// (#1360): its routes then resolve the Share-Link header, and each that
// needs a caller says whether a link alone is one.
func (o *APIOutput) HasShareLinks() bool {
	db := o.databaseSchema()
	return db != nil && db.ShareLinksTable() != nil
}

// LinkGate is the step of a route that needs a caller after the one that
// establishes it, in an API whose database keeps share links (#1360): the
// route takes a request that holds a link and no other credential as the
// link's, or answers it 401 as one with no credential. It is "" for every
// other API and route. The routes, their rechecks and the MCP tools ask it
// here, so that they agree.
func (r routeData) LinkGate() string {
	if !r.Output.HasShareLinks() || !r.RequiresAuth {
		return ""
	}
	if r.Operation.AdmitsLink() {
		return "\nadmitShareLink,"
	}
	return "\nrefuseShareLink,"
}

// PublicLinkStep are the steps of a route that needs no caller, in an API
// whose database keeps share links (#1360): a request that holds a link is
// refused once it has ended, runs as the caller its credential names, who
// gains what the link opens, and is the link's own without one. It is ""
// for a route no link opens, where a request with one is nobody's, as it is
// without, and for the operations of the user model: whoever holds a link
// that ended, or one to accept, still signs in.
func (r routeData) PublicLinkStep() string {
	if !r.Output.HasShareLinks() || r.RequiresAuth || r.IdentityOperation != "" || r.ServiceCallers != nil || !r.Operation.AdmitsLink() {
		return ""
	}
	return "\nonShareLink(cfg.AuthMiddleware),\nadmitShareLink,"
}

// RefusesLinkAlone reports whether the endpoint is one tools/list leaves out
// for a link alone (#1360).
func (r routeData) RefusesLinkAlone() bool {
	return r.Output.HasShareLinks() && r.RequiresAuth && !r.Operation.AdmitsLink()
}
