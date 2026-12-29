package tsrestgen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// ShareRoute is an operation of a table's share links or its invitations
// (#1360) as the router mounts it: one the loader added for a
// @shareLinkOperations or an @invitationOperations set, run by the
// runtime's shareLinkOperation or invitationOperation over
// RouterOptions.orm.
type ShareRoute struct {
	// Set is the set that serves the operation.
	Set string
	// Database is the API's database, Type the table and Key its key, a
	// path parameter of every operation but accept and opened, and Levels the levels
	// the table's @audience lists.
	Database string
	Type     string
	Key      string
	Levels   []string
	// Operation is one of ir.ShareLinkOperationNames, or with Invitation of
	// ir.InvitationOperationNames.
	Operation  string
	Invitation bool
}

// Literal is the operation as router.ts's table of them holds it, a
// ShareLinkOperation or an InvitationOperation:
// { type: 'Page', key: 'id', levels: ['read', 'edit'], operation: 'create' }.
func (r *ShareRoute) Literal() string {
	return "{ type: " + tsString(r.Type) + ", key: " + tsString(r.Key) + ", levels: " + tsStringList(r.Levels) + ", operation: " + tsString(r.Operation) + " }"
}

// Handler is the runtime's handler of the operation, and Table router.ts's
// table of the operations it runs.
func (r *ShareRoute) Handler() string {
	if r.Invitation {
		return "invitationOperation"
	}
	return "shareLinkOperation"
}

// Table is the const of router.ts that holds the operation.
func (r *ShareRoute) Table() string { return r.Handler() + "s" }

// What names what the operation is of, for its route's comment.
func (r *ShareRoute) What() string {
	if r.Invitation {
		return "invitations"
	}
	return "share links"
}

func (o *APIOutput) shareRoutes(invitation bool) []*ShareRoute {
	var out []*ShareRoute
	for _, endpoint := range o.Endpoints {
		if endpoint.Share != nil && endpoint.Share.Invitation == invitation {
			out = append(out, endpoint.Share)
		}
	}
	return out
}

// HasShareLinks reports whether the API serves a table's share links
// (#1360), which the router runs over RouterOptions.orm.
func (o *APIOutput) HasShareLinks() bool { return len(o.shareRoutes(false)) > 0 }

// HasInvitations reports whether the API serves a table's invitations
// (#1360), which the router runs over RouterOptions.orm.
func (o *APIOutput) HasInvitations() bool { return len(o.shareRoutes(true)) > 0 }

// checkShareDeps refuses deps for an API that serves share links or
// invitations when they hold no repositories, which the router runs them
// through.
func (o *APIOutput) checkShareDeps(deps DepsInfo) error {
	routes := append(o.shareRoutes(false), o.shareRoutes(true)...)
	if len(routes) == 0 || depsORM(deps) {
		return nil
	}
	route := routes[0]
	return fmt.Errorf("tsrestgen: %s serves the %s of %s (%s), which run through Deps.orm, the repositories %s's TypeScript types export; enable outputs.types.typescript in %s's config (#1360)", o.SchemaName, route.What(), route.Type, route.Set, route.Database, route.Database)
}

// shareEndpoint is an operation of a table's share links or invitations as
// the router mounts it: the route, its parameters, its body and its result,
// decoded as an implemented endpoint's, and what it runs. Its types are
// rendered by a builder of its own, so they add no import to interfaces.ts,
// which has no method for it.
func (b *builder) shareEndpoint(ep apigen.EndpointInfo) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	route := &ShareRoute{Set: behaviorSet(b.schema, ep.Operation)}
	if op := ep.Operation.ShareLinkOperation; op != nil {
		route.Database, route.Type, route.Key, route.Levels, route.Operation = op.Database, op.Type, op.Key, op.Levels, op.Operation
	} else {
		op := ep.Operation.InvitationOperation
		route.Database, route.Type, route.Key, route.Levels, route.Operation, route.Invitation = op.Database, op.Type, op.Key, op.Levels, op.Operation, true
	}
	if route.Database == "" || route.Type == "" || route.Key == "" || len(route.Levels) == 0 || route.Operation == "" {
		return endpoint, fmt.Errorf("tsrestgen: %s.%s serves a row's %s (#1360) and its marker is not whole; the loader fills it, so load the schema before generating", route.Set, ep.Operation.Name, route.What())
	}
	endpoint.Share = route
	for pkg, symbols := range own.validatorImports {
		for symbol := range symbols {
			b.addImport(b.validatorImports, pkg, symbol)
		}
	}
	return endpoint, nil
}

// opensToLinks reports whether op answers a share link with no other
// credential beside being public (ir.FieldDef.OpenToLinks, #1360).
func opensToLinks(op *ir.FieldDef) bool { return op != nil && op.OpenToLinks }
