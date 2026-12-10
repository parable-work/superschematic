package rustrestgen

import (
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/permcatalog"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// BehaviorPermissions are the permissions the API's permission catalog and
// its behavior operations name, sorted and each once, when the router
// mounts a behavior operation: the ones a caller's behavior command asks
// the authenticator's own matcher about, as the Go and TypeScript servers
// ask theirs (D103).
func (o *APIOutput) BehaviorPermissions() []string {
	if !o.HasBehaviorOperations() {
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
	for _, endpoint := range o.Endpoints {
		if endpoint.Behavior != nil {
			for _, perm := range endpoint.Behavior.Permissions {
				add(perm)
			}
		}
	}
	slices.Sort(out)
	return out
}

// BehaviorMatcher reports whether src/behaviors.rs asks the router's
// authenticator about a caller's permissions (D103): an API whose behavior
// operations name a permission and whose routes have an authenticator,
// the implementation's or the identity runtime's. The router then hands
// Behaviors the authenticator (`Behaviors::matched_by`), and a caller holds
// for the core each of BEHAVIOR_PERMISSIONS the authenticator's own rule
// grants it, by name, when its rule is the project's own.
func (o *APIOutput) BehaviorMatcher() bool {
	return (o.HasAuth || o.Identity != nil) && len(o.BehaviorPermissions()) > 0
}

// BehaviorPermissionsConst is src/behaviors.rs's BEHAVIOR_PERMISSIONS, as
// rustfmt lays it out: on one line when it fits in 100 columns, else an
// element a line.
func (o *APIOutput) BehaviorPermissionsConst() string {
	perms := o.BehaviorPermissions()
	quoted := make([]string, len(perms))
	for i, perm := range perms {
		quoted[i] = strconv.Quote(perm)
	}
	const head = "const BEHAVIOR_PERMISSIONS: &[&str] = &["
	if line := head + strings.Join(quoted, ", ") + "];"; len(line) <= 100 {
		return line
	}
	return head + "\n    " + strings.Join(quoted, ",\n    ") + ",\n];"
}

// BehaviorStamp is what a behavior operation's write of a row of Type
// stamps (D103): UpdatedAt, the column the database's clock sets, and
// UpdatedBy, the column that holds the request's user, each unquoted and
// empty for a table that keeps no such field.
type BehaviorStamp struct {
	Type, UpdatedAt, UpdatedBy string
}

// BehaviorStamps are the stamps of each table whose behavior operations
// the router mounts that keeps updatedAt or updatedBy, in the order it
// mounts them: src/behaviors.rs hands the adapter each operation's
// (`stamped`), as the repositories' operation and the Go and TypeScript
// ORMs stamp the row. Empty for an API whose tables keep neither.
func (o *APIOutput) BehaviorStamps() []BehaviorStamp {
	db := o.databases[o.BehaviorDatabase()]
	if db == nil {
		return nil
	}
	tables, _ := sqlutil.TablesModelled(db, o.databases)
	var out []BehaviorStamp
	for _, name := range o.BehaviorTypes() {
		for i := range tables {
			if tables[i].Type != name {
				continue
			}
			stamp := BehaviorStamp{Type: name}
			if c := tables[i].AuditColumn(sqlutil.AuditUpdatedAt); c != nil {
				stamp.UpdatedAt = c.Name
			}
			if c := tables[i].AuditColumn(sqlutil.AuditUpdatedBy); c != nil {
				stamp.UpdatedBy = c.Name
			}
			if stamp.UpdatedAt != "" || stamp.UpdatedBy != "" {
				out = append(out, stamp)
			}
		}
	}
	return out
}
