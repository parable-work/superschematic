package apigen

import (
	"slices"

	"github.com/parable-work/superschematic/internal/generator/permcatalog"
)

// BuildsBehaviorCaller reports whether the module defines behaviorCaller,
// the caller a write through the behaviors' core runs as (D103): an API
// that serves a behavior operation (behaviors.go), or whose table
// operations write a table that composes behaviors (tables.go). It then
// holds behavior_caller.go, whose principalCaller hands the core the
// request's principal whole (D156, D158, D200).
func (o *APIOutput) BuildsBehaviorCaller() bool {
	return o.HasBehaviorEndpoints() || (o.Tables != nil && o.Tables.Rules)
}

// BehaviorPermissions returns the sorted, deduplicated list of permissions
// named by the API's permission catalog and behavior operations, when the
// module builds a behavior caller. A generated behavior caller asks a custom
// permission matcher on the request context about each one, and the core
// holds the caller to the ones it grants, by name (D103).
func (o *APIOutput) BehaviorPermissions() []string {
	if !o.BuildsBehaviorCaller() {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(perm string) {
		if perm == "" {
			return
		}
		if _, ok := seen[perm]; ok {
			return
		}
		seen[perm] = struct{}{}
		out = append(out, perm)
	}
	if o.PermissionCatalogJSON != "" {
		if catalog, err := permcatalog.Parse([]byte(o.PermissionCatalogJSON)); err == nil {
			for _, perm := range catalog.Permissions {
				add(perm.Name)
			}
		}
	}
	for _, ep := range o.HandlerEndpoints() {
		if bo := ep.BehaviorOperation(); bo != nil {
			for _, perm := range bo.Permissions {
				add(perm)
			}
		}
	}
	slices.Sort(out)
	return out
}

// HasBehaviorPermissions reports whether the module builds a behavior caller
// and its API names a permission for a custom permission matcher to decide.
func (o *APIOutput) HasBehaviorPermissions() bool {
	return len(o.BehaviorPermissions()) > 0
}
