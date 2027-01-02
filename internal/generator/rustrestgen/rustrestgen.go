// Package rustrestgen generates Rust Axum REST API server crates from
// API-kind schemas.
package rustrestgen

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/identitydesc"
	"github.com/parable-work/superschematic/internal/generator/importplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/permcatalog"
	"github.com/parable-work/superschematic/internal/generator/rustapigen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// EndpointInfo describes a generated Rust REST endpoint.
type EndpointInfo struct {
	Name         string
	Namespace    string
	FunctionName string
	HandlerName  string
	Path         string
	Method       string
	Description  string
	// ArgsName is the operation's Args struct: its decoded path, query and
	// body arguments and its input, one field each.
	ArgsName  string
	PathArgs  []ParamInfo
	QueryArgs []ParamInfo
	// BodyArgs are the undecorated scalar arguments of an operation that is
	// not GET, read from the JSON body object; BodyRequired reports whether
	// one is required, so a request without a body is refused.
	BodyArgs     []ParamInfo
	BodyRequired bool
	// Input is the operation's input type, read from the body; nil without
	// one.
	Input *InputInfo
	// Uploads are the operation's multipart file upload fields (D81), in
	// input field order; empty when the operation takes no file parts.
	Uploads []UploadFieldInfo
	// Download is the operation's FileDownload<C> result spec (D81, D141),
	// nil for JSON operations.
	Download *ir.FileDownloadDef
	// Page is the operation's @paginated (D60), nil for every other: its
	// Args carry the page asked for, read from the cursor and limit query
	// parameters, and it returns a page of the list it declares.
	Page *PageInfo
	// Sort is an unpaged list operation's SortBy argument (D60, amended),
	// nil for paged operations (which carry Page.Sort) and unsorted ones.
	Sort *SortInfo
	// Filter is the operation's FilterBy (D106), nil for every other: its
	// Args carry what the request filters by, typed, read from the bracket
	// form's query parameters after the operation's own.
	Filter *FilterInfo
	// OutputRustType is the Rust type of the operation's result: for a
	// paged operation the page, runtime::page::Page<types::ItemView>, which
	// names the runtime by the API crate's re-export (D43).
	OutputRustType string
	// WebhookProvider is the @hmacVerified provider, or empty. build_router
	// wraps the route in webhook_verified with that provider's verifier.
	WebhookProvider string
	// RequiresAuth marks a route that needs a caller (@auth,
	// @requirePermission, @requireOwnership, an Authenticated set), which
	// Implementations.authenticator establishes. RequiredPerms is its
	// @requirePermission list, of which the caller must hold one.
	// RequireOwnership leaves the ownership check to the implementation.
	RequiresAuth bool
	// OpenToLinks marks a route that needs a caller and lets a share link
	// with nobody signed in be one (#1360), and ResolvesLink a route that
	// needs none and resolves the link a request carries.
	OpenToLinks      bool
	ResolvesLink     bool
	RequiredPerms    []string
	RequireOwnership bool
	// RateLimit, BodyLimit and Timeout are the route's @rateLimit requests
	// per minute, @bodyLimit megabytes and @timeout seconds; 0 without the
	// directive. A value below 1 is no directive, as in the TypeScript
	// server.
	RateLimit int
	BodyLimit int
	Timeout   int
	// PrincipalRateLimit marks a RateLimit that counts per principal, the
	// core's @rateLimit key 'principal' (D131): the route counts each
	// caller its permission check admits in
	// Implementations.principal_rate_limit_store, under RateLimitBucket.
	PrincipalRateLimit bool
	RateLimitBucket    string
	// Idempotent is the operation's @idempotent (D140), nil for every
	// other: the route keeps the key a request sends in
	// Implementations.idempotency_store and answers a repeat what the first
	// request was, after the permission check and around the timeout.
	Idempotent *ir.IdempotentConfig
	// ServiceCallers is the operation's effective @requireService or
	// @allowService clause; nil without one. ServiceStep marks a route of a
	// crate whose schema has a service clause anywhere: Implementations then
	// has a service_authenticator, and every route verifies a service
	// credential when the request carries one (D37).
	ServiceCallers *ir.ServiceCallers
	ServiceStep    bool
	// Manual marks an operation declared @manualRouteRegistration, whose
	// handler is a method of the ManualRoutes trait, which
	// build_router_with_manual_routes mounts, or which the service mounts
	// itself (D51).
	Manual bool
	// OperationID is the operation's OpenAPI operation id, apigen's
	// HandlerName (GreetingGreetHandler): its key in what the user model's
	// capabilities route answers (D50).
	OperationID string
	// IdentityOperation names the user model's operation (D50) the
	// endpoint is, one of the ir.IdentityOp constants; empty for every
	// other. The identity runtime serves it: build_router mounts the
	// runtime's handler, and no namespace trait has a method for it.
	IdentityOperation string
	// Behavior is the behavior operation the endpoint runs (D103), nil for
	// every other: build_router mounts it as any operation, and its
	// handler runs it through the behaviors' core (src/behaviors.rs), so
	// no namespace trait has a method for it.
	Behavior *BehaviorInfo

	// Table is the table operation the endpoint is (D106), nil for every
	// other: the router's handler serves it from the table's repository
	// (src/tables.rs), and its namespace's trait has no method for it.
	Table *TableInfo

	// Graph is the graph operation the endpoint is (D138), nil for every
	// other: the router's handler runs it through the graph's facade
	// (src/graphs.rs), and its namespace's trait has no method for it.
	Graph *GraphInfo

	// RowFeature is the row feature operation the endpoint is (#723), nil
	// for every other: the router's handler runs it through the
	// repositories' references and attachments (src/rowfeatures.rs), and
	// its namespace's trait has no method for it.
	RowFeature *RowFeatureInfo

	// AccessGrants is the active grants' route the endpoint is (#735), nil
	// for every other: the router's handler lists the grants the caller may
	// see through the repositories of the API's database
	// (src/accessgrants.rs), and its namespace's trait has no method for
	// it.
	AccessGrants *AccessGrantsInfo

	// Share is the share link or invitation operation the endpoint is
	// (#1360), nil for every other: the router's handler runs it through
	// src/sharing.rs, so its namespace's trait has no method for it.
	Share *ShareInfo

	// Triage is the triage operation the endpoint is (#746), nil for every
	// other: the router's handler runs it through Implementations.inbound
	// (src/triage.rs), and its namespace's trait has no method for it.
	Triage *TriageInfo
	// Erasure is the cross-store erasure operation (#926), nil for every other.
	Erasure *ErasureInfo

	// Moderation is the moderation operation the endpoint is (#931), nil
	// for every other: the router's handler runs it through
	// Implementations.moderation (src/moderation.rs).
	Moderation *ModerationInfo

	// WebhookEndpoint is the webhook endpoint operation the endpoint is
	// (#821), nil for every other: the router's handler runs it through
	// RouterOptions.webhook_endpoints.
	WebhookEndpoint *WebhookEndpointInfo

	// BatchOf is the operation the endpoint runs once for each id of its
	// request (#819), nil for every other, and BatchKey the path parameter
	// that names its row; ExportOf is the list of which the endpoint
	// streams every row (#820). The router serves both, so its namespace's
	// trait has no method for either. Batched marks an operation of which
	// the API has a batch.
	BatchOf  *EndpointInfo
	BatchKey string
	ExportOf *EndpointInfo
	Batched  bool

	// Import is the operation's import route when it is an @importer's
	// start or cancel (#820), which the runtime's importer serves; nil for
	// every other operation. Imported marks a table's read those routes
	// answer with.
	Import   *ImportRoute
	Imported bool
	// Autonomy is the operation's @autonomy declaration (D158, #622), nil
	// when undeclared: the router's handler passes it to RouterOptions.route_gate
	// when an agent run calls the route directly.
	Autonomy *ir.OperationAutonomy

	// Subscribable is the operation's @subscribable configuration (#696), nil
	// when undeclared.
	Subscribable *ir.SubscribableConfig

	// PublicRoute marks an operation declared @publicRoute (or belonging to a
	// @publicRoute operation set) (#923).
	PublicRoute bool

	// PublicAllowTenantGlobalDB marks a @publicRoute operation opting into
	// read/write access to @tenantGlobal tables via PublicDeps.global_db (#923).
	PublicAllowTenantGlobalDB bool
}

// PageInfo is a paged operation's @paginated (D60) as the crate renders it.
// Its Args struct has the associated const PAGE,
// PageSpec::new(DefaultLimit, MaxLimit), by which the router reads the page
// asked for into its page field and its check holds a caller's to the
// route's rules; the implementation returns runtime::page::Page of
// ItemRustType, which the router answers as the envelope's data,
// {items, next}.
type PageInfo struct {
	// DefaultLimit is the limit of a request that sends none, and MaxLimit
	// the largest one may send.
	DefaultLimit int
	MaxLimit     int
	// ItemRustType is the Rust type of the page's items, the element of the
	// list the operation declares: types::ItemView, or String.
	ItemRustType string
	// Sort is the operation's sort argument (D60, amended), nil for a page
	// without one. PAGE is then sorted by it: the router's decode reads the
	// request with PageSpec::query and unbinds it with PageSpec::unbind, so
	// the implementation's args.page holds the sort, its default filled
	// in, and its own cursor; the handler binds the page's next to the
	// sort with Page::bind. An in-process caller (D43) checks its Args,
	// unbinds and binds the same way. The sort is not one of the Args'
	// query fields.
	Sort *apigen.PageSort
}

// SpecExpr is the PageSpec of the route's limits, and its sort:
// PageSpec::new(2, 5).sorted(SortSpec::new("sort", &["name", "sku"],
// "name")).
func (p PageInfo) SpecExpr() string {
	spec := fmt.Sprintf("PageSpec::new(%d, %d)", p.DefaultLimit, p.MaxLimit)
	if p.Sort == nil {
		return spec
	}
	fields := make([]string, len(p.Sort.Fields))
	for i, field := range p.Sort.Fields {
		fields[i] = rustString(field)
	}
	return fmt.Sprintf("%s.sorted(SortSpec::new(%s, &[%s], %s))", spec, rustString(p.Sort.Param), strings.Join(fields, ", "), rustString(p.Sort.Default))
}

// IdentityConst is the identity runtime's constant naming the user model's
// operation: OP_CHANGE_PASSWORD for changePassword.
func (e EndpointInfo) IdentityConst() string {
	return "OP_" + strings.ToUpper(rustutil.ToSnakeCase(e.IdentityOperation))
}

