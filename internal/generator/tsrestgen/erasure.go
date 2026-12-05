package tsrestgen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// ErasureRoute describes one @erasureOperations(Root) route mounted by router.ts (#926).
type ErasureRoute struct {
	Set      string
	Database string
	Op       string
	Root     string
}

// Literal renders the ErasureOperationDescriptor literal in router.ts.
func (r *ErasureRoute) Literal() string {
	return "{ op: " + tsString(r.Op) + ", root: " + tsString(r.Root) + " }"
}

// ErasureRoutes returns all erasure routes in Endpoints order.
func (o *APIOutput) ErasureRoutes() []*ErasureRoute {
	var out []*ErasureRoute
	for _, ep := range o.Endpoints {
		if ep.Erasure != nil {
			out = append(out, ep.Erasure)
		}
	}
	return out
}

// HasErasure reports whether the API serves any @erasureOperations routes.
func (o *APIOutput) HasErasure() bool {
	return len(o.ErasureRoutes()) > 0
}

func (b *builder) erasureEndpoint(ep apigen.EndpointInfo, op *ir.ErasureOperation) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	owner := behaviorSet(b.schema, ep.Operation)
	if op.Database == "" || op.Root == "" || op.Op == "" {
		return endpoint, fmt.Errorf("tsrestgen: %s.%s serves erasure (#926) and its marker is incomplete (database=%q root=%q op=%q)", owner, ep.Operation.Name, op.Database, op.Root, op.Op)
	}
	endpoint.Erasure = &ErasureRoute{Set: owner, Database: op.Database, Op: op.Op, Root: op.Root}
	return endpoint, nil
}
