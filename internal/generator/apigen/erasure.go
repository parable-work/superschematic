package apigen

import (
	"fmt"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// Cross-store erasure routes (#926): the six operations the loader adds to an
// @erasureOperations(Root) set are served by generated erasure.go through
// Config.Erasure (*erasure.Executor), with no implementation method.
// NewErasure builds that executor from the schema.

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

// erasureOperations are the erasure operations endpoints serve (#926), in
// their order.
func erasureOperations(endpoints []EndpointInfo) []*ir.ErasureOperation {
	var out []*ir.ErasureOperation
	for _, ep := range endpoints {
		if op := ep.ErasureOperation(); op != nil && op.Database != "" {
			out = append(out, op)
		}
	}
	return out
}

// HasErasureService reports whether erasure.go declares NewErasure, which a
// stack's server builds Config.Erasure with (#926).
func (o *APIOutput) HasErasureService() bool {
	return o.HasErasureEndpoints() && o.Erasure != nil && o.Deps.Database != ""
}

// ErasureHandlers are the endpoints erasure.go has a method for: one of each
// operation, which serves every root's.
func (o *APIOutput) ErasureHandlers() []EndpointInfo {
	seen := map[string]bool{}
	var out []EndpointInfo
	for _, ep := range o.ErasureEndpoints {
		if name := ep.ErasureOperation().Op; !seen[name] {
			seen[name] = true
			out = append(out, ep)
		}
	}
	return out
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