// IdentityControlCalls are ControlCalls without the route's permissions,
// for a user model's route: the identity runtime's handler checks an
// administration route's permission itself, under the service's
// permission prefix, so the router asks only for a caller.
func (e EndpointInfo) IdentityControlCalls(limits, authenticator, serviceAuthenticator string) []string {
	e.RequiredPerms = nil
	return e.ControlCalls(limits, authenticator, serviceAuthenticator)
}

// ServiceOnly reports whether only a service calls the route
// (@requireService), so the user model's capabilities leaves it out.
func (e EndpointInfo) ServiceOnly() bool {
	return e.ServiceCallers != nil && e.ServiceCallers.Mode == ir.ServiceCallersRequire
}

// AllowsService reports whether the route is @allowService: a listed
// service caller stands in for the end user, so the handler may get no
// principal.
func (e EndpointInfo) AllowsService() bool {
	return e.ServiceCallers != nil && e.ServiceCallers.Mode == ir.ServiceCallersAllow
}

// RateLimitExpr is the route's @rateLimit as OperationInfo.rate_limit
// states it: Some(<requests per minute>), or None without one. The
// router's limiter is the operation's in the RateLimits registry, which
// reads it (D44, amended).
func (e EndpointInfo) RateLimitExpr() string {
	if e.RateLimit <= 0 {
		return "None"
	}
	return fmt.Sprintf("Some(%d)", e.RateLimit)
}

// BodyLimitExpr is the operation's @bodyLimit in mebibytes as
// OperationInfo.body_limit states it: Some(n), or None without one.
func (e EndpointInfo) BodyLimitExpr() string {
	if e.BodyLimit <= 0 {
		return "None"
	}
	return fmt.Sprintf("Some(%d)", e.BodyLimit)
}

// ServiceExpr is the operation's effective service clause as
// OperationInfo.service states it, as its route applies it:
// Some(ServiceClause { mode: ServiceMode::Require, from: &["shop-orders"] }),
// or None without one. A route applies a clause only on a crate with the
// service step, so an operation of a crate without one has none (D37,
// amended).
func (e EndpointInfo) ServiceExpr() string {
	if e.ServiceCallers == nil || !e.ServiceStep {
		return "None"
	}
	from := make([]string, len(e.ServiceCallers.From))
	for i, api := range e.ServiceCallers.From {
		from[i] = rustString(api)
	}
	mode := "Require"
	if e.AllowsService() {
		mode = "Allow"
	}
	return fmt.Sprintf("Some(ServiceClause { mode: ServiceMode::%s, from: &[%s] })", mode, strings.Join(from, ", "))
}

// ConstName is the operation's OperationInfo constant in the crate's
// operations module: ORDERS_GET_ORDER.
func (e EndpointInfo) ConstName() string {
	return constName(e.HandlerName)
}

// ImplementationsField is the field of Implementations that holds the
// operation's namespace implementation.
func (e EndpointInfo) ImplementationsField() string {
	return rustutil.ToSnakeCase(e.Namespace)
}

// SnakeName is the operation's namespace and method in snake_case,
// orders_get_order, as the router names its handler and decoder.
func (e EndpointInfo) SnakeName() string {
	return e.ImplementationsField() + "_" + e.FunctionName
}

// SortInfo is an unpaged list operation's SortBy argument (D60, amended).
type SortInfo struct {
	Param   string
	Field   string
	Fields  []string
	Default string
}

// SpecExpr is the SortSpec expression for the route's standalone SortBy.
func (s SortInfo) SpecExpr() string {
	fields := make([]string, len(s.Fields))
	for i, field := range s.Fields {
		fields[i] = rustString(field)
	}
	if s.Default == "" {
		return fmt.Sprintf("SortSpec::optional(%s, &[%s])", rustString(s.Param), strings.Join(fields, ", "))
	}
	return fmt.Sprintf("SortSpec::new(%s, &[%s], %s)", rustString(s.Param), strings.Join(fields, ", "), rustString(s.Default))
}

// UploadFieldInfo describes one multipart file field of an operation (D81).
type UploadFieldInfo struct {
	Name         string
	Required     bool
	MaxBytes     int64
	ContentTypes []string
	Extensions   []string
}

// SpecExpr renders this field as a Rust UploadFieldSpec literal.
func (u UploadFieldInfo) SpecExpr() string {
	types := make([]string, len(u.ContentTypes))
	for i, ct := range u.ContentTypes {
		types[i] = rustString(ct)
	}
	exts := make([]string, len(u.Extensions))
	for i, ext := range u.Extensions {
		exts[i] = rustString(ext)
	}
	return fmt.Sprintf(
		"UploadFieldSpec { name: %s, required: %t, max_bytes: %d, content_types: &[%s], extensions: &[%s] }",
		rustString(u.Name),
		u.Required,
		u.MaxBytes,
		strings.Join(types, ", "),
		strings.Join(exts, ", "),
	)
}

// DownloadConst is the router static holding this operation's FileSpec.
func (e EndpointInfo) DownloadConst() string {
	return e.ConstName() + "_DOWNLOAD"
}

// DownloadSpecExpr renders this operation's FileDownload as a Rust FileSpec literal.
func (e EndpointInfo) DownloadSpecExpr() string {
	d := e.Download
	if d == nil {
		return ""
	}
	contentTypes := make([]string, len(d.ContentTypes))
	for i, ct := range d.ContentTypes {
		contentTypes[i] = rustString(ct)
	}
	optStr := func(s string) string {
		if s == "" {
			return "None"
		}
		return fmt.Sprintf("Some(%s)", rustString(s))
	}
	sandbox := d.Sandbox != nil
	var allow []string
	if d.Sandbox != nil {
		allow = make([]string, len(d.Sandbox.Allow))
		for i, tok := range d.Sandbox.Allow {
			allow[i] = rustString(tok)
		}
	}
	return fmt.Sprintf(
		"FileSpec { content_type: %s, content_types: &[%s], filename: %s, disposition: %s, cache_control: %s, sandbox: %t, sandbox_allow: &[%s] }",
		rustString(d.ContentType),
		strings.Join(contentTypes, ", "),
		optStr(d.Filename),
		optStr(d.Disposition),
		optStr(d.CacheControl),
		sandbox,
		strings.Join(allow, ", "),
	)
}

// HasArgs reports whether the implementation method takes an Args struct:
// a paged operation's holds its page, an unpaged sorted one's its sort,
// and a filtered one's its filter, even without another argument.
func (e EndpointInfo) HasArgs() bool {
	return e.Input != nil || len(e.Uploads) > 0 || len(e.PathArgs) > 0 || len(e.QueryArgs) > 0 || len(e.BodyArgs) > 0 || e.Page != nil || e.Sort != nil || e.Filter != nil || e.ExportOf != nil
}

// ReadsQuery reports whether the handler's decode function reads the query
// string: for a query argument, for the filters, for an unpaged sort, or
// for the page's cursor and limit.
func (e EndpointInfo) ReadsQuery() bool {
	return len(e.QueryArgs) > 0 || e.Page != nil || e.Sort != nil || e.Filter != nil || e.ExportOf != nil
}

// DecodeSteps are what the handler's decode function reads, in its order,
// as its comment lists them.
func (e EndpointInfo) DecodeSteps() string {
	steps := []string{"path", "query"}
	if e.Filter != nil {
		steps = append(steps, "the filter")
	}
	if e.Page != nil {
		steps = append(steps, "the page")
	} else if e.Sort != nil {
		steps = append(steps, "the sort")
	}
	return strings.Join(append(steps, "input"), ", ") + ", then body fields"
}

// ReadsBody reports whether the handler reads the request body: for the
// input, which the Go router reads on any method, for file uploads, or for
// scalar arguments.
func (e EndpointInfo) ReadsBody() bool {
	return e.Input != nil || len(e.Uploads) > 0 || len(e.BodyArgs) > 0
}

// UsesBytesBody reports whether the handler decodes its JSON request body
// directly from raw bytes via parse_<type>_bytes without allocating an
// intermediate serde_json::Value DOM.
func (e EndpointInfo) UsesBytesBody() bool {
	return e.Input != nil && len(e.Uploads) == 0 && len(e.BodyArgs) == 0 && !e.TakesRawInput()
}

// DecodeParams are the parameters of the handler's decode function, one
// per place it reads an argument from.
func (e EndpointInfo) DecodeParams() []string {
	var params []string
	if len(e.PathArgs) > 0 {
		params = append(params, "captures: &HashMap<String, String>")
	}
	if e.ReadsQuery() {
		params = append(params, "query: &QueryValues")
	}
	if len(e.Uploads) > 0 {
		params = append(params, "decoded: &DecodedUpload")
	} else if e.UsesBytesBody() {
		params = append(params, "body: &[u8]")
	} else if e.ReadsBody() {
		params = append(params, "body: Option<Value>")
	}
	return params
}

// DecodeCall is the argument list the handler passes its decode function.
func (e EndpointInfo) DecodeCall() string {
	var args []string
	if len(e.PathArgs) > 0 {
		args = append(args, "&path_params")
	}
	if e.ReadsQuery() {
		args = append(args, "&query")
	}
	if len(e.Uploads) > 0 {
		args = append(args, "&decoded")
	} else if e.UsesBytesBody() {
		args = append(args, "&body")
	} else if e.ReadsBody() {
		args = append(args, "body")
	}
	return strings.Join(args, ", ")
}

// UsesTypes reports whether the method's signature names the types crate.
func (e EndpointInfo) UsesTypes() bool {
	return strings.Contains(e.OutputRustType, "types::")
}

// HasPathCaptures reports whether the route's path has a {param} capture,
// which a manual route's handler reads into its RequestContext.
func (e EndpointInfo) HasPathCaptures() bool {
	return strings.Contains(e.Path, "{")
}

// HasControls reports whether the route has a traffic control, needs a
// caller, runs the service step, uploads files, or keeps idempotency keys:
// build_router applies RouteControls to it.
func (e EndpointInfo) HasControls() bool {
	return e.ReadsCaller() || e.ServiceStep || e.RateLimit > 0 || e.BodyLimit > 0 || len(e.Uploads) > 0 || e.Timeout > 0 || e.Idempotent != nil
}

// AutonomyClassExpr is the Rust Option<&'static str> expression for the
// endpoint's @autonomy class, or None when undeclared (#622).
func (e EndpointInfo) AutonomyClassExpr() string {
	if e.Autonomy == nil || e.Autonomy.Class == "" {
		return "None"
	}
	return fmt.Sprintf("Some(%s)", rustString(e.Autonomy.Class))
}

