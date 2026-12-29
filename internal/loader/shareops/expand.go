// Package shareops adds a table's share links and its invitations to an API
// as routes (#1360). An API marks a class with no members
// @shareLinkOperations(Type) or @invitationOperations(Type), from
// @superschematic/api, naming a table of its database whose @audience has
// links, or levels:
//
//	@shareLinkOperations(Page)
//	@auth
//	export abstract class PageLinks {}
//
// Once the set passes its checks (verify.CheckShareOperations), and before
// the rest of the verification pass, the loader fills it here with one
// operation for each of ir.ShareLinkOperationNames or
// ir.InvitationOperationNames, routed under the table and its key as a
// table's behavior operations are (POST page/{id}/links), with generated
// @docs, the set's clause as its own and the marker
// ir.FieldDef.ShareLinkOperation or InvitationOperation. The lists are
// tools; what changes who may see a row, and what the link of a request
// opens, stay routes, their @mcp hidden.
// The types they take and return are named Row... and shared by every set
// of the API. No type holds a token's hash, and only the answer that makes
// a link holds its token. So every check the pass makes of an authored
// operation holds for these, and the OpenAPI document, the SDKs, the
// permission catalog and the tool documents read them as any other; only
// the servers route them, to a generated handler.
package shareops

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader/rowfeatureops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
)

// The names of the types and the enum the expansion adds.
const (
	LevelEnum           = rowfeatureops.ShareLevelEnum
	LinkType            = "RowShareLink"
	LinkInputType       = "RowShareLinkInput"
	LinkCreatedType     = "RowShareLinkCreated"
	LinkAcceptInputType = "RowShareLinkAcceptInput"
	LinkAcceptedType    = "RowShareLinkAccepted"
	LinkOpenedType      = "RowShareLinkOpened"
	InvitationType      = "RowInvitation"
	InvitationInputType = "RowInvitationInput"
)

// spec is what the expansion says of one operation.
type spec struct {
	method, suffix, title, description string
	// reads is true for one that changes nothing.
	reads bool
	// table is true for accept and opened, whose row the link names.
	table bool
	// route is why the operation is a route alone, its @mcp hidden reason;
	// "" for a list, which is a tool.
	route string
}

var linkSpecs = map[string]spec{
	ir.ShareLinkOpCreate: {method: "POST", title: "create link", route: RouteOnlyReason,
		description: "Makes a link that opens the row at a level, to whoever holds it, until it ends or is revoked. The answer holds the link's token, which nothing can read again. Whoever may change whom the row is shared with may call it."},
	ir.ShareLinkOpList: {method: "GET", title: "list links", reads: true,
		description: "Lists the row's links, newest first, those that ended and were revoked among them, never with a token. Whoever may change whom the row is shared with may call it."},
	ir.ShareLinkOpRevoke: {method: "POST", suffix: "/{" + ir.ShareLinkParam + "}/revoke", title: "revoke link", route: RouteOnlyReason,
		description: "Ends one of the row's links at once. A person the link was accepted by keeps the access that gave them. Whoever may change whom the row is shared with may call it."},
	ir.ShareLinkOpAccept: {method: "POST", suffix: "/accept", title: "accept link", table: true, route: RouteOnlyReason,
		description: "Adds the signed-in caller to the list of the row a link opens, at the link's level, so they reach it without the link."},
	ir.ShareLinkOpOpened: {method: "GET", suffix: "/opened", title: "opened by link", reads: true, table: true, route: OpenedRouteReason,
		description: "Answers which row the link in the request's " + ir.ShareLinkHeader + " header opens, and what the link lets its bearer do with it. Whoever holds the link may call it, with no credential beside it unless the link needs one, and hears the same of it. A link that opens nothing answers 403 link_ended, whatever the reason."},
}

var invitationSpecs = map[string]spec{
	ir.InvitationOpInvite: {method: "POST", title: "invite", route: RouteOnlyReason,
		description: "Invites an address to the row at a level: the user who confirms the address joins the row's list. Inviting an address that has an open invitation changes that one. Whoever may change whom the row is shared with may call it."},
	ir.InvitationOpList: {method: "GET", title: "list invitations", reads: true,
		description: "Lists the row's invitations, newest first, those that were claimed, ended and were revoked among them. Whoever may change whom the row is shared with may call it."},
	ir.InvitationOpRevoke: {method: "POST", suffix: "/{" + ir.InvitationParam + "}/revoke", title: "revoke invitation", route: RouteOnlyReason,
		description: "Ends one of the row's open invitations. A person who claimed one keeps the access it gave. Whoever may change whom the row is shared with may call it."},
}

// RouteOnlyReason is the @mcp hidden reason of an operation that changes who
// may see a row.
const RouteOnlyReason = "Who may see a row is a person's decision, so a link and an invitation are made, ended and accepted through a route (#1360)."

