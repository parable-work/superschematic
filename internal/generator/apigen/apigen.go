// Package apigen generates Go REST API server modules from API-kind schemas.
//
// This is the v2 port of the v1 apigen. Endpoints come from
// [ir.Schema.OperationSets]: each operation is a [ir.FieldDef] carrying an
// explicit HTTP method, REST path, auth/permission decorators, and
// middleware overrides. The v1 GraphQL-isms are gone: there is no
// Queries/Mutations split, no nested-namespace recursion, no CRUD-verb
// detection, and no legacy/resource dual paths -- the schema states the
// route and the generator emits it.
package apigen

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/permcatalog"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// Param represents a single endpoint parameter: a path parameter, a query
// parameter, or a scalar argument. The Go type and parse strategy are
// precomputed here so templates branch on simple flags instead of matching
// type-name tokens.
type Param struct {
	Name   string // schema argument name (also the wire name)
	GoName string // PascalCase Go name

	Type   string // canonical schema type name (e.g. "Identity.UUID", "boolean")
	GoType string // Go type expression as used in generated code (e.g. "types.IdentityUUID", "int64")

	// Exactly one parse strategy applies. IsString covers the bare string
	// primitive; the final fallback (none of the flags set) is a
	// string-backed scalar or enum cast via GoType.
	IsInt      bool
	IsFloat    bool
	IsBool     bool
	IsUUID     bool
	IsDateTime bool
	IsString   bool

	// Scalar carries the definition for SDKs that need the wire type of
	// a scalar with no dedicated parse strategy.
	Scalar *ir.ScalarDef `json:"-"`

	// ParseFunc is the typed parse function for UUID-like params
	// (e.g. "types.ParseIdentityUUID"). Empty unless IsUUID.
	ParseFunc string

	Required bool
	IsArray  bool
	// IsArrayOfArrays marks T[][] (ir.TypeRef.IsArrayOfArrays); IsArray is
	// also set. Only a request body carries one: a body argument or a field
	// of a type. ArrayDepth and GoListType read both flags.
	IsArrayOfArrays bool
	IsMap           bool
	DefaultValue    *string

	ir.ValueRules

	// Reference is the reference the argument or field holds (D61), as
	// written or, for a field, derived from a relation's key, resolved in
	// the API schema; nil when it refers to nothing. The OpenAPI document
	// and the tool documents write it under their reference keys.
	Reference *Reference
	// Search marks the operation's search argument (SearchQuery, D62).
	Search bool
	// QueryParameter marks a @query parameter, as against an argument of
	// a GET operation, which travels in the query string too.
	QueryParameter bool
	// Sort is the operation's sort argument (SortBy, D60 amended), nil for
	// every other. It stays among the endpoint's QueryParams, so the SDKs
	// and the tool documents send it as the optional query argument it
	// is; the servers read it with the page and leave it out of the
	// implementation's arguments (ArgQueryParams).
	Sort *SortParam

	// Description is the reader-facing description of the parameter or
	// field: @purpose when set, else description or comment (and for a
	// field of a @source type, falling back to the source table's field).
	Description string
	// RichText is set for a field that holds a document (#1348).
	RichText *codegen.RichTextInfo
}

// SortParam is a sort argument's order (D60, amended): the fields it
// sorts by, by their JSON names; the single-term values it takes, each field
// and then the field after "-" (ir.SortValues); the optional default sort
// expression (@paginated's defaultSort, or an unpaged list's Default<SortBy<...>>);
// and whether the operation is unpaged (no @paginated).
type SortParam struct {
	Fields  []string
	Values  []string
	Default string
	Unpaged bool
}

// Pattern returns a JSON Schema / OpenAPI ECMA-262 regex matching one or more
// comma-separated sort terms naming allowed fields (with optional leading '-').
func (s *SortParam) Pattern() string {
	if s == nil || len(s.Fields) == 0 {
		return ""
	}
	alts := strings.Join(s.Fields, "|")
	return "^-?(?:" + alts + ")(?:,-?(?:" + alts + "))*$"
}

// ArrayDepth is 0 for T, 1 for T[] and 2 for T[][], as ir.TypeRef.ArrayDepth.
func (p Param) ArrayDepth() int {
	return ir.TypeRef{IsArray: p.IsArray, IsArrayOfArrays: p.IsArrayOfArrays}.ArrayDepth()
}

// IsGoPrimitive reports whether GoType is a Go primitive (string, int64,
// float64, bool), which has no validation of its own; a scalar, enum or
// object type of the types package may.
func (p Param) IsGoPrimitive() bool {
	return p.IsString || p.IsInt || p.IsFloat || p.IsBool
}

// GoListType is GoType with one "[]" per list level: "string", "[]string"
// or "[][]string", inside "map[string]" for a map: "map[string]string" or
// "map[string][]string".
func (p Param) GoListType() string {
	listType := goListType(p.GoType, p.ArrayDepth())
	if p.IsMap {
		return "map[string]" + listType
	}
	return listType
}

// goListType wraps a Go element type in depth slice levels.
func goListType(elem string, depth int) string {
	return codegen.WrapArray(elem, depth, func(inner string) string { return "[]" + inner })
}

// SDK and tool-binding generators use these aliases for the unified Param type.
type (
	QueryParam    = Param
	PathParam     = Param
	ScalarArg     = Param
	FieldArgument = Param
)

// FileUploadField represents a file upload field in an endpoint's input type.
type FileUploadField struct {
	Name         string
	GoName       string
	ScalarType   string
	MaxSize      int64
	AllowedTypes []string
	// AllowedExtensions are the filename extensions the part's filename
	// may end in, with the dot, matched without regard to case (D81);
	// empty admits any.
	AllowedExtensions []string
	Category          string
	Required          bool
	ImageConstraints  *ir.ImageConstraints
}

// EndpointInfo represents one REST API endpoint extracted from an operation.
type EndpointInfo struct {
	Name          string // operation name as declared in the schema
	Title         string // short reader-facing title from @docs; "" without it
	Path          string // full route path including the /api prefix
	RoutePath     string // route path relative to the /api mount point
	Method        string // upper-case HTTP method ("GET", "POST", ...)
	HandlerName   string // handler factory name stem (e.g. "OrdersGetOrderHandler")
	ImplName      string // namespace-qualified implementation name (e.g. "OrdersGetOrder")
	ShortImplName string // implementation method name without the namespace prefix
	Namespace     string // kebab-case namespace derived from the operation set name

	InputType       string  // input type name when the operation takes an @input-style argument
	InputTypeFields []Param // fields of the input type (for scaffold docs)
	// InputChecks are the sentences of the input type's @check
	// declarations, in the order declared; nil without one.
	InputChecks []string
	// RawBodyChecks are the raw-body checks the route runs on the input's
	// JSON before decoding it (RawBodyCheck), ordered by each one's first
	// field; nil without an input or a registered check.
	RawBodyChecks []RawBodyCheckCall
	// DecodeAnswer words the 400 the route sends when the input type's
	// decoder refuses the body (InputDecodeAnswer); nil without an input or
	// a registered answer.
	DecodeAnswer *InputDecodeAnswer
	HasInput     bool
	// InputRequired reports whether the input argument is non-null.
	InputRequired bool
	// InputDefaults are the input type's required fields a decoder fills
	// from the schema's default when a request leaves them out, in field
	// order, and InputFillsDefaults says whether a decoder fills any
	// default in the input, a field's of its own or of a value it holds
	// (#1055): an SDK lets a caller leave the first out, and checks the
	// input as the server reads it, with its defaults filled in.
	InputDefaults      []string
	InputFillsDefaults bool
	// InputAllowsUnknownFields reports whether every server decodes the
	// input accepting a top-level key its type does not declare and
	// dropping it (D87): its type is @allowUnknownFields, or the operation
	// is a @webhook and its type is neither @strictJSON nor
	// @denyUnknownFields. Every other input refuses such a key (D42).
	InputAllowsUnknownFields bool
	// InputShape is the recursive field-shape graph for @webhook inputs
	// that allow unknown fields (D87): non-closed nested types also drop
	// undeclared and case-mismatched keys while closed nested types
	// (@strictJSON or @denyUnknownFields) refuse them. Nil for non-webhook
	// operations (including @allowUnknownFields types, which stay scoped
	// to their own type) and closed webhook inputs.
	InputShape *codegen.InputShape `json:"-"`
	// InputClosed reports whether the input's type is @strictJSON or
	// @denyUnknownFields, a closed contract whose undeclared keys every
	// router refuses, whatever go_api.undeclared_input_keys says.
	InputClosed bool
	// InputStrictJSON reports whether the input's type is @strictJSON, whose
	// own decoder refuses an undeclared key.
	InputStrictJSON bool

	OutputType    string // schema output type name
	OutputGoType  string // qualified Go type expression for the output
	OutputIsArray bool
	// OutputIsArrayOfArrays marks a T[][] response; OutputIsArray is also
	// set. OutputArrayDepth and OutputGoListType read both flags.
	OutputIsArrayOfArrays bool
	// OutputIsMap marks a Record<string, T> response (map[string]T), or,
	// with OutputIsArray, Record<string, T[]> (map[string][]T): a JSON
	// object whose values are the output at OutputArrayDepth.
	OutputIsMap bool
	// OutputNullable marks a response that may be null (Nullable<T>, an
	// operation that is not required). An operation without a result
	// (OutputType "") is not marked: it always answers null.
	OutputNullable bool
	// OutputAnyJSON and OutputStructuredJSON describe an output scalar
	// whose value is a JSON value, as BodyArg.AnyJSON and
	// BodyArg.StructuredJSON describe an argument's: a Generic.JSON output
	// is any JSON value, and a Generic.StringMap or Embedding.Vector one a
	// JSON object or array. The response carries that value.
	OutputScalar         *ir.ScalarDef `json:"-"`
	OutputAnyJSON        bool
	OutputStructuredJSON string

	PathParams  []Param
	QueryParams []Param
	ScalarArgs  []Param
	// BodyArgs are the ScalarArgs of an operation that is not GET, with how
	// the Go route decodes each from the JSON body; nil on GET.
	BodyArgs []BodyArg
	// QueryListArgs are the list QueryParams, and on GET the list
	// ScalarArgs, with how the Go route decodes each from the query string
	// (bodyargs.QueryList).
	QueryListArgs []BodyArg

	Description string
	// Operation is the schema operation the endpoint is generated from.
	Operation *ir.FieldDef `json:"-"`
	// TableByHand marks, in the view ImplementedOutput returns, a table
	// operation the Go server writes no handler for yet (D106,
	// UnservedTableOperations): it is among Endpoints, an operation the
	// project implements.
	TableByHand bool
	// GraphRoutes is, in the view ImplementedOutput returns, the type of
	// graphs.go that serves a graph operation (D138), and GraphMember the
	// field of Graphs that holds its graph's facade; "" for any other.
	GraphRoutes string
	GraphMember string
	// BehaviorPreconditions is a behavior operation whose input carries the
	// caller's preconditions (D16, D104), each use's entry by its use id,
	// in its member preconditions (BehaviorPreconditionsMember), which the
	// loader adds to every behavior operation's input on a table one of
	// whose uses takes them: its handler presents them to the core rather
	// than as the operation's parameters.
	BehaviorPreconditions bool

	// BatchOf is the endpoint whose operation a batch repeats (#819), and
	// ExportOf the list an export streams (#820), nil for every other
	// endpoint and in the output Generate returns; ImplementedOutput sets
	// them. ExportTimeout is the export's @timeout, in seconds, which its
	// handler applies.
	BatchOf       *EndpointInfo
	ExportOf      *EndpointInfo
	ExportTimeout *int

	// Docs is the operation's @docs record; nil without it.
	Docs *ir.OperationDocs
	// MCP is the operation's resolved @mcp record: for a visible tool, Name
	// and Description come from @docs, Icon from @icon, and Invocation is
	// set, to the policy's default when the record had none. Nil without
	// @mcp. It is a copy; the schema's record is unchanged.
	MCP *ir.OperationMCP

	RequiresAuth     bool
	RequiredPerms    []string
	RequireOwnership bool
	// PublicRoute marks an operation declared @publicRoute: intentionally
	// unauthenticated, as opposed to one that merely declares no auth.
	PublicRoute bool
	// PublicAllowTenantGlobalDB marks a @publicRoute operation allowed to
	// access @tenantGlobal tables via PublicDeps.GlobalDB (#923).
	PublicAllowTenantGlobalDB bool
	// ServiceCallers is the operation's effective service clause
	// (@requireService or @allowService, its own or else its set's, as
	// ir.EffectiveServiceCallers resolves it); nil when it has none.
	// RequiresAuth and RequiredPerms stay the end-user clause alone.
	ServiceCallers *ir.ServiceCallers

	// IsScopedEndpoint and ScopeParamName are filled by the auth provider's
	// Endpoint hook; the SDK generators read them to hoist one path
	// parameter (the scope: an account, a workspace, a project) to the
	// namespace client's constructor. ScopeParamName is that path
	// parameter's name.
	IsScopedEndpoint bool
	ScopeParamName   string
	// Auth is provider-owned per-endpoint data the provider's templates read.
	Auth any

	HasFileUpload    bool
	FileUploadFields []FileUploadField

	// FileDownload is the operation's FileDownload<C> result (D81), nil for
	// every other endpoint: the route answers the file's bytes with its
	// Content-Type and a Content-Disposition filename, not the envelope,
	// and OutputType is empty.
	FileDownload *ir.FileDownloadDef

	// BinaryStream is the operation's @httpBinaryStream (D167), nil for
	// every other endpoint: its success body is a stream of the media type
	// it names, which the route's handler writes, and each SDK method
	// returns that stream unread. OutputType stays the declared result,
	// which the tool documents read.
	BinaryStream *ir.HTTPBinaryStreamDef

	// Middleware values resolved from the operation set defaults plus
	// field-level overrides. Nil means no directive.
	RateLimit *int
	// RateLimitKey is what RateLimit counts per (D131): "" or "ip" per
	// client IP address, "principal" or an extension's key per principal.
	RateLimitKey string
	BodyLimit    *int
	Timeout      *int

	// Idempotent is the operation's @idempotent (D140), nil for every
	// other: the route keeps a key a request sends and answers a repeat
	// what the first request was.
	Idempotent *ir.IdempotentConfig

	// Subscribable is the operation's @subscribable config (#696), nil for
	// non-subscribable operations.
	Subscribable *ir.SubscribableConfig

	Encrypted bool

	// Filter is the operation's FilterBy (D106), nil for every other
	// endpoint. It is not among QueryParams: each writer renders the
	// bracket form's parameters from Filter.
	Filter *FilterInfo

	// Page is the operation's @paginated (D60), nil for every other
	// endpoint. Its two query parameters, cursor and limit, are not IR
	// arguments and so not in QueryParams: each writer renders them from
	// Page, and wraps the response, still OutputIsArray, in the page.
	Page *PageInfo

	// Sort is the operation's SortBy argument (D60, amended), populated for
	// both @paginated operations (matching Page.Sort) and unpaged GET lists.
	Sort *PageSort

	// ManualRouteRegistration marks an operation whose handler is the
	// service's (@manualRouteRegistration): RegisterRoutes mounts the one
	// Config.ManualRoutes holds for it, behind the steps its route would
	// have, or, without Config.ManualRoutes, leaves the route to the
	// service (D51). Its interface method and handler factory are still
	// generated.
	ManualRouteRegistration bool

	// IdentityOperation names the user model's operation (D50) the endpoint
	// is, one of the ir.IdentityOp constants; empty for every other. The
	// identity runtime serves it, so the server writers leave it out of the
	// implementation (ImplementedOutput), and the OpenAPI document and the
	// SDKs read it as any other endpoint.
	IdentityOperation string

	IsWebhook                    bool
	WebhookHMACProvider          string
	WebhookHMACProviderTypesExpr string

	// NeedsTypesImport reports whether the endpoint scaffold references the
	// generated types module.
	NeedsTypesImport bool
}