// AutonomyModeExpr is the Rust Option<&'static str> expression for the
// endpoint's @autonomy mode, or None when undeclared (#622).
func (e EndpointInfo) AutonomyModeExpr() string {
	if e.Autonomy == nil || e.Autonomy.Mode == "" {
		return "None"
	}
	return fmt.Sprintf("Some(%s)", rustString(e.Autonomy.Mode))
}

// IdempotencyOperation names the endpoint to the store of its keys: its
// namespace and its name, as the Go and TypeScript routers name it (D140).
func (e EndpointInfo) IdempotencyOperation() string {
	return e.Namespace + "." + e.Name
}

// RequiredPermsExpr is the Rust slice literal of the endpoint's
// @requirePermission list, e.g. `&["orders.read"]` or `&[]`.
func (e EndpointInfo) RequiredPermsExpr() string {
	perms := make([]string, len(e.RequiredPerms))
	for i, perm := range e.RequiredPerms {
		perms[i] = rustString(perm)
	}
	return fmt.Sprintf("&[%s]", strings.Join(perms, ", "))
}

// IdempotencyTTLExpr is the Rust Duration expression for the endpoint's
// @idempotent TTL.
func (e EndpointInfo) IdempotencyTTLExpr() string {
	if e.Idempotent == nil || e.Idempotent.TTL() == 0 {
		return "idempotency::DEFAULT_TTL"
	}
	return fmt.Sprintf("std::time::Duration::from_secs(%d)", e.Idempotent.TTL())
}

// IdempotencyInFlightExpr is the Rust Duration expression for the endpoint's
// in-flight idempotency lease (its @timeout, or idempotency::DEFAULT_IN_FLIGHT).
func (e EndpointInfo) IdempotencyInFlightExpr() string {
	if e.Timeout > 0 {
		return fmt.Sprintf("std::time::Duration::from_secs(%d)", e.Timeout)
	}
	return "idempotency::DEFAULT_IN_FLIGHT"
}

// ControlCalls are the RouteControls builder calls of the route, in the
// order a request meets them: the rate limit, the body limit, the service
// step, the permission check, a rate limit per principal, the idempotency
// step (D140), then the timeout around the handler.
// limits is the Rust expression of the RateLimits registry the route takes
// its operation's limiter from (D44, amended); empty gives the route a
// limiter of its own, as a manual route the service mounts itself has.
// authenticator and serviceAuthenticator are the Rust expressions of the
// Arc<dyn Authenticator> and the Arc<dyn ServiceAuthenticator> the checks
// use.
func (e EndpointInfo) ControlCalls(limits, authenticator, serviceAuthenticator string) []string {
	return e.controlCalls(limits, authenticator, serviceAuthenticator, false)
}

func (e EndpointInfo) controlCalls(limits, authenticator, serviceAuthenticator string, check bool) []string {
	var calls []string
	if e.RateLimit > 0 && !e.PrincipalRateLimit {
		if limits == "" {
			calls = append(calls, fmt.Sprintf(".rate_limit(%d)", e.RateLimit))
		} else {
			calls = append(calls, fmt.Sprintf(".rate_limiter(%s.of(&crate::operations::%s))", limits, e.ConstName()))
		}
	}
	if e.BodyLimit > 0 {
		calls = append(calls, fmt.Sprintf(".body_limit_megabytes(%d)", e.BodyLimit))
	} else if len(e.Uploads) > 0 {
		calls = append(calls, fmt.Sprintf(".body_limit_bytes(upload_body_limit_bytes(%s::UPLOADS, DEFAULT_BODY_LIMIT))", e.ArgsName))
	}
	if e.ServiceStep {
		calls = append(calls, e.serviceCall(serviceAuthenticator))
	}
	if e.RequiresAuth {
		perms := make([]string, len(e.RequiredPerms))
		for i, perm := range e.RequiredPerms {
			perms[i] = rustString(perm)
		}
		calls = append(calls, fmt.Sprintf(".authorize(%s, &[%s])", authenticator, strings.Join(perms, ", ")))
		// The authenticator is told of each call of the operation, which
		// the access log records (D156).
		calls = append(calls, fmt.Sprintf(".operation(%s)", rustString(e.Name)))
	}
	if e.OpenToLinks {
		calls = append(calls, ".open_to_links()")
	}
	if e.ResolvesLink {
		calls = append(calls, fmt.Sprintf(".resolve_link(%s)", authenticator))
	}
	if e.RateLimit > 0 && e.PrincipalRateLimit {
		calls = append(calls, fmt.Sprintf(".principal_rate_limit(%s, %s, %d)", principalStore(serviceAuthenticator), rustString(e.RateLimitBucket), e.RateLimit))
	}
	if e.Idempotent != nil {
		method := ".idempotent"
		if check {
			method = ".idempotent_check"
		}
		calls = append(calls, fmt.Sprintf("%s(%s, %s, %d, %t)", method, idempotencyStore(serviceAuthenticator), rustString(e.IdempotencyOperation()), e.Idempotent.TTL(), e.Idempotent.Required))
	}
	if e.Timeout > 0 {
		calls = append(calls, fmt.Sprintf(".timeout_seconds(%d)", e.Timeout))
	}
	return calls
}

// principalStore is the Rust expression of the store a principal rate
// limit counts in (D131): the router's Implementations field when the
// route's other controls read the router's state, the bare name in a
// manual route's doc.
func principalStore(serviceAuthenticator string) string {
	if strings.Contains(serviceAuthenticator, "state.implementations.") {
		return "Arc::clone(&state.implementations.principal_rate_limit_store)"
	}
	return "principal_rate_limit_store"
}

// idempotencyStore is the Rust expression of the store an @idempotent
// route keeps its keys in (D140), as principalStore names its store.
func idempotencyStore(serviceAuthenticator string) string {
	if strings.Contains(serviceAuthenticator, "state.implementations.") {
		return "Arc::clone(&state.implementations.idempotency_store)"
	}
	return "idempotency_store"
}

// serviceCall is the route's service step: its @requireService or
// @allowService rule with the APIs of its from, or, on a route without a
// rule, identify_service, which verifies a credential that is present and
// puts its caller on the request.
func (e EndpointInfo) serviceCall(serviceAuthenticator string) string {
	if e.ServiceCallers == nil {
		return fmt.Sprintf(".identify_service(%s)", serviceAuthenticator)
	}
	from := make([]string, len(e.ServiceCallers.From))
	for i, api := range e.ServiceCallers.From {
		from[i] = rustString(api)
	}
	method := "require_service"
	if e.AllowsService() {
		method = "allow_service"
	}
	return fmt.Sprintf(".%s(%s, &[%s])", method, serviceAuthenticator, strings.Join(from, ", "))
}

