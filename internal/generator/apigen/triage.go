package apigen

import (
	"fmt"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// The inbound path's triage (#746, D157), the operations the loader adds to a
// @triageOperations set, are the build's to serve: the Go server's router
// mounts each at its route behind the steps any route runs, from the set's
// clause, on the handler factory of any route, whose call is a method of
// triage.go rather than of the implementation. Each method runs the inbound
// path (Config.Inbound, wired from Deps.Inbound) as the request's caller. The
// OpenAPI document, the SDKs, the permission catalog and the tool documents
// read them as any other operation, so they stay in APIOutput.Endpoints, and
// ImplementedOutput moves them to APIOutput.TriageEndpoints for the Go
// server's writers.

// TriageOperation is the triage operation the endpoint serves (#746), or nil.
func (e EndpointInfo) TriageOperation() *ir.TriageOperation {
	if e.Operation == nil {
		return nil
	}
	return e.Operation.TriageOperation
}

// triageDatabase is the database whose inbound path's triage the endpoints
// serve, the API's database, or "" when none serves it.
func triageDatabase(endpoints []EndpointInfo) string {
	for _, ep := range endpoints {
		if op := ep.TriageOperation(); op != nil && op.Database != "" {
			return op.Database
		}
	}
	return ""
}

// HasTriageOperations reports whether the API serves the inbound path's
// triage: an endpoint the loader added for a @triageOperations set.
func (o *APIOutput) HasTriageOperations() bool {
	return slices.ContainsFunc(o.Endpoints, func(ep EndpointInfo) bool { return ep.TriageOperation() != nil })
}

// HasTriageEndpoints reports whether the Go server serves the inbound path's
// triage: one of its TriageEndpoints in the view ImplementedOutput returns, or
// of its Endpoints that it would move there. Its Config then takes the inbound
// path (Config.Inbound), and the module holds triage.go.
func (o *APIOutput) HasTriageEndpoints() bool {
	return len(o.TriageEndpoints) > 0 || o.HasTriageOperations()
}

// TriageUsesPaging reports whether a triage endpoint in the view is paginated
// (the list operation), so triage.go imports paging.
func (o *APIOutput) TriageUsesPaging() bool {
	return slices.ContainsFunc(o.TriageEndpoints, func(ep EndpointInfo) bool { return ep.Page != nil })
}

// checkTriage refuses a Go server whose triage operations it cannot serve:
// IR the loader did not fill, or Deps whose Wiring holds no inbound path.
func (o *APIOutput) checkTriage() error {
	for _, list := range [][]EndpointInfo{o.Endpoints, o.TriageEndpoints} {
		for _, ep := range list {
			op := ep.TriageOperation()
			if op == nil {
				continue
			}
			owner := ep.Namespace + "." + ep.Name
			if op.Database == "" || op.Messages == "" || op.Party == "" || op.Operation == "" {
				return fmt.Errorf("apigen: %s serves triage (#746) and its marker is not whole (database %q, messages %q, party %q, operation %q); the loader fills it, so load the schema before generating", owner, op.Database, op.Messages, op.Party, op.Operation)
			}
			if o.Deps.Database != op.Database || o.Deps.ORMModule == "" {
				return fmt.Errorf("apigen: %s serves triage of %s, and the Go server's Deps hold the ORM of %q (#746)", o.SchemaName, op.Database, o.Deps.Database)
			}
			if o.Deps.Wiring == nil || !o.Deps.Wiring.Inbound {
				return fmt.Errorf("apigen: %s serves the inbound path's triage (@triageOperations on %s), which runs through Deps.Inbound, and its Deps.Wiring holds no inbound path (#746)", o.SchemaName, op.Database)
			}
		}
	}
	return nil
}