// OutputArrayDepth is 0 for a T response, 1 for T[] and 2 for T[][].
func (e EndpointInfo) OutputArrayDepth() int {
	return ir.TypeRef{IsArray: e.OutputIsArray, IsArrayOfArrays: e.OutputIsArrayOfArrays}.ArrayDepth()
}

// OutputGoListType is OutputGoType with one "[]" per list level of the
// response.
func (e EndpointInfo) OutputGoListType() string {
	return goListType(e.OutputGoType, e.OutputArrayDepth())
}

// OutputGoMapType is the Go type of a map response: map[string] of
// OutputGoListType, the value at its list levels.
func (e EndpointInfo) OutputGoMapType() string {
	return "map[string]" + e.OutputGoListType()
}

// APIOutput contains everything needed to render the generated API module.
type APIOutput struct {
	SchemaName  string
	ModulePath  string
	TypesModule string

	// ModuleDependencies lists sibling type modules the types module depends
	// on; the API go.mod carries replace directives for them.
	ModuleDependencies []string

	// IndirectModules are the generated Go types modules the API module
	// reaches only through TypesModule and the upstream ORM: the upstream
	// types module, and what AddIndirectModules adds. go.mod requires each
	// as indirect and replaces it, since Go takes neither from a
	// dependency's go.mod.
	IndirectModules []string

	ORMModule           string // upstream ORM module path (public APIs only)
	IsPublic            bool
	UpstreamSchema      string // upstream DB schema name (public APIs only)
	UpstreamTypesModule string // upstream types module path (public APIs only)

	// UpstreamVersionGraph reports whether the upstream schema declares a
	// version graph. Its ORM then imports the version-graph core's Go
	// binding, and this module's go.mod carries the binding's replace
	// directive, since a replace in the ORM's go.mod does not reach it.
	UpstreamVersionGraph bool

	// TableDerivers are the API's derivers, each of which fills tables
	// that implement Derived (D146), sorted by name.
	TableDerivers []DeriverInfo

	// GoDerivers are the derivers of a Go API's server output (D146), its
	// TableDerivers typed by the database's Go types (SetDerivers), which
	// deps.go declares; nil on the output the generators share.
	GoDerivers []GoDeriver

	// Auth is the provider's analysis of the upstream schema: it gates the
	// ORM-backed auth store adapters in middleware.go on what the upstream
	// schema actually declares.
	Auth AuthModel

	// Provider rendered this output; WriteAPI renders its templates and
	// files next to the core ones.
	Provider AuthProvider `json:"-"`

	Endpoints  []EndpointInfo
	Namespaces []string

	// MCPEvents are the SEP-3415 MCP event feeds declared via @mcpEvents/@mcpEvent
	// or @subscribable({ mcpEvent }), excluded from REST Endpoints.
	MCPEvents []MCPEventInfo

	// IdentityEndpoints are the user model's operations (D50), which the
	// identity runtime serves: ImplementedOutput moves them here from
	// Endpoints, so the Go server mounts them on the runtime's handlers
	// and implements none of them. Nil in the output Generate returns,
	// whose Endpoints hold every operation.
	IdentityEndpoints []EndpointInfo

	// BehaviorEndpoints are a table's behavior operations (D103), which the
	// generated handlers run through the ORM of the API's database:
	// ImplementedOutput moves them here from Endpoints, so the Go server
	// mounts them on those handlers and implements none of them. Nil in the
	// output Generate returns, whose Endpoints hold every operation.
	BehaviorEndpoints []EndpointInfo

	// TableEndpoints are the API's table operations (D106), which the
	// generated handlers serve from the tables of the API's database
	// through its ORM: ImplementedOutput moves them here from Endpoints,
	// so the Go server mounts them on those handlers and implements none
	// of them, and Tables is what tables.go is written from. Both are nil
	// in the output Generate returns, whose Endpoints hold every
	// operation.
	TableEndpoints []EndpointInfo
	Tables         *TablesInfo

	// FilterCopies is what filters.go is written from: a ToORMFilter method
	// per filtered list endpoint whose item is a @source view of a table in
	// Deps.Database (D112).
	FilterCopies *FilterCopiesInfo

	// GraphEndpoints are the operations of the API's @graphOperations sets
	// (D138), which graphs.go serves through each graph's facade in the ORM
	// of the API's database: ImplementedOutput moves them here from
	// Endpoints, so the Go server mounts them on its handlers and
	// implements none of them, and Graphs is what graphs.go is written
	// from. Both are nil in the output Generate returns.
	GraphEndpoints []EndpointInfo
	Graphs         *GraphsInfo

	// RowFeatureEndpoints are the operations of the API's
	// @rowFeatureOperations sets (#723), which rowfeatures.go serves through
	// References() and Attachments() of the ORM of the API's database:
	// ImplementedOutput moves them here from Endpoints, so the Go server
	// mounts them on its handlers and implements none of them. Nil in the
	// output Generate returns.
	RowFeatureEndpoints []EndpointInfo

	// AccessGrantEndpoints are the operations of the API's
	// @accessGrantsOperations set (#735), which accessgrants.go serves
	// through ActiveGrants of the ORM of the API's database:
	// ImplementedOutput moves them here from Endpoints, so the Go server
	// mounts them on its handlers and implements none of them. Nil in the
	// output Generate returns.
	AccessGrantEndpoints []EndpointInfo

	// ShareEndpoints are the operations of the API's @shareLinkOperations
	// and @invitationOperations sets (#1360), which shares.go serves through
	// Sharing() of the ORM of the API's database: ImplementedOutput moves
	// them here from Endpoints. Nil in the output Generate returns.
	ShareEndpoints []EndpointInfo

	// ErasureEndpoints are the operations of the API's @erasureOperations sets (#926).
	ErasureEndpoints []EndpointInfo
	// Erasure is what the erasure service those routes run through is built
	// on: nil for an API with no erasure operation, and for one generated
	// without its database's schema.
	Erasure *sqlutil.Erasure

	// TriageEndpoints are the operations of the API's @triageOperations set
	// (#746), which triage.go serves through Config.Inbound:
	// ImplementedOutput moves them here from Endpoints, so the Go server
	// mounts them on its handlers and implements none of them. Nil in the
	// output Generate returns.
	TriageEndpoints []EndpointInfo

	// ModerationEndpoints are the operations of the API's @moderationOperations
	// sets (#931), which moderation.go serves through Config.Moderation.
	ModerationEndpoints []EndpointInfo
	// Moderation is what the moderation service those routes run through is
	// built on, the database's tables and the API's reportable ones: nil for
	// an API with no moderation operation, and for one generated without its
	// database's schema.
	Moderation *sqlutil.Moderation
	// WebhookEndpoints are the operations of the API's
	// @webhookEndpointOperations set (#821), which webhook_endpoints.go serves
	// through Config.WebhookEndpoints.
	WebhookEndpoints []EndpointInfo

	// RepeatedEndpoints are the API's batches (#819) and exports (#820)
	// whose handlers run what serves the operation they repeat:
	// ImplementedOutput moves them here from Endpoints, so the Go server
	// implements none of them. Nil in the output Generate returns.
	RepeatedEndpoints []EndpointInfo

	// ImporterEndpoints are the starts and the cancels of the API's @importer
	// classes (#820), which the runtime's importer serves through
	// Config.Imports: importers.go has their handlers.
	ImporterEndpoints []EndpointInfo

	// ImporterRows are what the worker of each @importer class (#820) runs
	// for a line, in declaration order. No route serves them, so no
	// document, SDK, tool or permission catalog names them.
	ImporterRows []ImporterRows

	// graphOwner is the API's schema, which holds each @graphOperations
	// set, and graphSchemas its dependencies, its database's among them,
	// which graphs.go is modelled from.
	graphOwner   *ir.Schema
	graphSchemas map[string]*ir.Schema

	// tables is what the table operations' handlers are modelled from:
	// the schema, its dependencies, the database's among them, and the
	// type mapper Generate read the operations with.
	tables *tableSource

	// Registration is the API's @userSessions when its register admits
	// users otherwise than open registration with no roles does (D81), and
	// nil otherwise: the identity wiring passes it to the runtime.
	Registration *ir.UserSessionsConfig
	// SubscriptionSettings carries outputs.api.subscriptions (#927).
	SubscriptionSettings
	// RoleReview is the API's reviewed role-edits policy (#625), when
	// enabled on @userAdministration or inherited from the authDb's
	// UserRole trait; nil otherwise.
	RoleReview *ir.RoleReviewConfig
	// EmailConfirmation is the API's @userSessions({ emailConfirmation })
	// (#815): ir.IdentityEmailConfirmationCode, ir.IdentityEmailConfirmationTrusted,
	// or empty for none. The identity wiring passes it to the runtime with
	// the notifier as its verifier.
	EmailConfirmation string
	// NoPasswords is the API's @userSessions({ passwords: false }): the
	// identity wiring turns the runtime's passwords off.
	NoPasswords bool

	HasAuth                  bool
	HasEncryptedEndpoints    bool
	HasPermissionEndpoints   bool
	HasFilteredEndpoints     bool
	HasFileUpload            bool
	HasWebhookHMACEndpoints  bool
	RequiredWebhookProviders []string
	// HasServiceCallers reports whether any endpoint has a service clause;
	// the OpenAPI document then declares the serviceAuth scheme.
	HasServiceCallers bool

	// RoutesNeedTime gates the time import in routes.go: only @rateLimit and
	// @timeout render a time call, on the routes RegisterRoutes mounts, a
	// manual one's included.
	RoutesNeedTime bool

	// RawBodyCheckImports are the packages routes.go imports for the
	// endpoints' raw-body checks, sorted by path.
	RawBodyCheckImports []RawBodyCheckImport

	// UUIDTypeExpr is the qualified Go expression for the schema's UUID
	// scalar (e.g. "types.IdentityUUID"). Empty when the schema declares no
	// UUID-like scalar; constants.go is then skipped.
	UUIDTypeExpr   string
	SystemUserUUID string

	Timestamp      string
	OpenAPISpec    string // backtick-escaped JSON for Go embedding
	OpenAPISpecRaw string // raw JSON written to openapi.json
	// PermissionCatalogJSON is permissions.json, written beside
	// openapi.json: every permission the endpoints name (package
	// permcatalog). It is empty when none names one, and no file is written.
	PermissionCatalogJSON string

	// Scalars carries JSON Schema metadata for tool-calling bindings: the
	// schema's scalars and its dependencies' (scalarJSONSchemaInfoOf).
	Scalars map[string]ScalarJSONSchemaInfo

	// TypeFields holds the fields of every object type a tool argument can
	// reach, in the schema and its dependencies, so the tool schemas expand
	// nested objects.
	TypeFields map[string][]Param
	// TypeUnions holds every union a tool argument can reach; the tool
	// schemas render them as oneOf.
	TypeUnions map[string]ToolUnionInfo
	// TypeEnums holds every enum a tool argument can reach; the tool
	// schemas list their values.
	TypeEnums map[string]ToolEnumInfo
	// ToolKeys are the vendor-extension keys the SDK tool documents are
	// written with: ToolKeysForNaming(Naming), as the tool hooks left them.
	ToolKeys ToolKeys
	// ToolInvocation is the invocation policy the tool documents write
	// each visible tool's policy under (Options.ToolInvocation).
	ToolInvocation ToolInvocationPolicy
	// SDKModel is one generation run's lazy SDK and tool catalog.
	SDKModel SDKModel `json:"-"`
	// toolHooks are the tool hooks the API was generated with
	// (Options.ToolHooks), whose Entry ToolEntryKeys calls, and toolSchema
	// the API schema it passes them.
	toolHooks  []ToolHook
	toolSchema *ir.Schema

	// RateLimitKeys are the extensions' principal @rateLimit keys
	// (Options.RateLimitKeys).
	RateLimitKeys []RateLimitKey `json:"-"`
	// HasPrincipalRateLimit reports that a route the router mounts has a
	// principal @rateLimit (D131): Config then takes a
	// PrincipalRateLimitStore, and Validate refuses a nil one.
	HasPrincipalRateLimit bool
	// IdempotencyTable names the table of the API's database that keeps
	// the keys of its @idempotent operations (Options.IdempotencyTable,
	// D140), nil for an API with none: Config then takes an
	// IdempotencyStore, and the package exports the names for the
	// entrypoint's store.
	IdempotencyTable *ir.IdempotencyTable `json:"-"`
	// PrincipalRateLimitImports are the imports the routes' principal
	// readers need, beyond the runtime's: those of the extension keys the
	// routes use, sorted by path.
	PrincipalRateLimitImports []GoImport `json:"-"`

	// EnvConfig holds environment-variable loader output when populated by
	// the dispatch layer before WriteAPI.
	EnvConfig *envgen.ConfigOutput `json:"-"`

	// MCP is the API's MCP endpoint with outputs.api.mcp on (D81, D116,
	// #660), which mcp.go mounts; nil without it. The generator package
	// sets it on the Go server's output (mcp_go.go).
	MCP *GoMCP `json:"-"`

	// Deps is what the generated Deps holds beside the config and the
	// logger. Generate sets the upstream auth schema's ORM for a public
	// API; the dispatch layer sets the rest with SetDeps before WriteAPI.
	Deps DepsInfo `json:"-"`

	// Jobs are the API's jobs, sorted by name: a method each of the
	// generated Jobs interface, which the implementation builds with the
	// API's Deps (D52).
	Jobs []JobInfo `json:"-"`

	// Workers are the API's workers, sorted by name: a method each of the
	// generated Workers interface, which handles one message of the
	// worker's queue with the API's Deps (D53). SetDeps types each message.
	Workers []WorkerInfo `json:"-"`

	// Apps are the API's apps, sorted by name: a Parts struct each in
	// apps.go, which the app's entrypoint fills and hands to the app
	// package's Serve (D78, #654).
	Apps []AppInfo `json:"-"`

	// Naming supplies the module root and runtime module paths the templates
	// import; the SDK generators derive their package names from it.
	Naming naming.Naming

	// Tenancy metadata for row-level multi-tenancy (#923). Populated when the
	// API schema declares tenancy or connects to a tenant-enabled database.
	HasTenancy              bool
	DBHasTenancy            bool
	TenancyMode             string
	FailClosedOnUnknownHost bool
	TenancyIssuerClaim      string
	TenantTable             string
	// TenantTableSQL is the tenant table's SQL name: the name @table gives
	// it (D85), else its name in snake case.
	TenantTableSQL     string
	TenantHostField    string
	TenantHostColumn   string
	TenantKeyField     string
	TenantKeyColumn    string
	TenantKeyIsUUID    bool
	TenantGlobalTables []TenantGlobalTable

	// ConformanceTrace arms the router's runtime conformance seams (#928).
	ConformanceTrace bool

	// NeedsTypesImport reports whether any endpoint interface signature
	// references the generated types module.
	NeedsTypesImport bool

	// Replace directive paths computed by SetReplacePaths. Empty values omit
	// the corresponding replace directive.
	ScalarLibReplacePath     string
	SchemaIRReplacePath      string
	HTTPRuntimeReplacePath   string
	SchemaRuntimeReplacePath string
	PtrReplacePath           string
	VersionGraphReplacePath  string
	// RulesReplacePath replaces the rules module, which the ORM of a
	// database whose tables' fields are behaviors requires, and which
	// behaviors.go imports (D103; Deps.Rules).
	RulesReplacePath string

	// Pins are the runtime modules go.mod takes from the module proxy, at
	// the release that generates it (SetReleasePins).
	Pins naming.Pins
}

