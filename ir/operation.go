package ir

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// OperationSet represents a named group of API operations with shared
// middleware. It replaces the v1 Queries/Mutations split: the set name (the
// authoring class name) carries intent, and each operation carries its HTTP
// method explicitly via [FieldDef.HTTPMethod].
//
// Operations are modeled as [FieldDef] entries since they share the same
// structural properties (name, type reference, arguments, decorators).
// API-specific fields on FieldDef (Auth, Permissions, HTTPMethod, Middleware)
// are used by operation fields.
type OperationSet struct {
	// Name is the operation set name (the authoring class name).
	Name string `json:"name" yaml:"name"`

	// Description is the human-readable description.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Comment stores the node-attached comment for the operation set declaration.
	Comment string `json:"comment,omitempty" yaml:"comment,omitempty"`

	// Operations lists individual operations in declaration order.
	Operations []*FieldDef `json:"operations" yaml:"operations"`

	// Middleware holds set-level middleware defaults inherited by all operations.
	// Individual operations can override these via their own Middleware field.
	Middleware *MiddlewareConfig `json:"middleware,omitempty" yaml:"middleware,omitempty"`

	// ServiceCallers is the set-level service clause (@requireService or
	// @allowService on the class), inherited by every operation that declares
	// none and is not @publicRoute (see [EffectiveServiceCallers]).
	ServiceCallers *ServiceCallers `json:"serviceCallers,omitempty" yaml:"serviceCallers,omitempty"`

	// MCP holds set-level per-kind MCP invocation policy defaults (@mcp on
	// an operation-set class, D111, #683) inherited by @tableOperation
	// methods that declare no @mcp of their own.
	MCP *OperationSetMCP `json:"mcp,omitempty" yaml:"mcp,omitempty"`

	// Encrypted marks this entire operation set as requiring encrypted
	// payload transport.
	Encrypted bool `json:"encrypted,omitempty" yaml:"encrypted,omitempty"`

	// UserSessions is @userSessions on a class with no methods (D50): the
	// loader fills Operations with the user model's session routes. Nil for
	// every other set. See [UserSessionsConfig].
	UserSessions *UserSessionsConfig `json:"userSessions,omitempty" yaml:"userSessions,omitempty"`

	// UserAdministration is @userAdministration on a class with no methods
	// (D50): the loader fills Operations with the routes that manage users,
	// roles and grants. Nil for every other set. See
	// [UserAdministrationConfig].
	UserAdministration *UserAdministrationConfig `json:"userAdministration,omitempty" yaml:"userAdministration,omitempty"`

	// BehaviorOperations is @behaviorOperations(Type) on a class with no
	// methods (D103): the loader fills Operations with the operations of
	// the table's behaviors. Nil for every other set. See
	// [BehaviorOperationsConfig].
	BehaviorOperations *BehaviorOperationsConfig `json:"behaviorOperations,omitempty" yaml:"behaviorOperations,omitempty"`

	// GraphOperations is @graphOperations(Root, { ... }) on a class with
	// no methods (D138): the loader fills Operations with the operations
	// of the root's version graph. Nil for every other set. See
	// [GraphOperationsConfig].
	GraphOperations *GraphOperationsConfig `json:"graphOperations,omitempty" yaml:"graphOperations,omitempty"`

	// RowFeatureOperations is @rowFeatureOperations(Type, { ... }) on a
	// class with no methods (#723, D154): the loader fills Operations with
	// the operations of the table's references and files. Nil for every
	// other set. See [RowFeatureOperationsConfig].
	RowFeatureOperations *RowFeatureOperationsConfig `json:"rowFeatureOperations,omitempty" yaml:"rowFeatureOperations,omitempty"`

	// TriageOperations is @triageOperations(Party, { ... }) on a class
	// with no methods (#746, D157): the loader fills Operations with the
	// operations of the inbound path's triage. Nil for every other set.
	// See [TriageOperationsConfig].
	TriageOperations *TriageOperationsConfig `json:"triageOperations,omitempty" yaml:"triageOperations,omitempty"`

	// AccessGrantsOperations is @accessGrantsOperations({ ... }) on a
	// class with no methods (#735): the loader fills Operations with the
	// route of the active grants. Nil for every other set. See
	// [AccessGrantsOperationsConfig].
	AccessGrantsOperations *AccessGrantsOperationsConfig `json:"accessGrantsOperations,omitempty" yaml:"accessGrantsOperations,omitempty"`

	// ShareLinkOperations is @shareLinkOperations(Type, { path? }), and
	// InvitationOperations @invitationOperations(Type, { path? }), each on a
	// class with no methods (#1360): the loader fills Operations with the
	// routes of the table's share links, or of its invitations. Nil for
	// every other set. See [ShareLinkOperationsConfig] and
	// [InvitationOperationsConfig].
	ShareLinkOperations  *ShareLinkOperationsConfig  `json:"shareLinkOperations,omitempty" yaml:"shareLinkOperations,omitempty"`
	InvitationOperations *InvitationOperationsConfig `json:"invitationOperations,omitempty" yaml:"invitationOperations,omitempty"`

	// ErasureOperations is @erasureOperations(Root) on a class with no
	// methods (#926): the loader fills Operations with the operator routes
	// of the root's erasures. Nil for every other set. See
	// [ErasureOperationsConfig].
	ErasureOperations *ErasureOperationsConfig `json:"erasureOperations,omitempty" yaml:"erasureOperations,omitempty"`

	// ModerationOperations is @moderationOperations(Table, { ... }) on a
	// class with no methods (#931): the loader fills Operations with the
	// moderation report, queue, and act routes. Nil for every other set.
	// See [ModerationOperationsConfig].
	ModerationOperations *ModerationOperationsConfig `json:"moderationOperations,omitempty" yaml:"moderationOperations,omitempty"`

	// WebhookEndpointOperations is @webhookEndpointOperations(Table, { ... })
	// on a class with no methods (#821): the loader fills Operations with the
	// routes that register and run webhook endpoints. Nil for every other
	// set. See [WebhookEndpointOperationsConfig].
	WebhookEndpointOperations *WebhookEndpointOperationsConfig `json:"webhookEndpointOperations,omitempty" yaml:"webhookEndpointOperations,omitempty"`

	// Importer is @importer<Table>({ ... }) on a class with no methods
	// (#820): the loader fills Operations with the routes that start an
	// import of the table's rows, read it and cancel it. Nil for every other
	// set. See [ImporterConfig].
	Importer *ImporterConfig `json:"importer,omitempty" yaml:"importer,omitempty"`

	// MCPEvents is @mcpEvents(Table) on an API operation set class (SEP-3415):
	// methods in the set carrying @mcpEvent project DB @event occurrences on
	// Table into MCP events. Nil for every other set.
	MCPEvents *MCPEventsSetConfig `json:"mcpEvents,omitempty" yaml:"mcpEvents,omitempty"`

	// Auth, Permissions and Public are a @behaviorOperations set's and a
	// @graphOperations set's user clause, @auth, @requirePermission and
	// @publicRoute on its class
	// (D103, D138), which each operation the loader adds takes as its own. Every
	// other set's user clause is its operations' (an Authenticated base
	// reaches them as Auth), and the verification pass refuses these on
	// one.
	Auth                      bool     `json:"auth,omitempty" yaml:"auth,omitempty"`
	Permissions               []string `json:"permissions,omitempty" yaml:"permissions,omitempty"`
	Public                    bool     `json:"public,omitempty" yaml:"public,omitempty"`
	PublicAllowTenantGlobalDB bool     `json:"publicAllowTenantGlobalDb,omitempty" yaml:"publicAllowTenantGlobalDb,omitempty"`

	// Extensions holds extension decorator data keyed by extension name; see
	// [Schema.Extensions].
	Extensions map[string]json.RawMessage `json:"extensions,omitempty" yaml:"extensions,omitempty"`
}