// APIOutput contains generated Rust REST API metadata.
type APIOutput struct {
	rustapigen.APIOutputBase
	// Endpoints are the operations the router mounts.
	Endpoints []EndpointInfo
	// FilterCopies holds whole-filter copy impls for filtered list operations
	// whose items source from a table in a dependency database (D112).
	FilterCopies []FilterCopyInfo
	// ManualEndpoints are the @manualRouteRegistration operations: a method
	// each of the ManualRoutes trait, whose handlers
	// build_router_with_manual_routes mounts, as a stack's server does with
	// what the implementation's create_manual_routes builds (D51), or the
	// service mounts itself.
	ManualEndpoints []EndpointInfo
	// IdentityEndpoints are the user model's operations (D50), which the
	// identity runtime serves: build_router mounts the runtime's handler of
	// each with its route's controls.
	IdentityEndpoints []EndpointInfo
	// Identity is the core user model's wiring (D50): set when the API's
	// authDb has a User table and an operation, one of IdentityEndpoints
	// included, needs a caller. Implementations.authenticator is then the
	// identity runtime's IdentityAuthenticator, build_router serves the
	// user model's routes and the trusted origins' CORS, and src/identity.rs
	// holds the authDb's descriptor, the scalar catalog, the store and the
	// service. Nil otherwise, and the crate is the one it was before.
	Identity *IdentityInfo
	// WebhookProviders are the @hmacVerified providers of every endpoint,
	// manual ones included, sorted: Implementations.webhook_verifiers needs a
	// verifier for each, as the Go server's WebhookVerifiers map does.
	WebhookProviders []string
	// HasAuth reports whether an endpoint, manual ones and the user model's
	// included, needs a caller: Implementations then has an authenticator.
	HasAuth bool
	// ResolvesLinks reports whether a database the API reads keeps share
	// links (#1360): the routes that need no caller then resolve the one a
	// request carries, and Implementations has an authenticator for it.
	ResolvesLinks bool
	// HasControls reports whether an endpoint, manual ones and the user
	// model's included, has RouteControls.
	HasControls bool
	// HasServiceCallers reports whether an endpoint, manual ones included,
	// has a service clause: Implementations then has a
	// service_authenticator, and every route runs the service step (D37).
	HasServiceCallers bool
	// HasPrincipalRateLimit reports whether a route's @rateLimit counts per
	// principal (D131): Implementations then has a
	// principal_rate_limit_store, which every such route counts in.
	HasPrincipalRateLimit bool
	// IdempotencyTable names the table of the API's database that keeps
	// the keys of its @idempotent operations (D140), nil for an API with
	// none: Implementations then has an idempotency_store, lib.rs states
	// the names as IDEMPOTENCY_TABLE, and Implementations::new builds the
	// store over Deps.db on it.
	IdempotencyTable *ir.IdempotencyTable
	// OpenAPIJSON is the service's OpenAPI document as apigen builds it
	// for every server: written to openapi.json, embedded in src/openapi.rs
	// and served at GET /api/openapi.json.
	OpenAPIJSON string
	// PermissionCatalogJSON is the API's permissions.json as apigen builds
	// it, written beside openapi.json; empty when no operation names a
	// permission.
	PermissionCatalogJSON string
	// HasEnvConfig is true when the build writes src/config.rs, the env
	// loader of the service's @envVars type and, for a crate with Deps,
	// its EnvConfig (D57); lib.rs then declares it.
	HasEnvConfig bool
	// ReadsAcrossTables is whether a database the API reads has a calendar
	// source (D152) or a @searchable table (D155): the crate's dependency
	// on its Rust types then turns on their repositories, whose definition
	// the runtime's orm::calendar and orm::search_tables read and an app's
	// routes for them open, on Postgres (D188) or SQLite (#615).
	ReadsAcrossTables bool
	// heldDatabases are the databases the API reads whose rows keep to a
	// caller (D156): an @audience table or grants. A behavior operation on
	// one checks the caller's reach of the row before the core runs
	// (BehaviorsHeld).
	heldDatabases map[string]bool
	// Providers are the API's runtime providers (D159, D185): its slots,
	// the provider crates its config lists, which Cargo.toml depends on,
	// and the config fields they read. src/providers.rs holds them, and
	// Deps.providers the Providers an environment configures. Nil for an
	// API with neither.
	Providers *ProvidersInfo
	// AuthProviderFiles and AuthProviderMods are emitted when the selected
	// AuthProvider implements apigen.RustAuthProvider.
	AuthProviderFiles []apigen.RenderedFile
	AuthProviderMods  []string
	// Importers are the API's @importer classes (#820): src/importers.rs
	// builds the runtime's Imports of them, which Implementations.imports
	// holds. Nil for an API with none.
	Importers *ImportersInfo
	// Deps is what src/deps.rs's Deps holds beside the config and the span
	// (D57), which the dispatch layer sets (SetDeps). Nil writes no
	// src/deps.rs, and the crate is the one it was before.
	Deps *DepsInfo
	// TypesCrateIdent is TypesCrate as a Rust path segment; lib.rs
	// re-exports the crate as `types`.
	TypesCrateIdent string
	// UnservedTables are the operations marked @tableOperation the crate
	// writes no handler for yet (D106, D116), each with why: it stays a
	// method of its namespace's trait.
	UnservedTables []UnservedTable
	// VersionGraphDepPath is the path of the version graph's engine crate
	// from the API crate, which an API that serves a graph's operations
	// depends on (D138); SetReplacePaths sets it. VersionGraphCrate is the
	// crate's name, and VersionGraphCrateIdent the name src/graphs.rs uses
	// it by.
	VersionGraphDepPath    string
	VersionGraphCrate      string
	VersionGraphCrateIdent string
	// MCP is the API's MCP endpoint with outputs.api.mcp on (D81, D116),
	// nil otherwise: src/router/mcp.rs declares its tools and the router
	// serves them at POST /api/mcp.
	MCP *MCPInfo

	// SubscriptionSettings carries outputs.api.subscriptions (#927).
	apigen.SubscriptionSettings

	// ScalarParse is how the router reads a filter's dates and decimals by
	// the scalar core (D106): nil unless a filter has a field of either
	// kind. The crate then depends on the scalar crate, as one with the
	// user model does.
	ScalarParse *ScalarParseInfo
	// Patterns are the compiled patterns the parameter specs share.
	Patterns []PatternStatic
	// DependencyCrates are the dependency types crates whose validators
	// the router calls, for an input or argument of a type a dependency
	// declares.
	DependencyCrates []DependencyCrate
	// Jobs are the API's jobs, sorted by name: a method each of the Jobs
	// trait deps.rs declares, which the implementation's create_jobs
	// builds with the API's Deps (D52, D65).
	Jobs []JobInfo
	// Workers are the API's workers, sorted by name: a method each of the
	// Workers trait deps.rs declares, which handles one message of the
	// worker's queue (D53, D65).
	Workers []WorkerInfo
	// BehaviorWorkers are the API's behavior workers, sorted by name
	// (D103): each runs its table's behavior queues through the behaviors'
	// core, by functions src/behaviors.rs holds, and has no method of the
	// Workers trait nor of the scaffold.
	BehaviorWorkers []WorkerInfo
	// RuntimeWorkers are the API's @worker classes of a queue the runtime
	// handles, sorted by name (#620, #622, #617): the notifier's dispatch
	// queue, the agent dispatcher's requests queue, the inbound path's run
	// requests queue and a @searchable declaration's queue. Each runs
	// through src/wiring.rs and has no method of the Workers trait nor of
	// the scaffold. SetDeps moves them out of Workers.
	RuntimeWorkers []WorkerInfo
	// Derivers are the API's derivers, sorted by name: a trait each in
	// deps.rs, which the implementation's create_derivers builds with the
	// API's Deps (D74). The dispatch layer sets them with SetDerivers.
	Derivers []DeriverInfo
	// Apps are the API's apps, sorted by name: a parts struct each in
	// src/apps.rs, which the app's entrypoint builds and hands to the
	// app's program (D78).
	Apps []AppInfo

	// databases are the DB schemas the API reads, by name, which SetDeps
	// reads the wiring of its database from (wiringOf).
	databases map[string]*ir.Schema
	stamps    map[string]func() map[string]BehaviorStamp
	// moderationOperations are the API's moderation operations (#931), by
	// which SetDeps reads what their service runs on.
	moderationOperations []*ir.ModerationOperation
	// erasureOperations are the API's erasure operations (#926), by which
	// SetDeps reads what their service runs on.
	erasureOperations []*ir.ErasureOperation
	// webhookEndpointManage is the managePermission of the API's
	// @webhookEndpointOperations set (#821).
	webhookEndpointManage string

	// Multi-tenancy metadata from schema.Tenancy and dependent DBs (#923).
	HasTenancy              bool
	TenancyMode             string
	FailClosedOnUnknownHost bool
	TenancyIssuerClaim      string
	TenantGlobalTables      []string
	PublicGlobalDBAllowed   bool

	// ConformanceTrace arms the router's runtime conformance seams (#928).
	ConformanceTrace bool
}

// HasIdempotent reports whether a route the router mounts is @idempotent
// (D140): Implementations then has an idempotency_store.
func (o *APIOutput) HasIdempotent() bool {
	return o.IdempotencyTable != nil
}

// IdempotencyTableLiteral is the names of the API's idempotency table as
// the HTTP runtime's idempotency::Table, laid out as rustfmt lays it out.
func (o *APIOutput) IdempotencyTableLiteral() string {
	t := o.IdempotencyTable
	if t == nil {
		t = &ir.IdempotencyTable{}
	}
	columns := [][2]string{
		{"lookup", t.Lookup}, {"operation", t.Operation}, {"principal", t.Principal}, {"key", t.Key},
		{"request_hash", t.RequestHash}, {"state", t.State}, {"status", t.Status}, {"body", t.Body},
		{"started_at", t.StartedAt}, {"expires_at", t.ExpiresAt},
	}
	var b strings.Builder
	b.WriteString("runtime::idempotency::Table {\n    table: " + rustString(t.Table) + ",\n    columns: runtime::idempotency::Columns {\n")
	for _, column := range columns {
		b.WriteString("        " + column[0] + ": " + rustString(column[1]) + ",\n")
	}
	b.WriteString("    },\n")
	if t.Tenant != "" {
		// A tenant's keys (#1122).
		b.WriteString("    tenant: Some(" + rustString(t.Tenant) + "),\n")
	} else {
		b.WriteString("    tenant: None,\n")
	}
	b.WriteString("}")
	return b.String()
}

// HasRateLimits reports whether a route the router mounts, a manual one
// included, has a per-client @rateLimit: build_router_with then takes the
// routes' limiters from its options' registry (D44, amended).
func (o *APIOutput) HasRateLimits() bool {
	for _, endpoint := range o.AllEndpoints() {
		if endpoint.RateLimit > 0 && !endpoint.PrincipalRateLimit {
			return true
		}
	}
	return false
}

// HasPages reports whether a mounted operation pages (D60): the router then
// names the runtime's PageSpec, and the interfaces its page module.
func (o *APIOutput) HasPages() bool {
	return pages(o.Endpoints)
}

// HasSortedPages reports whether a mounted operation's page sorts (D60,
// amended): the router then names the runtime's SortSpec.
func (o *APIOutput) HasSortedPages() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Page != nil && endpoint.Page.Sort != nil {
			return true
		}
	}
	return false
}

// HasUnpagedSorts reports whether a mounted operation declares SortBy without
// @paginated (D60, amended): the router then names the runtime's SortSpec.
func (o *APIOutput) HasUnpagedSorts() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Sort != nil {
			return true
		}
	}
	return false
}

// HasFilters reports whether a mounted operation filters its list (D106):
// the router then names the runtime's filter module, and the interfaces
// the runtime.
func (o *APIOutput) HasFilters() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Filter != nil {
			return true
		}
	}
	return false
}

// HasVerifiedDispatch excludes manual webhooks, which only run on axum.
func (o *APIOutput) HasVerifiedDispatch() bool {
	return slices.ContainsFunc(o.Endpoints, func(e EndpointInfo) bool { return e.WebhookProvider != "" })
}

// HasFileUploads reports whether a mounted operation accepts multipart file
// uploads (D81).
func (o *APIOutput) HasFileUploads() bool {
	for _, endpoint := range o.Endpoints {
		if len(endpoint.Uploads) > 0 {
			return true
		}
	}
	return false
}

// HasFileDownloads reports whether a mounted operation returns a FileDownload
// (D81, D141).
func (o *APIOutput) HasFileDownloads() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Download != nil {
			return true
		}
	}
	return false
}

// pages reports whether one of endpoints pages.
func pages(endpoints []EndpointInfo) bool {
	for _, endpoint := range endpoints {
		if endpoint.Page != nil {
			return true
		}
	}
	return false
}

// AllEndpoints are the mounted, the manual and the user model's operations,
// in the order sortEndpoints gives them: the operations module declares
// each.
func (o *APIOutput) AllEndpoints() []EndpointInfo {
	all := append(append(append([]EndpointInfo{}, o.Endpoints...), o.ManualEndpoints...), o.IdentityEndpoints...)
	sortEndpoints(all)
	return all
}

// IdentityInfo is what src/identity.rs and the manifest need of the core
// user model (D50).
type IdentityInfo struct {
	// AuthDB is the authDb's service name, whose User table holds the
	// API's users.
	AuthDB string
	// Descriptor is the authDb's identity descriptor (identitydesc) as a
	// Rust raw string literal, the IDENTITY_DESCRIPTOR constant.
	Descriptor string
	// PermissionPrefix is the naming key identity_permission_prefix, which
	// the administration routes' permissions start with.
	PermissionPrefix string
	// ScalarCrate is the scalar crate's Cargo name and ScalarRegistry the
	// Rust expression of its registry (Naming.ScalarRustRegistryExpr):
	// the identity store parses logins, names and keys with it.
	ScalarCrate    string
	ScalarRegistry string
	// ScalarDepPath is the scalar crate's directory relative to the
	// crate's, set by SetReplacePaths; empty names the crate's version.
	ScalarDepPath string
	// Registration is how register admits users (D81), when the API's
	// @userSessions declares approval, default roles or a first
	// administrator; nil otherwise.
	Registration *ir.UserSessionsConfig
	// RoleReview is the API's reviewed role-edits policy (#625); nil otherwise.
	RoleReview *ir.RoleReviewConfig
	// OAuth is the schema's OAuth 2.1 authorization server configuration
	// (#695), when the API's @userSessions declares oauth; nil otherwise.
	OAuth *IdentityOAuthInfo
	// OAuthAdministration reports whether @userAdministration declares oauth: true.
	OAuthAdministration bool
	// EmailConfirmation is the API's @userSessions({ emailConfirmation })
	// (#815): "Code" or "Trusted", the runtime's EmailConfirmation variant,
	// or empty for none.
	EmailConfirmation string
	// NoPasswords is the API's @userSessions({ passwords: false }): the
	// service is built without_passwords.
	NoPasswords bool
	// ExternalSignIn reports whether the project's auth provider signs its
	// users in (#1323, apigen.ExternalUserProvider): the service then
	// authenticates with auth_provider::external_sign_in alone.
	ExternalSignIn bool
	// Directory is true when the issuer's directory creates those users
	// (apigen.DirectoryUserProvider): the router then merges the SCIM
	// routes. DirectoryTeams is whether it keeps teams as well.
	Directory      bool
	DirectoryTeams bool
}