// AddIndirectModules adds modules to IndirectModules: the dispatch layer
// adds the Go types modules the types module and the upstream types module
// import, directly or through one another, to its copy of the output before
// it writes the Go server.
func (o *APIOutput) AddIndirectModules(modules []string) {
	o.IndirectModules = goutil.UniqueModules([]string{o.TypesModule}, o.IndirectModules, modules)
}

// TypesModuleReplaces lists the generated Go types modules go.mod replaces
// beside TypesModule: the declared dependencies' and IndirectModules, sorted.
func (o *APIOutput) TypesModuleReplaces() []string {
	return goutil.UniqueModules([]string{o.TypesModule}, o.ModuleDependencies, o.IndirectModules)
}

// RoutedEndpoints are the endpoints RegisterRoutes mounts and the identity
// route table lists: Endpoints, IdentityEndpoints, BehaviorEndpoints and
// TableEndpoints, in Generate's order (by path, then method). Without the
// last three they are Endpoints.
func (o *APIOutput) RoutedEndpoints() []EndpointInfo {
	if len(o.IdentityEndpoints) == 0 && len(o.BehaviorEndpoints) == 0 && len(o.TableEndpoints) == 0 && len(o.GraphEndpoints) == 0 && len(o.RowFeatureEndpoints) == 0 && len(o.AccessGrantEndpoints) == 0 && len(o.ShareEndpoints) == 0 && len(o.TriageEndpoints) == 0 && len(o.ErasureEndpoints) == 0 && len(o.ModerationEndpoints) == 0 && len(o.WebhookEndpoints) == 0 && len(o.RepeatedEndpoints) == 0 && len(o.ImporterEndpoints) == 0 {
		return o.Endpoints
	}
	return sortedEndpoints(o.Endpoints, o.IdentityEndpoints, o.BehaviorEndpoints, o.TableEndpoints, o.GraphEndpoints, o.RowFeatureEndpoints, o.AccessGrantEndpoints, o.ShareEndpoints, o.TriageEndpoints, o.ErasureEndpoints, o.ModerationEndpoints, o.WebhookEndpoints, o.RepeatedEndpoints, o.ImporterEndpoints)
}

// ManualEndpoints are the @manualRouteRegistration endpoints among
// RoutedEndpoints, in their order: the ManualRoutes struct routes.go
// declares holds a handler for each, which RegisterRoutes mounts when
// Config.ManualRoutes is set (D51).
func (o *APIOutput) ManualEndpoints() []EndpointInfo {
	var manual []EndpointInfo
	for _, ep := range o.RoutedEndpoints() {
		if ep.ManualRouteRegistration {
			manual = append(manual, ep)
		}
	}
	return manual
}

// HasManualRoutes reports whether an endpoint is @manualRouteRegistration:
// routes.go then declares ManualRoutes and Config.ManualRoutes, deps.go
// ManualRoutesConstructor, and the scaffold NewManualRoutes.
func (o *APIOutput) HasManualRoutes() bool {
	return len(o.ManualEndpoints()) > 0
}

// GroupedManualEndpoints are the manual endpoints RegisterRoutes mounts in
// the protected group, behind Config.AuthMiddleware, as it mounts the
// protected routes: those that need a caller and have no service clause,
// on an API whose Config takes an auth middleware. UngroupedManualEndpoints
// are the others, which it mounts beside the public and the service routes.
func (o *APIOutput) GroupedManualEndpoints() []EndpointInfo {
	var grouped []EndpointInfo
	for _, ep := range o.ManualEndpoints() {
		if o.inProtectedGroup(ep) {
			grouped = append(grouped, ep)
		}
	}
	return grouped
}

// UngroupedManualEndpoints are the manual endpoints outside the protected
// group (GroupedManualEndpoints).
func (o *APIOutput) UngroupedManualEndpoints() []EndpointInfo {
	var ungrouped []EndpointInfo
	for _, ep := range o.ManualEndpoints() {
		if !o.inProtectedGroup(ep) {
			ungrouped = append(ungrouped, ep)
		}
	}
	return ungrouped
}

// inProtectedGroup reports whether RegisterRoutes mounts ep's route in the
// group that runs Config.AuthMiddleware first.
func (o *APIOutput) inProtectedGroup(ep EndpointInfo) bool {
	return o.AuthWired() && ep.RequiresAuth && ep.ServiceCallers == nil
}

// AuthWired reports whether the Go server's Config takes an auth
// middleware, which every protected route runs: a public API's, or one
// whose server authenticates with the identity runtime (Auth.Identity)
// whether or not it is public. The database wiring stays public's alone.
func (o *APIOutput) AuthWired() bool {
	return o.IsPublic || o.Auth.Identity
}

// HasConstants reports whether constants.go is generated: public schemas
// with a UUID-like scalar get a SystemUserID constant.
func (o *APIOutput) HasConstants() bool {
	return o.IsPublic && o.UUIDTypeExpr != ""
}