// OpenedRouteReason is the @mcp hidden reason of the read of what a link
// opens.
const OpenedRouteReason = "What a link opens is asked once, by the page the link leads to, so it is a route (#1401)."

// Added is a type or an enum the expansion adds: its kind ("type" or
// "enum") and its name.
type Added = rowfeatureops.Added

// Plan is what the expansion adds for one set.
type Plan struct {
	Operations []*ir.FieldDef
	Types      []*ir.TypeDef
	Enums      []*ir.EnumDef
	// Added lists every type and enum, in the order they are first named.
	Added []Added
	// Scalars are the scalar names the operations and types name.
	Scalars []string
}

// TypeOf is the table the set serves, or "" for a set that is neither.
func TypeOf(set *ir.OperationSet) string {
	switch {
	case set.IsShareLinkOperations():
		return set.ShareLinkOperations.Type
	case set.IsInvitationOperations():
		return set.InvitationOperations.Type
	}
	return ""
}

// Is reports whether set is one the expansion fills.
func Is(set *ir.OperationSet) bool {
	return set.IsShareLinkOperations() || set.IsInvitationOperations()
}

// IsOrigin reports whether origin is one the expansion marks what it adds
// with.
func IsOrigin(origin string) bool {
	return origin == ir.OriginShareLinkOperations || origin == ir.OriginInvitationOperations
}

type builder struct {
	plan   *Plan
	origin string
	named  map[string]bool
}

// PlanSet works out what the expansion adds for set, whose table db, the
// API's database, declares. It assumes the set passed
// verify.CheckShareOperations.
func PlanSet(set *ir.OperationSet, db *ir.Schema, reg *registry.Registry) (*Plan, error) {
	typeName := TypeOf(set)
	td := db.Types[typeName]
	if td == nil || td.Audience == nil {
		return nil, fmt.Errorf("shareops: %s: %s declares no @audience table %s", set.Name, db.Name, typeName)
	}
	var key *ir.FieldDef
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			key = fd
		}
	}
	if key == nil {
		return nil, fmt.Errorf("shareops: %s: %s has no @key field", set.Name, typeName)
	}
	b := &builder{plan: &Plan{}, named: map[string]bool{}, origin: ir.OriginInvitationOperations}
	names, specs, segment := ir.InvitationOperationNames, invitationSpecs, set.InvitationOperations.Segment()
	table := db.InvitationsTable()
	if set.IsShareLinkOperations() {
		b.origin = ir.OriginShareLinkOperations
		names, specs, segment = ir.ShareLinkOperationNames, linkSpecs, set.ShareLinkOperations.Segment()
		table = db.ShareLinksTable()
	}
	if table == nil {
		return nil, fmt.Errorf("shareops: %s: %s declares no table for it", set.Name, db.Name)
	}
	b.useScalar(key.TypeRef.Name)
	policy := reg.ToolInvocationPolicy()
	for _, name := range names {
		s := specs[name]
		path := rowfeatureops.RowPath(td.Name, key.Name) + "/" + segment + s.suffix
		if s.table {
			path = codegen.ToKebabCase(td.Name) + "/" + segment + s.suffix
		}
		op := &ir.FieldDef{
			Name: name, Comment: s.description, Required: true, HTTPMethod: s.method, RestPath: path,
			Auth: set.Auth, Permissions: slices.Clone(set.Permissions), Origin: b.origin,
			Docs: &ir.OperationDocs{
				Title: td.Name + ": " + s.title, Description: s.description,
				Capability: codegen.ToKebabCase(td.Name) + "." + segment + "." + name,
				Lifecycle:  ir.DocsLifecycleActive, Visibility: ir.DocsVisibilityPublic, MappingStatus: ir.DocsMappingStatusMapped,
			},
			MCP: &ir.OperationMCP{Hidden: true, HiddenReason: s.route},
		}
		if s.reads {
			op.Docs.ReplayMode = ir.DocsReplayModeReadOnly
		}
		if s.route == "" {
			op.MCP = &ir.OperationMCP{
				Handle:     codegen.ToSnakeCase(td.Name) + "_" + codegen.ToSnakeCase(name+"_"+segmentName(set)),
				Invocation: ir.MCPInvocation{Key: policy.Key, Value: policy.Default},
			}
		}
		if !s.table {
			b.argument(op, key.Name, key.TypeRef.Name, "The key of the "+td.Name+" row the operation runs on.")
		}
		if set.IsShareLinkOperations() {
			op.ShareLinkOperation = &ir.ShareLinkOperation{Database: db.Name, Type: td.Name, Key: key.Name, Links: table.Name, Levels: slices.Clone(td.Audience.Levels), Operation: name}
			b.link(op, name)
		} else {
			op.InvitationOperation = &ir.InvitationOperation{Database: db.Name, Type: td.Name, Key: key.Name, Invitations: table.Name, Levels: slices.Clone(td.Audience.Levels), Operation: name}
			b.invitation(op, name)
		}
		b.plan.Operations = append(b.plan.Operations, op)
	}
	return b.plan, nil
}

