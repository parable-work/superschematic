package tsrestgen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// ModerationRoute is a moderation operation (#931) as the router mounts it:
// an operation expanded from @moderationOperations(Table) (report, queue, act),
// run by the runtime's moderationOperation over RouterOptions.moderation as
// the request's caller.
type ModerationRoute struct {
	// Set is the @moderationOperations set that serves the operation.
	Set string
	// Database, Target, KeyField and Operation are the loader's marker.
	Database  string
	Target    string
	KeyField  string
	Operation string
}

// Literal is the operation as router.ts's table of them holds it, a
// ModerationRouteOp: { table: 'Post', keyField: 'id', operation: 'report' }.
func (r *ModerationRoute) Literal() string {
	return "{ table: " + tsString(r.Target) + ", keyField: " + tsString(r.KeyField) + ", operation: " + tsString(r.Operation) + " }"
}

// ModerationRoutes are the moderation operations the router mounts, in the
// order of Endpoints.
func (o *APIOutput) ModerationRoutes() []*ModerationRoute {
	var out []*ModerationRoute
	for _, endpoint := range o.Endpoints {
		if endpoint.Moderation != nil {
			out = append(out, endpoint.Moderation)
		}
	}
	return out
}

// HasModeration reports whether the API serves @moderationOperations routes (#931).
func (o *APIOutput) HasModeration() bool {
	return len(o.ModerationRoutes()) > 0
}

// moderationEndpoint is a moderation operation (#931) as the router mounts it:
// its route, parameters, input, and result decoded as an implemented endpoint's,
// without adding a method to interfaces.ts.
func (b *builder) moderationEndpoint(ep apigen.EndpointInfo, op *ir.ModerationOperation) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	owner := behaviorSet(b.schema, ep.Operation)
	if !slices.Contains(ir.ModerationOperationKinds, op.Operation) || op.Table == "" || op.KeyField == "" || op.Database == "" {
		return endpoint, fmt.Errorf("tsrestgen: %s.%s is a moderation operation (#931) whose marker is not whole (operation %q, table %q, key field %q, database %q); load the schema before generating", owner, ep.Operation.Name, op.Operation, op.Table, op.KeyField, op.Database)
	}
	endpoint.Moderation = &ModerationRoute{
		Set:       owner,
		Database:  op.Database,
		Target:    op.Table,
		KeyField:  op.KeyField,
		Operation: op.Operation,
	}
	for pkg, symbols := range own.validatorImports {
		for symbol := range symbols {
			b.addImport(b.validatorImports, pkg, symbol)
		}
	}
	return endpoint, nil
}