// HasBodyArgs reports whether a route decodes body arguments, a list
// argument of a GET operation or an input type, so routes.go imports the
// HTTP runtime's bodyargs package.
func (o *APIOutput) HasBodyArgs() bool {
	for _, endpoint := range o.HandlerEndpoints() {
		if len(endpoint.BodyArgs) > 0 || len(endpoint.QueryListArgs) > 0 || endpoint.HasInput || endpoint.Filter != nil {
			return true
		}
		for _, p := range endpoint.PathParams {
			if p.ValidatePrecision != nil {
				return true
			}
		}
		for _, p := range endpoint.ArgQueryParams() {
			if p.ValidatePrecision != nil {
				return true
			}
		}
		if endpoint.Method == "GET" {
			for _, p := range endpoint.ScalarArgs {
				if p.ValidatePrecision != nil {
					return true
				}
			}
		}
	}
	return false
}

// RenamesQueryListValidators reports whether routes.go renames the
// validators of the errors bodyargs.QueryList records: a route decodes a
// list in the query string and the naming file's go_api.validator_names
// renames a validator.
func (o *APIOutput) RenamesQueryListValidators() bool {
	if len(o.Naming.GoAPI.ValidatorNames) == 0 {
		return false
	}
	for _, endpoint := range o.HandlerEndpoints() {
		if len(endpoint.QueryListArgs) > 0 {
			return true
		}
	}
	return false
}

