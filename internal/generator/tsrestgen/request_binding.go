package tsrestgen

// Implemented reports whether the router runs the endpoint as a method of
// the API's Implementations: every endpoint but one a handler of the
// runtime's, or of the service's own, serves (a user model's operation, a
// @manualRouteRegistration one, and the behavior, table, graph, row
// feature, active grants, share link, invitation, triage, erasure and moderation operations, an
// importer's start and cancel, and the batches and exports).
func (e EndpointInfo) Implemented() bool {
	return !e.Manual() && e.Behavior == nil && e.Table == nil && e.Graph == nil && e.RowFeature == nil &&
		e.AccessGrants == nil && e.Share == nil && e.Triage == nil && e.Erasure == nil && e.Moderation == nil && e.Import == nil && e.Batch == nil && e.Export == nil
}

// ImplementsOperations reports whether the router runs an operation as a
// method of Implementations. Its handlers then read the request's
// implementations (requestImplementations): the binding's, on a router
// that binds each request (RouterOptions.bind, #1094), else the ones
// buildRouter was given. buildRequestRouter, which is given none, then
// refuses a binding that names none.
func (o *APIOutput) ImplementsOperations() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Implemented() {
			return true
		}
	}
	return false
}