// MiddlewareConfig holds middleware configuration for rate limiting, body size
// limits, and request timeouts.
//
// When set on an [OperationSet], values are inherited by all operations within
// the set. When set on a [FieldDef], values override the OperationSet defaults
// for that operation. A nil pointer for any field means no override (inherit
// from parent or use server default).
type MiddlewareConfig struct {
	// RateLimit is the maximum number of requests per minute.
	RateLimit *int `json:"rateLimit,omitempty" yaml:"rateLimit,omitempty"`

	// RateLimitKey names what RateLimit counts per (D131): empty or
	// RateLimitKeyIP counts per client IP address, RateLimitKeyPrincipal
	// per the principal the auth provider resolves for the request. An
	// extension may name another principal key, its own word for the
	// principal its routers read. It travels with RateLimit: an operation's
	// own @rateLimit replaces the set's, key and all.
	RateLimitKey string `json:"rateLimitKey,omitempty" yaml:"rateLimitKey,omitempty"`

	// BodyLimit is the maximum request body size in megabytes.
	BodyLimit *int `json:"bodyLimit,omitempty" yaml:"bodyLimit,omitempty"`

	// Timeout is the maximum request processing time in seconds.
	Timeout *int `json:"timeout,omitempty" yaml:"timeout,omitempty"`
}