// RouteValidatorNames are the renames of go_api.validator_names in key
// order, which routes.go writes as routeValidatorNames.
func (o *APIOutput) RouteValidatorNames() [][2]string {
	var out [][2]string
	for from, to := range o.Naming.GoAPI.ValidatorNames {
		out = append(out, [2]string{from, to})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// RoutesNeedScalars gates the scalar Go module's import in routes.go, as
// scalars: a body argument or a query-string list of a JSON-object scalar
// is built with superscalar's check of the scalar (BodyArg.ChecksJSON).
func (o *APIOutput) RoutesNeedScalars() bool {
	for _, endpoint := range o.HandlerEndpoints() {
		for _, args := range [][]BodyArg{endpoint.BodyArgs, endpoint.QueryListArgs} {
			for _, arg := range args {
				if arg.ChecksJSON() {
					return true
				}
			}
		}
	}
	return false
}

// RoutesNeedTypes gates the types import in routes.go: only a handler
// factory (written for every endpoint, mounted or not, a behavior
// operation's included) references the generated types module, as
// handlerUsesTypes lists.
func (o *APIOutput) RoutesNeedTypes() bool {
	for _, endpoint := range o.HandlerEndpoints() {
		if endpoint.handlerUsesTypes() {
			return true
		}
	}
	return false
}

// ArgumentsInBody reports whether the route reads the endpoint's
// ScalarArgs from the JSON body object, as it does for every method but
// GET, whose arguments travel in the query string. An SDK sends them where
// the route reads them.
func (e EndpointInfo) ArgumentsInBody() bool {
	return e.Method != "GET"
}

// RoutesNeedPaging gates the paging import in routes.go: a handler factory
// of a paged or unpaged-sorted endpoint reads its page or sort, an
// implemented one's and a table operation's alike (D60, D106).
func (o *APIOutput) RoutesNeedPaging() bool {
	return slices.ContainsFunc(o.HandlerEndpoints(), func(ep EndpointInfo) bool { return ep.Page != nil || ep.Sort != nil || ep.ExportOf != nil })
}

// RoutesNeedFilters gates the filterparse import in routes.go: a handler
// factory of a filtered endpoint reads its filters, an implemented one's
// and a table operation's alike (D106).
func (o *APIOutput) RoutesNeedFilters() bool {
	return slices.ContainsFunc(o.HandlerEndpoints(), func(ep EndpointInfo) bool { return ep.Filter != nil })
}

// RoutesCheckFiniteParams gates checkFiniteParam, checkFiniteQueryParam
// and the math import in routes.go: a route parses a float path
// parameter, @query parameter or argument of a GET operation itself.
func (o *APIOutput) RoutesCheckFiniteParams() bool {
	return slices.ContainsFunc(o.HandlerEndpoints(), EndpointInfo.parsesFloatParam)
}

// RoutesCheckParams gates checkParam in routes.go: a route casts a path or
// @query parameter to a string-backed scalar or an enum.
func (o *APIOutput) RoutesCheckParams() bool {
	return slices.ContainsFunc(o.HandlerEndpoints(), func(ep EndpointInfo) bool {
		return slices.ContainsFunc(ep.PathParams, Param.castFromText) || slices.ContainsFunc(ep.ArgQueryParams(), Param.castFromText)
	})
}

// parsesFloatParam reports whether the endpoint's route parses a single
// float from the path or the query string, which checkFiniteParam checks.
func (e EndpointInfo) parsesFloatParam() bool {
	single := func(p Param) bool { return p.IsFloat && !p.IsArray }
	return slices.ContainsFunc(e.PathParams, single) || slices.ContainsFunc(e.ArgQueryParams(), single) ||
		(!e.ArgumentsInBody() && slices.ContainsFunc(e.ScalarArgs, single))
}

// castFromText reports whether routes.go reads the single path or @query
// parameter by casting its text to its type, a string-backed scalar or an
// enum, which checkParam then checks.
func (p Param) castFromText() bool {
	return !p.IsArray && !p.IsInt && !p.IsFloat && !p.IsBool && !p.IsUUID && !p.IsDateTime && !p.IsString &&
		p.GoType != "types.TemporalDateTime"
}

// handlerUsesTypes reports whether the endpoint's handler factory in
// routes.go references the generated types module. It follows the branches
// of routes.tmpl.
func (e EndpointInfo) handlerUsesTypes() bool {
	// An input type, with or without file uploads, is decoded into
	// types.<Input>, and body arguments collect types.ValidationErrors.
	if e.HasInput || (len(e.ScalarArgs) > 0 && e.ArgumentsInBody()) {
		return true
	}
	// A filter's values collect types.ValidationErrors (D106), and an
	// export's page is of the list's views (#820).
	if e.Filter != nil || e.ExportOf != nil {
		return true
	}
	// A nil inner list of a list-of-lists response is sent as []<Output>{}.
	if e.OutputType != "" && e.OutputIsArrayOfArrays && strings.HasPrefix(e.OutputGoType, "types.") {
		return true
	}
	// A behavior operation's result is decoded into its output type.
	if e.BehaviorOperation() != nil && strings.Contains(e.BehaviorResultGoType(), "types.") {
		return true
	}
	// A float that is not finite reports a types.ValidationError
	// (checkFiniteParam).
	if e.parsesFloatParam() {
		return true
	}
	// A path parameter of a generated type is parsed (a UUID or a
	// timestamp) or cast (a string-backed scalar or an enum).
	for _, param := range e.PathParams {
		if strings.HasPrefix(param.GoType, "types.") {
			return true
		}
	}
	for _, param := range e.QueryParams {
		if param.queryParamUsesTypes() {
			return true
		}
	}
	if !e.ArgumentsInBody() {
		for _, arg := range e.ScalarArgs {
			if arg.queryArgUsesTypes() {
				return true
			}
		}
	}
	return false
}

// queryParamUsesTypes reports whether routes.go references the generated
// types module to read the @query parameter: a list collects
// types.ValidationErrors, a generated type is parsed or cast, and a
// bound on a number or a length or pattern rule on a string reports a
// types.ValidationError.
func (p Param) queryParamUsesTypes() bool {
	switch {
	case p.IsArray, strings.HasPrefix(p.GoType, "types."), p.HasDecimal(), p.HasDimensions():
		return true
	case p.IsInt, p.IsFloat:
		return p.HasRange()
	case p.IsString:
		return p.HasText()
	}
	return false
}

// queryArgUsesTypes reports whether routes.go references the generated
// types module to read the argument of a GET operation from the query
// string: a list collects types.ValidationErrors, a bound on a number
// reports a types.ValidationError, a UUID or a timestamp is parsed into a
// generated type, and a string, a string-backed scalar or an enum is
// checked against types.ValidationError. A boolean uses none of them.
func (p Param) queryArgUsesTypes() bool {
	switch {
	case p.IsArray:
		return true
	case p.IsInt, p.IsFloat:
		return p.HasRange()
	case p.IsBool:
		return false
	}
	return true
}

// EndpointOutput is the template data for per-endpoint scaffold files.
type EndpointOutput struct {
	SchemaName  string
	ModulePath  string
	TypesModule string
	ORMModule   string
	IsPublic    bool
	Endpoint    EndpointInfo
	Naming      naming.Naming
}

// NamespaceOutput is the template data for per-namespace scaffold files.
type NamespaceOutput struct {
	SchemaName  string
	ModulePath  string
	TypesModule string
	ORMModule   string
	IsPublic    bool
	Namespace   string
	Naming      naming.Naming
}

// Options configures API generation.
type Options struct {
	// SchemaName is the service name (e.g. "fixture-api").
	SchemaName string

	// ModulePath is the Go module path for the generated API module.
	ModulePath string

	// TypesModule is the Go module path of the schema's generated types.
	TypesModule string

	// ModuleDependencies lists sibling type module paths the types module
	// requires (one per declared service dependency with Go types).
	ModuleDependencies []string

	// Dependencies contains loaded dependency schemas. OpenAPI generation uses
	// these to materialize components for imported enums referenced by local
	// input/output types.
	Dependencies map[string]*ir.Schema

	// IsPublic marks a public-facing API: auth middleware, the provider's
	// request-scope resolution, and the upstream ORM wiring are generated.
	IsPublic bool

	// UpstreamSchema is the DB schema backing authentication (the authDb
	// config value, or the single DB-kind dependency). Empty for non-public
	// APIs.
	UpstreamSchema string

	// UpstreamIR is the loaded IR of the upstream schema, which the auth
	// provider analyzes: the user model it declares (D50) and any store of
	// the provider's own. Required when UpstreamSchema is set. A non-public
	// API sets it alone, to its authDb's, when that declares the user
	// model.
	UpstreamIR *ir.Schema

	// ORMModule is the upstream ORM module path. Derived from
	// UpstreamSchema when empty.
	ORMModule string

	// Naming supplies the Go module root and the runtime module paths.
	// Empty fields fall back to naming.Default().
	Naming naming.Naming

	// Provider is the auth provider the output is generated with. Required;
	// the registry's SelectedAuthProvider resolves it from
	// Naming.AuthProvider.
	Provider AuthProvider

	// Clock stamps generated file headers.
	Clock codegen.Clock

	// Subscriptions carries outputs.api.subscriptions (#927), nil when unset.
	Subscriptions *SubscriptionsConfig

	// OpenAPIHooks edit the OpenAPI document before it is written, in
	// order. The registry's OpenAPIHooks supplies them.
	OpenAPIHooks []OpenAPIHook

	// ToolHooks edit the tool vendor keys and the resolved @mcp records,
	// in order, before the SDK generators read them. The registry's
	// ToolHooks supplies them.
	ToolHooks []ToolHook

	// ToolInvocation is the invocation policy a visible tool's @mcp record
	// is resolved against: a record without one gets its default, and one
	// under another key or with another value fails the build. The zero
	// value is DefaultToolInvocationPolicy; the registry's
	// ToolInvocationPolicy supplies it.
	ToolInvocation ToolInvocationPolicy

	// RawBodyChecks looks up the raw-body check of each scalar an input
	// type's fields use; nil means none. The registry's RawBodyChecks
	// supplies it from the registered scalar catalog.
	RawBodyChecks RawBodyChecks

	// InputDecodeAnswers are the extensions' answers to a body an input
	// type's decoder refuses, by input type name; the registry's
	// InputDecodeAnswers supplies them.
	InputDecodeAnswers map[string]InputDecodeAnswer

	// RateLimitKeys are the principal @rateLimit keys extensions name
	// (D131), beside the core's "ip" and "principal". The registry's
	// RateLimitKeys supplies them.
	RateLimitKeys []RateLimitKey

	// IdempotencyTable names the table of the API's database that keeps
	// idempotency keys (D140), which the build reads from the DB schema's
	// class that implements IdempotencyKeys. An API with an @idempotent
	// operation needs it.
	IdempotencyTable *ir.IdempotencyTable

	// TableDerivers are the API's derivers that fill tables that implement
	// Derived (D146), which the generator package reads from the
	// database's IR.
	TableDerivers []DeriverInfo

	// WritePermissions are the permissions the core checks on the writes
	// of an operation that is not a behavior's (D104): the permission of
	// each Constants and StateRules use of a table the operation updates a
	// row of through a @source view of it, which the permission catalog
	// lists under the operation beside the route's own. The generator
	// package sets it to behaviorops.WritePermissions over the API and its
	// dependencies, which apigen cannot call itself (behaviorops imports the
	// registry, which imports apigen); nil lists none.
	WritePermissions func(op *ir.FieldDef) []string

	// ConformanceTrace arms the router's runtime conformance seams (#928):
	// middleware, per-route markers/guards, and SUPERSCHEMATIC_CONFORMANCE_TRACE.
	ConformanceTrace bool
}

// Generate extracts REST endpoints from the schema's operation sets and
// assembles the API output. Returns (nil, nil) when the schema declares no
// operations.
func Generate(schema *ir.Schema, opts Options) (*APIOutput, error) {
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}

	if len(schema.OperationSets) == 0 {
		return nil, nil
	}
	if opts.Provider == nil {
		return nil, fmt.Errorf("apigen: Options.Provider is required")
	}
	opts.Naming = opts.Naming.OrDefault()
	opts.ToolInvocation = opts.ToolInvocation.OrDefault()
	if err := opts.ToolInvocation.Validate(); err != nil {
		return nil, fmt.Errorf("apigen: %w", err)
	}

	ormModule := opts.ORMModule
	if ormModule == "" && opts.UpstreamSchema != "" {
		ormModule = opts.Naming.GoORMModule(opts.UpstreamSchema)
	}
	upstreamTypesModule := ""
	if opts.UpstreamSchema != "" {
		upstreamTypesModule = opts.Naming.GoTypesModule(opts.UpstreamSchema)
	}

	output := &APIOutput{
		SchemaName:           opts.SchemaName,
		ModulePath:           opts.ModulePath,
		TypesModule:          opts.TypesModule,
		SubscriptionSettings: SubscriptionSettings{Subscriptions: opts.Subscriptions},
		ModuleDependencies:   append([]string{}, opts.ModuleDependencies...),
		ORMModule:            ormModule,
		IsPublic:             opts.IsPublic,
		UpstreamSchema:       opts.UpstreamSchema,
		UpstreamTypesModule:  upstreamTypesModule,
		Naming:               opts.Naming,
		Provider:             opts.Provider,
		ToolInvocation:       opts.ToolInvocation,
		RateLimitKeys:        opts.RateLimitKeys,
		IdempotencyTable:     opts.IdempotencyTable,
		Endpoints:            []EndpointInfo{},
		Timestamp:            opts.Clock.RFC3339(),
		SystemUserUUID:       "00000000-0000-4000-8000-000000000000",
		UUIDTypeExpr:         resolveUUIDTypeExpr(schema),
		TableDerivers:        opts.TableDerivers,
		ConformanceTrace:     opts.ConformanceTrace,
	}

	if opts.UpstreamSchema != "" && opts.UpstreamIR == nil {
		return nil, fmt.Errorf("apigen: upstream schema %s declared but no upstream IR provided", opts.UpstreamSchema)
	}
	output.Jobs = jobsOf(schema)
	output.Workers = workersOf(schema, opts.Dependencies)
	output.Apps = appsOf(schema)
	output.Registration = IdentityRegistration(schema)
	output.RoleReview = IdentityRoleReview(schema)
	output.EmailConfirmation = IdentityEmailConfirmation(schema)
	output.NoPasswords = schema.NoPasswords()
	output.IndirectModules = goutil.UniqueModules([]string{output.TypesModule}, []string{upstreamTypesModule})
	output.UpstreamVersionGraph = declaresVersionGraph(opts.UpstreamIR)
	if opts.IsPublic && opts.UpstreamSchema != "" {
		// The upstream auth schema is the API's database (resolveUpstreamAuth
		// reads authDb, or the one DB-kind dependency, as Deps does).
		output.Deps = DepsInfo{Database: opts.UpstreamSchema, ORMModule: ormModule, VersionGraph: output.UpstreamVersionGraph, Rules: DeclaresTableBehaviors(opts.UpstreamIR)}
	}
	auth, err := opts.Provider.Analyze(schema, opts.UpstreamIR)
	if err != nil {
		return nil, fmt.Errorf("apigen: auth provider %s: %w", opts.Provider.Name(), err)
	}
	if err := checkExternalUsers(schema, opts, auth); err != nil {
		return nil, err
	}
	output.Auth = auth

	types := newTypeMapper(schema, opts.Dependencies, codegen.GoOptionalShapes{KeepZero: opts.Naming.Go.KeepsOptionalZero()})
	output.TypeFields = types.allTypeFields()
	output.TypeUnions = types.allTypeUnions()
	output.TypeEnums = types.allTypeEnums()

	output.MCPEvents = extractMCPEvents(schema)

	for _, set := range schema.OperationSets {
		if set.IsMCPEvents() {
			continue
		}
		namespace := codegen.OperationNamespace(set.Name)
		defaultMethod := defaultMethodForSet(set.Name)

		for _, op := range set.Operations {
			endpoint, err := operationToEndpoint(op, namespace, defaultMethod, set, types, schema, opts.Provider, opts.ToolInvocation)
			if err != nil {
				return nil, err
			}
			endpoint.RawBodyChecks = rawBodyCheckCalls(endpoint.InputTypeFields, opts.RawBodyChecks)
			if answer, ok := opts.InputDecodeAnswers[endpoint.InputType]; ok && endpoint.InputType != "" {
				endpoint.DecodeAnswer = &answer
			}
			output.Endpoints = append(output.Endpoints, *endpoint)
		}
		if set.IsImporter() {
			importer, err := importerRowsOf(set, func(op *ir.FieldDef) (*EndpointInfo, error) {
				endpoint, err := operationToEndpoint(op, namespace, defaultMethod, set, types, schema, opts.Provider, opts.ToolInvocation)
				if err == nil {
					endpoint.RawBodyChecks = rawBodyCheckCalls(endpoint.InputTypeFields, opts.RawBodyChecks)
				}
				return endpoint, err
			})
			if err != nil {
				return nil, err
			}
			output.ImporterRows = append(output.ImporterRows, *importer)
		}
	}

	if len(output.Endpoints) == 0 && len(output.MCPEvents) == 0 {
		return nil, nil
	}
	// The behavior operations run through the ORM of the API's database
	// (D103), which Deps holds; the dispatch layer sets Deps again with
	// SetDeps, from the database it loads.
	if db := behaviorDatabase(output.Endpoints); db != "" && output.Deps.Database == "" {
		output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), Rules: true}
	}
	// Keep the schema, its dependencies, and the type mapper whenever
	// dependencies are present so both @tableOperation handlers (D106) and
	// whole-filter copy helpers for hand-written lists (D112) can inspect
	// @source views and their database tables.
	if len(opts.Dependencies) > 0 {
		output.tables = &tableSource{schema: schema, dependencies: opts.Dependencies, types: types}
	}
	// The table operations are served from the tables of the API's
	// database through its ORM (D106), which Deps holds too.
	if db := tableDatabase(output.Endpoints); db != "" {
		if output.Deps.Database == "" {
			output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), Rules: DeclaresTableBehaviors(opts.Dependencies[db])}
		}
		output.setTableDeps()
	}
	// The graph operations run through the facade of each graph in the ORM
	// of the API's database (D138), which Deps holds too.
	if db := graphDatabase(output.Endpoints); db != "" {
		output.graphOwner, output.graphSchemas = schema, opts.Dependencies
		if output.Deps.Database == "" {
			output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), VersionGraph: true, Rules: DeclaresTableBehaviors(opts.Dependencies[db])}
		}
		output.setTableDeps()
	}
	// A table's references and files run through References() and
	// Attachments() of the ORM of the API's database (#723), which Deps
	// holds too.
	if db := rowFeatureDatabase(output.Endpoints); db != "" {
		if output.Deps.Database == "" {
			output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), Rules: DeclaresTableBehaviors(opts.Dependencies[db])}
		}
		output.setTableDeps()
	}
	// The active grants are read through ActiveGrants of the ORM of the
	// API's database (#735), which Deps holds too.
	if db := accessGrantsDatabase(output.Endpoints); db != "" {
		if output.Deps.Database == "" {
			output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), Rules: DeclaresTableBehaviors(opts.Dependencies[db])}
		}
		output.setTableDeps()
	}
	// The links and invitations of a table are made through Sharing() of the
	// ORM of the API's database (#1360), which Deps holds too.
	if db := shareDatabase(output.Endpoints); db != "" {
		if output.Deps.Database == "" {
			output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), Rules: DeclaresTableBehaviors(opts.Dependencies[db])}
		}
		output.setTableDeps()
	}
	// The triage operations run through the inbound path of the API's
	// database (#746), which Deps.Wiring holds.
	if db := triageDatabase(output.Endpoints); db != "" {
		if output.Deps.Database == "" {
			output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), Rules: DeclaresTableBehaviors(opts.Dependencies[db])}
		}
		if output.Deps.Wiring == nil {
			output.Deps.Wiring = WiringOf(opts.Dependencies[db], false)
		}
		output.setTableDeps()
	}

	// The moderation operations run through a service over the tables of the
	// API's database (#931), which Deps holds too.
	if operations := moderationOperations(output.Endpoints); len(operations) > 0 {
		db := operations[0].Database
		if output.Deps.Database == "" {
			output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), Rules: DeclaresTableBehaviors(opts.Dependencies[db])}
		}
		moderation, err := sqlutil.ModerationOf(opts.Dependencies[db], operations)
		if err != nil {
			return nil, fmt.Errorf("apigen: %s: %w", schema.Name, err)
		}
		output.Moderation = moderation
	}

	// The erasure operations run through a service over them too (#926).
	if operations := erasureOperations(output.Endpoints); len(operations) > 0 {
		db := operations[0].Database
		if output.Deps.Database == "" {
			output.Deps = DepsInfo{Database: db, ORMModule: opts.Naming.GoORMModule(db), Rules: DeclaresTableBehaviors(opts.Dependencies[db])}
		}
		erasure, err := sqlutil.ErasureOf(opts.Dependencies[db], operations)
		if err != nil {
			return nil, fmt.Errorf("apigen: %s: %w", schema.Name, err)
		}
		output.Erasure = erasure
	}

	output.populateTenancy(schema, opts)

	// A row that breaks a @check of the API's database is answered by
	// errors.go, whichever operation wrote it.
	if database := output.Deps.Database; database != "" {
		tables := opts.Dependencies[database]
		if tables == nil && database == opts.UpstreamSchema {
			tables = opts.UpstreamIR
		}
		output.Deps.Checks = DeclaresChecks(tables)
		var err error
		if output.Deps.MergesPart, err = DeclaresMergeParts(tables, opts.Dependencies); err != nil {
			return nil, err
		}
	}

	if err := output.summarizeEndpoints(); err != nil {
		return nil, err
	}

	sort.Slice(output.Endpoints, func(i, j int) bool {
		if output.Endpoints[i].Path != output.Endpoints[j].Path {
			return output.Endpoints[i].Path < output.Endpoints[j].Path
		}
		return output.Endpoints[i].Method < output.Endpoints[j].Method
	})

	if err := validateRouteCollisions(output.Endpoints); err != nil {
		return nil, err
	}
	if err := validateHandlerNameCollisions(output.Endpoints); err != nil {
		return nil, err
	}
	if output.RawBodyCheckImports, err = rawBodyCheckImports(output.Endpoints); err != nil {
		return nil, err
	}
	keys, err := applyToolHooks(schema, output.Endpoints, ToolKeysForNaming(opts.Naming), opts.ToolHooks)
	if err != nil {
		return nil, err
	}
	output.ToolKeys = keys
	output.toolHooks, output.toolSchema = opts.ToolHooks, schema
	if err := validateMCPInvocations(output.Endpoints, opts.ToolInvocation); err != nil {
		return nil, err
	}
	if err := validateMCPCollisions(output.Endpoints); err != nil {
		return nil, err
	}

	rawSpec, escapedSpec, err := generateOpenAPISpec(output, schema, opts.Dependencies, opts.OpenAPIHooks)
	if err != nil {
		return nil, fmt.Errorf("apigen: openapi spec: %w", err)
	}
	output.OpenAPISpecRaw = rawSpec
	output.OpenAPISpec = escapedSpec
	output.Scalars = scalarJSONSchemaInfoOf(schema, opts.Dependencies)
	if output.PermissionCatalogJSON, err = permissionCatalog(output, schema, opts.Dependencies, opts.WritePermissions); err != nil {
		return nil, err
	}

	return output, nil
}

