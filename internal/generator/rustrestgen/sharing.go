package rustrestgen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	ir "github.com/parable-work/superschematic/ir"
)

// A table's share links and invitations in a Rust API (#1360). An operation
// the loader adds for a @shareLinkOperations or an @invitationOperations set
// has no method in its namespace's trait: the router's handler hands what it
// decoded to src/sharing.rs, which runs it through the repositories of the
// API's database, in the database's Rust types, as the request's caller (the
// HTTP runtime's share::Sharing), and answers it as the API's types hold it.

// SharingFile is the file of an API crate that serves its share links and
// its invitations.
const SharingFile = "sharing.rs"

// ShareInfo is a share operation as the crate serves it.
type ShareInfo struct {
	// Variant is the runtime's ShareOp it is.
	Variant string
	// Database and Type are the loader's marker: the API's database and the
	// table whose rows the operation shares.
	Database string
	Type     string
	// Bearer is whether the operation reads the link the request carries,
	// which its header names, rather than arguments (#1401).
	Bearer bool
	// KeyField is the Args' field of the row's key (empty for accept and
	// opened, whose row the link names), NamedField the one of the link or
	// the invitation the path names, and Input whether the Args hold a body.
	KeyField   string
	NamedField string
	Input      bool
}

var shareLinkVariants = map[string]string{
	ir.ShareLinkOpCreate: "CreateLink", ir.ShareLinkOpList: "ListLinks",
	ir.ShareLinkOpRevoke: "RevokeLink", ir.ShareLinkOpAccept: "AcceptLink",
	ir.ShareLinkOpOpened: "OpenedLink",
}

var invitationVariants = map[string]string{
	ir.InvitationOpInvite: "Invite", ir.InvitationOpList: "ListInvitations",
	ir.InvitationOpRevoke: "RevokeInvitation",
}

// shareInfo is the share operation endpoint runs, nil for every other. info
// must hold its arguments (builder.params). IR the loader did not fill is an
// error that names the operation.
func shareInfo(endpoint apigen.EndpointInfo, info EndpointInfo) (*ShareInfo, error) {
	if endpoint.Operation == nil {
		return nil, nil
	}
	var out ShareInfo
	var key, named string
	links, invitations := endpoint.Operation.ShareLinkOperation, endpoint.Operation.InvitationOperation
	switch {
	case links != nil:
		out = ShareInfo{
			Variant: shareLinkVariants[links.Operation], Database: links.Database, Type: links.Type,
			Bearer: links.Operation == ir.ShareLinkOpOpened,
		}
		key, named = links.Key, ir.ShareLinkParam
	case invitations != nil:
		out = ShareInfo{Variant: invitationVariants[invitations.Operation], Database: invitations.Database, Type: invitations.Type}
		key, named = invitations.Key, ir.InvitationParam
	default:
		return nil, nil
	}
	owner := info.Namespace + "." + info.Name
	if out.Variant == "" || out.Database == "" || out.Type == "" || key == "" {
		return nil, fmt.Errorf("rustrestgen: %s is a share operation (#1360) whose marker is not whole (database %q, table %q, key %q); the loader fills it, so load the schema before generating", owner, out.Database, out.Type, key)
	}
	out.Input = info.Input != nil
	for _, arg := range info.PathArgs {
		switch arg.Name {
		case key:
			out.KeyField = arg.Field
		case named:
			out.NamedField = arg.Field
		}
	}
	if out.KeyField == "" && out.Variant != "AcceptLink" && !out.Bearer {
		return nil, fmt.Errorf("rustrestgen: share operation %s is routed at %s %s, which has no path parameter %s, the key of %s (#1360)", owner, info.Method, info.Path, key, out.Type)
	}
	return &out, nil
}

// HasShareOperations reports whether the router serves share links or
// invitations (#1360): the crate then has src/sharing.rs, Implementations
// holds the Sharing its handlers run them on, and the crate depends on the
// database's Rust types for its repositories.
func (o *APIOutput) HasShareOperations() bool { return len(o.ShareEndpoints()) > 0 }

// ShareEndpoints are the share operations the router serves, in route order.
func (o *APIOutput) ShareEndpoints() []EndpointInfo {
	var out []EndpointInfo
	for _, endpoint := range o.Endpoints {
		if endpoint.Share != nil {
			out = append(out, endpoint)
		}
	}
	return out
}

// ShareDatabase is the DB service whose rows the share operations share, the
// API's database; empty without one.
func (o *APIOutput) ShareDatabase() string {
	for _, endpoint := range o.ShareEndpoints() {
		return endpoint.Share.Database
	}
	return ""
}

// ShareInterfacesUse is src/sharing.rs's import of the operations' Args
// structs.
func (o *APIOutput) ShareInterfacesUse() string {
	var names []string
	for _, endpoint := range o.ShareEndpoints() {
		if endpoint.HasArgs() {
			names = append(names, endpoint.ArgsName)
		}
	}
	slices.Sort(names)
	return rustutil.UseLine("crate::interfaces", names)
}

// SharingNewSignature is the signature of Sharing::new, indented as a method
// of an impl, formatted as rustfmt lays it out.
func (o *APIOutput) SharingNewSignature() string {
	params := []string{"db: " + o.DatabaseType()}
	if o.ShareFieldKeys() {
		params = append(params, "field_keys: Arc<crate::runtime::orm::FieldKeyring>")
	}
	return rustFn("    ", "pub fn new", params, "Self")
}

// checkShareDeps refuses share operations the crate cannot serve: an API
// with no database of its own in Deps, one whose operations are of another
// DB service, and a database whose Rust types are not generated.
func (o *APIOutput) checkShareDeps() error {
	if !o.HasShareOperations() {
		return nil
	}
	db := o.ShareDatabase()
	switch {
	case o.Deps == nil || o.Deps.Database == "":
		return fmt.Errorf("rustrestgen: %s shares rows of %s (#1360), and its Deps hold no database; depend on %s", o.SchemaName, db, db)
	case o.Deps.Database != db:
		return fmt.Errorf("rustrestgen: %s shares rows of %s (#1360), and its Deps hold %s's", o.SchemaName, db, o.Deps.Database)
	case o.Deps.DatabaseTypesCrate == "":
		return fmt.Errorf("rustrestgen: %s shares rows of %s (#1360), whose repositories are in its Rust types, and %s generates none; enable outputs.types.rust in %s's config", o.SchemaName, db, db, db)
	}
	return nil
}
