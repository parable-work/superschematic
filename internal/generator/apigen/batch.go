package apigen

import (
	"fmt"
	"slices"
)

// A batch (#819) runs an operation of a table (D106) or of a behavior (D103)
// once for each id of its request, and an export (#820) streams every row
// of a table's list. The loader adds both as operations of their own
// (internal/loader/batchops), so the SDKs, the tools and the OpenAPI
// document read them as any other, and they stay in APIOutput.Endpoints;
// ImplementedOutput moves them to APIOutput.RepeatedEndpoints for the Go
// server's writers, whose handlers call what serves the operation they
// repeat.

// repeats reports whether the endpoint is a batch or an export.
func (e EndpointInfo) repeats() bool {
	return e.Operation != nil && (e.Operation.BatchOperation != nil || e.Operation.ExportOperation != nil)
}

// Exports reports whether the endpoint is an export (#820), which answers its
// rows as the lines of a stream (BinaryStream): an SDK's method yields each,
// a value of OutputType, and fails at the last line of one cut short.
func (e EndpointInfo) Exports() bool {
	return e.Operation != nil && e.Operation.ExportOperation != nil
}

// bindRepeated moves the batches and the exports among view's Endpoints to
// RepeatedEndpoints, each with the endpoint it repeats. One of an operation
// the project implements (EndpointInfo.TableByHand) stays, to be implemented
// too: no generated handler serves a row of it.
func (o *APIOutput) bindRepeated() error {
	served := map[string]*EndpointInfo{}
	for _, list := range [][]EndpointInfo{o.TableEndpoints, o.BehaviorEndpoints} {
		for i := range list {
			served[list[i].Namespace+"."+list[i].Name] = &list[i]
		}
	}
	implemented := make([]EndpointInfo, 0, len(o.Endpoints))
	for _, endpoint := range o.Endpoints {
		if !endpoint.repeats() {
			implemented = append(implemented, endpoint)
			continue
		}
		var name string
		if batch := endpoint.Operation.BatchOperation; batch != nil {
			name = batch.Operation
		} else {
			name = endpoint.Operation.ExportOperation.Operation
		}
		of := served[endpoint.Namespace+"."+name]
		switch {
		case of == nil:
			implemented = append(implemented, endpoint)
			continue
		case endpoint.Operation.BatchOperation != nil:
			endpoint.BatchOf = of
		case of.Page == nil:
			return fmt.Errorf("apigen: %s.%s exports %s, which is no paged list", endpoint.Namespace, endpoint.Name, name)
		default:
			// The handler reads the list's page and sort itself, its filter
			// as the list's type, and holds only the first page's read to
			// the @timeout, whose middleware keeps a response until it is
			// whole.
			endpoint.ExportOf = of
			endpoint.Filter, endpoint.Sort, endpoint.Page = of.Filter, nil, nil
			endpoint.QueryParams = of.ArgQueryParams()
			endpoint.ExportTimeout, endpoint.Timeout = endpoint.Timeout, nil
		}
		o.RepeatedEndpoints = append(o.RepeatedEndpoints, endpoint)
	}
	o.Endpoints = implemented
	return nil
}

// HasBatches reports whether the Go server serves a batch: routes.go then
// holds batchRows, and imports the runtime's batch package.
func (o *APIOutput) HasBatches() bool {
	return slices.ContainsFunc(o.RepeatedEndpoints, func(ep EndpointInfo) bool { return ep.BatchOf != nil })
}

// HasTableBatches reports whether one of them runs a table's operation,
// whose function takes the database.
func (o *APIOutput) HasTableBatches() bool {
	return slices.ContainsFunc(o.RepeatedEndpoints, func(ep EndpointInfo) bool { return ep.BatchOf != nil && ep.BatchOf.ServedTable() != nil })
}

// BatchKey is the path parameter of the operation a batch repeats that
// names its row.
func (e EndpointInfo) BatchKey() (Param, error) {
	for _, param := range e.BatchOf.PathParams {
		if param.Name == e.Operation.BatchOperation.Key {
			return param, nil
		}
	}
	return Param{}, fmt.Errorf("apigen: %s.%s repeats %s, whose path has no {%s}", e.Namespace, e.Name, e.BatchOf.Name, e.Operation.BatchOperation.Key)
}