// HasDirectorySync reports whether src/identity.rs has sync_directory: the
// issuer's directory creates the users (#1323), and the database Deps holds
// is the one they are in.
func (o *APIOutput) HasDirectorySync() bool {
	return o.Identity != nil && o.Identity.Directory && o.Deps != nil && o.Deps.Database != "" && o.Deps.Database == o.Identity.AuthDB
}

// DirectoryPushDevices reports whether a user the directory disables has
// push devices for sync_directory to revoke.
func (o *APIOutput) DirectoryPushDevices() bool {
	return o.HasDirectorySync() && o.Deps.Wiring.Notifier() && o.Deps.Wiring.PushDevices
}

// IdentityOAuthInfo is what src/identity.rs, src/router.rs, src/mcp.rs and
// Cargo.toml need of @userSessions({ oauth }) (#695).
type IdentityOAuthInfo struct {
	AccessTokenTTL    int64
	RefreshTokenTTL   int64
	GrantMaxTTL       int64
	MetadataDocuments bool
	Registration      bool
	ConsentPath       string
	SignInPath        string
	SessionsPath      string
}

// Specs are the ParamSpec statics of every mounted operation's arguments,
// and of each value of its filter's fields (D106).
func (o *APIOutput) Specs() []ParamInfo {
	var specs []ParamInfo
	for _, endpoint := range o.Endpoints {
		if endpoint.ExportOf != nil {
			// Its arguments are the list's, which has their statics.
			continue
		}
		specs = append(specs, endpoint.PathArgs...)
		specs = append(specs, endpoint.QueryArgs...)
		if endpoint.Filter != nil {
			for _, field := range endpoint.Filter.Fields {
				specs = append(specs, field.Value)
			}
		}
		specs = append(specs, endpoint.BodyArgs...)
	}
	return specs
}

// NamespaceOutput contains data for generating namespace scaffold files.
type NamespaceOutput struct {
	SchemaName        string
	Namespace         string
	CrateName         string
	CrateIdent        string
	RuntimeCrateIdent string
	// Endpoints are the namespace's mounted operations, each a method of
	// its trait and a file of its own.
	Endpoints []EndpointInfo
}

// UsesTypes reports whether a method signature of the namespace names the
// types crate.
func (n NamespaceOutput) UsesTypes() bool {
	for _, endpoint := range n.Endpoints {
		if endpoint.UsesTypes() {
			return true
		}
	}
	return false
}

// HasPages reports whether a method of the namespace returns a page, whose
// type names the runtime (D60).
func (n NamespaceOutput) HasPages() bool {
	return pages(n.Endpoints)
}

// HasDownloads reports whether a method of the namespace returns a
// FileDownload, whose type names the runtime (D81).
func (n NamespaceOutput) HasDownloads() bool {
	for _, endpoint := range n.Endpoints {
		if endpoint.Download != nil {
			return true
		}
	}
	return false
}

// ArgsNames are the Args structs the namespace's methods take.
func (n NamespaceOutput) ArgsNames() []string {
	var names []string
	for _, endpoint := range n.Endpoints {
		if endpoint.HasArgs() {
			names = append(names, endpoint.ArgsName)
		}
	}
	return names
}

// EndpointOutput contains data for generating endpoint scaffold files.
type EndpointOutput struct {
	SchemaName        string
	Namespace         string
	CrateName         string
	CrateIdent        string
	RuntimeCrateIdent string
	Endpoint          EndpointInfo
}

// Options configures Rust REST API generation.
type Options struct {
	SchemaName string
	// Dependencies are the loaded dependency schemas, which declare the
	// enums, scalars and types an argument, input or result may name.
	Dependencies map[string]*ir.Schema
	TypesCrate   string
	TypesDir     string
	OutputDir    string
	Naming       naming.Naming
	Clock        codegen.Clock
	// AuthDB is the loaded schema the API's authDb names; nil without one.
	// When it has a User table, the crate authenticates with the identity
	// runtime and serves the user model's routes (D50).
	AuthDB *ir.Schema
	// MCP is outputs.api.mcp: the router serves the API's visible @mcp
	// tools at POST /api/mcp (D81, D116).
	MCP bool
	// MCPInstructions is outputs.api.mcpInstructions: domain guidance sent
	// to MCP clients on initialize unless overridden in RouterOptions.mcp.
	MCPInstructions string
	// ConformanceTrace is outputs.api.conformanceTrace (#928).
	ConformanceTrace bool
	// Subscriptions carries outputs.api.subscriptions (#927), nil when unset.
	Subscriptions *apigen.SubscriptionsConfig
	// Importers is the plan of the API's @importer classes (#820), nil for
	// an API with none.
	Importers *importplan.Plan
}

