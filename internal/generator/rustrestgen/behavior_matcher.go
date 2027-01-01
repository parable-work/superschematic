package rustrestgen

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/permcatalog"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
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
		quoted[i] = rustutil.Quote(perm)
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
// empty for a table that keeps no such field. CreatedBy is the column of
// the rows an operation makes (Tree's copy, #1360) that holds that user,
// empty for a table no mounted operation makes a row of.
type BehaviorStamp struct {
	Type, UpdatedAt, UpdatedBy, CreatedBy string
}

// BehaviorStamps are the stamps of each table whose behavior operations
// the router mounts that keeps updatedAt or updatedBy, in the order it
// mounts them: src/behaviors.rs hands the adapter each operation's
// (`stamped`), as the repositories' operation and the Go and TypeScript
// ORMs stamp the row. Empty for an API whose tables keep neither.
func (o *APIOutput) BehaviorStamps() []BehaviorStamp {
	stamps := o.databaseStamps()
	if len(stamps) == 0 {
		return nil
	}
	var out []BehaviorStamp
	for _, name := range o.BehaviorTypes() {
		stamp := stamps[name]
		if !o.behaviorCreates(name) {
			stamp.CreatedBy = ""
		}
		if stamp.UpdatedAt != "" || stamp.UpdatedBy != "" || stamp.CreatedBy != "" {
			out = append(out, stamp)
		}
	}
	return out
}

// BehaviorCreates reports whether the router mounts an operation that makes
// rows of its table (Tree's copy, #1360): src/behaviors.rs then stamps them
// as its caller's and, on a database whose rows are held to their caller,
// refuses one the caller's grants do not reach (D156).
func (o *APIOutput) BehaviorCreates() bool {
	return slices.ContainsFunc(o.BehaviorTypes(), o.behaviorCreates)
}

// behaviorCreates is BehaviorCreates of the operations on the table of type
// name, as the layout declares them.
func (o *APIOutput) behaviorCreates(name string) bool {
	if o.Deps == nil || o.Deps.Behaviors == nil {
		return false
	}
	var layout behaviorlayout.Layout
	if err := json.Unmarshal([]byte(o.Deps.Behaviors.Layout), &layout); err != nil {
		return false
	}
	return slices.ContainsFunc(o.Endpoints, func(endpoint EndpointInfo) bool {
		b := endpoint.Behavior
		if b == nil || b.Type != name || layout.Types[name] == nil {
			return false
		}
		return slices.ContainsFunc(layout.Types[name].Uses, func(use behaviorlayout.Use) bool {
			return use.ID == b.Use && slices.ContainsFunc(use.Operations, func(op behaviorlayout.Operation) bool { return op.Name == b.Operation && op.Creates })
		})
	})
}

// planBehaviorStamps lets all worker and router templates for this output
// share the database's stamps. SetDeps can select the worker's database
// after generation, so resolve only the database a template actually uses.
func (o *APIOutput) planBehaviorStamps() {
	if len(o.BehaviorWorkers) == 0 && !o.HasBehaviorOperations() {
		return
	}
	o.stamps = make(map[string]func() map[string]BehaviorStamp, len(o.databases))
	for name, db := range o.databases {
		o.stamps[name] = sync.OnceValue(func() map[string]BehaviorStamp {
			tables, _ := sqlutil.TablesModelled(db, o.databases)
			stamps := make(map[string]BehaviorStamp, len(tables))
			for i := range tables {
				t := &tables[i]
				stamp := BehaviorStamp{Type: t.Type}
				if c := t.AuditColumn(sqlutil.AuditUpdatedAt); c != nil {
					stamp.UpdatedAt = c.Name
				}
				if c := t.AuditColumn(sqlutil.AuditUpdatedBy); c != nil {
					stamp.UpdatedBy = c.Name
				}
				if c := t.AuditColumn(sqlutil.AuditCreatedBy); c != nil {
					stamp.CreatedBy = c.Name
				}
				stamps[t.Type] = stamp
			}
			return stamps
		})
	}
}

func (o *APIOutput) databaseStamps() map[string]BehaviorStamp {
	if stamps := o.stamps[o.BehaviorDatabase()]; stamps != nil {
		return stamps()
	}
	return nil
}

// WorkerNowColumn is the updatedAt column of the table whose behavior
// queues the behavior worker w runs, empty for a table that keeps none:
// src/behaviors.rs hands it to the adapter's run of a deadline and of a
// change (`now_stamped`), which stamp the row's write from the database's
// clock, as the Go and TypeScript workers' NowColumns do. A worker's
// caller is no user, so it stamps no updatedBy.
func (o *APIOutput) WorkerNowColumn(w WorkerInfo) string {
	if w.Behavior == nil {
		return ""
	}
	return o.databaseStamps()[w.Behavior.Table].UpdatedAt
}

// HasWorkerStamps says whether a behavior worker's table keeps updatedAt
// (WorkerNowColumn), so src/behaviors.rs holds `now_stamped`.
func (o *APIOutput) HasWorkerStamps() bool {
	for _, w := range o.BehaviorWorkers {
		if o.WorkerNowColumn(w) != "" {
			return true
		}
	}
	return false
}