// permissionCatalog is the API's permissions.json, from every endpoint, the
// user model's included, a behavior operation's with the permissions its
// behavior's config names, which the core checks (D103), any other with
// the permissions writes says the core checks on its writes (D104), and one
// that may change whom a row is shared with, its table's sharePermission
// (#1324); or "" when none names a permission.
func permissionCatalog(output *APIOutput, schema *ir.Schema, dependencies map[string]*ir.Schema, writes func(op *ir.FieldDef) []string) (string, error) {
	operations := make([]permcatalog.Operation, len(output.Endpoints))
	for i, endpoint := range output.Endpoints {
		permissions := endpoint.catalogPermissions()
		if writes != nil && endpoint.Operation != nil && endpoint.BehaviorOperation() == nil {
			for _, p := range writes(endpoint.Operation) {
				if !slices.Contains(permissions, p) {
					// A copy, so the endpoint's own requirements stay the
					// route's.
					permissions = append(slices.Clip(permissions), p)
				}
			}
		}
		if p := sharePermission(endpoint, schema, dependencies); p != "" && !slices.Contains(permissions, p) {
			permissions = append(slices.Clip(permissions), p)
		}
		operations[i] = permcatalog.Operation{
			ID:          endpoint.HandlerName,
			Permissions: permissions,
			Identity:    endpoint.IdentityOperation != "",
		}
	}
	catalog, ok := permcatalog.Build(output.SchemaName, schema.AuthDB, operations)
	if !ok {
		return "", nil
	}
	data, err := catalog.JSON()
	if err != nil {
		return "", fmt.Errorf("apigen: %w", err)
	}
	return string(data), nil
}

// summarizeEndpoints sets what output holds about its endpoints as a
// whole: the flags the templates gate on, the webhook providers and the
// namespaces. Generate calls it on every endpoint, and ImplementedOutput
// again on the ones a server implements.
func (o *APIOutput) summarizeEndpoints() error {
	o.HasAuth, o.RoutesNeedTime, o.HasFileUpload, o.HasEncryptedEndpoints = false, false, false, false
	o.HasPermissionEndpoints, o.HasFilteredEndpoints, o.HasWebhookHMACEndpoints = false, false, false
	o.HasServiceCallers, o.NeedsTypesImport = false, false
	o.RequiredWebhookProviders, o.Namespaces = nil, nil
	if err := o.summarizeRateLimits(); err != nil {
		return err
	}
	if err := o.checkIdempotency(); err != nil {
		return err
	}
	for _, endpoint := range o.Endpoints {
		o.summarizeRoute(endpoint)
		if endpoint.HasFileUpload {
			o.HasFileUpload = true
		}
		if endpoint.Encrypted {
			o.HasEncryptedEndpoints = true
		}
		if endpoint.Filter != nil {
			if endpoint.Method != "GET" || !endpoint.OutputIsArray {
				return fmt.Errorf("apigen: operation %s: a filter is an argument of a GET whose result is a list (D106)", endpoint.Filter.Operation)
			}
			o.HasFilteredEndpoints = true
		}
		if endpoint.WebhookHMACProvider != "" {
			o.HasWebhookHMACEndpoints = true
		}
		if endpoint.NeedsTypesImport {
			o.NeedsTypesImport = true
		}
	}
	if o.HasWebhookHMACEndpoints {
		// The WebhookVerifiers map is keyed by the directive provider string.
		o.NeedsTypesImport = true
	}

	webhookProvSet := make(map[string]struct{})
	for _, endpoint := range o.Endpoints {
		if endpoint.WebhookHMACProvider != "" {
			webhookProvSet[endpoint.WebhookHMACProvider] = struct{}{}
		}
	}
	for p := range webhookProvSet {
		o.RequiredWebhookProviders = append(o.RequiredWebhookProviders, p)
	}
	sort.Strings(o.RequiredWebhookProviders)

	namespaceSet := make(map[string]bool)
	for _, endpoint := range o.Endpoints {
		namespaceSet[endpoint.Namespace] = true
	}
	for ns := range namespaceSet {
		o.Namespaces = append(o.Namespaces, ns)
	}
	sort.Strings(o.Namespaces)
	return nil
}

// summarizeRoute sets the flags the router reads of a route RegisterRoutes
// mounts: whether it needs a caller or a permission, whether its
// middlewares call time, and whether it has a service clause.
// summarizeEndpoints calls it on every endpoint, and ImplementedOutput on
// the identity runtime's and the behavior operations' too, since the router
// mounts them.
func (o *APIOutput) summarizeRoute(endpoint EndpointInfo) {
	if endpoint.RequiresAuth {
		o.HasAuth = true
	}
	if endpoint.RateLimit != nil || endpoint.Timeout != nil || endpoint.RouteKeeps() {
		o.RoutesNeedTime = true
	}
	if len(endpoint.RequiredPerms) > 0 {
		o.HasPermissionEndpoints = true
	}
	if endpoint.ServiceCallers != nil {
		o.HasServiceCallers = true
	}
}

// RateLimitOperation names the operation in the shared rate limit's keys
// (D75): its namespace and its name, `product.getProduct`, as every
// language's server names it.
func (e EndpointInfo) RateLimitOperation() string {
	return e.Namespace + "." + e.Name
}

const (
	// defaultClientTimeout is how many seconds a generated client waits for
	// an attempt when neither the call, nor its settings, nor the operation
	// says it.
	defaultClientTimeout = 30
	// clientTimeoutMargin is how many seconds a client waits beyond the
	// operation's @timeout. The server answers when that is over, and its
	// answer has to arrive.
	clientTimeoutMargin = 5
)

// ClientTimeout is how many seconds a generated client waits for an attempt
// of the operation when neither the call nor the client's settings say it:
// its @timeout and five more. It is 0 for an operation without a @timeout,
// and for one that the clients' default of 30 seconds covers.
func (e EndpointInfo) ClientTimeout() int {
	if e.Timeout == nil || *e.Timeout+clientTimeoutMargin <= defaultClientTimeout {
		return 0
	}
	return *e.Timeout + clientTimeoutMargin
}

// defaultMethodForSet returns the HTTP method for operations that omit an
// explicit method. Mutation- and action-style sets default to POST.
func defaultMethodForSet(setName string) string {
	if strings.HasSuffix(setName, "Mutations") || strings.HasSuffix(setName, "Actions") {
		return "POST"
	}
	return "GET"
}

// implementationName is an operation's implementation name, its namespace
// and its name in PascalCase ("CatalogListItems").
func implementationName(namespace, operation string) string {
	return codegen.ToPascalCase(namespace) + codegen.ToPascalCase(operation)
}

// handlerName is an operation's handler name, its OpenAPI operationId
// ("CatalogListItemsHandler").
func handlerName(namespace, operation string) string {
	return implementationName(namespace, operation) + "Handler"
}