// Generate produces Rust REST API metadata for a schema. Each mounted
// operation's method takes an Args struct of its decoded arguments, typed
// as the schema declares them, and returns its result type (D39). The
// router decodes path, query and body arguments as the TypeScript router
// does (the runtime crate's ParamSpec), and parses an input with its type's
// generated parse_<type>, refusing a top-level key the type does not
// declare; a refusal is a 400 problem that names the parameter, or the
// input's field errors. Each Args struct's check makes the same checks on
// arguments a caller builds, and the operations module declares each
// operation's route and auth rules (OperationInfo), so an in-process caller
// runs an operation by its route's rules.
//
// An operation declared @manualRouteRegistration has no method on its
// namespace's trait and no scaffold of its own, as the TypeScript server
// leaves it out of its implementation interfaces: its handler is a method
// of the ManualRoutes trait, which build_router_with_manual_routes mounts
// behind the route's controls, as a stack's server does with what the
// implementation's create_manual_routes builds (D51). build_router does not
// mount it, and a service may add its route to the router build_router
// returns instead. The router has no step
// that decrypts a request body and none that reads a multipart one, so an
// encrypted operation or a file upload that is not
// @manualRouteRegistration is refused.
//
// A @paginated operation (D60) takes the page asked for in its Args,
// page, which the router reads from the cursor and limit query parameters
// after the operation's own, by the Args' PAGE spec, and which check holds
// to the same spec. Its method returns runtime::page::Page of the list's
// element, which the router answers as the envelope's data, {items, next};
// an in-process caller gets the same page.
//
// An operation with a FilterBy argument (D106) takes what the request
// filters by in its Args, under the argument's name: a struct of the
// operation, <Namespace><Operation>Filter, with a member per field, each
// the runtime's filter::Equals, Ordered or Text of the field's type by the
// operators it takes. The router reads the bracket form's query parameters,
// filter[field]=value and filter[field][op]=value, after the operation's
// own and before the page, by the Args' FILTER spec (the runtime's
// FilterSpec::query), and decodes each value as an item of a query list of
// the field's type; a refusal is the 400 at filter[field]. A date's and a
// decimal's value, which a query parameter takes as text, is read by the
// scalar core's parse, as its canonical text, so the crate of a filter with
// one depends on the scalar crate. check holds a filter a caller built to
// the same rules.
//
// An @hmacVerified operation's route runs its provider's WebhookVerifier
// before the handler, as the Go router runs the provider's WebhookVerifier
// before its other middleware, and build_router panics when
// Implementations.webhook_verifiers lacks a provider's verifier.
//
// A route's other controls follow the verifier, in the Go router's order:
// @rateLimit, @bodyLimit, the permission check of a route that needs a
// caller, and @timeout around the handler. They are the runtime crate's
// RouteControls. The caller comes from Implementations.authenticator,
// which the crate has when an operation needs one (D29). A @rateLimit
// route takes its operation's limiter from RouterOptions.rate_limits, a
// RateLimits registry, so the routers and the Topcoat surfaces built with
// one registry count a client against one budget (D44, amended).
//
// When an operation, a manual one included, has a service clause
// (@requireService or @allowService), Implementations has a
// service_authenticator and every route runs the service step between the
// body limit and the permission check (D37): a route with a clause applies
// it, and the others verify a service credential when one is present. A
// listed caller on an @allowService route skips the permission check, so
// its handler takes the principal as an Option. A schema without a service
// clause generates the crate it did before. Each operation's OperationInfo
// carries its clause, so an in-process call admits by the route's rule:
// admit, naming no service caller, refuses a @requireService operation,
// and admit_service holds a caller the process names to its from (D37,
// amended).
//
// An API whose authDb has a User table authenticates with the identity
// runtime (D50) when an operation needs a caller. The authenticator field
// of Implementations is then the runtime's IdentityAuthenticator, which a
// service builds over the identity service src/identity.rs gives it, so a
// crate without one does not compile (D29). build_router mounts the
// runtime's handler of each of the user model's operations, behind the
// request-id middleware and the route's controls, and wraps the router in
// the trusted origins' CORS. The namespace traits have no method for those
// operations, and the operations module declares each, so capabilities
// answers for every route.
//
// An operation the loader adds for a @behaviorOperations set (D103) is
// mounted as any other, behind its set's controls, its key and input
// decoded into its Args struct, and its handler runs it through the
// behaviors' core: src/behaviors.rs hands it to superschematic-rules-adapter
// on a transaction of the API's database's pool, as the request's caller,
// and answers a refusal as the problem of its status, code, message and
// details. The namespace traits and the scaffold have no method for it, so
// a namespace of behavior operations alone has no trait, and
// Implementations holds the Behaviors its handlers run on. The crate's
// Deps must name the database's layout and the adapter's and the
// behaviors' crates (DepsBehaviors), or WriteAPI refuses it.
//
// With opts.MCP, outputs.api.mcp, the router serves the API's visible @mcp
// tools at POST /api/mcp (D81, D116). src/router/mcp.rs holds the tool
// table the TypeScript router's mcp.ts holds, which the runtime's Mount
// serves: a call is a request to its operation's route, answered by the
// router's own routes as the caller the endpoint's request authenticated.
// When a tool asks the person first (D93), the module also holds each
// route's check, its controls but the rate limit and its decoding, which a
// call goes through before anyone is asked (D98).
//
// The endpoints and the OpenAPI document come from api, the apigen output
// generator.Run builds once for the Go and TypeScript servers and every
// SDK, with the service's dependencies, naming, OpenAPI and tool hooks and
// its authDb's auth model (D38). A nil api, or one without endpoints, is
// no server.
func Generate(schema *ir.Schema, api *apigen.APIOutput, opts Options) (*APIOutput, error) {
	if api == nil || len(api.Endpoints) == 0 {
		return nil, nil
	}
	// A feature of D152 to D159 the Rust server does not serve yet, of the
	// API or of a database it reads, is refused, not dropped (D181).
	var databases []*ir.Schema
	held := map[string]bool{}
	for _, name := range sortedSchemaNames(opts.Dependencies) {
		if dep := opts.Dependencies[name]; dep != nil && dep.Kind == ir.SchemaKindDB {
			databases = append(databases, dep)
			held[name] = len(dep.AudienceTables()) > 0 || dep.AccessGrantsTable() != nil
		}
	}
	if err := verify.RefuseRustServer(schema, databases...); err != nil {
		return nil, fmt.Errorf("rustrestgen: %w", err)
	}
	b := newBuilder(schema, opts)

	output := &APIOutput{
		APIOutputBase: rustapigen.NewBase(rustapigen.BaseOptions{
			SchemaName: opts.SchemaName,
			TypesCrate: opts.TypesCrate,
			TypesDir:   opts.TypesDir,
			OutputDir:  opts.OutputDir,
			Naming:     opts.Naming,
			Clock:      opts.Clock,
		}),
		Endpoints:             make([]EndpointInfo, 0, len(api.Endpoints)),
		OpenAPIJSON:           api.OpenAPISpecRaw,
		PermissionCatalogJSON: api.PermissionCatalogJSON,
	}
	// apigen refused an @idempotent operation without the table of its
	// keys (D140).
	if api.HasIdempotent() {
		output.IdempotencyTable = api.IdempotencyTable
	}
	output.TypesCrateIdent = strings.ReplaceAll(output.TypesCrate, "-", "_")
	output.databases = map[string]*ir.Schema{}
	for name, dep := range opts.Dependencies {
		if dep != nil && dep.Kind == ir.SchemaKindDB {
			output.databases[name] = dep
		}
	}
	output.heldDatabases = held
	for _, database := range databases {
		output.ResolvesLinks = output.ResolvesLinks || database.ShareLinksTable() != nil
	}
	applyTenancy(schema, opts.AuthDB, databases, output)
	for _, database := range databases {
		for _, td := range database.Types {
			output.ReadsAcrossTables = output.ReadsAcrossTables || len(td.CalendarSources) > 0 || td.Searchable != nil
		}
	}
	// The runtime providers of the API's @providers slots and the crates
	// its config lists (D159, D185).
	providers, perr := providersOf(schema, opts.OutputDir)
	if perr != nil {
		return nil, fmt.Errorf("rustrestgen: %s: %w", opts.SchemaName, perr)
	}
	output.Providers = providers

	// The user model's operations are the identity runtime's (D50): the
	// Implementations traits leave them out, and the router mounts the
	// runtime's handlers for them.
	var implemented, identityOps []apigen.EndpointInfo
	for _, endpoint := range api.Endpoints {
		if endpoint.IdentityOperation == "" {
			implemented = append(implemented, endpoint)
		} else {
			identityOps = append(identityOps, endpoint)
		}
	}
	for _, endpoint := range implemented {
		output.HasServiceCallers = output.HasServiceCallers || endpoint.ServiceCallers != nil
		// The Rust router reads the principal its permission check admits,
		// the core key's (D131); an extension's key reads another, which
		// only its Go readers know.
		if endpoint.PrincipalRateLimited() && endpoint.RateLimitKey != ir.RateLimitKeyPrincipal {
			return nil, fmt.Errorf("rustrestgen: operation %s.%s: @rateLimit key %q is an extension's, which only Go routers read; the Rust router counts per 'ip' or 'principal'", endpoint.Namespace, endpoint.Name, endpoint.RateLimitKey)
		}
		output.HasPrincipalRateLimit = output.HasPrincipalRateLimit || endpoint.PrincipalRateLimited()
	}

	namespaceSet := make(map[string]struct{})
	webhookProviders := make(map[string]struct{})
	// The @graphOperations sets the router serves (D138), by class.
	graphSets := make(map[string]*GraphSetInfo)
	filterTableCache := make(map[string]*rustDBTableCache)
	var err error
	var repeating []apigen.EndpointInfo
	for _, endpoint := range implemented {
		// A batch and an export are bound to what they repeat below (#819,
		// #820).
		if repeats(endpoint) != "" {
			repeating = append(repeating, endpoint)
			continue
		}
		// The Go router decrypts an encrypted operation's body with the
		// configured PayloadDecryptor before it parses it. The Rust router
		// has no such step and would hand the envelope to the implementation
		// as the body. An operation declared @manualRouteRegistration is not
		// mounted: the service's own route receives the envelope and
		// decrypts it.
		if endpoint.Encrypted && !endpoint.ManualRouteRegistration {
			return nil, fmt.Errorf("rustrestgen: operation %s.%s is encrypted (an Encrypted operation set, @encrypted, or an EncryptedField<T> result or argument); the Rust router has no decryption step, declare it @manualRouteRegistration and add its route in the service, which decrypts the payload", endpoint.Namespace, endpoint.Name)
		}
		info := endpointInfo(endpoint, output.HasServiceCallers)
		applyEndpointTenancy(schema, endpoint, &info)
		output.applyShareLinks(endpoint, &info)
		if info.PublicRoute && info.PublicAllowTenantGlobalDB {
			output.PublicGlobalDBAllowed = true
		}
		if info.WebhookProvider != "" {
			webhookProviders[info.WebhookProvider] = struct{}{}
		}
		output.HasAuth = output.HasAuth || info.ReadsCaller()
		if endpoint.ManualRouteRegistration {
			output.HasControls = output.HasControls || info.HasControls()
			output.ManualEndpoints = append(output.ManualEndpoints, info)
			continue
		}
		// A manual operation's route is the service's, which decodes its
		// own arguments.
		read := b.params
		if endpoint.ImportOperation() != nil {
			read = b.importRoute
		}
		if err := read(endpoint, &info); err != nil {
			return nil, err
		}
		output.HasControls = output.HasControls || info.HasControls()
		// A behavior operation's handler runs it through the behaviors'
		// core (D103): its namespace has no method for it, and a namespace
		// of behavior operations alone no trait.
		if info.Import != nil {
			output.Endpoints = append(output.Endpoints, info)
			continue
		}
		if info.Behavior, err = behaviorInfo(endpoint, info); err != nil {
			return nil, err
		}
		if info.Behavior != nil && tellsMentions(databaseType(output.databases, info.Behavior), info.Behavior) {
			info.Behavior.TellsMentions = true
		}
		// A table operation's handler serves it from the table's
		// repository (D106): its namespace has no method for it either.
		if info.Behavior == nil {
			var unserved string
			if info.Table, unserved, err = tableInfo(schema, output.databases, opts.AuthDB, endpoint, info); err != nil {
				return nil, err
			}
			if unserved != "" {
				output.UnservedTables = append(output.UnservedTables, UnservedTable{Operation: info.Namespace + "." + info.Name, Reason: unserved})
			}
		}
		// A graph operation's handler runs it through the graph's facade
		// (D138): its namespace has no method for it either.
		if info.Behavior == nil && info.Table == nil {
			if info.Graph, err = b.graphInfo(endpoint, info, graphSets); err != nil {
				return nil, err
			}
		}
		// A row feature operation's handler runs it through the
		// repositories' references and attachments (#723): its namespace
		// has no method for it either.
		if info.Behavior == nil && info.Table == nil && info.Graph == nil {
			if info.RowFeature, err = rowFeatureInfo(endpoint, info); err != nil {
				return nil, err
			}
		}
		// The active grants' handler lists them through the repositories
		// (#735): its namespace has no method for it either.
		if info.Behavior == nil && info.Table == nil && info.Graph == nil && info.RowFeature == nil {
			if info.AccessGrants, err = accessGrantsInfo(endpoint, info); err != nil {
				return nil, err
			}
		}
		// The triage operations' handlers run through the inbound path
		// (#746): their namespace has no method for them either.
		if info.Behavior == nil && info.Table == nil && info.Graph == nil && info.RowFeature == nil && info.AccessGrants == nil {
			if info.Triage, err = triageInfo(endpoint, info); err != nil {
				return nil, err
			}
		}
		if info.Behavior == nil && info.Table == nil && info.Graph == nil && info.RowFeature == nil && info.AccessGrants == nil && info.Triage == nil {
			if info.Erasure, err = erasureInfo(endpoint, info); err != nil {
				return nil, err
			}
			if info.Erasure != nil {
				output.erasureOperations = append(output.erasureOperations, endpoint.ErasureOperation())
			}
		}
		if info.Behavior == nil && info.Table == nil && info.Graph == nil && info.RowFeature == nil && info.AccessGrants == nil && info.Triage == nil && info.Erasure == nil {
			if info.Moderation, err = moderationInfo(endpoint, info); err != nil {
				return nil, err
			}
			if info.Moderation != nil {
				output.moderationOperations = append(output.moderationOperations, endpoint.ModerationOperation())
			}
		}
		// The webhook endpoints' handlers run through the runtime's service
		// (#821): their namespace has no method for them either.
		if info.WebhookEndpoint, err = webhookEndpointInfo(endpoint, info); err != nil {
			return nil, err
		}
		if info.WebhookEndpoint != nil {
			if set := schema.WebhookEndpointSet(); set != nil {
				output.webhookEndpointManage = set.WebhookEndpointOperations.ManagePermission
			}
		}
		// The share operations' handlers run them through the repositories
		// (#1360): their namespace has no method for them either.
		if info.Share, err = shareInfo(endpoint, info); err != nil {
			return nil, err
		}
		if !info.RouterServed() {
			namespaceSet[info.Namespace] = struct{}{}
		}
		output.Endpoints = append(output.Endpoints, info)
		if fc, ok := buildRustFilterCopy(schema, output.databases, opts.AuthDB, endpoint, info, filterTableCache); ok {
			output.FilterCopies = append(output.FilterCopies, fc)
		}
	}
	for _, endpoint := range repeating {
		info := endpointInfo(endpoint, output.HasServiceCallers)
		applyEndpointTenancy(schema, endpoint, &info)
		output.applyShareLinks(endpoint, &info)
		output.HasAuth = output.HasAuth || info.ReadsCaller()
		if err := output.repeated(endpoint, &info); err != nil {
			return nil, err
		}
		if info.ExportOf == nil {
			if err := b.params(endpoint, &info); err != nil {
				return nil, err
			}
			if fc, ok := buildRustFilterCopy(schema, output.databases, opts.AuthDB, endpoint, info, filterTableCache); ok {
				output.FilterCopies = append(output.FilterCopies, fc)
			}
		}
		output.HasControls = output.HasControls || info.HasControls()
		if !info.RouterServed() {
			namespaceSet[info.Namespace] = struct{}{}
		}
		output.Endpoints = append(output.Endpoints, info)
	}
	if err := output.importersOf(b, api, opts); err != nil {
		return nil, err
	}
	// The runtime's handlers decode their own arguments, so a user model's
	// operation has no Args struct.
	for _, endpoint := range identityOps {
		info := endpointInfo(endpoint, output.HasServiceCallers)
		applyEndpointTenancy(schema, endpoint, &info)
		output.HasAuth = output.HasAuth || info.RequiresAuth
		output.HasControls = output.HasControls || info.HasControls()
		output.IdentityEndpoints = append(output.IdentityEndpoints, info)
	}

	if api.Auth.User == nil || api.Auth.Identity {
		if output.Identity, err = identityOf(schema, opts, output.HasAuth, api.Registration, api.RoleReview); err != nil {
			return nil, err
		}
		if output.Identity != nil {
			output.Identity.ExternalSignIn = apigen.ExternalUsers(api.Provider)
			output.Identity.Directory = apigen.DirectoryUsers(api.Provider)
			output.Identity.DirectoryTeams = opts.AuthDB.TeamTable() != nil
		}
	}
	if rustProvider, ok := api.Provider.(apigen.RustAuthProvider); ok {
		files, mods, perr := rustProvider.RustFiles(api)
		if perr != nil {
			return nil, fmt.Errorf("rustrestgen: auth provider %s: %w", api.Provider.Name(), perr)
		}
		output.AuthProviderFiles = files
		output.AuthProviderMods = mods
	}
	if len(output.IdentityEndpoints) > 0 && output.Identity == nil {
		return nil, fmt.Errorf("rustrestgen: %s serves the user model's routes, which need its authDb's User table; no authDb with one was given", opts.SchemaName)
	}

	if output.HasGraphOperations() {
		names := opts.Naming.OrDefault()
		output.VersionGraphCrate, output.VersionGraphCrateIdent = names.VersionGraphRustCrate, names.VersionGraphRustCrateIdent()
	}
	output.Namespaces = rustapigen.SortedNamespaces(namespaceSet)
	for provider := range webhookProviders {
		output.WebhookProviders = append(output.WebhookProviders, provider)
	}
	sort.Strings(output.WebhookProviders)
	sortEndpoints(output.Endpoints)
	sortEndpoints(output.ManualEndpoints)
	sortEndpoints(output.IdentityEndpoints)
	output.Patterns = b.patterns
	output.ScalarParse = b.scalarParse()
	output.DependencyCrates = b.dependencyCrates()
	if output.Jobs, err = jobsOf(schema); err != nil {
		return nil, err
	}
	if output.Workers, output.BehaviorWorkers, err = workersOf(schema, opts.Dependencies); err != nil {
		return nil, err
	}
	output.Apps = appsOf(schema)
	output.ConformanceTrace = opts.ConformanceTrace
	if opts.Subscriptions != nil {
		output.Subscriptions = opts.Subscriptions
	} else {
		output.Subscriptions = api.Subscriptions
	}
	if opts.MCP {
		if output.MCP, err = mcpInfo(output, api, opts.Clock); err != nil {
			return nil, err
		}
		output.MCP.Instructions = opts.MCPInstructions
		output.MCP.Bridged = bridgedEventsOf(schema)
	}

	output.planBehaviorStamps()
	return output, nil
}

