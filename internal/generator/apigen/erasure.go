package apigen

import (
	"fmt"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// Cross-store erasure routes (#926): the six operations the loader adds to an
// @erasureOperations(Root) set are served by generated erasure.go through
// Config.Erasure (*erasure.Executor), with no implementation method.

// ErasureOperation returns the erasure marker on this endpoint, or nil.
func (e EndpointInfo) ErasureOperation() *ir.ErasureOperation {
	if e.Operation == nil {
		return nil
	}
	return e.Operation.ErasureOperation
}

// HasErasureOperations reports whether any endpoint in Endpoints is an erasure operation.
func (o *APIOutput) HasErasureOperations() bool {
	return slices.ContainsFunc(o.Endpoints, func(ep EndpointInfo) bool { return ep.ErasureOperation() != nil })
}

// HasErasureEndpoints reports whether the Go server serves @erasureOperations routes.
func (o *APIOutput) HasErasureEndpoints() bool {
	return len(o.ErasureEndpoints) > 0 || o.HasErasureOperations()
}

// checkErasure verifies that every erasure endpoint has a complete marker.
func (o *APIOutput) checkErasure() error {
	for _, list := range [][]EndpointInfo{o.Endpoints, o.ErasureEndpoints} {
		for _, ep := range list {
			op := ep.ErasureOperation()
			if op == nil {
				continue
			}
			if op.Op == "" || op.Database == "" || op.Root == "" {
				return fmt.Errorf("apigen: %s.%s serves erasure (#926) and its marker is incomplete (op=%q database=%q root=%q)", ep.Namespace, ep.Name, op.Op, op.Database, op.Root)
			}
		}
	}
	return nil
}