// operationToEndpoint converts an operation FieldDef into an endpoint.
func operationToEndpoint(op *ir.FieldDef, namespace, defaultMethod string, set *ir.OperationSet, types *typeMapper, schema *ir.Schema, provider AuthProvider, invocation ToolInvocationPolicy) (*EndpointInfo, error) {
	if err := ir.ValidateOperationDocs(op.Docs); err != nil {
		return nil, fmt.Errorf("apigen: operation %s.%s has invalid docs: %w", namespace, op.Name, err)
	}
	// The decorator refuses a :name segment where it is read (D100); the
	// data forms carry the path as it is.
	if err := ir.ValidateRestPath(op.RestPath); err != nil {
		return nil, fmt.Errorf("apigen: operation %s.%s: %w", namespace, op.Name, err)
	}
	mcp, err := resolveOperationMCP(op, namespace, invocation)
	if err != nil {
		return nil, err
	}
	method := strings.ToUpper(op.HTTPMethod)
	if method == "" {
		method = defaultMethod
	}

	shortImplName := codegen.ToPascalCase(op.Name)
	implName := implementationName(namespace, op.Name)

	embeddedParams := extractEmbeddedParams(op.RestPath)

	var pathParams, queryParams, scalarArgs []Param
	var inputType string
	hasInput := false
	inputRequired := false

	for _, arg := range op.Arguments {
		param, err := types.mapArgument(arg)
		if err != nil {
			return nil, fmt.Errorf("apigen: operation %s.%s argument %s: %w", namespace, op.Name, arg.Name, err)
		}
		if arg.Sort != nil {
			// The loader refuses any other sort (D60, amended); a generator
			// holds IR built without it to the same.
			if !arg.IsQuery || arg.Required || ir.SortArgument(op) != arg {
				return nil, fmt.Errorf("apigen: operation %s.%s argument %s: a sort argument is the one optional query parameter of a GET list operation", namespace, op.Name, arg.Name)
			}
			var defaultSort string
			if op.Page != nil {
				if op.Page.DefaultSort == "" || !ir.ValidSortExpression(op.Page.DefaultSort, arg.Sort) {
					return nil, fmt.Errorf("apigen: operation %s.%s argument %s: a @paginated operation's defaultSort must be a valid sort expression of its SortBy fields", namespace, op.Name, arg.Name)
				}
				defaultSort = op.Page.DefaultSort
			} else {
				if method != "GET" || !op.TypeRef.IsArray {
					return nil, fmt.Errorf("apigen: operation %s.%s argument %s: a sort argument is the one optional query parameter of a GET list operation", namespace, op.Name, arg.Name)
				}
				if arg.Default != nil {
					text := *arg.Default
					if !ir.ValidSortExpression(text, arg.Sort) {
						return nil, fmt.Errorf("apigen: operation %s.%s argument %s: default sort %q must be a valid sort expression of its SortBy fields", namespace, op.Name, arg.Name, text)
					}
					defaultSort = text
				}
			}
			param.Sort = &SortParam{
				Fields:  arg.Sort,
				Values:  ir.SortValues(arg.Sort),
				Default: defaultSort,
				Unpaged: op.Page == nil,
			}
		}

		// A @query argument whose name is also embedded in the rest path is a
		// contradiction: the path placeholder would never be substituted and the
		// handler would look for the value in the query string instead.
		if arg.IsQuery && op.RestPath != "" && embeddedParams[arg.Name] {
			return nil, fmt.Errorf(
				"apigen: operation %s.%s argument %s is declared @query but is also embedded in rest path %q; "+
					"drop the QueryParam<> wrapper so it is treated as a path parameter",
				namespace, op.Name, arg.Name, op.RestPath,
			)
		}

		switch {
		case arg.IsQuery:
			param.QueryParameter = true
			queryParams = append(queryParams, param)
		case op.RestPath != "" && embeddedParams[arg.Name]:
			pathParams = append(pathParams, param)
		case op.RestPath == "" && types.isPathParamType(arg.TypeRef):
			pathParams = append(pathParams, param)
		case types.isInputType(arg.TypeRef):
			if hasInput {
				return nil, fmt.Errorf("apigen: operation %s.%s declares multiple input-type arguments", namespace, op.Name)
			}
			inputType = arg.TypeRef.Name
			hasInput = true
			inputRequired = arg.Required
		default:
			scalarArgs = append(scalarArgs, param)
		}
	}

	if err := checkArraysOfArraysInBody(namespace, op.Name, method, pathParams, queryParams, scalarArgs); err != nil {
		return nil, err
	}
	if err := checkMapsInBody(namespace, op.Name, method, pathParams, queryParams, scalarArgs); err != nil {
		return nil, err
	}
	if err := checkEncryptedArguments(namespace, op, method, pathParams, queryParams); err != nil {
		return nil, err
	}
	if err := checkEncryptedMethod(namespace, set, op, method); err != nil {
		return nil, err
	}

	if hasInput && len(scalarArgs) > 0 {
		names := make([]string, len(scalarArgs))
		for i, a := range scalarArgs {
			names[i] = a.Name
		}
		return nil, fmt.Errorf("apigen: operation %s.%s mixes input type %s with undecorated scalar args (%s); decorate them with @query or fold them into the input type", namespace, op.Name, inputType, strings.Join(names, ", "))
	}

	path := buildPath(op, namespace, pathParams, embeddedParams)

	var inputTypeFields []Param
	var fileUploadFields []FileUploadField
	var inputDefaults []string
	inputFillsDefaults := false
	if inputType != "" {
		inputTypeFields = types.inputTypeFields(inputType)
		inputDefaults, inputFillsDefaults = types.inputDefaults(inputType)
		fileUploadFields, err = types.extractFileUploadFields(inputType)
		if err != nil {
			return nil, fmt.Errorf("apigen: operation %s.%s: %w", namespace, op.Name, err)
		}
		if err := checkEncryptedUpload(namespace, set, op, fileUploadFields); err != nil {
			return nil, err
		}
	}

	inputAllowsUnknownFields := false
	inputClosed, inputStrictJSON := false, false
	var inputChecks []string
	behaviorPreconditions := false
	var inputShape *codegen.InputShape
	if inputType != "" {
		if typeDef, ok := types.findTypeDef(inputType); ok {
			inputAllowsUnknownFields = InputAllowsUnknownFields(op, typeDef)
			inputClosed = typeDef.StrictJSON || typeDef.DenyUnknownFields
			inputStrictJSON = typeDef.StrictJSON
			for _, check := range typeDef.Checks {
				inputChecks = append(inputChecks, check.Message)
			}
			behaviorPreconditions = carriesBehaviorPreconditions(op, typeDef)
			if op.Webhook && inputAllowsUnknownFields {
				inputShape = codegen.BuildInputShape(inputType, types.schema, types.dependencies)
			}
		}
	}

	requiresAuth := op.Auth || op.RequireOwnership || len(op.Permissions) > 0

	rateLimit, rateLimitKey, bodyLimit, timeout := resolveMiddleware(set.Middleware, op.Middleware)

	outputGoType := types.qualifiedGoType(op.TypeRef.Name)
	outputScalar, _ := types.findScalarDef(op.TypeRef.Name)

	webhookHMACTypesExpr := ""
	if op.HMACVerifiedProvider != "" {
		webhookHMACTypesExpr = fmt.Sprintf("%q", op.HMACVerifiedProvider)
	}

	title := ""
	if op.Docs != nil {
		title = op.Docs.Title
	}

	filter, err := types.filterInfo(set, op)
	if err != nil {
		return nil, fmt.Errorf("apigen: operation %w", err)
	}

	endpoint := &EndpointInfo{
		Name:                         op.Name,
		Title:                        title,
		Path:                         path,
		RoutePath:                    strings.TrimPrefix(path, "/api"),
		Method:                       method,
		HandlerName:                  handlerName(namespace, op.Name),
		ImplName:                     implName,
		ShortImplName:                shortImplName,
		Namespace:                    namespace,
		InputType:                    inputType,
		InputTypeFields:              inputTypeFields,
		InputChecks:                  inputChecks,
		HasInput:                     hasInput,
		InputRequired:                inputRequired,
		InputDefaults:                inputDefaults,
		InputFillsDefaults:           inputFillsDefaults,
		InputAllowsUnknownFields:     inputAllowsUnknownFields,
		InputShape:                   inputShape,
		InputClosed:                  inputClosed,
		InputStrictJSON:              inputStrictJSON,
		OutputType:                   op.TypeRef.Name,
		OutputGoType:                 outputGoType,
		OutputIsArray:                op.TypeRef.IsArray,
		OutputIsArrayOfArrays:        op.TypeRef.IsArrayOfArrays,
		OutputIsMap:                  op.TypeRef.IsMap,
		OutputNullable:               op.TypeRef.Name != "" && !op.Required,
		OutputScalar:                 outputScalar,
		OutputAnyJSON:                outputScalar.IsAnyJSON(),
		OutputStructuredJSON:         outputScalar.StructuredJSONType(),
		PathParams:                   pathParams,
		QueryParams:                  queryParams,
		ScalarArgs:                   scalarArgs,
		Description:                  codegen.DocText(op.Description, op.Comment),
		Operation:                    op,
		BehaviorPreconditions:        behaviorPreconditions,
		Docs:                         op.Docs,
		MCP:                          mcp,
		RequiresAuth:                 requiresAuth,
		RequiredPerms:                op.Permissions,
		RequireOwnership:             op.RequireOwnership,
		PublicRoute:                  op.Public,
		PublicAllowTenantGlobalDB:    op.PublicAllowTenantGlobalDB || set.PublicAllowTenantGlobalDB,
		ServiceCallers:               ir.EffectiveServiceCallers(set, op),
		HasFileUpload:                len(fileUploadFields) > 0,
		FileUploadFields:             fileUploadFields,
		FileDownload:                 op.FileDownload,
		BinaryStream:                 op.HTTPBinaryStream,
		RateLimit:                    rateLimit,
		RateLimitKey:                 rateLimitKey,
		BodyLimit:                    bodyLimit,
		Timeout:                      timeout,
		Idempotent:                   op.Idempotent,
		Subscribable:                 op.Subscribable,
		Encrypted:                    operationEncrypted(set, op),
		Filter:                       filter,
		Page:                         pageInfo(set, op),
		Sort:                         sortInfo(op),
		ManualRouteRegistration:      op.ManualRouteRegistration,
		IdentityOperation:            op.IdentityOperation,
		IsWebhook:                    op.Webhook,
		WebhookHMACProvider:          op.HMACVerifiedProvider,
		WebhookHMACProviderTypesExpr: webhookHMACTypesExpr,
	}
	// A list in the query string, a @query parameter or an argument of a
	// GET operation, is decoded by bodyargs.QueryList.
	var queryLists []Param
	for _, param := range queryParams {
		if param.IsArray {
			queryLists = append(queryLists, param)
		}
	}
	if endpoint.ArgumentsInBody() {
		endpoint.BodyArgs = types.bodyArgs(scalarArgs)
	} else {
		for _, arg := range scalarArgs {
			if arg.IsArray {
				queryLists = append(queryLists, arg)
			}
		}
	}
	endpoint.QueryListArgs = types.bodyArgs(queryLists)
	endpoint.NeedsTypesImport = endpointNeedsTypesImport(endpoint)
	if err := provider.Endpoint(op, set, endpoint); err != nil {
		return nil, fmt.Errorf("apigen: operation %s.%s: auth provider %s: %w", namespace, op.Name, provider.Name(), err)
	}

	return endpoint, nil
}

// InputAllowsUnknownFields reports whether the servers decode op's input,
// of type input, accepting and dropping a top-level key the type does not
// declare (D87): a type that is @allowUnknownFields does so wherever it is
// decoded, and a @webhook's input does so unless its type is @strictJSON or
// @denyUnknownFields, since a provider adds keys to its payloads over time.
func InputAllowsUnknownFields(op *ir.FieldDef, input *ir.TypeDef) bool {
	if input == nil {
		return false
	}
	if input.AllowUnknownFields {
		return true
	}
	return op != nil && op.Webhook && !input.StrictJSON && !input.DenyUnknownFields
}

// buildPath assembles the full route path. An explicit @rest path wins;
// otherwise the path is /api/<namespace>/<kebab-name> plus path-param
// suffixes not already embedded in the segment.
func buildPath(op *ir.FieldDef, namespace string, pathParams []Param, embeddedParams map[string]bool) string {
	parts := []string{"api"}

	if op.RestPath != "" {
		parts = append(parts, strings.Trim(op.RestPath, "/"))
		return "/" + strings.Join(parts, "/")
	}

	if namespace != "" && namespace != "root" {
		parts = append(parts, namespace)
	}
	parts = append(parts, codegen.ToKebabCase(op.Name))
	for _, param := range pathParams {
		if !embeddedParams[param.Name] {
			parts = append(parts, "{"+param.Name+"}")
		}
	}
	return "/" + strings.Join(parts, "/")
}

// resolveMiddleware merges set-level middleware defaults with field-level
// overrides. The rate limit's key travels with it: an operation's own
// @rateLimit replaces the set's, key and all (D131).
func resolveMiddleware(setMW, fieldMW *ir.MiddlewareConfig) (rateLimit *int, rateLimitKey string, bodyLimit, timeout *int) {
	if setMW != nil {
		rateLimit = setMW.RateLimit
		rateLimitKey = setMW.RateLimitKey
		bodyLimit = setMW.BodyLimit
		timeout = setMW.Timeout
	}
	if fieldMW != nil {
		if fieldMW.RateLimit != nil {
			rateLimit = fieldMW.RateLimit
			rateLimitKey = fieldMW.RateLimitKey
		}
		if fieldMW.BodyLimit != nil {
			bodyLimit = fieldMW.BodyLimit
		}
		if fieldMW.Timeout != nil {
			timeout = fieldMW.Timeout
		}
	}
	return rateLimit, rateLimitKey, bodyLimit, timeout
}

// extractEmbeddedParams returns the set of parameter names embedded in a
// @rest path template (e.g. "orders/{id}" -> {"id"}).
func extractEmbeddedParams(restPath string) map[string]bool {
	params := make(map[string]bool)
	for i := 0; i < len(restPath); i++ {
		if restPath[i] != '{' {
			continue
		}
		end := strings.IndexByte(restPath[i:], '}')
		if end < 0 {
			break
		}
		name := restPath[i+1 : i+end]
		if name != "" {
			params[name] = true
		}
		i += end
	}
	return params
}

// endpointNeedsTypesImport reports whether the endpoint scaffold references
// the generated types module.
func endpointNeedsTypesImport(endpoint *EndpointInfo) bool {
	if endpoint.HasInput {
		return true
	}
	if strings.HasPrefix(endpoint.OutputGoType, "types.") {
		return true
	}
	for _, param := range endpoint.PathParams {
		if strings.HasPrefix(param.GoType, "types.") {
			return true
		}
	}
	for _, param := range endpoint.QueryParams {
		if strings.HasPrefix(param.GoType, "types.") {
			return true
		}
	}
	for _, arg := range endpoint.ScalarArgs {
		if strings.HasPrefix(arg.GoType, "types.") {
			return true
		}
	}
	// The filter's type names each field's (D106).
	if endpoint.Filter != nil {
		for _, field := range endpoint.Filter.Fields {
			if strings.HasPrefix(field.Value.GoType, "types.") {
				return true
			}
		}
	}
	return false
}

// declaresVersionGraph reports whether schema (nil for none) declares a
// @versionGraph root.
// DeclaresVersionGraph reports whether a schema declares a version graph,
// which its Go ORM imports the version-graph core's binding for.
func DeclaresVersionGraph(schema *ir.Schema) bool { return declaresVersionGraph(schema) }

func declaresVersionGraph(schema *ir.Schema) bool {
	if schema == nil {
		return false
	}
	for _, td := range schema.Types {
		if td.VersionGraph != nil {
			return true
		}
	}
	return false
}

// resolveUUIDTypeExpr finds the schema's UUID-like scalar and returns its
// qualified Go type expression: the least of those whose leaf is UUID, else
// the least of the others, whatever order the scalars are walked in (D94).
func resolveUUIDTypeExpr(schema *ir.Schema) string {
	var exact, fallback string
	for name, scalarDef := range schema.Scalars {
		tokens := codegen.BuildScalarTokens(name)
		traits := codegen.BuildScalarTraits(scalarDef, tokens, "")
		if !traits.IsUUIDLike {
			continue
		}
		expr := "types." + tokens.Symbol
		if strings.EqualFold(tokens.Leaf(), "uuid") {
			if exact == "" || expr < exact {
				exact = expr
			}
			continue
		}
		if fallback == "" || expr < fallback {
			fallback = expr
		}
	}
	if exact != "" {
		return exact
	}
	return fallback
}