// endpointInfo is an endpoint's route as the crate names and guards it,
// without its arguments (builder.params). serviceStep marks a crate whose
// schema has a service clause anywhere.
func endpointInfo(endpoint apigen.EndpointInfo, serviceStep bool) EndpointInfo {
	ns := endpoint.Namespace
	if ns == "" {
		ns = "root"
	}

	fnName := rustutil.ToSnakeCase(endpoint.ShortImplName)
	if fnName == "" {
		fnName = rustutil.ToSnakeCase(endpoint.Name)
	}
	if fnName == "" {
		fnName = "call"
	}

	var autonomy *ir.OperationAutonomy
	// An importer's start keeps its keys itself.
	idempotent := endpoint.Idempotent
	if !endpoint.RouteKeeps() {
		idempotent = nil
	}
	if endpoint.Operation != nil {
		autonomy = endpoint.Operation.Autonomy
	}
	handlerName := rustutil.ToPascalCase(ns) + rustutil.ToPascalCase(fnName)
	return EndpointInfo{
		Name:         endpoint.Name,
		Namespace:    ns,
		FunctionName: fnName,
		HandlerName:  handlerName,
		ArgsName:     handlerName + "Args",
		// apigen {param} placeholders pass through: axum 0.8 uses
		// {param} path captures natively (the 0.7-era :param panics).
		Path:        endpoint.Path,
		Method:      strings.ToLower(endpoint.Method),
		Description: endpoint.Description,

		WebhookProvider: endpoint.WebhookHMACProvider,

		RequiresAuth:       endpoint.RequiresAuth,
		RequiredPerms:      endpoint.RequiredPerms,
		RequireOwnership:   endpoint.RequireOwnership,
		RateLimit:          positive(endpoint.RateLimit),
		PrincipalRateLimit: endpoint.PrincipalRateLimited(),
		RateLimitBucket:    endpoint.RateLimitBucket(),
		Idempotent:         idempotent,
		BodyLimit:          positive(endpoint.BodyLimit),
		Timeout:            positive(endpoint.Timeout),
		ServiceCallers:     endpoint.ServiceCallers,
		ServiceStep:        serviceStep,
		Manual:             endpoint.ManualRouteRegistration,
		OperationID:        endpoint.HandlerName,
		IdentityOperation:  endpoint.IdentityOperation,
		Autonomy:           autonomy,
		Subscribable:       endpoint.Subscribable,
	}
}

// applyEndpointTenancy annotates info with @publicRoute metadata from the
// operation and its owning OperationSet (#923).
func applyEndpointTenancy(schema *ir.Schema, endpoint apigen.EndpointInfo, info *EndpointInfo) {
	if endpoint.Operation != nil {
		info.PublicRoute = endpoint.Operation.Public
		info.PublicAllowTenantGlobalDB = endpoint.Operation.PublicAllowTenantGlobalDB
	}
	if opSet := operationSetOf(schema, endpoint.Operation); opSet != nil {
		info.PublicRoute = info.PublicRoute || opSet.Public
		info.PublicAllowTenantGlobalDB = info.PublicAllowTenantGlobalDB || opSet.PublicAllowTenantGlobalDB
	}
}

// identityOf is the crate's user model wiring (D50): nil unless the authDb
// has a User table and an operation needs a caller, since otherwise no
// route reads a session.
func identityOf(schema *ir.Schema, opts Options, hasAuth bool, registration *ir.UserSessionsConfig, roleReview *ir.RoleReviewConfig) (*IdentityInfo, error) {
	if opts.AuthDB == nil || !hasAuth {
		return nil, nil
	}
	descriptor, ok, err := identitydesc.Describe(opts.AuthDB)
	if err != nil {
		return nil, fmt.Errorf("rustrestgen: the identity descriptor of %s: %w", opts.AuthDB.Name, err)
	}
	if !ok {
		return nil, nil
	}
	text, err := descriptor.JSON()
	if err != nil {
		return nil, fmt.Errorf("rustrestgen: the identity descriptor of %s: %w", opts.AuthDB.Name, err)
	}
	names := opts.Naming.OrDefault()
	info := &IdentityInfo{
		AuthDB:           opts.AuthDB.Name,
		Descriptor:       rustutil.RawString(strings.TrimSuffix(string(text), "\n")),
		PermissionPrefix: names.IdentityPermissionPrefix,
		ScalarCrate:      names.ScalarRustCrate,
		ScalarRegistry:   names.ScalarRustRegistryExpr(),
		Registration:     registration,
		RoleReview:       roleReview,
		NoPasswords:      schema.NoPasswords(),
	}
	if cfg := apigen.IdentityOAuth(schema); cfg != nil {
		o := cfg.OAuth
		info.OAuth = &IdentityOAuthInfo{
			AccessTokenTTL:    o.AccessTokenTTL(),
			RefreshTokenTTL:   o.RefreshTokenTTL(),
			GrantMaxTTL:       o.GrantMaxTTL(),
			MetadataDocuments: o.MetadataDocuments(),
			Registration:      o.Registration(),
			ConsentPath:       o.ConsentPath,
			SignInPath:        o.SignInPath,
			SessionsPath:      cfg.UserSessionsPath(),
		}
		info.OAuthAdministration = apigen.IdentityOAuthAdministration(schema)
	}
	switch apigen.IdentityEmailConfirmation(schema) {
	case ir.IdentityEmailConfirmationCode:
		info.EmailConfirmation = "Code"
	case ir.IdentityEmailConfirmationTrusted:
		info.EmailConfirmation = "Trusted"
	}
	return info, nil
}

// positive is the value of a directive, or 0 without one or for a value
// below 1.
func positive(value *int) int {
	if value == nil || *value < 1 {
		return 0
	}
	return *value
}

// sortEndpoints orders endpoints by namespace, then path, then method.
func sortEndpoints(endpoints []EndpointInfo) {
	sort.Slice(endpoints, func(i, j int) bool {
		if endpoints[i].Namespace == endpoints[j].Namespace {
			if endpoints[i].Path == endpoints[j].Path {
				return endpoints[i].Method < endpoints[j].Method
			}
			return endpoints[i].Path < endpoints[j].Path
		}
		return endpoints[i].Namespace < endpoints[j].Namespace
	})
}

