package tsrestgen

import (
	"slices"

	"github.com/parable-work/superschematic/internal/generator/permcatalog"
)

// BehaviorPermissions returns the sorted, deduplicated list of permissions
// named by the API's permission catalog when the router serves behavior or
// table operations. Generated routers pass this list on runtime options so
// behaviorCaller asks a custom permissionMatcher about each one, and the
// core holds the caller to the ones it grants, by name (D103).
func (o *APIOutput) BehaviorPermissions() []string {
	if (!o.HasBehaviors() && !o.HasTableOperations()) || o.PermissionCatalogJSON == "" {
		return nil
	}
	catalog, err := permcatalog.Parse([]byte(o.PermissionCatalogJSON))
	if err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	for _, perm := range catalog.Permissions {
		if perm.Name == "" {
			continue
		}
		if _, ok := seen[perm.Name]; ok {
			continue
		}
		seen[perm.Name] = struct{}{}
		out = append(out, perm.Name)
	}
	slices.Sort(out)
	return out
}

// HasBehaviorPermissions reports whether the router has permissions to pass
// to behaviorCaller when a custom permissionMatcher is active.
func (o *APIOutput) HasBehaviorPermissions() bool {
	return len(o.BehaviorPermissions()) > 0
}

// BehaviorPermissionsLiteral formats BehaviorPermissions as a TypeScript
// readonly string tuple literal.
func (o *APIOutput) BehaviorPermissionsLiteral() string {
	return tsStringList(o.BehaviorPermissions()) + " as const"
}

// HasPermissionMatcher reports whether deps.ts declares matcherOptionsOf,
// which the entrypoint hands the implementation's permissionMatcher on
// with: to the router of an API whose routes establish an end user, by its
// authenticate or the user model, and to its agent dispatcher (D103,
// #587).
func (o *APIOutput) HasPermissionMatcher() bool {
	return o.ChecksEndUsers() || o.Identity != nil || o.HasAgents()
}
