package apigen

import (
	"fmt"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// ModerationOperation returns the moderation operation the endpoint serves (#931), or nil.
func (e EndpointInfo) ModerationOperation() *ir.ModerationOperation {
	if e.Operation == nil {
		return nil
	}
	return e.Operation.ModerationOperation
}

// HasModerationOperations reports whether the API serves @moderationOperations routes (#931).
func (o *APIOutput) HasModerationOperations() bool {
	return slices.ContainsFunc(o.Endpoints, func(ep EndpointInfo) bool { return ep.ModerationOperation() != nil })
}

// moderationOperations are the moderation operations endpoints serve (#931),
// in their order.
func moderationOperations(endpoints []EndpointInfo) []*ir.ModerationOperation {
	var out []*ir.ModerationOperation
	for _, ep := range endpoints {
		if op := ep.ModerationOperation(); op != nil && op.Database != "" {
			out = append(out, op)
		}
	}
	return out
}

// HasModerationService reports whether moderation.go declares NewModeration,
// which a stack's server builds Config.Moderation with (#931).
func (o *APIOutput) HasModerationService() bool {
	return o.HasModerationEndpoints() && o.Moderation != nil && o.Deps.Database != ""
}

// HasModerationEndpoints reports whether the Go server serves @moderationOperations
// routes: one of its ModerationEndpoints in ImplementedOutput or Endpoints.
func (o *APIOutput) HasModerationEndpoints() bool {
	return len(o.ModerationEndpoints) > 0 || o.HasModerationOperations()
}

// ModerationUsesPaging reports whether a moderation endpoint of the view is
// paginated, the queue, so moderation.go imports paging.
func (o *APIOutput) ModerationUsesPaging() bool {
	return slices.ContainsFunc(o.ModerationEndpoints, func(ep EndpointInfo) bool { return ep.Page != nil })
}

// checkModeration refuses IR whose moderation operation markers were not filled
// by the loader.
func (o *APIOutput) checkModeration() error {
	for _, list := range [][]EndpointInfo{o.Endpoints, o.ModerationEndpoints} {
		for _, ep := range list {
			op := ep.ModerationOperation()
			if op == nil {
				continue
			}
			owner := ep.Namespace + "." + ep.Name
			if op.Database == "" || op.Table == "" || !slices.Contains(ir.ModerationOperationKinds, op.Operation) {
				return fmt.Errorf("apigen: %s serves moderation (#931) and its marker is not whole (database %q, table %q, operation %q); load the schema before generating", owner, op.Database, op.Table, op.Operation)
			}
		}
	}
	return nil
}