// segmentName is what a list's tool is named for (page_list_links), whatever
// path the set's routes are under.
func segmentName(set *ir.OperationSet) string {
	if set.IsShareLinkOperations() {
		return ir.ShareLinkDefaultPath
	}
	return ir.InvitationDefaultPath
}

// link gives op, the operation name of a share link set, its arguments and
// its result.
func (b *builder) link(op *ir.FieldDef, name string) {
	switch name {
	case ir.ShareLinkOpCreate:
		b.input(op, b.addType(LinkInputType, "The link to make.", ir.RoleAPIInput,
			b.fieldOf("level", b.level(), true, "What the link lets its bearer do with the row: one of the levels the table lists."),
			b.field("endsAt", dateTimeScalar, false, "When the link ends; no date unless given."),
		))
		op.TypeRef = b.addType(LinkCreatedType, "A new link and its token.", ir.RoleEmbeddedStruct,
			b.fieldOf("link", b.shareLink(), true, "The link."),
			b.field("token", "string", true, "The link's token, which a request sends in the "+ir.ShareLinkHeader+" header. It is answered once; the database keeps its hash alone."),
		)
	case ir.ShareLinkOpList:
		op.TypeRef = b.shareLink()
		op.TypeRef.IsArray = true
	case ir.ShareLinkOpRevoke:
		b.argument(op, ir.ShareLinkParam, uuidScalar, "The id of the link, one of the row's.")
		op.TypeRef = b.shareLink()
	case ir.ShareLinkOpAccept:
		b.input(op, b.addType(LinkAcceptInputType, "The link to accept.", ir.RoleAPIInput,
			b.field("token", "string", true, "The link's token."),
		))
		op.TypeRef = b.addType(LinkAcceptedType, "The row a link the caller accepted opens.", ir.RoleEmbeddedStruct,
			b.field("targetType", "string", true, "The row's table, by its type's name."),
			b.field("targetId", uuidScalar, true, "The row's key."),
			b.fieldOf("level", b.level(), true, "What the caller may now do with the row."),
		)
	case ir.ShareLinkOpOpened:
		op.TypeRef = b.addType(LinkOpenedType, "The row a request's link opens.", ir.RoleEmbeddedStruct,
			b.field("targetType", "string", true, "The row's table, by its type's name."),
			b.field("targetId", uuidScalar, true, "The row's key."),
			b.fieldOf("level", b.level(), true, "What the link lets its bearer do with the row. A link of the level edit does so once a signed-in person accepts it."),
		)
	}
}

// invitation gives op, the operation name of an invitation set, its
// arguments and its result.
func (b *builder) invitation(op *ir.FieldDef, name string) {
	switch name {
	case ir.InvitationOpInvite:
		b.input(op, b.addType(InvitationInputType, "The address to invite, and what the person may do.", ir.RoleAPIInput,
			b.field("email", ir.EmailScalar, true, "The address."),
			b.fieldOf("level", b.level(), true, "What the person may do with the row: one of the levels the table lists."),
			b.field("endsAt", dateTimeScalar, false, "When the invitation can no longer be claimed; no date unless given."),
		))
		op.TypeRef = b.rowInvitation()
	case ir.InvitationOpList:
		op.TypeRef = b.rowInvitation()
		op.TypeRef.IsArray = true
	case ir.InvitationOpRevoke:
		b.argument(op, ir.InvitationParam, uuidScalar, "The id of the invitation, one of the row's.")
		op.TypeRef = b.rowInvitation()
	}
}

func (b *builder) argument(op *ir.FieldDef, name, typeName, comment string) {
	b.useScalar(typeName)
	op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: typeName}, Required: true})
}

func (b *builder) input(op *ir.FieldDef, ref ir.TypeRef) {
	op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: ir.ShareInputArgument, TypeRef: ref, Required: true})
}

func (b *builder) level() ir.TypeRef {
	if b.claim("enum", LevelEnum) {
		b.plan.Enums = append(b.plan.Enums, rowfeatureops.ShareLevels(b.origin))
	}
	return ir.TypeRef{Name: LevelEnum}
}