// ServiceCallersMode is how an operation admits a calling service (D37).
type ServiceCallersMode string

const (
	// ServiceCallersRequire (@requireService) admits only a listed service.
	// With a user clause, the service must forward an end user who meets
	// it; without one, no end user is looked at.
	ServiceCallersRequire ServiceCallersMode = "require"

	// ServiceCallersAllow (@allowService) admits an end user who meets the
	// operation's user clause, or a listed service with no end user, which
	// then stands in for the user. It needs a user clause.
	ServiceCallersAllow ServiceCallersMode = "allow"
)

// ServiceCallers is the service clause of an operation or an operation set
// (@requireService or @allowService): which deployables may call it, beside
// the end-user clause (Auth, Permissions, RequireOwnership). Section 9.3 of
// docs/stack-model.md has the rules.
//
// When set on an [OperationSet], every operation of the set takes it unless
// the operation declares its own, which replaces it, or is @publicRoute.
// [EffectiveServiceCallers] applies that rule.
type ServiceCallers struct {
	// Mode is ServiceCallersRequire or ServiceCallersAllow.
	Mode ServiceCallersMode `json:"mode" yaml:"mode"`

	// From lists the API services whose servers may call, by service name
	// (the handles in @requireService({ from })). Empty means every server
	// with a calls edge to the API in the stack: from narrows the edges and
	// never widens them.
	From []string `json:"from,omitempty" yaml:"from,omitempty"`
}

// EffectiveServiceCallers returns the service clause that applies to op in
// set: op's own, else the set's unless op is @publicRoute, which opens its
// route even in a set with a service clause. Nil means no service clause.
func EffectiveServiceCallers(set *OperationSet, op *FieldDef) *ServiceCallers {
	if op == nil {
		return nil
	}
	if op.ServiceCallers != nil {
		return op.ServiceCallers
	}
	if set == nil || op.Public {
		return nil
	}
	return set.ServiceCallers
}

// HasUserClause reports whether the operation requires an end user: @auth
// (an Authenticated set reaches its operations as Auth), @requirePermission
// or @requireOwnership.
func (f *FieldDef) HasUserClause() bool {
	return f.Auth || len(f.Permissions) > 0 || f.RequireOwnership
}

// ValidateRestPath refuses a path segment of an operation's rest path
// written as :name, a parameter in Express's and Hono's routes, which
// OpenAPI and every generated router read as text: a path parameter is
// {name} (D100). The message gives the path with each such segment
// rewritten. A colon inside a segment ("orders:cancel") is text.
func ValidateRestPath(path string) error {
	segments := strings.Split(path, "/")
	var colons []string
	for i, segment := range segments {
		if name, ok := strings.CutPrefix(segment, ":"); ok && name != "" {
			colons = append(colons, strconv.Quote(segment))
			segments[i] = "{" + name + "}"
		}
	}
	if len(colons) == 0 {
		return nil
	}
	what := "a path parameter as " + colons[0]
	if len(colons) > 1 {
		what = "path parameters as " + strings.Join(colons[:len(colons)-1], ", ") + " and " + colons[len(colons)-1]
	}
	return fmt.Errorf("@rest path %q writes %s, which OpenAPI and the generated routers read as text; write it in braces: %q", path, what, strings.Join(segments, "/"))
}

// IsMCPEvents reports whether this operation set is an @mcpEvents(Table)
// declaration (SEP-3415) whose methods declare MCP events rather than REST routes.
func (s *OperationSet) IsMCPEvents() bool {
	return s != nil && s.MCPEvents != nil
}

// The @rateLimit keys of the core (D131). An extension may register
// another principal key.
const (
	// RateLimitKeyIP counts a route's requests per client IP address. It is
	// the key of a @rateLimit that names none.
	RateLimitKeyIP = "ip"
	// RateLimitKeyPrincipal counts a route's requests per the principal the
	// auth provider resolves for the request, in a store every replica
	// shares.
	RateLimitKeyPrincipal = "principal"
)