// WriteAPI writes generated Rust REST API module files.
func WriteAPI(output *APIOutput, outputDir string) error {
	if err := os.MkdirAll(filepath.Join(outputDir, "src"), 0o755); err != nil {
		return fmt.Errorf("create output dir %s: %w", outputDir, err)
	}

	files := []struct {
		templateName string
		outputName   string
	}{
		{templateName: "cargo.tmpl", outputName: "Cargo.toml"},
		{templateName: "lib.tmpl", outputName: filepath.Join("src", "lib.rs")},
		{templateName: "interfaces.tmpl", outputName: filepath.Join("src", "interfaces.rs")},
		{templateName: "router.tmpl", outputName: filepath.Join("src", "router.rs")},
		{templateName: "openapi.tmpl", outputName: filepath.Join("src", "openapi.rs")},
		{templateName: "operations.tmpl", outputName: filepath.Join("src", "operations.rs")},
	}

	// The behaviors' core runs the behavior operations on the Deps' pool
	// (D103), with the layout and the crates the Deps name.
	if err := output.checkBehaviorDeps(output.Deps); err != nil {
		return err
	}

	// The user model's wiring (D50), the implementation's Deps (D57), the
	// apps' parts (D78) and the behavior operations' runner (D103); a crate
	// written before with one keeps no stale module.
	for _, module := range []struct {
		template, file string
		written        bool
	}{
		{"identity.tmpl", "identity.rs", output.Identity != nil},
		{"deps.tmpl", "deps.rs", output.Deps != nil},
		{"apps.tmpl", "apps.rs", output.HasApps()},
		{output.BehaviorsTemplate(), "behaviors.rs", output.HasBehaviors()},
		{"tables.tmpl", TablesFile, output.HasTableOperations()},
		{"importers.tmpl", ImportersFile, output.HasImporters() && output.Deps != nil},
		{"filters.tmpl", FiltersFile, output.HasFilterCopies()},
		{"graphs.tmpl", GraphsFile, output.HasGraphOperations()},
		{"rowfeatures.tmpl", RowFeaturesFile, output.HasRowFeatureOperations()},
		{"accessgrants.tmpl", AccessGrantsFile, output.HasAccessGrantOperations()},
		{"sharing.tmpl", SharingFile, output.HasShareOperations()},
		{"triage.tmpl", TriageFile, output.HasTriageOperations()},
		{"erasure.tmpl", ErasureFile, output.HasErasureOperations()},
		{"moderation.tmpl", ModerationFile, output.HasModerationOperations()},
		{"files.tmpl", FilesFile, output.HasFileProcessing()},
		{"providers.tmpl", ProvidersFile, output.Providers != nil},
		{"wiring.tmpl", WiringFile, output.HasWiring()},
	} {
		path := filepath.Join("src", module.file)
		if module.written {
			files = append(files, struct {
				templateName string
				outputName   string
			}{templateName: module.template, outputName: path})
		} else if err := os.Remove(filepath.Join(outputDir, path)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}

	generateFile := newFileWriter()
	for _, file := range files {
		if err := generateFile(file.templateName, filepath.Join(outputDir, file.outputName), output); err != nil {
			return fmt.Errorf("generate %s: %w", file.outputName, err)
		}
	}
	for _, f := range output.AuthProviderFiles {
		target := filepath.Join(outputDir, f.Path)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(target), err)
		}
		if err := os.WriteFile(target, f.Content, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", f.Path, err)
		}
	}

	// The MCP endpoint's module, which the router declares with
	// outputs.api.mcp on (D116).
	if err := writeMCP(generateFile, output, outputDir); err != nil {
		return err
	}

	// The document every server's build writes; src/openapi.rs embeds it.
	document := output.OpenAPIJSON
	if document == "" {
		document = "{}"
	}
	if !json.Valid([]byte(document)) {
		return fmt.Errorf("openapi.json for %s is not valid JSON", output.SchemaName)
	}
	if err := os.WriteFile(filepath.Join(outputDir, "openapi.json"), []byte(document), 0o644); err != nil {
		return fmt.Errorf("write openapi.json: %w", err)
	}
	if output.PermissionCatalogJSON != "" {
		if err := os.WriteFile(filepath.Join(outputDir, permcatalog.FileName), []byte(output.PermissionCatalogJSON), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", permcatalog.FileName, err)
		}
	}

	return nil
}

// WriteScaffolds writes implementation scaffold files and skips existing
// files: a mod.rs that declares one module per namespace, and in each
// namespace's directory (its snake_case name, a Rust module name) a mod.rs,
// implementation.rs with the struct and its one impl of the namespace
// trait, and a file per operation with the function that impl calls. The
// files name the generated crate, not crate::, since they belong to the
// service's own crate.
func WriteScaffolds(output *APIOutput, scaffoldsDir string) (*codegen.ScaffoldResult, error) {
	generateFile := newFileWriter()
	moduleOf := func(namespace string) string { return rustutil.ToSnakeCase(namespace) }
	namespaceByModule := make(map[string]string, len(output.Namespaces))
	modules := make([]string, 0, len(output.Namespaces))
	for _, namespace := range output.Namespaces {
		namespaceByModule[moduleOf(namespace)] = namespace
		modules = append(modules, moduleOf(namespace))
	}
	namespaceData := func(module string) NamespaceOutput {
		namespace := namespaceByModule[module]
		data := NamespaceOutput{
			SchemaName:        output.SchemaName,
			Namespace:         namespace,
			CrateName:         output.CrateName,
			CrateIdent:        strings.ReplaceAll(output.CrateName, "-", "_"),
			RuntimeCrateIdent: output.RuntimeCrateIdent,
		}
		for _, endpoint := range output.ImplementedEndpoints() {
			if endpoint.Namespace == namespace {
				data.Endpoints = append(data.Endpoints, endpoint)
			}
		}
		return data
	}
	result, err := codegen.WriteScaffolds(codegen.ScaffoldConfig[EndpointInfo]{
		ScaffoldsDir: scaffoldsDir,
		ReadmeData:   output,
		Namespaces:   modules,
		Endpoints:    output.ImplementedEndpoints(),
		EndpointNamespace: func(endpoint EndpointInfo) string {
			return moduleOf(endpoint.Namespace)
		},
		NamespaceData: func(module string) any {
			return namespaceData(module)
		},
		EndpointData: func(namespace string, endpoint EndpointInfo) any {
			return EndpointOutput{
				SchemaName:        output.SchemaName,
				Namespace:         namespace,
				CrateName:         output.CrateName,
				CrateIdent:        strings.ReplaceAll(output.CrateName, "-", "_"),
				RuntimeCrateIdent: output.RuntimeCrateIdent,
				Endpoint:          endpoint,
			}
		},
		EndpointFileName: func(endpoint EndpointInfo) string {
			return endpoint.FunctionName + ".rs"
		},
		ImplFileName: "implementation.rs",
		GenerateFile: generateFile,
	})
	if err != nil {
		return nil, err
	}
	record := func(generated bool, path string) {
		if generated {
			result.Generated = append(result.Generated, path)
		} else {
			result.Skipped = append(result.Skipped, path)
		}
	}
	rootPath := filepath.Join(scaffoldsDir, "mod.rs")
	generated, err := codegen.GenerateFileIfNotExists(generateFile, "scaffold-root.tmpl", rootPath, output)
	if err != nil {
		return nil, fmt.Errorf("generate scaffold %s: %w", rootPath, err)
	}
	record(generated, rootPath)
	for _, module := range modules {
		modPath := filepath.Join(scaffoldsDir, module, "mod.rs")
		generated, err := codegen.GenerateFileIfNotExists(generateFile, "scaffold-mod.tmpl", modPath, namespaceData(module))
		if err != nil {
			return nil, fmt.Errorf("generate scaffold %s: %w", modPath, err)
		}
		record(generated, modPath)
	}
	return result, nil
}

type fileWriter func(templateName, outputPath string, data any) error

// Reuse the parsed definitions across every file in one API or scaffold.
func newFileWriter() fileWriter {
	generator := codegen.NewFileGenerator(templatesFS, templateFuncs())
	return func(templateName, outputPath string, data any) error {
		return generator.GenerateFile(codegen.NewFileConfig(templatesFS, templateName, outputPath, data, nil))
	}
}

func templateFuncs() template.FuncMap {
	return rustapigen.TemplateFuncs(template.FuncMap{
		"isGetMethod": func(m string) bool { return strings.EqualFold(m, "get") },
		"join":        strings.Join,
		"toUpper":     strings.ToUpper,
		"rustString":  rustString,
		// moderationTargetLines is a reportable table's config (#931).
		"moderationTargetLines": ModerationTargetLines,
		// erasureTableLines is a table's plan (#926).
		"erasureTableLines":   ErasureTableLines,
		"tracingVersion":      func() string { return TracingVersion },
		"databaseTypesModule": func() string { return DatabaseTypesModule },
		"rulesAdapterCrate":   func() string { return RulesAdapterCrate },
		"rulesBehaviorsCrate": func() string { return RulesBehaviorsCrate },
		"rulesSerdeVersion":   func() string { return RulesSerdeVersion },
		"graphInput":          graphInput,
	})
}

// rustString renders a Rust string literal (rustutil.Quote).
func rustString(s string) string {
	return rustutil.Quote(s)
}

// SetReplacePaths computes dependency path fields for generated Cargo.toml.
// Unlike the Go targets, the http-runtime path dependency is mandatory: there
// is no published crate for Cargo to fall back on, so an unset [paths]
// http_runtime_rust is an error rather than a no-op. The scalar crate a
// crate with the user model reads (D50), or one whose filters parse a date
// or a decimal (D106), follows [paths] scalar_rust, as the types crate's
// does: unset, the manifest names its version.
func SetReplacePaths(output *APIOutput, paths naming.LocalPaths, outputDir string) error {
	if paths.HTTPRuntimeRust == "" || outputDir == "" {
		return fmt.Errorf("rustrestgen: [paths] http_runtime_rust and an output dir are required to locate the http-runtime crate")
	}
	rel, err := naming.RelPath(outputDir, paths.HTTPRuntimeRust)
	if err != nil {
		return fmt.Errorf("http runtime crate path: %w", err)
	}
	output.RuntimeDepPath = rel
	if output.HasGraphOperations() {
		// The graph operations run on the version graph's engine (D138),
		// whose Postgres client the crate binds to its pool.
		if output.VersionGraphDepPath, err = naming.RelPath(outputDir, paths.VersionGraphRust); err != nil {
			return fmt.Errorf("version graph engine crate path: %w", err)
		}
	}
	if output.Identity != nil {
		if output.Identity.ScalarDepPath, err = naming.RelPath(outputDir, paths.ScalarRust); err != nil {
			return fmt.Errorf("scalar crate path: %w", err)
		}
	}
	if output.ScalarParse != nil {
		if output.ScalarParse.DepPath, err = naming.RelPath(outputDir, paths.ScalarRust); err != nil {
			return fmt.Errorf("scalar crate path: %w", err)
		}
	}
	return nil
}
