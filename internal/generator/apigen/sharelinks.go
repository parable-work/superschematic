package apigen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// databaseSchema is the database the API's Deps hold, or nil.
func (o *APIOutput) databaseSchema() *ir.Schema {
	if o == nil || o.tables == nil || o.Deps.Database == "" {
		return nil
	}
	return o.tables.dependencies[o.Deps.Database]
}

// HasShareLinks reports whether the API's database keeps share links
// (#1360): its routes then resolve the Share-Link header, and each that
// needs a caller says whether a link alone is one.
func (o *APIOutput) HasShareLinks() bool {
	db := o.databaseSchema()
	return db != nil && db.ShareLinksTable() != nil
}

// HasGuests reports whether the API's database marks guests, on its users or
// on the members of a tenant (#1360): each auth step is then followed by one
// that marks them.
func (o *APIOutput) HasGuests() bool {
	db := o.databaseSchema()
	if db == nil {
		return false
	}
	if user := db.UserTable(); user != nil && user.User != nil && user.User.Guest != "" {
		return true
	}
	for _, t := range db.Types {
		if t.TenantMembers != nil && t.TenantMembers.Guests {
			return true
		}
	}
	return false
}

// LinkGate is the step of a route that needs a caller after the one that
// establishes it, in an API whose database keeps share links (#1360): the
// route takes a request that holds a link and no other credential as the
// link's, or answers it 401 as one with no credential. It is "" for every
// other API and route. The routes, their rechecks and the MCP tools ask it
// here, so that they agree.
func (r routeData) LinkGate() string {
	if !r.Output.HasShareLinks() || !r.RequiresAuth {
		return ""
	}
	if r.Operation.AdmitsLink() {
		return "\nadmitShareLink,"
	}
	return "\nrefuseShareLink,"
}

// PublicLinkStep are the steps of a route that needs no caller, in an API
// whose database keeps share links (#1360): a request that holds a link is
// refused once it has ended, runs as the caller its credential names, who
// gains what the link opens, and is the link's own without one. It is ""
// for a route no link opens, where a request with one is nobody's, as it is
// without, and for the operations of the user model: whoever holds a link
// that ended, or one to accept, still signs in.
func (r routeData) PublicLinkStep() string {
	if !r.Output.HasShareLinks() || r.RequiresAuth || r.IdentityOperation != "" || r.ServiceCallers != nil || !r.Operation.AdmitsLink() {
		return ""
	}
	return "\nonShareLink(cfg.AuthMiddleware),\nadmitShareLink,"
}

// RefusesLinkAlone reports whether the endpoint is one tools/list leaves out
// for a link alone (#1360).
func (r routeData) RefusesLinkAlone() bool {
	return r.Output.HasShareLinks() && r.RequiresAuth && !r.Operation.AdmitsLink()
}

// The operations of a table's share links and invitations (#1360), which
// the loader adds to @shareLinkOperations and @invitationOperations sets,
// are the build's to serve: a method of shares.go runs each through
// Sharing() of the ORM of the API's database, as the request's caller, with
// no implementation method. ImplementedOutput moves them to
// APIOutput.ShareEndpoints for the Go server's writers.

// ShareOperation is what a share endpoint runs, one shape for the two sets.
type ShareOperation struct {
	// Database is the DB service the table belongs to, Type the table's type
	// name, and Key the path parameter that names its row.
	Database, Type, Key string
	// Links is whether the operation is one of @shareLinkOperations.
	Links bool
	// Operation is its name (ir.ShareLinkOperationNames,
	// ir.InvitationOperationNames).
	Operation string
}

// Decorator is the decorator of the operation's set.
func (s ShareOperation) Decorator() string {
	if s.Links {
		return "@shareLinkOperations"
	}
	return "@invitationOperations"
}

// ShareOperation is the operation of a table's links or invitations the
// endpoint runs, or nil.
func (e EndpointInfo) ShareOperation() *ShareOperation {
	if e.Operation == nil {
		return nil
	}
	if op := e.Operation.ShareLinkOperation; op != nil {
		return &ShareOperation{Database: op.Database, Type: op.Type, Key: op.Key, Links: true, Operation: op.Operation}
	}
	if op := e.Operation.InvitationOperation; op != nil {
		return &ShareOperation{Database: op.Database, Type: op.Type, Key: op.Key, Operation: op.Operation}
	}
	return nil
}

// ShareRoutes is the type of shares.go whose method serves the endpoint:
// one per namespace, whose methods are named as an implementation's would
// be.
func (e EndpointInfo) ShareRoutes() string {
	if e.ShareOperation() == nil {
		return ""
	}
	return codegen.LowerFirst(codegen.ToPascalCase(e.Namespace)) + "Shares"
}

// ShareRouteTypes are the types of shares.go, each once, in route order.
func (o *APIOutput) ShareRouteTypes() []string {
	var out []string
	for _, ep := range o.ShareEndpoints {
		if name := ep.ShareRoutes(); !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// shareDatabase is the database of the endpoints' share operations, or "".
func shareDatabase(endpoints []EndpointInfo) string {
	for _, ep := range endpoints {
		if op := ep.ShareOperation(); op != nil && op.Database != "" {
			return op.Database
		}
	}
	return ""
}

// HasShareEndpoints reports whether the Go server serves links or
// invitations: one of its ShareEndpoints in the view ImplementedOutput
// returns, or of its Endpoints that it would move there.
func (o *APIOutput) HasShareEndpoints() bool {
	return len(o.ShareEndpoints) > 0 || slices.ContainsFunc(o.Endpoints, func(ep EndpointInfo) bool { return ep.ShareOperation() != nil })
}

// ServesShareLinks and ServesInvitations report which of the two views
// shares.go holds.
func (o *APIOutput) ServesShareLinks() bool {
	return slices.ContainsFunc(o.ShareEndpoints, func(ep EndpointInfo) bool { return ep.ShareOperation().Links })
}

func (o *APIOutput) ServesInvitations() bool {
	return slices.ContainsFunc(o.ShareEndpoints, func(ep EndpointInfo) bool { return !ep.ShareOperation().Links })
}

// checkShares refuses a Go server whose share operations it cannot serve:
// IR the loader did not fill, and Deps that hold the ORM of another
// database.
func (o *APIOutput) checkShares() error {
	for _, ep := range o.Endpoints {
		op := ep.ShareOperation()
		if op == nil {
			continue
		}
		owner := ep.Namespace + "." + ep.Name
		names := ir.InvitationOperationNames
		if op.Links {
			names = ir.ShareLinkOperationNames
		}
		if op.Database == "" || op.Type == "" || op.Key == "" || !slices.Contains(names, op.Operation) {
			return fmt.Errorf("apigen: %s is an operation of %s (#1360) whose marker is not whole (operation %q, table %q, key %q, database %q); the loader fills it, so load the schema before generating", owner, op.Decorator(), op.Operation, op.Type, op.Key, op.Database)
		}
		if o.Deps.Database != op.Database || o.Deps.ORMModule == "" {
			return fmt.Errorf("apigen: %s shares the rows of %s, of %s, and the Go server's Deps hold the ORM of %q (#1360)", o.SchemaName, op.Type, op.Database, o.Deps.Database)
		}
		if o.IsPublic && o.ORMModule != o.Deps.ORMModule {
			return fmt.Errorf("apigen: %s shares the rows of %s, of %s, and its Config.DB is the ORM of %s, its auth schema: share them from an API whose auth schema is %s (#1360)", o.SchemaName, op.Type, op.Database, o.UpstreamSchema, op.Database)
		}
	}
	return nil
}