// validateRouteCollisions checks that no two endpoints claim the same
// (path, method) pair, a manual one included, which RegisterRoutes mounts
// with its handler from Config.ManualRoutes. Chi silently replaces handlers
// on collision.
func validateRouteCollisions(endpoints []EndpointInfo) error {
	type routeKey struct {
		path   string
		method string
	}

	registered := make(map[routeKey]string)
	for _, ep := range endpoints {
		key := routeKey{path: ep.Path, method: ep.Method}
		if existing, ok := registered[key]; ok && existing != ep.Name {
			return fmt.Errorf("apigen: route collision: %s %s is claimed by both %q and %q", ep.Method, ep.Path, existing, ep.Name)
		}
		registered[key] = ep.Name
	}
	return nil
}

// validateHandlerNameCollisions checks that no two endpoints produce the
// same handler factory name.
func validateHandlerNameCollisions(endpoints []EndpointInfo) error {
	seen := make(map[string]string)
	for _, ep := range endpoints {
		if existing, ok := seen[ep.HandlerName]; ok {
			return fmt.Errorf("apigen: handler name collision: %q is generated for both %s and %s", ep.HandlerName, existing, ep.Path)
		}
		seen[ep.HandlerName] = ep.Path
	}
	return nil
}

// typeMapper resolves schema type names to Go type expressions, parse
// strategies, and classification flags.
type typeMapper struct {
	schema       *ir.Schema
	dependencies map[string]*ir.Schema
	scalars      map[string]scalarEntry
	// shapes is how the Go types hold an optional field
	// (go.optional_zero, D161), which goMemberOf reads.
	shapes codegen.GoOptionalShapes
}

type scalarEntry struct {
	symbol string
	traits codegen.ScalarTraits
}

func newTypeMapper(schema *ir.Schema, dependencies map[string]*ir.Schema, shapes codegen.GoOptionalShapes) *typeMapper {
	scalars := make(map[string]scalarEntry, len(schema.Scalars))
	for name, scalarDef := range schema.Scalars {
		tokens := codegen.BuildScalarTokens(name)
		symbol := strings.TrimSpace(tokens.Symbol)
		if symbol == "" {
			symbol = name
		}
		scalars[name] = scalarEntry{
			symbol: symbol,
			traits: codegen.BuildScalarTraits(scalarDef, tokens, scalarDef.TypeMappings["go"]),
		}
	}
	return &typeMapper{schema: schema, dependencies: dependencies, scalars: scalars, shapes: shapes}
}

// isInputType reports whether an argument of this type is the operation's
// input payload: a single object type. The v2 IR drops the GraphQL
// Object/Input split: any data shape passed as an operation argument is
// that operation's input. A list or a map of objects is not one; it is a
// body argument.
func (m *typeMapper) isInputType(ref ir.TypeRef) bool {
	if ref.IsArray || ref.IsMap {
		return false
	}
	typeDef, ok := m.findTypeDef(ref.Name)
	if !ok {
		return false
	}
	switch typeDef.Role {
	case ir.RoleAPIInput, ir.RoleAPIView, ir.RoleEmbeddedStruct:
		return true
	default:
		return false
	}
}

// findTypeDef finds an object type of the schema or of a dependency, in
// the order a reference's target is found (ir.LookupScopes): the schema's
// own, the dependency an import names it in, then the rest by name.
func (m *typeMapper) findTypeDef(name string) (*ir.TypeDef, bool) {
	for _, scope := range ir.LookupScopes(m.schema, m.dependencies, name) {
		if typeDef, ok := scope.Schema.Types[name]; ok {
			return typeDef, true
		}
	}
	return nil, false
}

// isPathParamType reports whether an argument of this type can appear as a
// URL path parameter when no explicit @rest path positions the arguments.
// A list is never one path segment, whatever its element type.
func (m *typeMapper) isPathParamType(ref ir.TypeRef) bool {
	if ref.IsArray {
		return false
	}
	if entry, ok := m.scalars[ref.Name]; ok {
		return entry.traits.IsPathLike || entry.traits.IsUUIDLike || entry.traits.IsIDLike || entry.traits.IsIntegerLike
	}
	return codegen.LanguagePrimitiveTraits(ref.Name).IsPathLike
}

// mapArgument converts an IR argument into a Param with its Go type and
// parse strategy resolved.
func (m *typeMapper) mapArgument(arg *ir.ArgumentDef) (Param, error) {
	param := Param{
		Name:            arg.Name,
		GoName:          codegen.ToPascalCase(arg.Name),
		Type:            arg.TypeRef.Name,
		Required:        arg.Required,
		IsArray:         arg.TypeRef.IsArray,
		IsArrayOfArrays: arg.TypeRef.IsArrayOfArrays,
		IsMap:           arg.TypeRef.IsMap,
		DefaultValue:    arg.Default,
		ValueRules:      arg.ValueRules,
		Reference:       resolveReference(m.schema, m.dependencies, arg.References),
		Search:          arg.Search,
		Description:     strings.TrimSpace(codegen.DocText(arg.Description, arg.Comment)),
	}
	m.applyGoMapping(&param, arg.TypeRef.Name)
	return param, nil
}

// applyGoMapping resolves the Go type expression and parse flags for a
// schema type name.
func (m *typeMapper) applyGoMapping(param *Param, typeName string) {
	switch typeName {
	case codegen.PrimitiveString:
		param.GoType = "string"
		param.IsString = true
		return
	case codegen.PrimitiveNumber:
		param.GoType = "float64"
		param.IsFloat = true
		return
	case codegen.PrimitiveBoolean:
		param.GoType = "bool"
		param.IsBool = true
		return
	}

	if entry, ok := m.scalars[typeName]; ok {
		param.Scalar = m.schema.Scalars[typeName]
		switch {
		case entry.traits.IsUUIDLike:
			param.GoType = "types." + entry.symbol
			param.IsUUID = true
			param.ParseFunc = "types.Parse" + entry.symbol
		case entry.traits.IsDateTimeLike:
			param.GoType = "types." + entry.symbol
			param.IsDateTime = true
			param.ParseFunc = "types.Parse" + entry.symbol
		case entry.traits.IsIntegerLike:
			param.GoType = "int64"
			param.IsInt = true
		case entry.traits.IsFloatLike && !entry.traits.IsStringLike:
			param.GoType = "float64"
			param.IsFloat = true
		case entry.traits.IsBooleanLike && !entry.traits.IsStringLike:
			param.GoType = "bool"
			param.IsBool = true
		default:
			// String-backed scalar: cast from the raw string and validate
			// via the scalar's Validate/ValidateRequired methods.
			param.GoType = "types." + entry.symbol
		}
		return
	}

	// Enums and any other named definition: string-backed cast.
	param.GoType = goutil.QualifiedType("types", typeName, nil)
}

// qualifiedGoType returns the Go type expression for an output type name.
func (m *typeMapper) qualifiedGoType(typeName string) string {
	return goutil.QualifiedType("types", typeName, m.isScalar)
}

// isScalar reports whether the schema declares a scalar named typeName.
func (m *typeMapper) isScalar(typeName string) bool {
	_, ok := m.scalars[typeName]
	return ok
}

// inputTypeFields extracts the fields of an input type for scaffold docs.
func (m *typeMapper) inputTypeFields(inputTypeName string) []Param {
	typeDef, ok := m.findTypeDef(inputTypeName)
	if !ok {
		return nil
	}
	return m.fieldsFromTypeDef(typeDef)
}

// fieldsFromTypeDef maps a type's fields to Params, with their shape,
// Validate<> bounds, reference and reader-facing description.
func (m *typeMapper) fieldsFromTypeDef(typeDef *ir.TypeDef) []Param {
	var fields []Param
	for _, field := range typeDef.Fields {
		param := Param{
			Name:            field.Name,
			GoName:          codegen.ToPascalCase(field.Name),
			Type:            field.TypeRef.Name,
			Required:        field.Required,
			IsArray:         field.TypeRef.IsArray,
			IsArrayOfArrays: field.TypeRef.IsArrayOfArrays,
			IsMap:           field.TypeRef.IsMap,
			ValueRules:      field.ValueRules,
			Reference:       m.fieldReference(typeDef, field),
			Description:     m.fieldDescription(typeDef, field),
			RichText:        codegen.NewRichTextInfo(field),
		}
		m.applyGoMapping(&param, field.TypeRef.Name)
		fields = append(fields, param)
	}
	return fields
}

// fieldDocText selects a field's reader-facing text: @purpose first, then
// description, then comment.
func fieldDocText(field *ir.FieldDef) string {
	if field == nil {
		return ""
	}
	if purpose := strings.TrimSpace(field.Purpose); purpose != "" {
		return purpose
	}
	return strings.TrimSpace(codegen.DocText(field.Description, field.Comment))
}

// fieldDescription returns field's own doc text, or for a field of a @source
// type without its own doc text, the matching field's (or to-one relation's)
// doc text on the source table.
func (m *typeMapper) fieldDescription(holder *ir.TypeDef, field *ir.FieldDef) string {
	if doc := fieldDocText(field); doc != "" {
		return doc
	}
	if holder == nil || holder.Source == nil || field == nil {
		return ""
	}
	src := m.sourceTypeDef(holder.Source.Target)
	if src == nil {
		return ""
	}
	for _, sf := range src.Fields {
		if sf != nil && sf.Name == field.Name {
			return fieldDocText(sf)
		}
	}
	if rel, ok := ir.RelationKey(src, field); ok {
		return fieldDocText(rel)
	}
	return ""
}

// sourceTypeDef looks up a @source target ("service.Type" or "Type") across
// the schema and its dependencies.
func (m *typeMapper) sourceTypeDef(target string) *ir.TypeDef {
	service, name, ok := strings.Cut(target, ".")
	if !ok {
		return m.schema.Types[target]
	}
	if service == m.schema.Name {
		return m.schema.Types[name]
	}
	if dep := m.dependencies[service]; dep != nil {
		return dep.Types[name]
	}
	return nil
}

// extractFileUploadFields extracts file upload fields from an input type. A
// field is an upload when its scalar carries fileUpload metadata; the
// scalar's name plays no part. A multipart request carries files as flat
// form parts, so a file upload field that is an array of arrays is refused.
func (m *typeMapper) extractFileUploadFields(inputTypeName string) ([]FileUploadField, error) {
	typeDef, ok := m.findTypeDef(inputTypeName)
	if !ok {
		return nil, nil
	}

	var fields []FileUploadField
	for _, field := range typeDef.Fields {
		fu := ir.FileUploadOf(field, m.findScalarDef)
		if fu == nil {
			continue
		}

		if field.TypeRef.IsArrayOfArrays {
			return nil, fmt.Errorf("input field %s.%s: a file upload cannot be an array of arrays", inputTypeName, field.Name)
		}
		maxSize := int64(fu.MaxSize)
		allowedTypes := fu.AllowedTypes
		if field.ValidateUploadMaxBytes != nil {
			maxSize = *field.ValidateUploadMaxBytes
		}
		if maxSize <= 0 {
			maxSize = ir.DefaultUploadMaxBytes
		}
		if allowedTypes == nil {
			allowedTypes = []string{}
		}
		var imageConstraints *ir.ImageConstraints
		if field.FileUpload == nil {
			if scalarDef, ok := m.findScalarDef(field.TypeRef.Name); ok {
				imageConstraints = scalarDef.ImageConstraints
			}
		}

		fields = append(fields, FileUploadField{
			Name:              field.Name,
			GoName:            codegen.ToPascalCase(field.Name),
			ScalarType:        field.TypeRef.Name,
			MaxSize:           maxSize,
			AllowedTypes:      allowedTypes,
			AllowedExtensions: append([]string{}, fu.AllowedExtensions...),
			Category:          fu.Category,
			Required:          field.Required,
			ImageConstraints:  imageConstraints,
		})
	}
	return fields, nil
}

// findScalarDef finds the scalar name in the first of ir.LookupScopes that
// declares it: the schema, the dependency it imports name from, then the
// others by service name, never in the order of a map walk (D94).
func (m *typeMapper) findScalarDef(name string) (*ir.ScalarDef, bool) {
	for _, scope := range ir.LookupScopes(m.schema, m.dependencies, name) {
		if scalarDef, ok := scope.Schema.Scalars[name]; ok {
			return scalarDef, true
		}
	}
	return nil, false
}