func (b *builder) shareLink() ir.TypeRef {
	return b.addType(LinkType, "A link that opens a row to whoever holds its token.", ir.RoleEmbeddedStruct,
		b.field("id", uuidScalar, true, "The link's id."),
		b.field("targetType", "string", true, "The table of the row it opens, by its type's name."),
		b.field("targetId", uuidScalar, true, "The row's key."),
		b.fieldOf("level", b.level(), true, "What it lets its bearer do."),
		b.field("endsAt", dateTimeScalar, false, "When it ends; absent for no date."),
		b.field("revokedAt", dateTimeScalar, false, "When it was revoked."),
		b.field("createdBy", uuidScalar, true, "Who made it."),
		b.field("createdAt", dateTimeScalar, true, "When it was made."),
	)
}

func (b *builder) rowInvitation() ir.TypeRef {
	return b.addType(InvitationType, "An address invited to a row.", ir.RoleEmbeddedStruct,
		b.field("id", uuidScalar, true, "The invitation's id."),
		b.field("email", ir.EmailScalar, true, "The invited address."),
		b.field("targetType", "string", true, "The table of the row shared, by its type's name."),
		b.field("targetId", uuidScalar, true, "The row's key."),
		b.fieldOf("level", b.level(), true, "What the person may do."),
		b.field("invitedBy", uuidScalar, true, "Who invited them."),
		b.field("createdAt", dateTimeScalar, true, "When they were invited."),
		b.field("endsAt", dateTimeScalar, false, "When it can no longer be claimed; absent for no date."),
		b.field("acceptedAt", dateTimeScalar, false, "When it was claimed."),
		b.field("acceptedBy", uuidScalar, false, "The user who claimed it."),
		b.field("revokedAt", dateTimeScalar, false, "When it was revoked."),
	)
}

func (b *builder) claim(kind, name string) bool {
	if b.named[name] {
		return false
	}
	b.named[name] = true
	b.plan.Added = append(b.plan.Added, Added{Kind: kind, Name: name})
	return true
}

func (b *builder) useScalar(name string) {
	switch name {
	case "string", "number", "boolean":
		return
	}
	if !slices.Contains(b.plan.Scalars, name) {
		b.plan.Scalars = append(b.plan.Scalars, name)
	}
}

func (b *builder) field(name, typeName string, required bool, comment string) *ir.FieldDef {
	b.useScalar(typeName)
	return b.fieldOf(name, ir.TypeRef{Name: typeName}, required, comment)
}

func (b *builder) fieldOf(name string, ref ir.TypeRef, required bool, comment string) *ir.FieldDef {
	return &ir.FieldDef{Name: name, Comment: comment, TypeRef: ref, Required: required, Origin: b.origin}
}

func (b *builder) addType(name, comment string, role ir.Role, fields ...*ir.FieldDef) ir.TypeRef {
	if b.claim("type", name) {
		b.plan.Types = append(b.plan.Types, &ir.TypeDef{Name: name, Comment: comment, Role: role, Origin: b.origin, Fields: fields})
	}
	return ir.TypeRef{Name: name}
}

// Expand fills each set of api with its operations, read from db, the API's
// database, and adds the types they take and return. It assumes the sets
// passed verify.CheckShareOperations, and does nothing for an API without
// one. It returns the scalar names the added types use, so the caller can
// hydrate any api did not hold; one only db declares is copied from it. It
// may run again on its own output.
func Expand(api, db *ir.Schema, reg *registry.Registry) ([]string, error) {
	if db == nil {
		return nil, nil
	}
	var scalars []string
	for _, set := range api.OperationSets {
		if !Is(set) {
			continue
		}
		plan, err := PlanSet(set, db, reg)
		if err != nil {
			return nil, err
		}
		set.Operations = plan.Operations
		if api.Types == nil {
			api.Types = map[string]*ir.TypeDef{}
		}
		if api.Enums == nil {
			api.Enums = map[string]*ir.EnumDef{}
		}
		for _, td := range plan.Types {
			td.Owner = api.Name
			api.Types[td.Name] = td
		}
		for _, ed := range plan.Enums {
			ed.Owner = api.Name
			// Both sets name the enum, and a table's row features may
			// too; the first to add it keeps it.
			if api.Enums[ed.Name] == nil {
				api.Enums[ed.Name] = ed
			}
		}
		for _, name := range plan.Scalars {
			if !slices.Contains(scalars, name) {
				scalars = append(scalars, name)
			}
		}
	}
	if len(scalars) == 0 {
		return nil, nil
	}
	if api.Scalars == nil {
		api.Scalars = map[string]*ir.ScalarDef{}
	}
	for _, name := range scalars {
		if api.Scalars[name] != nil {
			continue
		}
		def := &ir.ScalarDef{Name: name}
		if declared := db.Scalars[name]; declared != nil {
			copied := *declared
			def = &copied
		}
		api.Scalars[name] = def
	}
	return scalars, nil
}
