// Package tsrestgen generates TypeScript REST API server packages from
// API-kind schemas. The generated package (Naming.NpmAPIPackage,
// <scope>/<svc>-api) carries one implementation interface per operation
// class, a Hono router built on the TypeScript HTTP runtime
// (Naming.HTTPRuntimeNpmPackage), the OpenAPI document, and Deps and the
// constructor's type in deps.ts (D51). It also writes the scaffold of the
// API's implementation (deps.go in this package).
//
// It is the TypeScript sibling of the Go and Rust API generators: endpoints
// come from the shared apigen extraction, so path, method, parameter
// placement, auth decorators and body limits agree with the Go and Rust
// routers by construction. The router is provider-neutral: the operation
// table declares each route's auth requirement, and the service supplies the
// authenticator that establishes the caller. An API whose authDb has a User
// table (D50) is the exception: its router takes the identity runtime's
// service, which authenticates every route and serves the user model's
// operations.
package tsrestgen

import (
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/importplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/permcatalog"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

const (
	// HonoVersion pins the Hono the generated package is checked against; it
	// must match the runtime's peer range. The naming file's
	// typescript.hono_version names another for a generated manifest.
	HonoVersion = "4.13.26"
	// TypeScriptVersion pins the compiler the generated package is checked with.
	TypeScriptVersion = tsutil.TypeScriptVersion
)

// ParamInfo is one path, query, or body argument as the generated
// TypeScript sees it.
type ParamInfo struct {
	Name   string // wire name
	TSName string // argument key in the implementation's args object
	TSType string // TypeScript type of the decoded value
	// Kind is the runtime ParamKind. A body argument of an object type (T,
	// T[] or T[][]) has Kind "object": the runtime parses each value with
	// the generated strict parser of T. A body argument of a JSON-valued
	// scalar (Generic.JSON) has Kind "json": any JSON value but null, and
	// null too for an optional single one, apart from absent. One of
	// a JSON object or array scalar (Generic.StringMap, Embedding.Vector) has
	// Kind "jsonObject" or "jsonArray". The runtime reads every body argument
	// from its JSON value.
	Kind     string
	Required bool
	IsArray  bool
	// IsArrayOfArrays marks a T[][] body argument (IsArray is also set). The
	// runtime decodes it from the JSON body with the list rules: an inner
	// list is never null and each element is checked at name[i][j].
	IsArrayOfArrays bool
	// IsMap marks a map body argument (Record<string, T>, or
	// Record<string, T[]> with IsArray). The runtime decodes it from a JSON
	// object whose values are checked as list elements at name[key], and a
	// list value's elements at name[key][i].
	IsMap bool
	// SpecLiteral is the ParamSpec object literal the router carries.
	SpecLiteral string
}

// EndpointInfo is one generated route.
type EndpointInfo struct {
	Name string // operation name (camelCase, the schema's)
	// Key is the endpoint's key in the router's flat tables
	// (operationSpecs, RouterOptions' bodyLimits, rateLimits, timeouts and
	// manualRoutes, and the MCP tools' operation): its name, or, when an
	// operation of another namespace has the same name, its namespace's
	// camelCase name and its own in PascalCase (orderStatusTransition), so
	// two namespaces' operations of one name keep a key each.
	Key               string
	Namespace         string // kebab-case namespace
	NamespaceProperty string // camelCase key in Implementations
	ArgsTypeName      string // <Op>Args
	Method            string
	Path              string // /api/... with {param} placeholders
	Description       string
	Title             string

	HasInput  bool
	InputType string
	// InputValidator is parse<Input>Json: the generated decoder that
	// validates the wire object (strict for @strictJSON contracts);
	// InputParser is parse<Input>FromJSON, the wire-to-runtime conversion
	// (dates). The router applies the validator, then the parser.
	InputValidator string
	InputParser    string
	InputRequired  bool
	// InputShape is the recursive field-shape spec for a @webhook input
	// whose root type is neither @strictJSON nor @denyUnknownFields (D87):
	// declaredKeysOnly walks nested object fields, arrays, arrays of
	// arrays, maps, unions, and variants before parse<Input>Json while
	// stopping at closed nested types (@strictJSON or @denyUnknownFields).
	// Nil for every other input (including non-webhook @allowUnknownFields
	// types, whose own parser strips top-level keys only).
	InputShape *codegen.InputShape
	// Uploads are the input's file parts (D81), in field order, nil for an
	// input without one: the operation table carries their limits, the
	// router reads the multipart body and hands the method the files in
	// args.files, and args.input omits their fields.
	Uploads []UploadInfo
	// Download is the operation's FileDownload result (D81), nil for every
	// other: the method returns the runtime's FileDownload, and the router
	// answers the file with its Content-Type and Content-Disposition.
	Download *ir.FileDownloadDef

	// OutputType is the TypeScript type expression of the result; a paged
	// operation's is Page<T>, a page of its list's elements.
	OutputType string
	// OutputIsArrayOfArrays marks a T[][] result; the runtime sends a
	// nullish inner list as [].
	OutputIsArrayOfArrays bool
	// Page is the operation's @paginated limits (D60), nil for an
	// operation that does not page. The operation table carries them, and
	// the router reads the request's cursor and limit with the runtime's
	// readPage after the query parameters and hands them to the method as
	// args.page, a PageRequest; the method answers a Page, which the
	// router sends as data. Its Sort is the operation's sort argument (D60,
	// amended), which readPage reads into args.page.sort, and which the
	// router binds the page's next to (bindPage); it is not among
	// QueryParams.
	Page *apigen.PageInfo
	// Sort is an unpaged list operation's SortBy argument (D60, amended),
	// nil for paged operations (which carry Page.Sort) and unsorted ones.
	Sort *SortInfo
	// Filter is the operation's FilterBy (D106), nil for an operation that
	// takes no filter. The operation table carries its fields, and the
	// router reads the request's filters with the runtime's readFilter
	// after the query parameters and before the page, and hands them to
	// the method typed, under the filter's argument; it is not among
	// QueryParams.
	Filter *FilterInfo

	PathParams  []ParamInfo
	QueryParams []ParamInfo
	BodyParams  []ParamInfo

	PublicRoute               bool
	PublicAllowTenantGlobalDB bool
	RequiresAuth              bool
	// OpenToLinks marks a route a share link with no other credential
	// reaches (#1360): its spec says auth.links, and the runtime answers
	// such a caller 401 on every other that is not public.
	OpenToLinks             bool
	RequiredPerms           []string
	PermsLiteral            string
	ManualRouteRegistration bool
	BodyLimitBytes          *int
	// RateLimitPerMinute and TimeoutSeconds are @rateLimit and @timeout
	// (set-level defaults with operation overrides, resolved by apigen);
	// the adapter applies them with the Go runtime's semantics.
	RateLimitPerMinute *int
	TimeoutSeconds     *int
	// Idempotent is the operation's @idempotent (D140), nil for every
	// other: the operation table carries it, and the router keeps a
	// request's key in RouterOptions.idempotencyStore.
	Idempotent *ir.IdempotentConfig
	// Subscribable is the operation's @subscribable config (#696), nil for
	// non-subscribable operations.
	Subscribable *ir.SubscribableConfig
	// RateLimitPrincipal marks a RateLimitPerMinute that counts per
	// principal, the core's @rateLimit key 'principal' (D131): the spec
	// says rateLimitKey 'principal', and the runtime counts each caller
	// the permission gate admits in RouterOptions.principalRateLimitStore.
	RateLimitPrincipal bool
	// WebhookProvider is the @hmacVerified provider, or empty. The router
	// mounts the route with Implementations.webhookVerifiers[provider],
	// which runs before every other step.
	WebhookProvider string
	// ServiceCallers is the effective @requireService or @allowService
	// clause, nil when the operation has none; ServiceLiteral is the
	// operation table's `service` object for it, empty without one. The
	// runtime's service step applies it before the end-user step (D37).
	ServiceCallers *ir.ServiceCallers
	ServiceLiteral string

	// DocLines is the JSDoc body of the implementation method: title,
	// description, route, and the auth requirement.
	DocLines []string

	// IdentityOperation names the user model's operation (D50) the
	// endpoint is, one of the ir.IdentityOp constants; empty for every
	// other. The router mounts it with the identity runtime's handler, so
	// it has no implementation method, and its table entry declares no
	// input: the runtime decodes the body itself.
	IdentityOperation string

	// Behavior is the behavior operation the endpoint runs (D103), nil for
	// every other: the router mounts it with a handler that runs it
	// through the table's repository in RouterOptions.orm, so it has no
	// implementation method.
	Behavior *BehaviorRoute
	// Table is the table operation the endpoint is (D106), nil for every
	// other: the router mounts it with the runtime's handler of its kind,
	// over RouterOptions.orm, and the implementation has no method for it.
	Table *TableRoute
	// Graph is the graph operation the endpoint runs (D138), nil for every
	// other: the router mounts it with the runtime's handler of the
	// operation, over RouterOptions.orm and the graph's facade in
	// RouterOptions.graphs, and the implementation has no method for it.
	Graph *GraphRoute
	// RowFeature is the row feature operation the endpoint runs (#723),
	// nil for every other: the router mounts it with the runtime's
	// rowFeatureOperation over RouterOptions.orm, and the implementation
	// has no method for it.
	RowFeature *RowFeatureRoute
	// Triage is the triage operation the endpoint runs (#746), nil for
	// every other: the router mounts it with the runtime's triageOperation
	// over RouterOptions.inbound, and the implementation has no method for
	// it.
	Triage *TriageRoute
	// AccessGrants is the active grants the endpoint lists (#735), nil for
	// every other: the router mounts it with the runtime's
	// accessGrantsOperation over RouterOptions.orm, and the implementation
	// has no method for it.
	AccessGrants *AccessGrantsRoute
	// Share is the operation of a table's share links or invitations the
	// endpoint runs (#1360), nil for every other: the router mounts it with
	// the runtime's handler over RouterOptions.orm, and the implementation
	// has no method for it.
	Share *ShareRoute
	// Erasure is the cross-store erasure operation the endpoint runs (#926),
	// nil for every other.
	Erasure *ErasureRoute
	// Moderation is the moderation operation the endpoint runs (#931), nil
	// for every other: the router mounts it with moderationOperation over
	// RouterOptions.moderation, and the implementation has no method for it.
	Moderation *ModerationRoute
	// WebhookEndpoint is the webhook endpoint operation the endpoint runs
	// (#821), nil for every other: the router mounts it with
	// webhookEndpointOperation over RouterOptions.webhookEndpoints, and the
	// implementation has no method for it.
	WebhookEndpoint *WebhookEndpointRoute

	// Import is the importer's start or cancel the endpoint runs (#820), nil
	// for every other operation.
	Import *ImportRoute
	// Batch is the operation the endpoint runs for each id of its request
	// (#819), and Export the list it streams (#820), nil for every other:
	// the router mounts each over the handler of that operation, and the
	// implementation has no method for it.
	Batch  *BatchRoute
	Export *ExportRoute
}

// TableRoute is a table operation (D106) as the router mounts it: the
// route of an operation marked @tableOperation, which the runtime's
// handler of its kind serves from the table's repository in the
// database's orm.ts, with no implementation method. Its literal is the
// runtime's TableOperation, which the handler reads.
type TableRoute struct {
	// Operation names the operation as the loader does, Set.operation.
	Operation string
	// Kind, Database and Type are the loader's: what the operation does,
	// the DB service, and the table, or for a read and a list a keyed
	// projection (D90).
	Kind     string
	Database string
	Type     string
	// Repository is the member of the ORM that holds the type's
	// repository, as tsgen names it.
	Repository string
	// Key is the table's key, the path parameter of a read, an update,
	// a delete and a merge; empty for a list and a create.
	Key string
	// Parents are the path parameters beside the key, each the row's
	// member that holds a to-one relation's key.
	Parents []string
	// Tenant is the row's member that holds a membership's tenant, for an
	// operation over the @tenantMembers table (#1123): the request's tenant
	// holds it as a parent the path never names.
	Tenant string
	// View are the members of the result's view, and Decrypted those of
	// them marked @decrypted.
	View      []string
	Decrypted []string
	// Reveal are the @decrypted members whose value only a holder of a
	// permission sees (D156), by member, each its permission, in the
	// view's order.
	Reveal [][2]string
	// Computed are the view's @computed members (#812), each the use and
	// field a behavior computes at a read ("rollups.values"), in the
	// view's order: the handler fills each from the use's view, read
	// through the behaviors' core as the caller.
	Computed [][2]string
	// Body are the members of a create's, an update's and a restore's body;
	// nil for a restore that takes none (#1360).
	Body []string
	// Deleted makes a list one of the soft-deleted rows (#1360).
	Deleted bool
	// Search is a list's SearchQuery argument, by its query parameter.
	Search string
	// Paths are a list's filter's paths (#811), each the name the request
	// filters by and the related row's field it names, in the filter's
	// order.
	Paths [][2]string
	// By is the row rule (D108): the row's members that name who may
	// reach it, and Override the permission whose holder reaches every
	// row.
	By       []string
	Override string
	// Starts are the members of a create's body that name the state the
	// row starts in (D109), which the handler reaches by the Workflow's
	// transition and leaves out of the row it creates.
	Starts []string
	// Behaviors is true for a create whose body carries the expanded
	// behaviors member (#729): the handler reads body.behaviors and passes
	// it to repository.createOne in its options instead of row columns.
	Behaviors bool
	// Transitions are the @stateMachine transition guards for members of an
	// update's body (D118), by member, each its imported helper name from
	// <db-types>/state-machines, in the body's order.
	Transitions [][2]string
	// Member is the ID-list column mutated by an add or remove operation (#814).
	Member string
	// Of names whose ID an add or remove operates on when not supplied as
	// {member} ("caller" uses the authenticated caller's subject, #814).
	Of string
	// Max caps the length of Member's list on an add operation (#814);
	// positive on add (EffectiveMax), zero on all other kinds.
	Max int
	// Include are the nested views loaded through to-one and one-to-many
	// relations via ORM include (D90, #679), in the result view's field order.
	Include []TableInclude
	// Fixed are members of the row and the text each must hold, and Own the
	// members of the view only the caller By names sees (#820).
	Fixed [][2]string
	Own   []string
	// Tombstone masks the configured content field for non-moderators when
	// reading a @source table that implements Moderation (#931).
	Tombstone *ir.ModerationTombstone
}

// TableInclude is one nested view of a table operation's result (D90, #679).
type TableInclude struct {
	Field     string
	Type      string
	Key       string
	Many      bool
	View      []string
	Decrypted []string
	Reveal    [][2]string
	Include   []TableInclude
}

// Handler is the runtime's handler of the operation's kind: tableRead,
// tableList, tableCreate, tableUpdate, tableDelete, tableMerge,
// tableRestore, tableAdd or tableRemove.
func (r *TableRoute) Handler() string {
	return "table" + codegen.ToPascalCase(r.Kind)
}

// CheckHandler is the runtime's dry-run pre-check handler for mutating row
// operations (D98, #675, #814, #679), or "" for read, list, and create.
func (r *TableRoute) CheckHandler() string {
	switch r.Kind {
	case ir.TableOperationUpdate:
		return "tableUpdateCheck"
	case ir.TableOperationUpsert:
		return "tableUpsertCheck"
	case ir.TableOperationDelete:
		return "tableDeleteCheck"
	case ir.TableOperationMerge:
		return "tableMergeCheck"
	case ir.TableOperationRestore:
		return "tableRestoreCheck"
	case ir.TableOperationAdd:
		return "tableAddCheck"
	case ir.TableOperationRemove:
		return "tableRemoveCheck"
	default:
		return ""
	}
}

// Article is the operation's kind with its article, as a sentence starts
// with it: A read, An update, An upsert, An add.
func (r *TableRoute) Article() string {
	if r.Kind == ir.TableOperationUpdate || r.Kind == ir.TableOperationUpsert || r.Kind == ir.TableOperationAdd {
		return "An " + r.Kind
	}
	return "A " + r.Kind
}

// Literal is the operation as router.ts's table of them holds it, a
// TableOperation: { kind: 'update', type: 'Issue', repository: 'issue',
// key: 'id', view: ['id', 'title'], body: ['title'] }.
func (r *TableRoute) Literal() string {
	fields := []string{
		"kind: " + tsString(r.Kind),
		"type: " + tsString(r.Type),
		"repository: " + tsString(r.Repository),
	}
	if r.Key != "" {
		fields = append(fields, "key: "+tsString(r.Key))
	}
	if len(r.Parents) > 0 {
		fields = append(fields, "parents: "+tsStringList(r.Parents))
	}
	if r.Tenant != "" {
		fields = append(fields, "tenant: "+tsString(r.Tenant))
	}
	if len(r.Fixed) > 0 {
		entries := make([]string, len(r.Fixed))
		for i, fixed := range r.Fixed {
			entries[i] = fixed[0] + ": " + tsString(fixed[1])
		}
		fields = append(fields, "fixed: { "+strings.Join(entries, ", ")+" }")
	}
	if len(r.Own) > 0 {
		fields = append(fields, "own: "+tsStringList(r.Own))
	}
	fields = append(fields, "view: "+tsStringList(r.View))
	if len(r.Decrypted) > 0 {
		fields = append(fields, "decrypted: "+tsStringList(r.Decrypted))
	}
	if len(r.Reveal) > 0 {
		entries := make([]string, len(r.Reveal))
		for i, reveal := range r.Reveal {
			entries[i] = reveal[0] + ": " + tsString(reveal[1])
		}
		fields = append(fields, "reveal: { "+strings.Join(entries, ", ")+" }")
	}
	if len(r.Computed) > 0 {
		entries := make([]string, len(r.Computed))
		for i, computed := range r.Computed {
			entries[i] = computed[0] + ": " + tsString(computed[1])
		}
		fields = append(fields, "computed: { "+strings.Join(entries, ", ")+" }")
	}
	if r.Kind == ir.TableOperationCreate || r.Kind == ir.TableOperationUpdate || r.Kind == ir.TableOperationUpsert ||
		(r.Kind == ir.TableOperationRestore && r.Body != nil) {
		fields = append(fields, "body: "+tsStringList(r.Body))
	}
	if r.Deleted {
		fields = append(fields, "deleted: true")
	}
	if r.Search != "" {
		fields = append(fields, "search: "+tsString(r.Search))
	}
	if len(r.Paths) > 0 {
		entries := make([]string, len(r.Paths))
		for i, path := range r.Paths {
			entries[i] = path[0] + ": " + tsString(path[1])
		}
		fields = append(fields, "paths: { "+strings.Join(entries, ", ")+" }")
	}
	if len(r.Starts) > 0 {
		fields = append(fields, "starts: "+tsStringList(r.Starts))
	}
	if r.Behaviors {
		fields = append(fields, "behaviors: true")
	}
	if len(r.Transitions) > 0 {
		entries := make([]string, len(r.Transitions))
		for i, transition := range r.Transitions {
			entries[i] = transition[0] + ": " + transition[1]
		}
		fields = append(fields, "transitions: { "+strings.Join(entries, ", ")+" }")
	}
	if len(r.By) > 0 {
		fields = append(fields, "by: "+tsStringList(r.By))
		if r.Override != "" {
			fields = append(fields, "overridePermission: "+tsString(r.Override))
		}
	}
	if r.Member != "" {
		fields = append(fields, "member: "+tsString(r.Member))
	}
	if r.Of != "" {
		fields = append(fields, "of: "+tsString(r.Of))
	}
	if r.Kind == ir.TableOperationAdd && r.Max > 0 {
		fields = append(fields, fmt.Sprintf("max: %d", r.Max))
	}
	if len(r.Include) > 0 {
		fields = append(fields, "include: "+tsIncludeMap(r.Include))
	}
	if r.Tombstone != nil {
		fields = append(fields, "tombstone: { field: "+tsString(r.Tombstone.Field)+", moderatorPermission: "+tsString(r.Tombstone.ModeratorPermission)+" }")
	}
	return "{ " + strings.Join(fields, ", ") + " }"
}

func tsIncludeMap(includes []TableInclude) string {
	entries := make([]string, len(includes))
	for i, inc := range includes {
		fields := []string{
			"type: " + tsString(inc.Type),
		}
		if inc.Key != "" {
			fields = append(fields, "key: "+tsString(inc.Key))
		}
		if inc.Many {
			fields = append(fields, "many: true")
		}
		fields = append(fields, "view: "+tsStringList(inc.View))
		if len(inc.Decrypted) > 0 {
			fields = append(fields, "decrypted: "+tsStringList(inc.Decrypted))
		}
		if len(inc.Reveal) > 0 {
			reveals := make([]string, len(inc.Reveal))
			for j, rev := range inc.Reveal {
				reveals[j] = rev[0] + ": " + tsString(rev[1])
			}
			fields = append(fields, "reveal: { "+strings.Join(reveals, ", ")+" }")
		}
		if len(inc.Include) > 0 {
			fields = append(fields, "include: "+tsIncludeMap(inc.Include))
		}
		entries[i] = inc.Field + ": { " + strings.Join(fields, ", ") + " }"
	}
	return "{ " + strings.Join(entries, ", ") + " }"
}

// BehaviorRoute is a behavior operation (D103) as the router mounts it:
// the operation of a use on a table of the API's database, which the
// loader added for a @behaviorOperations set, run through the table's
// repository in RouterOptions.orm (Deps.orm), as the request's caller.
type BehaviorRoute struct {
	// Set is the @behaviorOperations set that serves the operation.
	Set string
	// Database, Type, Use, Behavior and Operation are the loader's marker:
	// the API's database, the table, the use's id (its field, or the
	// behavior's name for a use the table implements), the behavior and
	// the operation's name in the behavior's declaration.
	Database  string
	Type      string
	Use       string
	Behavior  string
	Operation string
	// Repository is the ORM's member that holds the table's repository, as
	// tsgen names it: the table's name with its first letter lower-cased.
	Repository string
	// Member is the repository's member the use's operations sit under, as
	// tsgen names it (behaviorlayout.UseMember): the field, or timers for
	// implements Timers.
	Member string
	// Key is the path parameter that holds the row's key, which the
	// repository's method takes first; none for an operation of the table
	// as a whole.
	Key ParamInfo
	// Table reports an operation of the table as a whole (D104), a
	// declaration's scope schema: its route takes no key, and the
	// repository's method takes the parameters and the caller alone, which
	// the adapter runs as a command without a row. It never carries
	// preconditions, which only a row's command presents.
	Table bool
	// View reports a use's view, what its behavior computes at a read
	// (#713, #1008): a read-only GET route calling
	// options.orm.<repo>.<member>.view(key, { caller }).
	View bool
	// Optional are the input's optional members, by their wire names in
	// the input type's order: the members the API's types take null for as
	// their absence, which the handler leaves out of the repository's
	// parameters when they are null (behaviorParams, D104), as the Go
	// ORM's typed parameters omit one that is none, since a behavior's
	// paramsSchema types an optional parameter without null (Workflow's
	// from). None for an input without one, and not a parameter whose null
	// is a value of its own (BehaviorOperation.Nulls, #1360). The
	// preconditions member is
	// not among them: Preconditions says the handler presents it apart.
	Optional []string
	// Preconditions reports whether the input has the preconditions member
	// (D16, D104), which the loader adds, typed <Table>Preconditions, to
	// every behavior operation's input on a table one of whose uses takes a
	// precondition: the handler leaves it out of the repository's
	// parameters and presents it in the operation's options
	// (behaviorPreconditions), each use's entry by its use id, so the core
	// checks it before it reads the row.
	Preconditions bool
}

// PreconditionsMember is the member of a behavior operation's input that
// carries the caller's preconditions (D16, D104), keyed by use id: the
// body's preconditions, which the loader adds beside the operation's
// parameters and refuses a parameter of the name on a table that takes
// one.
const PreconditionsMember = "preconditions"

// OptionalList is Optional as router.ts writes it: a TypeScript array of
// the members' names.
func (r *BehaviorRoute) OptionalList() string {
	names := make([]string, len(r.Optional))
	for i, name := range r.Optional {
		names[i] = tsString(name)
	}
	return "[" + strings.Join(names, ", ") + "]"
}

// Method is the repository's method the route calls, under RouterOptions.orm:
// order.status.transition or ticket.timers.fireTimer, the operation under
// its use's member under the table's repository, as orm.ts declares them.
func (r *BehaviorRoute) Method() string {
	return r.Repository + "." + r.Member + "." + r.Operation
}

// UploadInfo is one file part of a multipart input (D81).
type UploadInfo struct {
	Name         string // the input type's field, the part's name
	TSName       string // its key in args.files
	Required     bool
	MaxBytes     int64
	ContentTypes []string
	Extensions   []string
}

// UploadsLiteral is the operation table's uploads, its OperationUpload list.
func (e EndpointInfo) UploadsLiteral() string {
	uploads := make([]string, 0, len(e.Uploads))
	for _, upload := range e.Uploads {
		uploads = append(uploads, fmt.Sprintf("{ name: %s, required: %t, maxBytes: %d, contentTypes: %s, extensions: %s }",
			tsString(upload.Name), upload.Required, upload.MaxBytes, tsStringList(upload.ContentTypes), tsStringList(upload.Extensions)))
	}
	return "[" + strings.Join(uploads, ", ") + "]"
}

// DownloadLiteral is the operation table's download, its OperationDownload:
// the media type, and each member the schema writes beside it (D141).
func (e EndpointInfo) DownloadLiteral() string {
	download := e.Download
	members := []string{"contentType: " + tsString(download.ContentType)}
	if len(download.ContentTypes) > 0 {
		members = append(members, "contentTypes: "+tsStringList(download.ContentTypes))
	}
	if download.Filename != "" {
		members = append(members, "filename: "+tsString(download.Filename))
	}
	if download.DispositionOrDefault() != ir.FileDispositionAttachment {
		members = append(members, "disposition: "+tsString(download.Disposition))
	}
	if download.CacheControl != "" {
		members = append(members, "cacheControl: "+tsString(download.CacheControl))
	}
	if download.Sandbox != nil {
		if len(download.Sandbox.Allow) == 0 {
			members = append(members, "sandbox: true")
		} else {
			members = append(members, "sandbox: "+tsStringList(download.Sandbox.Allow))
		}
	}
	return "{ " + strings.Join(members, ", ") + " }"
}

// InputArgType is args.input's type: the input type, without its file
// fields when it has file parts (D81), which arrive in args.files.
func (e EndpointInfo) InputArgType() string {
	if len(e.Uploads) == 0 {
		return e.InputType
	}
	names := make([]string, 0, len(e.Uploads))
	for _, upload := range e.Uploads {
		names = append(names, tsString(upload.Name))
	}
	return "Omit<" + e.InputType + ", " + strings.Join(names, " | ") + ">"
}

// FilesArgType is args.files' type: each file part's File, optional when
// its field is (D81).
func (e EndpointInfo) FilesArgType() string {
	fields := make([]string, 0, len(e.Uploads))
	for _, upload := range e.Uploads {
		optional := ""
		if !upload.Required {
			optional = "?"
		}
		fields = append(fields, fmt.Sprintf("%s%s: File", upload.TSName, optional))
	}
	return "{ " + strings.Join(fields, "; ") + " }"
}

// Manual reports whether the router mounts the endpoint with a handler of
// its own rather than an implementation method: a
// @manualRouteRegistration operation, or one of the user model's. A
// behavior operation (D103) is not manual: its route decodes the request
// as an implemented one's does.
func (e EndpointInfo) Manual() bool {
	return e.ManualRouteRegistration || e.IdentityOperation != ""
}

// AuthSummary is the README's auth cell: the user clause (public, the
// permissions, authenticated, or none), and the service clause when there
// is one: `and service: ...` for @requireService with a user clause (the
// service forwards the user), `service: ...` alone without one, and `or
// service: ...` for @allowService.
func (e EndpointInfo) AuthSummary() string {
	user := "none"
	switch {
	case e.PublicRoute:
		user = "public"
	case len(e.RequiredPerms) > 0:
		user = strings.Join(e.RequiredPerms, ", ")
	case e.RequiresAuth:
		user = "authenticated"
	}
	if e.ServiceCallers == nil {
		return user
	}
	service := "service: " + serviceCallersText(e.ServiceCallers, ", ", "any caller")
	switch {
	case e.ServiceCallers.Mode == ir.ServiceCallersAllow:
		return user + " or " + service
	case e.RequiresAuth:
		return user + " and " + service
	}
	return service
}

// serviceCallersText names the APIs a clause's callers serve, joined by
// sep, or none when from is empty (every caller with an edge).
func serviceCallersText(clause *ir.ServiceCallers, sep, none string) string {
	if len(clause.From) == 0 {
		return none
	}
	return strings.Join(clause.From, sep)
}

// SortInfo is an unpaged list operation's SortBy argument (D60, amended).
type SortInfo struct {
	Param   string
	TSName  string
	Fields  []string
	Default string
}

// SpecLiteral renders the SortSpec object literal for operationSpecs.
func (s SortInfo) SpecLiteral() string {
	if s.Default == "" {
		return fmt.Sprintf("{ param: %s, fields: %s }", tsString(s.Param), tsStringList(s.Fields))
	}
	return fmt.Sprintf("{ param: %s, fields: %s, default: %s }", tsString(s.Param), tsStringList(s.Fields), tsString(s.Default))
}

// HasArgs reports whether the implementation method takes any argument; a
// paged operation's takes its page, an unpaged sorted one's its sort, and a
// filtered one's its filter.
func (e EndpointInfo) HasArgs() bool {
	return e.HasInput || len(e.PathParams) > 0 || len(e.QueryParams) > 0 || len(e.BodyParams) > 0 || e.Page != nil || e.Sort != nil || e.Filter != nil
}

// FilterInfo is an endpoint's FilterBy (D106) as the package writes it:
// the operation table's filter, the runtime's FilterSpec, which the router
// reads a request's filters against, and the type the implementation
// takes them as.
type FilterInfo struct {
	// Argument is the filter argument's name, and TSName the member of the
	// method's arguments that holds the filter.
	Argument string
	TSName   string
	// TypeName names the filter's type in interfaces.ts, <Operation>Filter
	// (ListPartsFilter), as the arguments' type is <Operation>Args.
	TypeName string
	// Fields are the fields a caller may filter by, in FilterBy's order.
	Fields []FilterFieldInfo
	// Or is set when the filter takes groups (#816): the FilterSpec says
	// so and the filter's type has or, its groups.
	Or bool
}

// FilterFieldInfo is one field of a FilterInfo.
type FilterFieldInfo struct {
	// Name is the item's field, by its JSON name: the name the wire and
	// the filter's member carry.
	Name string
	// Kind is the field's kind, one of ir.FilterKinds, which the runtime
	// reads a date's and a decimal's value by.
	Kind string
	// Operators are the operators the field takes, in the wire's order.
	Operators []string
	// Shape is the shape of the field's filter (apigen's Equals, Ordered
	// or Text), which names the runtime's type of it.
	Shape string
	// TSType is the TypeScript type of one value of the field, as a query
	// parameter of the field's type has it.
	TSType string
	// SpecLiteral is the ParamSpec literal of one value of the field, a
	// query parameter named filter[<field>], which the runtime decodes
	// each value with.
	SpecLiteral string
}

// Type is the field's member of the filter's type: the runtime's filter of
// its shape over its value's type, OrderedFilter<number>.
func (f FilterFieldInfo) Type() string {
	return f.Shape + "Filter<" + f.TSType + ">"
}

// FieldSpecLiteral is one field of the operation table's filter, a
// FilterFieldSpec: { name: 'kind', kind: 'enum', operators: ['eq', 'ne',
// 'in', 'notIn'], value: { name: 'filter[kind]', kind: 'enum', required:
// false, enumValues: [...] } }.
func (f FilterFieldInfo) FieldSpecLiteral() string {
	return fmt.Sprintf("{ name: %s, kind: %s, operators: %s, value: %s }", tsString(f.Name), tsString(f.Kind), tsStringList(f.Operators), f.SpecLiteral)
}

// FieldNames are the filter's fields, by their JSON names.
func (f *FilterInfo) FieldNames() []string {
	names := make([]string, len(f.Fields))
	for i, field := range f.Fields {
		names[i] = field.Name
	}
	return names
}

// NamespaceInfo groups the implementable (non-manual) endpoints of one
// operation class.
type NamespaceInfo struct {
	Name          string // kebab-case
	InterfaceName string // <Namespace>Implementation
	Property      string // camelCase key in Implementations
	Endpoints     []EndpointInfo
	// AllPublic reports whether every implementable endpoint in this namespace
	// is declared @publicRoute (#923).
	AllPublic bool
	// AllowTenantGlobalDB reports whether any endpoint in this namespace sets
	// @publicRoute({ allowTenantGlobalDb: true }) (#923).
	AllowTenantGlobalDB bool
}

// ConstructorName is the per-namespace factory constructor type exported from
// deps.ts when tenancy is enabled (#923): <Namespace>ImplementationConstructor.
func (n NamespaceInfo) ConstructorName() string {
	return n.InterfaceName + "Constructor"
}

// HasPublicEndpoint reports whether any endpoint in this namespace is @publicRoute.
func (n NamespaceInfo) HasPublicEndpoint() bool {
	for _, ep := range n.Endpoints {
		if ep.PublicRoute {
			return true
		}
	}
	return false
}

// IdentityInfo is the user model (D50) as the generated server wires it:
// the API's authDb has a User table, so buildRouter takes the identity
// runtime's service, which authenticates every route, and mounts the
// operations of the API's @userSessions and @userAdministration sets (the
// endpoints with IdentityOperation set) with the runtime's handlers. An
// API with no route set still authenticates with it: it verifies the
// sessions another API's login made.
type IdentityInfo struct {
	// AuthDB names the authDb schema. DescriptorModule is the module of
	// its generated TypeScript types that exports identityDescriptor, the
	// descriptor the store reads the tables from.
	AuthDB           string
	DescriptorModule string
	// HasRoles reports whether the authDb has a UserRole table.
	HasRoles bool
	// Routes counts the user model's operations the API's route sets hold.
	Routes int
	// Registration is the RegistrationOptions literal of how register
	// admits users (D81), when the API's @userSessions declares
	// approval, default roles or a first administrator; empty otherwise.
	Registration string
	// OAuth is the OAuthOptions literal of the API's OAuth authorization
	// server (#695), when its @userSessions({ oauth }) turns it on; empty
	// otherwise. OAuthAdministration is @userAdministration({ oauth }).
	OAuth               string
	OAuthAdministration bool
	// RoleReview is the RoleReviewOptions literal of reviewed role edits
	// (#625), when enabled; empty otherwise.
	RoleReview string
	// EmailConfirmation is the API's @userSessions({ emailConfirmation })
	// (#815): "code" or "trusted", empty for none.
	EmailConfirmation string
	// NoPasswords is the API's @userSessions({ passwords: false }):
	// identityService builds the service with passwords: false.
	NoPasswords bool
	// ExternalSignIn is true when the project's auth provider signs its
	// users in (#1323, apigen.ExternalUserProvider): identityService then
	// needs the provider's sign-in, which its module exports as
	// externalSignIn(env).
	ExternalSignIn bool
	// Directory is true when the issuer's directory creates those users
	// (apigen.DirectoryUserProvider): the router then mounts the SCIM
	// routes. DirectoryTeams is whether it keeps teams as well.
	Directory      bool
	DirectoryTeams bool
}

// DirectoryFile is the module of the API package that holds syncDirectory.
const DirectoryFile = "directory.ts"

// HasDirectorySync reports whether the package writes directory.ts: the
// issuer's directory creates the users (#1323), and the database Deps
// holds is the one they are in.
func (o *APIOutput) HasDirectorySync() bool {
	return o.Identity != nil && o.Identity.Directory && (o.DepsPool() || o.DepsSQLite()) && o.Deps.Database == o.Identity.AuthDB
}

// DirectoryPushDevices reports whether a user the directory disables has
// push devices for syncDirectory to revoke.
func (o *APIOutput) DirectoryPushDevices() bool {
	return o.HasNotifier() && o.Deps.Notifier != nil && o.Deps.Notifier.PushDevices
}

// oauthLiteral renders cfg's oauth as the identity runtime's
// OAuthOptions, or "" when it has none: every lifetime and kind of
// client, the consent page when the schema names one, and the session
// set's path, under which the consent routes are.
func oauthLiteral(cfg *ir.UserSessionsConfig) string {
	if cfg == nil || cfg.OAuth == nil {
		return ""
	}
	o := cfg.OAuth
	members := []string{
		fmt.Sprintf("accessTokenTtlSeconds: %d", o.AccessTokenTTL()),
		fmt.Sprintf("refreshTokenTtlSeconds: %d", o.RefreshTokenTTL()),
		fmt.Sprintf("grantMaxTtlSeconds: %d", o.GrantMaxTTL()),
		fmt.Sprintf("clients: { metadataDocuments: %t, registration: %t }", o.MetadataDocuments(), o.Registration()),
	}
	if o.ConsentPath != "" {
		members = append(members, "consentPath: "+tsString(o.ConsentPath))
	}
	if o.SignInPath != "" {
		members = append(members, "signInPath: "+tsString(o.SignInPath))
	}
	members = append(members, "sessionsPath: "+tsString(cfg.UserSessionsPath()))
	return "{ " + strings.Join(members, ", ") + " }"
}

// registrationLiteral renders cfg as the identity runtime's
// RegistrationOptions, or "" for nil.
func registrationLiteral(cfg *ir.UserSessionsConfig) string {
	if cfg == nil {
		return ""
	}
	var members []string
	if cfg.Approval() {
		members = append(members, "approval: true")
	}
	if len(cfg.DefaultRoles) > 0 {
		members = append(members, "defaultRoles: "+tsStringList(cfg.DefaultRoles))
	}
	if first := cfg.FirstUser; first != nil {
		members = append(members, "firstUser: { role: "+tsString(first.Role)+", permissions: "+tsStringList(first.Permissions)+" }")
	}
	return "{ " + strings.Join(members, ", ") + " }"
}

// roleReviewLiteral renders cfg as the identity runtime's RoleReviewOptions,
// or "" for nil (#625).
func roleReviewLiteral(cfg *ir.RoleReviewConfig) string {
	if cfg == nil {
		return ""
	}
	return "{ permission: " + tsString(cfg.Permission) + " }"
}

// PackageImport lists the symbols the generated code imports from one package.
type PackageImport struct {
	Package string
	Symbols []string
}

// APIOutput is the template data for the generated package.
type APIOutput struct {
	// moderation is what the API's moderation service runs on (#931).
	moderation *sqlutil.Moderation
	// webhookEndpointManage is the managePermission of the API's
	// @webhookEndpointOperations set (#821).
	webhookEndpointManage string
	// erasure is what the API's erasure service runs on (#926).
	erasure *sqlutil.Erasure
	// IdempotencyTable names the table of the API's database that keeps
	// the keys of its @idempotent operations (D140), nil for an API with
	// none: router.ts exports the names for the entrypoint's store.
	IdempotencyTable *ir.IdempotencyTable
	// HasPrincipalRateLimit reports whether a route's @rateLimit counts per
	// principal (D131): RouterOptions then requires a
	// principalRateLimitStore.
	HasPrincipalRateLimit bool
	SchemaName            string
	PackageName           string
	TypesPackage          string
	// RuntimePackage is the TypeScript HTTP runtime the router is built on
	// (Naming.HTTPRuntimeNpmPackage); ScalarPackage is the scalar library
	// subpath scalar wire types come from, the one tsgen re-exports.
	RuntimePackage string
	ScalarPackage  string
	Author         string
	HonoVersion    string
	TSVersion      string
	Timestamp      string

	Namespaces      []NamespaceInfo
	Endpoints       []EndpointInfo // every endpoint, manual ones included
	ManualEndpoints []EndpointInfo
	// WebhookProviders are the @hmacVerified providers of every endpoint,
	// manual ones included, sorted: Implementations.webhookVerifiers has a
	// verifier for each, as the Go server's WebhookVerifiers map does.
	WebhookProviders []string
	// HasServiceCallers reports whether any endpoint has a service clause;
	// the docs then name RouterOptions.authenticateService.
	HasServiceCallers bool
	// Importers are the API's @importer classes (#820), nil for none.
	Importers *ImportersInfo

	// HasPages reports whether any endpoint is @paginated (D60): the
	// interfaces import the runtime's Page and PageRequest, and the router
	// its readPage and PageSpec.
	HasPages bool
	// HasSortedPages reports whether a paged endpoint sorts (D60,
	// amended): the router then imports the runtime's bindPage.
	HasSortedPages bool
	// HasUnpagedSorts reports whether an unpaged endpoint declares SortBy
	// (D60, amended): the router then imports readSort and SortSpec.
	HasUnpagedSorts bool
	// HasFilters reports whether any endpoint takes a filter (D106): the
	// operation table carries its FilterSpec.
	HasFilters bool
	// HasDownloads reports whether an implemented endpoint answers a
	// FileDownload (D81): the interfaces import the runtime's FileDownload.
	HasDownloads bool
	// Identity is the user model (D50), nil when the API's authDb has no
	// User table or the selected AuthProvider disables the identity runtime.
	Identity *IdentityInfo
	// AuthProviderFiles and AuthProviderExports are emitted when the selected
	// AuthProvider implements apigen.TypeScriptAuthProvider.
	AuthProviderFiles   []apigen.RenderedFile
	AuthProviderExports []string

	// TableBehaviors reports whether the API's database, found in
	// Options.Dependencies or Options.AuthDB, has a table that composes
	// behaviors, by implements or field types (D103): its repositories,
	// orm.ts, then import the behaviors' core's package
	// (Naming.RulesNpmPackage), which a server or a worker that opens
	// Deps.orm resolves and whose wasm module its image builds. Set whether
	// or not the API serves the table's behavior operations.
	TableBehaviors bool

	// BehaviorSignals reports whether a table of the API's database
	// composes a behavior that declares signals (registry.EmitsSignals,
	// D77's primitive 2): a server whose database has a subscription hub
	// opens its repositories with onBehaviorSignals publishing to the hub,
	// so the signals a committed transaction sent reach the streams open on
	// their rows (#1169).
	BehaviorSignals bool

	// GraphSets are the version graphs the API's @graphOperations sets
	// serve (D138), in the order their first operation is routed: router.ts
	// declares each for the runtime's handlers and takes its facade in
	// RouterOptions.graphs.
	GraphSets []GraphSetInfo

	// TypeImports are the type-only imports of interfaces.ts from
	// `<package>/types` (inputs, outputs, enum parameters);
	// RouterTypeImports the subset router.ts references (inputs and enum
	// parameters, the casts around the decoded request, and a behavior
	// operation's result);
	// ValidatorImports are value imports from `<package>/validators`;
	// ScalarImports are type-only imports from ScalarPackage, and
	// RouterScalarImports the ones router.ts takes: ScalarImports and the
	// scalars of the behavior operations' keys (D103), which
	// interfaces.ts does not declare.
	TypeImports         []PackageImport
	RouterTypeImports   []PackageImport
	ValidatorImports    []PackageImport
	StateMachineImports []PackageImport
	ScalarImports       []string
	RouterScalarImports []string
	// PeerPackages lists every generated types package the generated
	// code imports from, for package.json peerDependencies.
	PeerPackages []string

	// Deps is what deps.ts's Deps holds beside the config and the logger
	// (D51); the dispatch layer sets it with SetDeps before WriteAPI.
	Deps DepsInfo
	// Jobs are the API's jobs (D52) and Workers its workers (D53), sorted
	// by name: deps.ts declares the Jobs and Workers interfaces, and the
	// scaffold createJobs and createWorkers.
	Jobs    []JobInfo
	Workers []WorkerInfo
	// Derivers are the API's derivers (D74), sorted by name: deps.ts
	// declares the Derivers interface, and the scaffold createDerivers.
	// The dispatch layer sets them with SetDerivers.
	Derivers []DeriverInfo
	// HasEnvConfig reports whether the package's config.ts declares
	// EnvConfig and loadEnvConfig, which Deps.config holds. The dispatch
	// layer writes config.ts (envgen) and sets it.
	HasEnvConfig bool
	// ImplementationPackage is the npm name the scaffold gives the
	// implementation (Naming.NpmImplementationPackage).
	ImplementationPackage string
	// PGPeerRange, PGTypesVersion and NodeTypesVersion are the package
	// constants of the same names, for the templates.
	PGPeerRange      string
	PGTypesVersion   string
	NodeTypesVersion string

	OpenAPISpecRaw string
	// PermissionCatalogJSON is the API's permissions.json as apigen builds
	// it, written beside openapi.json and exported from the package; empty
	// when no operation names a permission.
	PermissionCatalogJSON string

	// MCP is the API's MCP endpoint with outputs.api.mcp on (D81), nil
	// otherwise: mcp.ts declares its tools and the router serves them at
	// POST /api/mcp.
	MCP *MCPInfo

	// MCPEventSettings are each MCP event's retention and longest webhook
	// subscription, which the durable event set keeps (#1106).
	MCPEventSettings []MCPEventSetting

	// Row-level multi-tenancy (#923), inspected from schema.Tenancy and
	// dependent DB schemas (authDb / DB dependencies).
	HasTenancy                   bool
	DatabaseHasTenancy           bool
	TenancyMode                  string
	FailClosedOnUnknownHost      bool
	TenancyIssuerClaim           string
	TenantGlobalTables           []string
	HasPublicAllowTenantGlobalDB bool

	// ConformanceTrace arms the router's runtime conformance seams (#928).
	ConformanceTrace bool

	// FilterCopies holds whole-filter copy helpers for hand-written list
	// operations whose item is a @source view of a dependency table (D112).
	FilterCopies []FilterCopyInfo
	// SubscriptionSettings carries outputs.api.subscriptions (#927).
	apigen.SubscriptionSettings
}

// HasUploads reports whether an endpoint's input has file parts (D81).
func (o *APIOutput) HasUploads() bool {
	for _, endpoint := range o.Endpoints {
		if len(endpoint.Uploads) > 0 {
			return true
		}
	}
	return false
}

// DropsUndeclaredKeys reports whether the router drops an input's
// undeclared keys itself for any endpoint (InputShape, D87).
func (o *APIOutput) DropsUndeclaredKeys() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.InputShape != nil {
			return true
		}
	}
	return false
}

// HasDownloadsAny reports whether an endpoint, manual or not, answers a
// FileDownload (D81).
func (o *APIOutput) HasDownloadsAny() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Download != nil {
			return true
		}
	}
	return false
}

// ReadsBodyLimits reports whether buildRouter reads an operation's
// RouterOptions.bodyLimits entry: every mounted operation's but a
// @manualRouteRegistration one's, whose handler reads its own body. The
// router declares the constant it reads them through only then, so a
// consumer's noUnusedLocals finds none unused.
func (o *APIOutput) ReadsBodyLimits() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.IdentityOperation != "" || !endpoint.ManualRouteRegistration {
			return true
		}
	}
	return false
}

// HasManualRoutes reports whether any operation is @manualRouteRegistration.
func (o *APIOutput) HasManualRoutes() bool {
	return len(o.ManualEndpoints) > 0
}

// BehaviorRoutes are the behavior operations the router mounts (D103), in
// the order of Endpoints.
func (o *APIOutput) BehaviorRoutes() []*BehaviorRoute {
	var out []*BehaviorRoute
	for _, endpoint := range o.Endpoints {
		if endpoint.Behavior != nil {
			out = append(out, endpoint.Behavior)
		}
	}
	return out
}

// BehaviorsOnFields reports whether every behavior operation the API serves
// is a field's (D103), as router.ts's and the README's prose say; one of a
// use a table implements is the table's.
func (o *APIOutput) BehaviorsOnFields() bool {
	for _, route := range o.BehaviorRoutes() {
		if route.Member != route.Use {
			return false
		}
	}
	return true
}

// TableRoutes are the table operations the router mounts (D106), in route
// order.
func (o *APIOutput) TableRoutes() []*TableRoute {
	var out []*TableRoute
	for _, endpoint := range o.Endpoints {
		if endpoint.Table != nil {
			out = append(out, endpoint.Table)
		}
	}
	return out
}

// HasTableOperations reports whether the API has an operation marked
// @tableOperation (D106), which the router serves from
// RouterOptions.orm.
func (o *APIOutput) HasTableOperations() bool {
	return len(o.TableRoutes()) > 0
}

// TableHandlers are the runtime's handlers the router mounts its table
// operations with, each once, sorted.
func (o *APIOutput) TableHandlers() []string {
	handlers := map[string]struct{}{}
	for _, route := range o.TableRoutes() {
		handlers[route.Handler()] = struct{}{}
		if check := route.CheckHandler(); check != "" {
			handlers[check] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(handlers))
}

// RouterNeedsORM reports whether the router runs operations through
// RouterOptions.orm, the repositories of the API's database: a table's
// behavior operations (D103), the table operations (D106) and a version
// graph's operations (D138), which read the root and the graph's refs
// through them, a table's references and files (#723), the active grants
// (#735), and a table's share links and invitations (#1360).
func (o *APIOutput) RouterNeedsORM() bool {
	return o.HasBehaviors() || o.HasTableOperations() || o.HasGraphs() || o.HasRowFeatures() || o.HasAccessGrants() || o.HasShareLinks() || o.HasInvitations()
}

// ORMOperations names what the router runs through RouterOptions.orm, with
// the decisions that say so: "the behavior operations", "D103".
func (o *APIOutput) ORMOperations() (what, decisions string) {
	var names, ids []string
	if o.HasBehaviors() {
		names, ids = append(names, "the behavior operations"), append(ids, "D103")
	}
	if o.HasTableOperations() {
		names, ids = append(names, "the table operations"), append(ids, "D106")
	}
	if o.HasGraphs() {
		names, ids = append(names, "the graph operations"), append(ids, "D138")
	}
	if o.HasRowFeatures() {
		names, ids = append(names, "the references and files"), append(ids, "#723")
	}
	if o.HasAccessGrants() {
		names, ids = append(names, "the active grants"), append(ids, "#735")
	}
	switch links, invitations := o.HasShareLinks(), o.HasInvitations(); {
	case links && invitations:
		names, ids = append(names, "the share links and invitations"), append(ids, "#1360")
	case links:
		names, ids = append(names, "the share links"), append(ids, "#1360")
	case invitations:
		names, ids = append(names, "the invitations"), append(ids, "#1360")
	}
	switch len(names) {
	case 0:
		return "the behavior operations", "D103"
	case 1:
		return names[0], ids[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1], strings.Join(ids, ", ")
}

// ORMRuns is what the router runs through RouterOptions.orm, as a
// sentence names it: "the behavior operations".
func (o *APIOutput) ORMRuns() string {
	what, _ := o.ORMOperations()
	return what
}

// ORMDecisions are the decisions that route operations through
// RouterOptions.orm: "D103".
func (o *APIOutput) ORMDecisions() string {
	_, decisions := o.ORMOperations()
	return decisions
}

// ImplementsPages reports whether an operation the implementation writes,
// or a @manualRouteRegistration one, is @paginated (D60): interfaces.ts
// then imports the runtime's Page and PageRequest. A paged behavior, table
// or moderation operation, or one of the webhook endpoints, is the router's
// alone.
func (o *APIOutput) ImplementsPages() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Page != nil && endpoint.Behavior == nil && endpoint.Table == nil && endpoint.Moderation == nil && endpoint.WebhookEndpoint == nil {
			return true
		}
	}
	return false
}

// ImplementsUnpagedSorts reports whether an implemented operation declares
// SortBy without @paginated: interfaces.ts then imports PageSort.
func (o *APIOutput) ImplementsUnpagedSorts() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Sort != nil && endpoint.Behavior == nil && endpoint.Table == nil {
			return true
		}
	}
	return false
}

// HasBehaviors reports whether the API serves a table's behavior
// operations (D103): RouterOptions then takes orm, the repositories of the
// API's database, which run them.
func (o *APIOutput) HasBehaviors() bool {
	return len(o.BehaviorRoutes()) > 0
}

// BehaviorsTakeOptional reports whether a behavior operation the API
// serves takes an optional member (D104), whose null its handler leaves out
// with behaviorParams.
func (o *APIOutput) BehaviorsTakeOptional() bool {
	for _, route := range o.BehaviorRoutes() {
		if len(route.Optional) > 0 {
			return true
		}
	}
	return false
}

// BehaviorsTakePreconditions reports whether a behavior operation the API
// serves takes the caller's preconditions (D16, D104), which its handler
// leaves out of the parameters with behaviorParams and presents with
// behaviorPreconditions.
func (o *APIOutput) BehaviorsTakePreconditions() bool {
	for _, route := range o.BehaviorRoutes() {
		if route.Preconditions {
			return true
		}
	}
	return false
}

// FilteredEndpoints are the endpoints whose filter the router reads and
// hands an implementation (D106): every filtered endpoint but a
// @manualRouteRegistration one, whose handler reads its own, and a table
// operation, whose handler takes the filter as the router read it.
func (o *APIOutput) FilteredEndpoints() []EndpointInfo {
	var filtered []EndpointInfo
	for _, endpoint := range o.Endpoints {
		if endpoint.Filter != nil && !endpoint.ManualRouteRegistration && endpoint.Table == nil {
			filtered = append(filtered, endpoint)
		}
	}
	return filtered
}

// ReadsFilters reports whether the router reads a request's filter
// (D106): for an implementation, or for a table operation's list.
func (o *APIOutput) ReadsFilters() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Filter != nil && !endpoint.ManualRouteRegistration {
			return true
		}
	}
	return false
}

// FilterTypeNames are the filter types of the endpoints the router reads
// a filter for, which it imports from interfaces.ts, sorted.
func (o *APIOutput) FilterTypeNames() []string {
	names := map[string]struct{}{}
	for _, endpoint := range o.FilteredEndpoints() {
		names[endpoint.Filter.TypeName] = struct{}{}
	}
	return slices.Sorted(maps.Keys(names))
}

// ResponseHeadersProperty is the member of Implementations that names the
// headers every route of the router adds to its answer (#1051).
const ResponseHeadersProperty = "responseHeaders"

// NamesResponseHeaders reports whether Implementations holds the
// responseHeaders member, which buildRouter hands the runtime as
// RouterRuntimeOptions.responseHeaders (#1051): every API but one with an
// operation class whose own member has that name, ResponseHeaders, which
// keeps the member for its implementation.
func (o *APIOutput) NamesResponseHeaders() bool {
	return !slices.ContainsFunc(o.Namespaces, func(namespace NamespaceInfo) bool {
		return namespace.Property == ResponseHeadersProperty
	})
}

// InterfaceRuntimeTypes are the types interfaces.ts imports from the
// runtime's main entry, sorted: the result and the context of every
// method, the headers Implementations may name for every answer (#1051), a
// download's file (D81), a page and its request (D60), and the filters of
// the shapes the filtered endpoints' fields have (D106).
func (o *APIOutput) InterfaceRuntimeTypes() []string {
	types := map[string]struct{}{"OperationResult": {}, "RequestContext": {}}
	if o.NamesResponseHeaders() {
		types["ResponseHeaders"] = struct{}{}
	}
	if o.HasDownloads {
		types["FileDownload"] = struct{}{}
	}
	if o.ImplementsPages() {
		types["Page"] = struct{}{}
		types["PageRequest"] = struct{}{}
	}
	if o.ImplementsUnpagedSorts() {
		types["PageSort"] = struct{}{}
	}
	for _, endpoint := range o.FilteredEndpoints() {
		for _, field := range endpoint.Filter.Fields {
			types[field.Shape+"Filter"] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(types))
}

// OperationTableType is the type router.ts holds its operation table to:
// the runtime's OperationSpec, with a filtered operation's FilterSpec
// (D106), a paged one's PageSpec (D60), and an unpaged sorted one's
// SortSpec, which the router reads beside it.
func (o *APIOutput) OperationTableType() string {
	var members []string
	if o.HasFilters {
		members = append(members, "readonly filter?: FilterSpec")
	}
	if o.HasPages {
		members = append(members, "readonly page?: PageSpec")
	}
	if o.HasUnpagedSorts {
		members = append(members, "readonly sort?: SortSpec")
	}
	if len(members) == 0 {
		return "OperationSpec"
	}
	return "OperationSpec & { " + strings.Join(members, "; ") + " }"
}

// RuntimeImport is router.ts's import from the runtime's main entry: the
// helpers of the behavior operations' handlers (D103, D104), the page
// helpers (D60), the filter reader (D106), the dropper of undeclared keys
// (D87), the graph operations' handlers (D138) and the table operations'
// handlers (D106) the router calls, and the types of the operation table,
// of the graph operations' and of the table operations'.
func (o *APIOutput) RuntimeImport() string {
	var values []string
	if o.HasBehaviors() {
		values = append(values, "behaviorCaller", "behaviorOperation")
		if o.BehaviorsTakeOptional() || o.BehaviorsTakePreconditions() {
			values = append(values, "behaviorParams")
		}
		if o.BehaviorsTakePreconditions() {
			values = append(values, "behaviorPreconditions")
		}
	}
	if o.HasBatches() {
		values = append(values, "batchCheck", "batchOperation")
	}
	if o.HasPages && o.HasSortedPages {
		values = append(values, "bindPage")
	}
	if o.DropsUndeclaredKeys() {
		values = append(values, "declaredKeysOnly")
	}
	values = append(values, o.GraphHandlers()...)
	if o.ReadsFilters() {
		values = append(values, "readFilter")
	}
	if o.HasPages {
		values = append(values, "readPage")
	}
	if o.HasUnpagedSorts {
		values = append(values, "readSort")
	}
	if o.HasAccessGrants() {
		values = append(values, "accessGrantsOperation")
	}
	if o.HasRowFeatures() {
		values = append(values, "rowFeatureOperation")
	}
	if o.HasShareLinks() {
		values = append(values, "shareLinkOperation")
	}
	if o.HasInvitations() {
		values = append(values, "invitationOperation")
	}
	values = append(values, o.TableHandlers()...)
	if o.HasTriage() {
		values = append(values, "triageOperation")
	}
	if o.HasErasure() {
		values = append(values, "dispatchErasureOperation")
	}
	if o.HasModeration() {
		values = append(values, "moderationOperation")
	}
	var types []string
	if o.HasAccessGrants() {
		types = append(types, "AccessGrantsOperation")
	}
	if o.HasShareLinks() {
		types = append(types, "ShareLinkOperation")
	}
	if o.HasInvitations() {
		types = append(types, "InvitationOperation")
	}
	if o.HasErasure() {
		types = append(types, "ErasureExecutor", "ErasureOperationDescriptor")
	}
	if o.Identity != nil {
		types = append(types, "Authenticator")
	}
	if o.RowFeatureBucket() != "" {
		if o.RowFeatureBucketContentAddressed() {
			types = append(types, "ContentBucket")
		} else {
			types = append(types, "Bucket")
		}
	}
	if o.HasFilters {
		types = append(types, "FilterSpec")
	}
	if o.HasGraphs() {
		types = append(types, "GraphOperation", "GraphSet")
	}
	types = append(types, "OperationSpec")
	if o.HasPages {
		types = append(types, "PageSpec")
	}
	if o.HasPrincipalRateLimit {
		types = append(types, "PrincipalRateLimitStore")
	}
	if o.HasRowFeatures() {
		types = append(types, "RowFeatureOperation")
	}
	if o.HasUnpagedSorts {
		types = append(types, "SortSpec")
	}
	if o.HasTableOperations() {
		types = append(types, "TableOperation")
	}
	if o.HasTriage() {
		types = append(types, "TriageInbound", "TriageOperation")
	}
	if o.HasImporters() {
		types = append(types, "Imports")
	}
	if o.HasModeration() {
		types = append(types, "ModerationRouteOp", "ModerationService")
	}
	if len(values) == 0 {
		return "import type { " + strings.Join(types, ", ") + " } from " + tsString(o.RuntimePackage) + ";"
	}
	for _, name := range types {
		values = append(values, "type "+name)
	}
	return "import { " + strings.Join(values, ", ") + " } from " + tsString(o.RuntimePackage) + ";"
}

// HasManualMounts reports whether the router mounts any endpoint with
// mountManualOperation: a @manualRouteRegistration operation or one of the
// user model's.
func (o *APIOutput) HasManualMounts() bool {
	return o.HasManualRoutes() || (o.Identity != nil && o.Identity.Routes > 0)
}

// Options configures TypeScript REST API generation.
type Options struct {
	SchemaName string
	// Dependencies are the loaded dependency schemas, used to find the
	// package that owns an imported input or output type.
	Dependencies map[string]*ir.Schema
	// Naming supplies the npm scope, the runtime and scalar package names
	// and the package author. Empty fields fall back to naming.Default().
	Naming naming.Naming
	Clock  codegen.Clock
	// AuthDB is the schema the API's config names as its authDb, loaded,
	// or nil when it names none. When it has a User table the API has the
	// user model (D50), and the router authenticates with the identity
	// runtime.
	AuthDB *ir.Schema
	// MCP is outputs.api.mcp: the router serves the API's visible @mcp
	// tools at POST /api/mcp (D81).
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

// Generate produces the TypeScript API package metadata from the endpoints
// apigen extracted (the same APIOutput the Go server and the SDKs read, so
// the OpenAPI document carries every registered hook's edits). Returns
// (nil, nil) when the schema declares no operations.
func Generate(schema *ir.Schema, apiOutput *apigen.APIOutput, opts Options) (*APIOutput, error) {
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}
	opts.Naming = opts.Naming.OrDefault()
	if apiOutput == nil || len(apiOutput.Endpoints) == 0 {
		return nil, nil
	}

	for _, ep := range apiOutput.Endpoints {
		// The TypeScript runtime counts the principal its gate admits, the
		// core key's (D131); an extension's key reads another, which only
		// its Go readers know.
		if ep.PrincipalRateLimited() && ep.RateLimitKey != ir.RateLimitKeyPrincipal {
			return nil, fmt.Errorf("tsrestgen: operation %s.%s: @rateLimit key %q is an extension's, which only Go routers read; the TypeScript router counts per 'ip' or 'principal'", ep.Namespace, ep.Name, ep.RateLimitKey)
		}
	}
	if err := checkEventSinksResolved(schema); err != nil {
		return nil, err
	}

	b := newBuilder(schema, opts)
	output := &APIOutput{
		HasPrincipalRateLimit: apiOutput.HasPrincipalRateLimit,
		IdempotencyTable:      apiOutput.IdempotencyTable,
		SchemaName:            opts.SchemaName,
		PackageName:           opts.Naming.NpmAPIPackage(opts.SchemaName),
		TypesPackage:          opts.Naming.NpmTypesPackage(opts.SchemaName),
		RuntimePackage:        opts.Naming.HTTPRuntimeNpmPackage,
		ScalarPackage:         opts.Naming.ScalarNpmPackage + "/scalars",
		Author:                opts.Naming.PackageAuthor,
		HonoVersion:           opts.Naming.TypeScript.HonoVersionOr(HonoVersion),
		TSVersion:             TypeScriptVersion,
		Timestamp:             opts.Clock.RFC3339(),
		OpenAPISpecRaw:        apiOutput.OpenAPISpecRaw,
		HasServiceCallers:     apiOutput.HasServiceCallers,
		PermissionCatalogJSON: apiOutput.PermissionCatalogJSON,

		ImplementationPackage: opts.Naming.NpmImplementationPackage(opts.SchemaName),
		PGPeerRange:           PGPeerRange,
		PGTypesVersion:        PGTypesVersion,
		NodeTypesVersion:      NodeTypesVersion,
		Jobs:                  jobsOf(schema),
		Workers:               workersOf(schema, opts.Dependencies),
	}

	if opts.AuthDB != nil && opts.AuthDB.UserTable() != nil && (apiOutput.Auth.User == nil || apiOutput.Auth.Identity) {
		output.Identity = &IdentityInfo{
			AuthDB:           opts.AuthDB.Name,
			DescriptorModule: opts.Naming.NpmTypesPackage(opts.AuthDB.Name) + "/identity",
			HasRoles:         opts.AuthDB.UserRoleTable() != nil,
			Registration:     registrationLiteral(apiOutput.Registration),
			RoleReview:       roleReviewLiteral(apiOutput.RoleReview),
			ExternalSignIn:   apigen.ExternalUsers(apiOutput.Provider),
			Directory:        apigen.DirectoryUsers(apiOutput.Provider),
			DirectoryTeams:   opts.AuthDB.TeamTable() != nil,
		}
		output.Identity.EmailConfirmation = apigen.IdentityEmailConfirmation(schema)
		output.Identity.NoPasswords = schema.NoPasswords()
		if cfg := apigen.IdentityOAuth(schema); cfg != nil {
			output.Identity.OAuth = oauthLiteral(cfg)
			output.Identity.OAuthAdministration = apigen.IdentityOAuthAdministration(schema)
		}
	}

	if tsProvider, ok := apiOutput.Provider.(apigen.TypeScriptAuthProvider); ok {
		files, exports, err := tsProvider.TypeScriptFiles(apiOutput)
		if err != nil {
			return nil, fmt.Errorf("tsrestgen: auth provider %s: %w", apiOutput.Provider.Name(), err)
		}
		output.AuthProviderFiles = files
		output.AuthProviderExports = exports
	}

	output.TableBehaviors = databaseHasTableBehaviors(schema, opts)
	output.BehaviorSignals = databaseEmitsSignals(schema, opts)
	populateTenancy(output, schema, opts)

	keyOf, err := operationKeys(apiOutput.Endpoints)
	if err != nil {
		return nil, err
	}
	byNamespace := map[string]*NamespaceInfo{}
	webhookProviders := map[string]struct{}{}
	filterTableCache := map[string]map[string]*sqlutil.TableModel{}
	// The operation each batch and export runs, by their keys.
	repeats := map[string]string{}
	var moderationOperations []*ir.ModerationOperation
	var erasureOperations []*ir.ErasureOperation
	for _, ep := range apiOutput.Endpoints {
		// The user model's operations are the identity runtime's (D50): the
		// implementation interfaces leave them out, and the router mounts
		// each with the runtime's handler.
		if ep.IdentityOperation != "" {
			if output.Identity == nil {
				return nil, fmt.Errorf("tsrestgen: operation %s.%s is the user model's %s, which the identity runtime serves from the User table of the API's authDb (%s); Options.AuthDB holds none", ep.Namespace, ep.Name, ep.IdentityOperation, authDBName(schema))
			}
			endpoint := b.identityEndpoint(ep)
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			output.Identity.Routes++
			continue
		}
		// A batch (#819) and an export (#820) run through the handler of
		// the operation they repeat, and have no implementation method.
		if op := ep.Operation; op != nil && (op.BatchOperation != nil || op.ExportOperation != nil) {
			endpoint, err := b.repeatedEndpoint(ep)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			row := ep
			row.Name = schema.RepeatedOperation(op).Name
			repeats[endpoint.Key] = keyOf(row)
			output.Endpoints = append(output.Endpoints, endpoint)
			continue
		}
		// A behavior operation runs through the database's repositories
		// (D103): the implementation interfaces leave it out too, and the
		// router mounts it with a handler that calls the repository.
		if op := ep.BehaviorOperation(); op != nil {
			endpoint, err := b.behaviorEndpoint(ep, op)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			if endpoint.WebhookProvider != "" {
				webhookProviders[endpoint.WebhookProvider] = struct{}{}
			}
			continue
		}
		// A table operation runs through the database's repositories too
		// (D106), with the runtime's handler of its kind and no
		// implementation method: the interfaces leave it out, and the
		// router mounts it over RouterOptions.orm.
		// A graph operation runs through the graph's facade (D138), with
		// the runtime's handler of the operation and no implementation
		// method: the interfaces leave it out, and the router mounts it
		// over RouterOptions.orm and RouterOptions.graphs.
		if op := ep.GraphOperation(); op != nil {
			endpoint, err := b.graphEndpoint(ep, op, output)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			continue
		}
		// A row feature operation runs through the database's references
		// and attachments (#723), with the runtime's handler and no
		// implementation method: the interfaces leave it out, and the
		// router mounts it over RouterOptions.orm.
		if ep.Operation != nil && ep.Operation.RowFeatureOperation != nil {
			endpoint, err := b.rowFeatureEndpoint(ep, ep.Operation.RowFeatureOperation)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			continue
		}
		// The active grants run through the database's repositories (#735),
		// with the runtime's handler and no implementation method: the
		// interfaces leave it out, and the router mounts it over
		// RouterOptions.orm.
		if ep.Operation != nil && ep.Operation.AccessGrantsOperation != nil {
			endpoint, err := b.accessGrantsEndpoint(ep, ep.Operation.AccessGrantsOperation)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			continue
		}
		// A table's share links and invitations run through the database's
		// repositories (#1360), with the runtime's handlers and no
		// implementation method, as the active grants do.
		if ep.Operation != nil && (ep.Operation.ShareLinkOperation != nil || ep.Operation.InvitationOperation != nil) {
			endpoint, err := b.shareEndpoint(ep)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			continue
		}
		// A triage operation runs through the inbound path (#746), with
		// the runtime's handler and no implementation method: the
		// interfaces leave it out, and the router mounts it over
		// RouterOptions.inbound.
		if ep.Operation != nil && ep.Operation.TriageOperation != nil {
			endpoint, err := b.triageEndpoint(ep, ep.Operation.TriageOperation)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			output.HasPages = output.HasPages || endpoint.Page != nil
			continue
		}
		if ep.Operation != nil && ep.Operation.ErasureOperation != nil {
			erasureOperations = append(erasureOperations, ep.Operation.ErasureOperation)
			endpoint, err := b.erasureEndpoint(ep, ep.Operation.ErasureOperation)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			continue
		}
		if ep.Operation != nil && ep.Operation.ModerationOperation != nil {
			moderationOperations = append(moderationOperations, ep.Operation.ModerationOperation)
			endpoint, err := b.moderationEndpoint(ep, ep.Operation.ModerationOperation)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			output.HasPages = output.HasPages || endpoint.Page != nil
			continue
		}
		// An operation of the webhook endpoints runs through the runtime's
		// service (#821), with no implementation method: the interfaces
		// leave it out, and the router mounts it over
		// RouterOptions.webhookEndpoints.
		if ep.Operation != nil && ep.Operation.WebhookEndpointOperation != nil {
			endpoint, err := b.webhookEndpoint(ep, ep.Operation.WebhookEndpointOperation)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			output.HasPages = output.HasPages || endpoint.Page != nil
			if set := schema.WebhookEndpointSet(); set != nil {
				output.webhookEndpointManage = set.WebhookEndpointOperations.ManagePermission
			}
			continue
		}
		if ep.ImportOperation() != nil {
			endpoint, err := b.importEndpoint(ep)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			continue
		}
		if ep.Operation != nil && ep.Operation.TableOperation != nil {
			endpoint, err := b.tableEndpoint(ep, ep.Operation.TableOperation)
			if err != nil {
				return nil, err
			}
			endpoint.Key = keyOf(ep)
			output.Endpoints = append(output.Endpoints, endpoint)
			output.HasPages = output.HasPages || endpoint.Page != nil
			output.HasSortedPages = output.HasSortedPages || (endpoint.Page != nil && endpoint.Page.Sort != nil)
			output.HasFilters = output.HasFilters || endpoint.Filter != nil
			continue
		}
		endpoint, err := b.endpoint(ep)
		if err != nil {
			return nil, err
		}
		endpoint.Key = keyOf(ep)
		output.Endpoints = append(output.Endpoints, endpoint)
		output.HasPages = output.HasPages || endpoint.Page != nil
		output.HasSortedPages = output.HasSortedPages || (endpoint.Page != nil && endpoint.Page.Sort != nil)
		output.HasUnpagedSorts = output.HasUnpagedSorts || endpoint.Sort != nil
		output.HasFilters = output.HasFilters || endpoint.Filter != nil
		output.HasDownloads = output.HasDownloads || (endpoint.Download != nil && !endpoint.ManualRouteRegistration)
		if endpoint.WebhookProvider != "" {
			webhookProviders[endpoint.WebhookProvider] = struct{}{}
		}
		if endpoint.ManualRouteRegistration {
			output.ManualEndpoints = append(output.ManualEndpoints, endpoint)
			continue
		}
		ns, ok := byNamespace[endpoint.Namespace]
		if !ok {
			ns = &NamespaceInfo{
				Name:          endpoint.Namespace,
				InterfaceName: codegen.ToPascalCase(endpoint.Namespace) + "Implementation",
				Property:      endpoint.NamespaceProperty,
			}
			byNamespace[endpoint.Namespace] = ns
		}
		ns.Endpoints = append(ns.Endpoints, endpoint)
		if fc, ok := buildFilterCopy(schema, opts.Dependencies, ep, endpoint, filterTableCache); ok {
			output.FilterCopies = append(output.FilterCopies, fc)
		}
	}
	if err := output.bindRepeated(repeats); err != nil {
		return nil, err
	}
	if err := b.setModeration(output, moderationOperations); err != nil {
		return nil, err
	}
	if err := b.setErasure(output, erasureOperations); err != nil {
		return nil, err
	}
	if err := output.importersOf(b, apiOutput, opts.Importers); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(byNamespace)) {
		ns := *byNamespace[name]
		if len(ns.Endpoints) > 0 {
			allPublic := true
			for _, ep := range ns.Endpoints {
				if !ep.PublicRoute {
					allPublic = false
				}
				if ep.PublicAllowTenantGlobalDB {
					ns.AllowTenantGlobalDB = true
				}
			}
			ns.AllPublic = allPublic
		}
		output.Namespaces = append(output.Namespaces, ns)
	}
	for _, ep := range output.Endpoints {
		if ep.PublicAllowTenantGlobalDB {
			output.HasPublicAllowTenantGlobalDB = true
			break
		}
	}
	output.WebhookProviders = slices.Sorted(maps.Keys(webhookProviders))

	output.TypeImports = b.packageImports(b.typeImports)
	output.RouterTypeImports = b.packageImports(b.routerTypeImports)
	output.ValidatorImports = b.packageImports(b.validatorImports)
	output.StateMachineImports = b.packageImports(b.stateMachineImports)
	for symbol := range b.scalarImports {
		b.routerScalarImports[symbol] = struct{}{}
	}
	// A filter's value types are interfaces.ts's alone (D106).
	for symbol := range b.filterScalarImports {
		b.scalarImports[symbol] = struct{}{}
	}
	output.ScalarImports = slices.Sorted(maps.Keys(b.scalarImports))
	output.RouterScalarImports = slices.Sorted(maps.Keys(b.routerScalarImports))
	peers := map[string]struct{}{}
	for pkg := range b.typeImports {
		peers[pkg] = struct{}{}
	}
	for pkg := range b.validatorImports {
		peers[pkg] = struct{}{}
	}
	for pkg := range b.stateMachineImports {
		peers[pkg] = struct{}{}
	}
	peers[output.TypesPackage] = struct{}{}
	output.PeerPackages = slices.Sorted(maps.Keys(peers))

	output.ConformanceTrace = opts.ConformanceTrace
	if opts.Subscriptions != nil {
		output.Subscriptions = opts.Subscriptions
	} else {
		output.Subscriptions = apiOutput.Subscriptions
	}
	if opts.MCP {
		mcp, err := mcpInfo(output, apiOutput, opts.Clock)
		if err != nil {
			return nil, err
		}
		mcp.Instructions = opts.MCPInstructions
		output.MCP = mcp
		output.MCPEventSettings = mcpEventSettings(apiOutput)
	}
	return output, nil
}

type builder struct {
	schema   *ir.Schema
	opts     Options
	depNames []string

	typeImports         map[string]map[string]struct{}
	routerTypeImports   map[string]map[string]struct{}
	validatorImports    map[string]map[string]struct{}
	stateMachineImports map[string]map[string]struct{}
	scalarImports       map[string]struct{}
	// routerScalarImports are the scalars router.ts imports beside
	// scalarImports: the behavior operations' keys (D103).
	routerScalarImports map[string]struct{}
	// filterScalarImports are the scalars interfaces.ts imports beside
	// scalarImports: the types of the filters' values (D106), which
	// router.ts does not name.
	filterScalarImports map[string]struct{}
}

func newBuilder(schema *ir.Schema, opts Options) *builder {
	depNames := make([]string, 0, len(opts.Dependencies))
	for name := range opts.Dependencies {
		depNames = append(depNames, name)
	}
	sort.Strings(depNames)
	return &builder{
		schema:              schema,
		opts:                opts,
		depNames:            depNames,
		typeImports:         map[string]map[string]struct{}{},
		routerTypeImports:   map[string]map[string]struct{}{},
		validatorImports:    map[string]map[string]struct{}{},
		stateMachineImports: map[string]map[string]struct{}{},
		scalarImports:       map[string]struct{}{},
		routerScalarImports: map[string]struct{}{},
		filterScalarImports: map[string]struct{}{},
	}
}

// operationKeys returns each endpoint's key in the router's flat tables
// (EndpointInfo.Key): its name, unless an endpoint of another namespace
// has the same name, when it is the namespace's camelCase name and the
// name in PascalCase (statusTransition in order and in shipment, the
// behavior operations of two tables (D103), are orderStatusTransition and
// shipmentStatusTransition). It refuses two endpoints that would take one
// key.
func operationKeys(endpoints []apigen.EndpointInfo) (func(apigen.EndpointInfo) string, error) {
	namespaces := map[string]map[string]struct{}{}
	for _, ep := range endpoints {
		name := tsutil.ToCamelCase(ep.Name)
		if namespaces[name] == nil {
			namespaces[name] = map[string]struct{}{}
		}
		namespaces[name][ep.Namespace] = struct{}{}
	}
	keyOf := func(ep apigen.EndpointInfo) string {
		name := tsutil.ToCamelCase(ep.Name)
		if len(namespaces[name]) < 2 {
			return name
		}
		return codegen.ToCamelCase(ep.Namespace) + codegen.ToPascalCase(name)
	}
	taken := map[string]apigen.EndpointInfo{}
	for _, ep := range endpoints {
		key := keyOf(ep)
		if prev, clash := taken[key]; clash {
			return nil, fmt.Errorf("tsrestgen: operations %s.%s and %s.%s both key the router's operation table as %s, since operations of several namespaces are named %s; rename one", prev.Namespace, prev.Name, ep.Namespace, ep.Name, key, tsutil.ToCamelCase(prev.Name))
		}
		taken[key] = ep
	}
	return keyOf, nil
}

// databaseOf is the API's database (its authDb, or its one DB dependency)
// as opts holds it loaded, or nil.
func databaseOf(schema *ir.Schema, opts Options) *ir.Schema {
	db, _, ok := schema.Database()
	if !ok {
		return nil
	}
	if opts.AuthDB != nil && opts.AuthDB.Name == db {
		return opts.AuthDB
	}
	return opts.Dependencies[db]
}

// databaseHasTableBehaviors reports whether the API's database, as opts
// holds it loaded, has a table that composes behaviors (D103).
func databaseHasTableBehaviors(schema *ir.Schema, opts Options) bool {
	_, _, found := databaseOf(schema, opts).FindTableBehavior()
	return found
}

// databaseEmitsSignals reports whether a table of the API's database, as
// opts holds it loaded, composes a behavior that declares signals (#1169).
func databaseEmitsSignals(schema *ir.Schema, opts Options) bool {
	db := databaseOf(schema, opts)
	if db == nil {
		return false
	}
	for _, name := range slices.Sorted(maps.Keys(db.Types)) {
		for _, ref := range db.Types[name].TableBehaviors() {
			if registry.EmitsSignals(ref.Name) {
				return true
			}
		}
	}
	return false
}

// tenantDatabaseOf finds the API's tenant-bearing DB schema across authDb,
// its primary DB dependency, and sorted dependency schemas (#923).
func tenantDatabaseOf(schema *ir.Schema, opts Options) *ir.Schema {
	seen := map[string]bool{}
	check := func(db *ir.Schema) *ir.Schema {
		if db == nil || db.Kind != ir.SchemaKindDB || seen[db.Name] {
			return nil
		}
		seen[db.Name] = true
		if db.HasTenancy() {
			return db
		}
		for _, td := range db.Types {
			if td != nil && td.TenantScoped {
				return db
			}
		}
		return nil
	}
	if db := check(opts.AuthDB); db != nil {
		return db
	}
	if db := check(databaseOf(schema, opts)); db != nil {
		return db
	}
	for _, name := range slices.Sorted(maps.Keys(opts.Dependencies)) {
		if db := check(opts.Dependencies[name]); db != nil {
			return db
		}
	}
	return nil
}

// populateTenancy inspects schema.Tenancy and dependent DB schemas to fill
// tenancy fields and @tenantGlobal repository members on output (#923).
func populateTenancy(output *APIOutput, schema *ir.Schema, opts Options) {
	if schema == nil {
		return
	}
	tenantDB := tenantDatabaseOf(schema, opts)
	if tenantDB != nil {
		output.DatabaseHasTenancy = true
	}
	if schema.Tenancy != nil {
		output.HasTenancy = true
		mode := schema.Tenancy.Resolve
		if mode == "" {
			mode = ir.TenancyResolveHost
		}
		output.TenancyMode = mode
		output.FailClosedOnUnknownHost = schema.Tenancy.FailsClosedOnUnknownHost()
		output.TenancyIssuerClaim = schema.Tenancy.IssuerClaim
	}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		if set.PublicAllowTenantGlobalDB {
			output.HasPublicAllowTenantGlobalDB = true
			break
		}
		for _, op := range set.Operations {
			if op != nil && op.PublicAllowTenantGlobalDB {
				output.HasPublicAllowTenantGlobalDB = true
				break
			}
		}
		if output.HasPublicAllowTenantGlobalDB {
			break
		}
	}
	db := databaseOf(schema, opts)
	if db == nil {
		db = tenantDB
	}
	if db != nil {
		var globals []string
		for _, td := range sqlutil.TableTypes(db) {
			if td.BehaviorTable != nil || td.RowTable != nil || td.SearchIndex {
				continue
			}
			if td.TenantGlobal && !td.TenantScoped {
				globals = append(globals, tsgen.RepositoryMember(td.Name))
			}
		}
		slices.Sort(globals)
		output.TenantGlobalTables = globals
	}
}

// operationSetOf returns the OperationSet in schema containing op, or nil.
func operationSetOf(schema *ir.Schema, op *ir.FieldDef) *ir.OperationSet {
	if schema == nil || op == nil {
		return nil
	}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, member := range set.Operations {
			if member == op {
				return set
			}
		}
	}
	return nil
}

// useMember is the repository's member the operations of the use op names
// sit under, as tsgen names it (behaviorlayout.UseMember): the use's field,
// or the behavior's storage key in camel case for a use the table
// implements, read from the API's database; the use's id in camel case
// when the database is not loaded.
func (b *builder) useMember(op *ir.BehaviorOperation) string {
	if db := databaseOf(b.schema, b.opts); db != nil {
		if td := db.Types[op.Type]; td != nil {
			for _, ref := range td.TableBehaviors() {
				if ref.UseID() == op.Use {
					return behaviorlayout.UseMember(ref)
				}
			}
		}
	}
	return tsutil.ToCamelCase(op.Use)
}

// preconditionsField reports whether field is the preconditions member of
// the behavior operation op's input (D16, D104): the member the loader adds,
// named preconditions and typed by the table's <Table>Preconditions, which
// holds each use's precondition by its use id.
func preconditionsField(field *ir.FieldDef, op *ir.BehaviorOperation) bool {
	return field.Name == PreconditionsMember && field.TypeRef.Name == op.Type+"Preconditions" && !field.TypeRef.IsArray && !field.TypeRef.IsMap
}

// identifierPattern matches a TypeScript identifier a member access can
// name after a dot.
var identifierPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// behaviorEndpoint is a behavior operation (D103) as the router mounts it:
// its route, its key parameter, its input and its result, decoded as an
// implemented endpoint's, and the repository method it runs through. Its
// types are rendered by a builder of their own, so they add no import to
// interfaces.ts, which has no method for it: its input's validators, its
// result (the handler's cast) and its key's scalar go to router.ts alone.
func (b *builder) behaviorEndpoint(ep apigen.EndpointInfo, op *ir.BehaviorOperation) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	route := &BehaviorRoute{
		Set:        behaviorSet(b.schema, ep.Operation),
		Database:   op.Database,
		Type:       op.Type,
		Use:        op.Use,
		Behavior:   op.Behavior,
		Operation:  op.Operation,
		Repository: codegen.LowerFirst(op.Type),
		Member:     b.useMember(op),
		View:       op.View,
	}
	for _, member := range []string{route.Repository, route.Member, route.Operation} {
		if !identifierPattern.MatchString(member) {
			return endpoint, fmt.Errorf("tsrestgen: behavior operation %s.%s runs %s's %s %s, and the repository's member %q is no identifier the router can call it by", ep.Namespace, ep.Name, op.Type, op.Use, op.Operation, member)
		}
	}
	if op.Table {
		// An operation of the table as a whole (D104) is routed with no
		// key: the repository's method takes none.
		route.Table = true
	} else {
		key := slices.IndexFunc(endpoint.PathParams, func(p ParamInfo) bool { return p.Name == op.Key })
		if key < 0 {
			return endpoint, fmt.Errorf("tsrestgen: behavior operation %s.%s is routed at %s %s, which has no path parameter %s, the key of %s", ep.Namespace, ep.Name, endpoint.Method, endpoint.Path, op.Key, op.Type)
		}
		route.Key = endpoint.PathParams[key]
	}
	if endpoint.HasInput {
		if input := b.findType(ep.InputType); input != nil {
			for _, field := range input.Fields {
				if field == nil {
					continue
				}
				if preconditionsField(field, op) {
					route.Preconditions = true
					continue
				}
				if !field.Required && !slices.Contains(op.Nulls, field.Name) {
					route.Optional = append(route.Optional, field.Name)
				}
			}
		}
	}
	endpoint.Behavior = route

	// The handler hands the repository the decoded input as its
	// parameters, which take the input's wire values, with no cast to the
	// input's type: the router imports the input's validators alone.
	merge := func(into, from map[string]map[string]struct{}, skip string) {
		for pkg, symbols := range from {
			for symbol := range symbols {
				if symbol != skip {
					b.addImport(into, pkg, symbol)
				}
			}
		}
	}
	merge(b.routerTypeImports, own.routerTypeImports, ep.InputType)
	merge(b.validatorImports, own.validatorImports, "")
	for symbol := range own.scalarImports {
		b.routerScalarImports[symbol] = struct{}{}
	}
	if pkg, ok := own.ownerPackage(ep.OutputType); ok {
		b.addImport(b.routerTypeImports, pkg, ep.OutputType)
	}
	return endpoint, nil
}

// tableEndpoint is a table operation (D106) as the router mounts it: its
// route, decoded as an implemented endpoint's, and what the runtime's
// handler of its kind reads of it. Its types are rendered by a builder of
// their own, so they add no import to interfaces.ts, which has no method
// for it, and none but its input's validators to router.ts, whose handler
// hands the runtime the decoded request whole. The loader fills an
// operation's TableOperation and refuses what no handler serves; IR that
// did not go through it is refused here, naming the operation, since a
// handler written from half of it would serve something else.
func (b *builder) tableEndpoint(ep apigen.EndpointInfo, op *ir.TableOperation) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	owner := behaviorSet(b.schema, ep.Operation) + "." + ep.Operation.Name
	refuse := func(format string, args ...any) (EndpointInfo, error) {
		return endpoint, fmt.Errorf("tsrestgen: %s is a @tableOperation (D106) %s; the loader fills an operation's tableOperation and checks it, so load the schema before generating", owner, fmt.Sprintf(format, args...))
	}
	if !slices.Contains(ir.TableOperationKinds, op.Kind) || op.Type == "" || op.Database == "" {
		return refuse("whose kind, table and database are not all set (kind %q, type %q, database %q)", op.Kind, op.Type, op.Database)
	}
	route := &TableRoute{
		Operation:  owner,
		Kind:       op.Kind,
		Database:   op.Database,
		Type:       op.Type,
		Repository: codegen.LowerFirst(op.Type),
		Key:        op.Key,
		By:         op.By,
		Override:   op.OverridePermission,
		Starts:     op.Starts,
		Behaviors:  len(op.Behaviors) > 0,
		Member:     op.Member,
		Of:         op.Of,
		Deleted:    op.Deleted,
	}
	if op.Kind == ir.TableOperationAdd {
		route.Max = op.EffectiveMax()
	}
	if filter := ep.Operation.Filter; filter != nil {
		for _, field := range filter.Fields {
			if field != nil && field.Path != "" {
				route.Paths = append(route.Paths, [2]string{field.Name, field.Path})
			}
		}
	}
	if len(op.Starts) > 0 && op.Kind != ir.TableOperationCreate {
		return refuse("whose %s names the state a row starts in", op.Kind)
	}
	if len(op.Behaviors) > 0 && op.Kind != ir.TableOperationCreate {
		return refuse("whose %s takes create behavior parameters", op.Kind)
	}
	if op.OverridePermission != "" && len(op.By) == 0 {
		return refuse("whose overridePermission lifts a row rule it does not have")
	}
	if op.Deleted && (op.Kind != ir.TableOperationList || op.Projection) {
		return refuse("whose %s lists no deleted rows of a table", op.Kind)
	}
	if op.Kind == ir.TableOperationRestore && op.Projection {
		return refuse("whose restore is over a projection")
	}
	if op.Kind == ir.TableOperationMerge {
		if op.Projection {
			return refuse("whose merge is over a projection")
		}
		if len(op.By) > 0 || len(op.Parents) > 0 {
			return refuse("whose merge takes a row rule or a parent in its path")
		}
	}
	isMemberOp := op.Kind == ir.TableOperationAdd || op.Kind == ir.TableOperationRemove
	if isMemberOp {
		if op.Projection {
			return refuse("whose %s is over a projection", op.Kind)
		}
		if op.Member == "" {
			return refuse("whose %s names no member column", op.Kind)
		}
		if op.Of != "" && op.Of != ir.TableOperationOfCaller {
			return refuse("whose %s names of %q", op.Kind, op.Of)
		}
		if op.Kind == ir.TableOperationRemove && op.Max > 0 {
			return refuse("whose remove names max %d", op.Max)
		}
	} else if op.Member != "" || op.Of != "" || op.Max != 0 {
		return refuse("whose %s sets member-list options", op.Kind)
	}
	if !identifierPattern.MatchString(route.Repository) {
		return endpoint, fmt.Errorf("tsrestgen: %s is a %s of %s, and the repository's member %q is no identifier the router can name it by", owner, op.Kind, op.Type, route.Repository)
	}
	inPath := func(name string) bool {
		return slices.ContainsFunc(endpoint.PathParams, func(p ParamInfo) bool { return p.Name == name })
	}
	keyed := op.Kind != ir.TableOperationList && op.Kind != ir.TableOperationCreate
	switch {
	case keyed && (op.Key == "" || !inPath(op.Key)):
		return refuse("whose route, %s %s, has no path parameter for the key of %s (%q)", endpoint.Method, endpoint.Path, op.Type, op.Key)
	case !keyed && op.Key != "":
		return refuse("whose %s names a key, %s", op.Kind, op.Key)
	}
	if op.Kind == ir.TableOperationMerge && !inPath(ir.TableOperationInto) {
		return refuse("whose route, %s %s, has no path parameter %q for the row merged into", endpoint.Method, endpoint.Path, ir.TableOperationInto)
	}
	if isMemberOp && op.Of == "" && !inPath(ir.TableOperationMemberParam) {
		return refuse("whose route, %s %s, has no path parameter %q for the member to %s", endpoint.Method, endpoint.Path, ir.TableOperationMemberParam, op.Kind)
	}
	if isMemberOp && op.Of == ir.TableOperationOfCaller && inPath(ir.TableOperationMemberParam) {
		return refuse("whose route, %s %s, holds path parameter %q beside of %q", endpoint.Method, endpoint.Path, ir.TableOperationMemberParam, op.Of)
	}
	for _, parent := range op.Parents {
		if parent.Param == "" || !inPath(parent.Param) {
			return refuse("whose route, %s %s, has no path parameter %q, a parent's", endpoint.Method, endpoint.Path, parent.Param)
		}
		route.Parents = append(route.Parents, parent.Param)
	}
	// The membership's tenant, the request's (#1123).
	route.Tenant = op.Tenant
	named := len(route.Parents)
	if keyed {
		named++
	}
	if op.Kind == ir.TableOperationMerge {
		named++
	}
	if isMemberOp && op.Of == "" {
		named++
	}
	if len(endpoint.PathParams) != named {
		if op.Kind == ir.TableOperationMerge {
			return refuse("whose route, %s %s, has a path parameter that is neither its key nor %q", endpoint.Method, endpoint.Path, ir.TableOperationInto)
		}
		if isMemberOp && op.Of == "" {
			return refuse("whose route, %s %s, has a path parameter that is neither its key, a parent nor %q", endpoint.Method, endpoint.Path, ir.TableOperationMemberParam)
		}
		return refuse("whose route, %s %s, has a path parameter that is neither its key nor a parent", endpoint.Method, endpoint.Path)
	}

	view := b.viewType(ep.OutputType)
	if view == nil || view.Source == nil || len(view.Fields) == 0 {
		return refuse("whose result, %s, is no @source view of %s's with fields", ep.OutputType, b.opts.SchemaName)
	}
	for _, field := range view.Fields {
		if field == nil {
			continue
		}
		if field.Virtual {
			return refuse("whose result %s has a @virtual field, %s, which no implementation fills", view.Name, field.Name)
		}
		route.View = append(route.View, field.Name)
		if field.Computed != "" {
			if op.Projection {
				return refuse("whose result %s has a @computed field, %s, over a projection, whose repository runs no behavior", view.Name, field.Name)
			}
			route.Computed = append(route.Computed, [2]string{field.Name, field.Computed})
		}
		if field.Decrypted {
			route.Decrypted = append(route.Decrypted, field.Name)
			if field.RevealPermission != "" {
				route.Reveal = append(route.Reveal, [2]string{field.Name, field.RevealPermission})
			}
		}
	}

	if len(op.Include) > 0 {
		inc, err := b.buildTableIncludes(op.Database, op.Include, refuse)
		if err != nil {
			return endpoint, err
		}
		route.Include = inc
	}

	writesBody := op.Kind == ir.TableOperationCreate || op.Kind == ir.TableOperationUpsert || op.TakesPatch()
	switch {
	case writesBody:
		route.Body = []string{}
		body := b.viewType(ep.InputType)
		if !endpoint.HasInput || op.Input == "" || body == nil || body.Source == nil {
			return refuse("whose %s takes no body the router decodes as an input type (input %q)", op.Kind, op.Input)
		}
		for _, field := range body.Fields {
			if field == nil {
				continue
			}
			if op.Kind == ir.TableOperationCreate && len(op.Behaviors) > 0 && field.Name == ir.TableOperationBehaviors && field.Origin == ir.OriginBehavior {
				continue
			}
			route.Body = append(route.Body, field.Name)
		}
	case endpoint.HasInput || len(endpoint.BodyParams) > 0 || op.Input != "":
		return refuse("whose %s takes a body", op.Kind)
	}
	if (op.TakesPatch() || op.Kind == ir.TableOperationUpsert) && len(route.Body) > 0 {
		if db := b.databaseSchema(op.Database); db != nil {
			if td := db.Types[op.Type]; td != nil {
				pkg := b.opts.Naming.NpmTypesPackage(op.Database)
				for _, member := range route.Body {
					if machine := td.StateMachineOf(member); machine != nil {
						helper := codegen.LowerFirst(td.Name) + "CanTransition" + codegen.ToPascalCase(machine.Field)
						route.Transitions = append(route.Transitions, [2]string{member, helper})
						b.addImport(b.stateMachineImports, pkg, helper)
					}
				}
			}
		}
	}

	if op.Kind == ir.TableOperationList {
		if endpoint.Page == nil {
			return refuse("that lists %s and is not @paginated", op.Type)
		}
		for _, param := range ep.ArgQueryParams() {
			if !param.Search {
				return refuse("that lists %s by a query parameter, %s, which nothing compares", op.Type, param.Name)
			}
			route.Search = param.Name
		}
	} else if endpoint.Page != nil || endpoint.Filter != nil || len(endpoint.QueryParams) > 0 {
		return refuse("whose %s takes a page, a filter or a query parameter", op.Kind)
	}
	route.Tombstone = op.Tombstone
	for _, fixed := range op.Fixed {
		route.Fixed = append(route.Fixed, [2]string{fixed.Member, fixed.Value})
	}
	route.Own = slices.Clone(op.Own)
	endpoint.Table = route

	// The handler reads the request the route decoded, with no cast: the
	// router imports the input's validators, which its table of
	// operations parses the body with, and no type of the operation's.
	for pkg, symbols := range own.validatorImports {
		for symbol := range symbols {
			b.addImport(b.validatorImports, pkg, symbol)
		}
	}
	return endpoint, nil
}

// buildTableIncludes builds the nested view specs carried by TableRoute.Include (D90, #679).
func (b *builder) buildTableIncludes(dbName string, includes []ir.TableOperationInclude, refuse func(string, ...any) (EndpointInfo, error)) ([]TableInclude, error) {
	db := b.databaseSchema(dbName)
	out := make([]TableInclude, 0, len(includes))
	for _, inc := range includes {
		view := b.viewType(inc.View)
		if view == nil || view.Source == nil || len(view.Fields) == 0 {
			_, err := refuse("whose nested result %s.%s (%s) is no @source view with fields", inc.Type, inc.Field, inc.View)
			return nil, err
		}
		keyField := ""
		if db != nil {
			if target := db.Types[inc.Type]; target != nil {
				for _, f := range target.Fields {
					if f != nil && f.Key {
						keyField = f.Name
						break
					}
				}
			}
		}
		item := TableInclude{
			Field: inc.Field,
			Type:  inc.Type,
			Key:   keyField,
			Many:  inc.Many,
		}
		for _, field := range view.Fields {
			if field == nil {
				continue
			}
			if field.Virtual {
				_, err := refuse("whose nested result %s has a @virtual field, %s", view.Name, field.Name)
				return nil, err
			}
			item.View = append(item.View, field.Name)
			if field.Decrypted {
				item.Decrypted = append(item.Decrypted, field.Name)
				if field.RevealPermission != "" {
					item.Reveal = append(item.Reveal, [2]string{field.Name, field.RevealPermission})
				}
			}
		}
		if len(inc.Include) > 0 {
			sub, err := b.buildTableIncludes(dbName, inc.Include, refuse)
			if err != nil {
				return nil, err
			}
			item.Include = sub
		}
		out = append(out, item)
	}
	return out, nil
}

// databaseSchema resolves a DB service's schema from opts.Dependencies or opts.AuthDB.
func (b *builder) databaseSchema(name string) *ir.Schema {
	if name == "" {
		return nil
	}
	if dep := b.opts.Dependencies[name]; dep != nil {
		return dep
	}
	if b.opts.AuthDB != nil && b.opts.AuthDB.Name == name {
		return b.opts.AuthDB
	}
	return nil
}

// viewType finds a view a table operation names: one of the API's own
// types, or of its inputs.
func (b *builder) viewType(name string) *ir.TypeDef {
	if name == "" {
		return nil
	}
	if td := b.schema.Types[name]; td != nil {
		return td
	}
	return b.schema.Inputs[name]
}

// behaviorSet names the operation set that holds op: the
// @behaviorOperations set the loader added it to (D103).
func behaviorSet(schema *ir.Schema, op *ir.FieldDef) string {
	for _, set := range schema.OperationSets {
		if set != nil && slices.Contains(set.Operations, op) {
			return set.Name
		}
	}
	return ""
}

// authDBName names the API's authDb for an error: its name, or that it
// names none.
func authDBName(schema *ir.Schema) string {
	if schema.AuthDB == "" {
		return "absent (the API's config names no authDb)"
	}
	return fmt.Sprintf("%q", schema.AuthDB)
}

// identityEndpoint is one of the user model's operations as the router
// mounts it: its route, its path parameters, its auth requirement and its
// route controls, with no input or body arguments, since the identity
// runtime decodes the body itself, and no implementation method. Its path
// parameters are rendered by a builder of their own, so they add no import
// to the files the project's operations share.
func (b *builder) identityEndpoint(ep apigen.EndpointInfo) EndpointInfo {
	endpoint := EndpointInfo{
		Name:              tsutil.ToCamelCase(ep.Name),
		Namespace:         ep.Namespace,
		NamespaceProperty: codegen.ToCamelCase(ep.Namespace),
		Method:            strings.ToUpper(ep.Method),
		Path:              ep.Path,
		Description:       ep.Description,
		Title:             ep.Title,
		PublicRoute:       ep.PublicRoute,
		RequiresAuth:      ep.RequiresAuth,
		OpenToLinks:       opensToLinks(ep.Operation),
		RequiredPerms:     append([]string(nil), ep.RequiredPerms...),
		PermsLiteral:      tsStringList(ep.RequiredPerms),
		IdentityOperation: ep.IdentityOperation,
	}
	if ep.BodyLimit != nil {
		bytes := *ep.BodyLimit * 1024 * 1024
		endpoint.BodyLimitBytes = &bytes
	}
	if ep.RateLimit != nil {
		rateLimit := *ep.RateLimit
		endpoint.RateLimitPerMinute = &rateLimit
		endpoint.RateLimitPrincipal = ep.PrincipalRateLimited()
	}
	if ep.RouteKeeps() {
		endpoint.Idempotent = ep.Idempotent
	}
	endpoint.Subscribable = ep.Subscribable
	if ep.Timeout != nil {
		timeout := *ep.Timeout
		endpoint.TimeoutSeconds = &timeout
	}
	params := newBuilder(b.schema, b.opts)
	for _, p := range ep.PathParams {
		// A path parameter is a scalar or a string, which param never
		// refuses.
		info, _ := params.param(p, inPath)
		endpoint.PathParams = append(endpoint.PathParams, info)
	}
	return endpoint
}

func (b *builder) endpoint(ep apigen.EndpointInfo) (EndpointInfo, error) {
	endpoint := EndpointInfo{
		Name:                      tsutil.ToCamelCase(ep.Name),
		Namespace:                 ep.Namespace,
		NamespaceProperty:         codegen.ToCamelCase(ep.Namespace),
		ArgsTypeName:              codegen.ToPascalCase(ep.Name) + "Args",
		Method:                    strings.ToUpper(ep.Method),
		Path:                      ep.Path,
		Description:               ep.Description,
		Title:                     ep.Title,
		HasInput:                  ep.HasInput,
		InputType:                 ep.InputType,
		InputRequired:             ep.InputRequired,
		PublicRoute:               ep.PublicRoute,
		PublicAllowTenantGlobalDB: ep.Operation != nil && ep.Operation.PublicAllowTenantGlobalDB,
		RequiresAuth:              ep.RequiresAuth,
		OpenToLinks:               opensToLinks(ep.Operation),
		RequiredPerms:             append([]string(nil), ep.RequiredPerms...),
		PermsLiteral:              tsStringList(ep.RequiredPerms),
		ManualRouteRegistration:   ep.ManualRouteRegistration,
		WebhookProvider:           ep.WebhookHMACProvider,
	}
	if set := operationSetOf(b.schema, ep.Operation); set != nil {
		if set.Public {
			endpoint.PublicRoute = true
		}
		if set.PublicAllowTenantGlobalDB {
			endpoint.PublicAllowTenantGlobalDB = true
		}
	}
	if ep.Page != nil {
		page := *ep.Page
		endpoint.Page = &page
	} else if ep.Sort != nil {
		endpoint.Sort = &SortInfo{
			Param:   ep.Sort.Param,
			TSName:  tsutil.ToCamelCase(ep.Sort.Param),
			Fields:  ep.Sort.Fields,
			Default: ep.Sort.Default,
		}
	}
	if ep.ServiceCallers != nil {
		clause := *ep.ServiceCallers
		clause.From = append([]string{}, clause.From...)
		endpoint.ServiceCallers = &clause
		endpoint.ServiceLiteral = fmt.Sprintf("{ mode: %s, from: %s }", tsString(string(clause.Mode)), tsStringList(clause.From))
	}
	if ep.BodyLimit != nil {
		bytes := *ep.BodyLimit * 1024 * 1024
		endpoint.BodyLimitBytes = &bytes
	}
	if ep.RateLimit != nil {
		rateLimit := *ep.RateLimit
		endpoint.RateLimitPerMinute = &rateLimit
		endpoint.RateLimitPrincipal = ep.PrincipalRateLimited()
	}
	if ep.RouteKeeps() {
		endpoint.Idempotent = ep.Idempotent
	}
	endpoint.Subscribable = ep.Subscribable
	if ep.Timeout != nil {
		timeout := *ep.Timeout
		endpoint.TimeoutSeconds = &timeout
	}
	// A file upload's input is multipart (D81): the runtime reads its
	// files, then its other fields.
	for _, field := range ep.FileUploadFields {
		endpoint.Uploads = append(endpoint.Uploads, UploadInfo{
			Name:         field.Name,
			TSName:       tsutil.ToCamelCase(field.Name),
			Required:     field.Required,
			MaxBytes:     field.MaxSize,
			ContentTypes: append([]string{}, field.AllowedTypes...),
			Extensions:   append([]string{}, field.AllowedExtensions...),
		})
	}
	endpoint.Download = ep.FileDownload
	// The Go router decrypts an encrypted operation's body with the
	// configured PayloadDecryptor before it parses it. The TypeScript router
	// has no such step and would hand the ciphertext to the body parser, so
	// the service mounts the route itself and decrypts in its handler.
	if ep.Encrypted && !ep.ManualRouteRegistration {
		return endpoint, fmt.Errorf("tsrestgen: operation %s.%s is encrypted (an Encrypted operation set, @encrypted, or an EncryptedField<T> result or argument); the TypeScript router has no decryption step, declare it @manualRouteRegistration and decrypt the payload in the service's handler", ep.Namespace, ep.Name)
	}

	if ep.HasInput {
		pkg, ok := b.ownerPackage(ep.InputType)
		if !ok {
			return endpoint, fmt.Errorf("tsrestgen: operation %s.%s input type %s is not declared by the schema or its dependencies", ep.Namespace, ep.Name, ep.InputType)
		}
		endpoint.InputValidator = "parse" + ep.InputType + "Json"
		endpoint.InputParser = "parse" + ep.InputType + "FromJSON"
		if ep.IsWebhook && ep.InputAllowsUnknownFields {
			if ep.InputShape != nil {
				endpoint.InputShape = ep.InputShape
			} else {
				endpoint.InputShape = codegen.BuildInputShape(ep.InputType, b.schema, b.opts.Dependencies)
			}
		}
		b.addImport(b.typeImports, pkg, ep.InputType)
		b.addImport(b.routerTypeImports, pkg, ep.InputType)
		b.addImport(b.validatorImports, pkg, endpoint.InputValidator)
		b.addImport(b.validatorImports, pkg, endpoint.InputParser)
	}

	outputType, err := b.outputType(ep)
	if err != nil {
		return endpoint, fmt.Errorf("tsrestgen: operation %s.%s: %w", ep.Namespace, ep.Name, err)
	}
	endpoint.OutputType = outputType
	endpoint.OutputIsArrayOfArrays = ep.OutputIsArrayOfArrays
	if ep.Filter != nil {
		filter, err := b.filter(ep)
		if err != nil {
			return endpoint, err
		}
		endpoint.Filter = filter
	}
	endpoint.DocLines = docLines(endpoint)

	// b.param fails only for a body argument whose type it cannot decode;
	// the error names the argument.
	param := func(p apigen.Param, place paramPlace) (ParamInfo, error) {
		info, err := b.param(p, place)
		switch {
		case err == nil:
			return info, nil
		case p.IsArrayOfArrays:
			return info, fmt.Errorf("tsrestgen does not support arrays of arrays yet (%s.%s(%s)): %w", ep.Namespace, ep.Name, p.Name, err)
		default:
			return info, fmt.Errorf("tsrestgen cannot decode body argument %s.%s(%s): %w", ep.Namespace, ep.Name, p.Name, err)
		}
	}
	for _, p := range ep.PathParams {
		info, err := param(p, inPath)
		if err != nil {
			return endpoint, err
		}
		endpoint.PathParams = append(endpoint.PathParams, info)
	}
	// The sort argument reaches the method in its page (D60, amended).
	for _, p := range ep.ArgQueryParams() {
		info, err := param(p, inQuery)
		if err != nil {
			return endpoint, err
		}
		endpoint.QueryParams = append(endpoint.QueryParams, info)
	}
	// Undecorated scalar arguments travel in the query string on GET (the Go
	// router's rule) and as fields of the JSON body object otherwise.
	scalarArgPlace := inBody
	if endpoint.Method == "GET" {
		scalarArgPlace = inQuery
	}
	for _, p := range ep.ScalarArgs {
		info, err := param(p, scalarArgPlace)
		if err != nil {
			return endpoint, err
		}
		if scalarArgPlace == inQuery {
			endpoint.QueryParams = append(endpoint.QueryParams, info)
		} else {
			endpoint.BodyParams = append(endpoint.BodyParams, info)
		}
	}
	return endpoint, nil
}

// filter is the endpoint's FilterBy as the package writes it (D106). Each
// field's value is resolved as a query parameter of the field's type is
// (param), named filter[<field>] and never required, so the runtime
// decodes a filter's value by the rules of a query list's item, and the
// filter's type holds the TypeScript type such a parameter has. The types
// a value names are interfaces.ts's to import, which declares the filter's
// type, and not router.ts's, which narrows the filter it read to that
// type; a @manualRouteRegistration operation's filter has no type there,
// its handler reading the operation table's filter itself.
func (b *builder) filter(ep apigen.EndpointInfo) (*FilterInfo, error) {
	info := &FilterInfo{
		Argument: ep.Filter.Argument,
		TSName:   tsutil.ToCamelCase(ep.Filter.Argument),
		TypeName: ep.Filter.TypeName,
		Or:       ep.Filter.Or,
	}
	values := newBuilder(b.schema, b.opts)
	for _, field := range ep.Filter.Fields {
		value := field.Value.Param
		value.Required = false
		param, err := values.param(value, inQuery)
		if err != nil {
			return nil, fmt.Errorf("tsrestgen cannot decode filter field %s.%s(%s): %w", ep.Namespace, ep.Name, field.Name, err)
		}
		info.Fields = append(info.Fields, FilterFieldInfo{
			Name:        field.Name,
			Kind:        field.Kind,
			Operators:   append([]string(nil), field.Operators...),
			Shape:       field.Shape(),
			TSType:      param.TSType,
			SpecLiteral: param.SpecLiteral,
		})
	}
	if ep.ManualRouteRegistration {
		return info, nil
	}
	for pkg, symbols := range values.typeImports {
		for symbol := range symbols {
			b.addImport(b.typeImports, pkg, symbol)
		}
	}
	for symbol := range values.scalarImports {
		b.filterScalarImports[symbol] = struct{}{}
	}
	return info, nil
}

// paramPlace is where a parameter travels: the path, the query string, or
// a field of the JSON body object.
type paramPlace int

const (
	inPath paramPlace = iota
	inQuery
	inBody
)

// param resolves the runtime kind, the TypeScript type, and the ParamSpec
// literal of one parameter from apigen's parse flags. A body argument
// arrives as a JSON value, so its type may also be an object type, alone,
// as the element of T[] or T[][] (apigen admits an array of arrays only in
// the body) or as the value of a map; the runtime parses each value with
// the generated strict parser of that type. A map body argument is
// Record<string, T> (Record<string, T[]>); apigen admits a map only in the
// body. A body argument of a JSON-valued scalar
// (Generic.JSON) is taken as the JSON value it is. A body argument whose
// type is a union is an object too: parse<Union>Json checks the member the
// union picks by the member's rules, and parse<Union>FromJSON reads it, so
// a value no member reads, or whose member breaks a rule, is refused as an
// object argument that breaks one is, as the Go and Rust routers refuse
// it. param fails for a body argument of any other type that is not
// declared. A scalar-typed parameter carries the scalar's own lengths,
// pattern and range, which the runtime checks on every value.
func (b *builder) param(p apigen.Param, place paramPlace) (ParamInfo, error) {
	info := ParamInfo{
		Name:            p.Name,
		TSName:          tsutil.ToCamelCase(p.Name),
		Required:        p.Required || place == inPath,
		IsArray:         p.IsArray,
		IsArrayOfArrays: p.IsArrayOfArrays,
		IsMap:           p.IsMap,
	}
	if p.IsMap && place != inBody {
		// apigen refuses a map outside the body; the query string and the
		// path have no encoding for one.
		return info, fmt.Errorf("a map travels only in the request body")
	}
	var enumValues []string
	var valueParser string
	switch {
	case p.IsInt:
		info.Kind, info.TSType = "integer", "number"
	case p.IsFloat:
		info.Kind, info.TSType = "number", "number"
	case p.IsBool:
		info.Kind, info.TSType = "boolean", "boolean"
	case p.IsUUID:
		info.Kind, info.TSType = "uuid", b.scalarType(p.Type)
	case p.IsDateTime:
		info.Kind, info.TSType = "datetime", "Date"
	case p.IsString:
		info.Kind, info.TSType = "string", "string"
	default:
		if enumDef, pkg, ok := b.findEnum(p.Type); ok {
			info.Kind = "enum"
			info.TSType = enumDef.Name
			b.addImport(b.typeImports, pkg, enumDef.Name)
			b.addImport(b.routerTypeImports, pkg, enumDef.Name)
			for _, value := range enumDef.Values {
				serialized := value.SerializedAs
				if serialized == "" {
					serialized = value.Name
				}
				enumValues = append(enumValues, serialized)
			}
		} else if scalar, isScalar := b.findScalar(p.Type); isScalar || place != inBody {
			info.Kind, info.TSType = "string", b.scalarType(p.Type)
			if place == inBody && isJSONValued(scalar) {
				info.Kind = "json"
			}
			if place == inBody && scalar != nil {
				switch scalar.StructuredJSONType() {
				case ir.JSONSchemaObjectType:
					info.Kind = "jsonObject"
				case ir.JSONSchemaArrayType:
					info.Kind = "jsonArray"
				}
			}
		} else {
			pkg, ok := b.ownerPackage(p.Type)
			if !ok {
				what := "type"
				if p.IsArray {
					what = "element type"
				}
				return info, fmt.Errorf("%s %s is not a scalar, enum, object type or union", what, p.Type)
			}
			info.Kind, info.TSType = "object", p.Type
			b.addImport(b.typeImports, pkg, p.Type)
			b.addImport(b.routerTypeImports, pkg, p.Type)
			validator, parser := "parse"+p.Type+"Json", "parse"+p.Type+"FromJSON"
			b.addImport(b.validatorImports, pkg, validator)
			b.addImport(b.validatorImports, pkg, parser)
			valueParser = fmt.Sprintf("(value: unknown) => %s(%s(value))", parser, validator)
		}
	}
	info.TSType = tsListType(info.TSType, p.ArrayDepth())
	if p.IsMap {
		info.TSType = "Record<string, " + info.TSType + ">"
	}

	fields := []string{
		"name: " + tsString(p.Name),
		"kind: " + tsString(info.Kind),
		fmt.Sprintf("required: %t", info.Required),
	}
	if p.IsArray {
		fields = append(fields, "isArray: true")
	}
	if p.IsArrayOfArrays {
		fields = append(fields, "isArrayOfArrays: true")
	}
	if p.IsMap {
		fields = append(fields, "isMap: true")
	}
	if len(enumValues) > 0 {
		fields = append(fields, "enumValues: "+tsStringList(enumValues))
	}
	if p.HasIn() {
		fields = append(fields, "in: "+tsStringList(p.ValidateIn))
	}
	if p.DefaultValue != nil {
		fields = append(fields, "defaultValue: "+tsString(*p.DefaultValue))
	}
	if p.ValidateMin != nil {
		fields = append(fields, fmt.Sprintf("min: %v", *p.ValidateMin))
	}
	if p.ValidateMax != nil {
		fields = append(fields, fmt.Sprintf("max: %v", *p.ValidateMax))
	}
	if p.ValidateMinLength != nil {
		fields = append(fields, fmt.Sprintf("minLength: %d", *p.ValidateMinLength))
	}
	if p.ValidateMaxLength != nil {
		fields = append(fields, fmt.Sprintf("maxLength: %d", *p.ValidateMaxLength))
	}
	// List bounds bound a list, not a map or its lists, as in the generated
	// types and the Go router.
	if p.ValidateListMin != nil && !p.IsMap {
		fields = append(fields, fmt.Sprintf("listMin: %d", *p.ValidateListMin))
	}
	if p.ValidateListMax != nil && !p.IsMap {
		fields = append(fields, fmt.Sprintf("listMax: %d", *p.ValidateListMax))
	}
	if p.ValidatePattern != "" {
		fields = append(fields, "pattern: "+tsString(p.ValidatePattern))
	}
	if p.ValidatePrecision != nil {
		fields = append(fields, fmt.Sprintf("precision: %d", *p.ValidatePrecision), fmt.Sprintf("scale: %d", p.DecimalScale()))
	}
	if p.ValidateDimensions != nil {
		fields = append(fields, fmt.Sprintf("dimensions: %d", *p.ValidateDimensions))
	}
	if valueParser != "" {
		fields = append(fields, "parse: "+valueParser)
	}
	if scalar, ok := b.findScalar(p.Type); ok {
		if constraints := scalarConstraints(scalar, info.Kind); constraints != "" {
			fields = append(fields, "scalar: "+constraints)
		}
	}
	info.SpecLiteral = "{ " + strings.Join(fields, ", ") + " }"
	return info, nil
}

// isJSONValued reports whether a scalar holds any JSON value
// (Generic.JSON): its TypeScript type is superscalar's JSONValue.
func isJSONValued(scalar *ir.ScalarDef) bool {
	return scalar != nil && scalar.TypeMappings["typescript"] == "JSONValue"
}

// scalarConstraints renders the ScalarConstraints literal of a scalar's
// own lengths and pattern (kind "string") or range (kinds "integer" and
// "number"), or "" when the scalar has none for the kind. The runtime
// checks them on every value, before the argument's own constraints, and
// names a failure by its rule (D14). UUID and timestamp kinds are parsed
// by the scalar library instead.
func scalarConstraints(scalar *ir.ScalarDef, kind string) string {
	var fields []string
	switch kind {
	case "string":
		if scalar.MinLength > 0 {
			fields = append(fields, fmt.Sprintf("minLength: %d", scalar.MinLength))
		}
		if scalar.MaxLength > 0 {
			fields = append(fields, fmt.Sprintf("maxLength: %d", scalar.MaxLength))
		}
		if scalar.Pattern != "" {
			fields = append(fields, "pattern: "+tsString(scalar.Pattern))
		}
	case "integer", "number":
		if scalar.Minimum != nil {
			fields = append(fields, fmt.Sprintf("min: %d", *scalar.Minimum))
		}
		if scalar.Maximum != nil {
			fields = append(fields, fmt.Sprintf("max: %d", *scalar.Maximum))
		}
	}
	if len(fields) == 0 {
		return ""
	}
	return "{ " + strings.Join(append([]string{"name: " + tsString(scalar.Name)}, fields...), ", ") + " }"
}

// tsListType wraps a TypeScript element type in depth list levels: "T",
// "T[]" or "T[][]".
func tsListType(elem string, depth int) string {
	return codegen.WrapArray(elem, depth, func(inner string) string { return inner + "[]" })
}

// scalarType returns the scalar library wire type symbol of a named scalar,
// recording the import; unknown names fall back to string.
func (b *builder) scalarType(typeName string) string {
	if _, ok := b.findScalar(typeName); !ok {
		return "string"
	}
	symbol := strings.TrimSpace(codegen.BuildScalarTokens(typeName).Symbol)
	if symbol == "" {
		return "string"
	}
	b.scalarImports[symbol] = struct{}{}
	return symbol
}

func (b *builder) outputType(ep apigen.EndpointInfo) (string, error) {
	name := ep.OutputType
	var tsType string
	switch {
	case ep.FileDownload != nil:
		// The runtime's FileDownload (D81): the file and its name.
		return "FileDownload", nil
	case name == "":
		return "void", nil
	case codegen.IsLanguagePrimitive(name):
		tsType = name
	default:
		if scalar, ok := b.findScalar(name); ok {
			traits := codegen.BuildScalarTraits(scalar, codegen.BuildScalarTokens(name), scalar.TypeMappings["typescript"])
			if traits.IsDateTimeLike {
				tsType = "Date"
			} else {
				tsType = b.scalarType(name)
			}
		} else if pkg, ok := b.ownerPackage(name); ok {
			b.addImport(b.typeImports, pkg, name)
			tsType = name
		} else {
			return "", fmt.Errorf("output type %s is not declared by the schema or its dependencies", name)
		}
	}
	if ep.Page != nil {
		// A paged operation answers a page of its list (D60), which the
		// loader keeps to one level.
		return "Page<" + tsListType(tsType, ep.OutputArrayDepth()-1) + ">", nil
	}
	return tsListType(tsType, ep.OutputArrayDepth()), nil
}

// ownerPackage returns the generated types package that declares a type,
// an enum or a union: the schema's own package, or a dependency's.
func (b *builder) ownerPackage(name string) (string, bool) {
	if declares(b.schema, name) {
		return b.opts.Naming.NpmTypesPackage(b.opts.SchemaName), true
	}
	for _, depName := range b.depNames {
		if dep := b.opts.Dependencies[depName]; dep != nil && declares(dep, name) {
			return b.opts.Naming.NpmTypesPackage(depName), true
		}
	}
	return "", false
}

// findType returns the type named name, the schema's own or a
// dependency's, or nil.
func (b *builder) findType(name string) *ir.TypeDef {
	if typeDef := b.schema.Types[name]; typeDef != nil {
		return typeDef
	}
	for _, depName := range b.depNames {
		if dep := b.opts.Dependencies[depName]; dep != nil && dep.Types[name] != nil {
			return dep.Types[name]
		}
	}
	return nil
}

// declares reports whether schema declares name as a type, an enum or a
// union.
func declares(schema *ir.Schema, name string) bool {
	return schema.Types[name] != nil || schema.Enums[name] != nil || schema.Unions[name] != nil
}

func (b *builder) findEnum(name string) (*ir.EnumDef, string, bool) {
	if enumDef, ok := b.schema.Enums[name]; ok {
		return enumDef, b.opts.Naming.NpmTypesPackage(b.opts.SchemaName), true
	}
	for _, depName := range b.depNames {
		dep := b.opts.Dependencies[depName]
		if dep == nil {
			continue
		}
		if enumDef, ok := dep.Enums[name]; ok {
			return enumDef, b.opts.Naming.NpmTypesPackage(depName), true
		}
	}
	return nil, "", false
}

func (b *builder) findScalar(name string) (*ir.ScalarDef, bool) {
	if scalar, ok := b.schema.Scalars[name]; ok {
		return scalar, true
	}
	for _, depName := range b.depNames {
		dep := b.opts.Dependencies[depName]
		if dep == nil {
			continue
		}
		if scalar, ok := dep.Scalars[name]; ok {
			return scalar, true
		}
	}
	return nil, false
}

func (b *builder) addImport(set map[string]map[string]struct{}, pkg, symbol string) {
	if set[pkg] == nil {
		set[pkg] = map[string]struct{}{}
	}
	set[pkg][symbol] = struct{}{}
}

func (b *builder) packageImports(set map[string]map[string]struct{}) []PackageImport {
	imports := make([]PackageImport, 0, len(set))
	for _, pkg := range slices.Sorted(maps.Keys(set)) {
		imports = append(imports, PackageImport{Package: pkg, Symbols: slices.Sorted(maps.Keys(set[pkg]))})
	}
	return imports
}

// docLines assembles the JSDoc body of an implementation method.
func docLines(ep EndpointInfo) []string {
	var lines []string
	if ep.Title != "" {
		lines = append(lines, ep.Title)
	}
	// A description written with CRLF line ends splits on its LFs alone,
	// so its CRs go first, as codegen's doc helpers drop them.
	if desc := strings.TrimSpace(strings.ReplaceAll(ep.Description, "\r\n", "\n")); desc != "" {
		lines = append(lines, strings.Split(desc, "\n")...)
	}
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	lines = append(lines, ep.Method+" "+ep.Path)
	if ep.Filter != nil {
		lines = append(lines, "Filtered (FilterBy): args."+ep.Filter.TSName+" holds a member for each of "+strings.Join(ep.Filter.FieldNames(), ", ")+
			" the request filters by, and an item is kept when it matches them all; {} for a request that filters by none.")
	}
	if ep.Page != nil {
		lines = append(lines, "Paged (@paginated): answers the Page args.page asks for, whose next is null after the last page.")
	}
	if len(ep.Uploads) > 0 {
		names := make([]string, 0, len(ep.Uploads))
		for _, upload := range ep.Uploads {
			names = append(names, upload.TSName)
		}
		lines = append(lines, "Multipart: the files ("+strings.Join(names, ", ")+") arrive in args.files, checked against their fields' limits.")
	}
	if ep.Download != nil {
		line := "Answers a file (" + strings.Join(ep.Download.AllContentTypes(), ", or ") + "), " + ep.Download.DispositionOrDefault() + ": a FileDownload, its body and its filename"
		if ep.Download.Filename != "" {
			line += ", " + ep.Download.Filename + " when it names none"
		}
		if len(ep.Download.ContentTypes) > 0 {
			line += ", and its contentType when it is not the first"
		}
		lines = append(lines, line+". An etag or a lastModified beside them answers a matching request 304.")
	}
	if ep.WebhookProvider != "" {
		lines = append(lines, "Webhook: the "+ep.WebhookProvider+" webhook verifier checks the request before every other step.")
	}
	if ep.RateLimitPerMinute != nil {
		lines = append(lines, fmt.Sprintf("Rate limited to %d requests per minute per client.", *ep.RateLimitPerMinute))
	}
	if ep.TimeoutSeconds != nil {
		lines = append(lines, fmt.Sprintf("Times out after %d seconds (504).", *ep.TimeoutSeconds))
	}
	switch {
	case ep.PublicRoute:
		lines = append(lines, "Public route: no authentication.")
	case len(ep.RequiredPerms) > 0:
		lines = append(lines, "Requires a principal holding one of: "+strings.Join(ep.RequiredPerms, ", ")+".")
	case ep.RequiresAuth:
		lines = append(lines, "Requires an authenticated principal.")
	}
	if clause := ep.ServiceCallers; clause != nil {
		caller := "a calling service (ctx.serviceCaller)"
		if len(clause.From) > 0 {
			caller += " that serves " + serviceCallersText(clause, " or ", "")
		}
		switch {
		case clause.Mode == ir.ServiceCallersAllow:
			lines = append(lines, "Or "+caller+", standing in for the principal (ctx.principal is null).")
		case ep.RequiresAuth:
			lines = append(lines, "Requires "+caller+", forwarding that principal.")
		default:
			lines = append(lines, "Requires "+caller+"; no end user.")
		}
	}
	return lines
}

// tsString renders a single-quoted TypeScript string literal.
func tsString(s string) string {
	return tsutil.Quote(s)
}

// PageSpecLiteral is the operation table's page, its PageSpec: { defaultLimit:
// 2, maxLimit: 5 }, and with a sort, sort: { param: 'sort', fields: ['name',
// 'sku'], default: 'name' }.
func (e EndpointInfo) PageSpecLiteral() string {
	literal := fmt.Sprintf("{ defaultLimit: %d, maxLimit: %d", e.Page.DefaultLimit, e.Page.MaxLimit)
	if sort := e.Page.Sort; sort != nil {
		literal += fmt.Sprintf(", sort: { param: %s, fields: %s, default: %s }", tsString(sort.Param), tsStringList(sort.Fields), tsString(sort.Default))
	}
	return literal + " }"
}

func tsStringList(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, tsString(value))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// WriteAPI writes the generated package into outputDir. It refuses an API
// that serves a table's behavior operations (D103), or has a table
// operation (D106), whose Deps (SetDeps) holds no repositories, which
// router.ts types RouterOptions.orm by.
func WriteAPI(output *APIOutput, outputDir string) error {
	if err := output.checkBehaviorDeps(output.Deps); err != nil {
		return err
	}
	if err := output.checkTableDeps(output.Deps); err != nil {
		return err
	}
	if err := output.checkGraphDeps(output.Deps); err != nil {
		return err
	}
	if err := output.checkBehaviorWorkers(output.Deps); err != nil {
		return err
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("create output dir %s: %w", outputDir, err)
	}

	files := []struct {
		templateName string
		outputName   string
	}{
		{templateName: "package.tmpl", outputName: "package.json"},
		{templateName: "tsconfig.tmpl", outputName: "tsconfig.json"},
		{templateName: "index.tmpl", outputName: "index.ts"},
		{templateName: "interfaces.tmpl", outputName: "interfaces.ts"},
		{templateName: "router.tmpl", outputName: "router.ts"},
		{templateName: "deps.tmpl", outputName: "deps.ts"},
		{templateName: "readme.tmpl", outputName: "README.md"},
	}
	for _, file := range files {
		if err := generateFile(file.templateName, filepath.Join(outputDir, file.outputName), output); err != nil {
			return fmt.Errorf("generate %s: %w", file.outputName, err)
		}
	}
	// behavior-workers.ts exports the behavior workers' queues (D103); one
	// an earlier build wrote for a worker no longer declared is removed.
	if output.HasBehaviorWorkers() {
		if err := generateFile("behavior-workers.tmpl", filepath.Join(outputDir, BehaviorWorkersFile), output); err != nil {
			return fmt.Errorf("generate %s: %w", BehaviorWorkersFile, err)
		}
	} else if err := os.Remove(filepath.Join(outputDir, BehaviorWorkersFile)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale %s: %w", BehaviorWorkersFile, err)
	}
	// event-sinks.ts holds what the behavior workers' event sinks resolve
	// to (#1096), only for an API that declares one; one an earlier build
	// wrote for sinks no longer declared is removed.
	if output.HasEventSinks() {
		if err := generateFile("event-sinks.tmpl", filepath.Join(outputDir, EventSinksFile), output); err != nil {
			return fmt.Errorf("generate %s: %w", EventSinksFile, err)
		}
	} else if err := os.Remove(filepath.Join(outputDir, EventSinksFile)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale %s: %w", EventSinksFile, err)
	}
	// providers.ts reads the runtime providers (D159), and runtime.ts
	// builds Deps' runtime pieces and their routes; one an earlier build
	// wrote for what the API no longer has is removed, and so is agents.ts,
	// which runtime.ts replaces.
	if err := os.Remove(filepath.Join(outputDir, AgentsFile)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale %s: %w", AgentsFile, err)
	}
	for _, file := range []struct {
		write    bool
		template string
		name     string
	}{
		{output.HasProviders(), "providers.tmpl", ProvidersFile},
		{output.HasRuntime(), "runtime.tmpl", RuntimeFile},
		{output.HasImporters(), "importers.tmpl", ImportersFile},
		{output.HasDirectorySync(), "directory.tmpl", DirectoryFile},
		{output.HasAudienceQueues(), "audience.tmpl", AudienceFile},
		{output.HasFilterCopies(), "filters.tmpl", FiltersFile},
		{output.HasModerationService(), "moderation.tmpl", ModerationFile},
		{output.HasErasureService(), "erasure.tmpl", ErasureFile},
	} {
		if file.write {
			if err := generateFile(file.template, filepath.Join(outputDir, file.name), output); err != nil {
				return fmt.Errorf("generate %s: %w", file.name, err)
			}
		} else if err := os.Remove(filepath.Join(outputDir, file.name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale %s: %w", file.name, err)
		}
	}
	// config.ts is envgen's, written after this when the API has a
	// configuration; one an earlier build wrote would import what no
	// longer exists.
	if !output.HasEnvConfig {
		if err := os.Remove(filepath.Join(outputDir, ConfigFile)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale %s: %w", ConfigFile, err)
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

	if output.OpenAPISpecRaw != "" {
		if !json.Valid([]byte(output.OpenAPISpecRaw)) {
			return fmt.Errorf("openapi document for %s is not valid JSON", output.SchemaName)
		}
		if err := os.WriteFile(filepath.Join(outputDir, "openapi.json"), []byte(output.OpenAPISpecRaw), 0o644); err != nil {
			return fmt.Errorf("write openapi.json: %w", err)
		}
	}
	if output.PermissionCatalogJSON != "" {
		if err := os.WriteFile(filepath.Join(outputDir, permcatalog.FileName), []byte(output.PermissionCatalogJSON), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", permcatalog.FileName, err)
		}
	}
	return writeServedDocuments(output, outputDir)
}

func generateFile(templateName, outputPath string, data any) error {
	return codegen.GenerateFile(
		codegen.NewFileConfig(templatesFS, templateName, outputPath, data, templateFuncs()),
	)
}

// ConfigFile is the API package's EnvConfig and loadEnvConfig, which
// envgen writes (WriteTypeScriptEnvConfig) when the API has a
// configuration.
const ConfigFile = "config.ts"

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"tsString": tsString,
		// moderationTarget is a reportable table's config (#931).
		"moderationTarget": ModerationTargetLiteral,
		// erasureTable is a table an erasure reaches (#926).
		"erasureTable": ErasureTableLiteral,
		"jsonString":   jsonStringLiteral,
		// jsonQuote is a JSON string, as a package.json writes it: unlike
		// jsonString it leaves <, > and & as they are.
		"jsonQuote":    tsutil.QuoteDouble,
		"toPascalCase": codegen.ToPascalCase,
		"splitLines":   func(s string) []string { return strings.Split(strings.TrimSpace(s), "\n") },
		"join":         strings.Join,
		"add":          func(a, b int) int { return a + b },
		"sub":          func(a, b int) int { return a - b },
		// jsdoc keeps text from ending the JSDoc comment it goes in: a
		// schedule such as */15 would.
		"jsdoc": codegen.JSDocEscape,
		// lineComment keeps free text such as a route's path inside the //
		// comment it goes in: a line terminator in it would end the comment.
		"lineComment": tsutil.LineComment,
	}
}

func jsonStringLiteral(s string) string {
	data, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(data)
}

// IdempotentLiteral is the operation table's idempotent, its
// OperationIdempotency (D140).
func (e EndpointInfo) IdempotentLiteral() string {
	literal := fmt.Sprintf("{ ttlSeconds: %d", e.Idempotent.TTL())
	if e.Idempotent.Required {
		literal += ", required: true"
	}
	return literal + " }"
}

// IdempotencyTableLiteral is the names of the API's idempotency table as
// the HTTP runtime's IdempotencyTable (D140).
func (o *APIOutput) IdempotencyTableLiteral() string {
	t := o.IdempotencyTable
	tenant := ""
	if t.Tenant != "" {
		// A tenant's keys (#1122).
		tenant = ", tenant: " + tsString(t.Tenant)
	}
	return fmt.Sprintf("{ table: %s, columns: { lookup: %s, operation: %s, principal: %s, key: %s, requestHash: %s, state: %s, status: %s, body: %s, startedAt: %s, expiresAt: %s }%s }",
		tsString(t.Table), tsString(t.Lookup), tsString(t.Operation), tsString(t.Principal), tsString(t.Key), tsString(t.RequestHash),
		tsString(t.State), tsString(t.Status), tsString(t.Body), tsString(t.StartedAt), tsString(t.ExpiresAt), tenant)
}

// HasSubscribable reports whether any endpoint of the API is @subscribable (#696).
func (o *APIOutput) HasSubscribable() bool {
	if o == nil {
		return false
	}
	for _, ep := range o.Endpoints {
		if ep.Subscribable != nil {
			return true
		}
	}
	return false
}

// SubscribableEndpoints returns every endpoint carrying @subscribable (#696, #927).
func (o *APIOutput) SubscribableEndpoints() []EndpointInfo {
	if o == nil {
		return nil
	}
	var out []EndpointInfo
	for _, ep := range o.Endpoints {
		if ep.Subscribable != nil {
			out = append(out, ep)
		}
	}
	return out
}

// HasMultiplexWebSocket reports whether this API serves a multiplexed WebSocket endpoint (#927).
func (o *APIOutput) HasMultiplexWebSocket() bool {
	return o.HasSubscribable() && o.MultiplexWebSocketPath() != ""
}

// SubscribableLiteral renders OperationSubscribable for operationSpecs (#696, #927).
func (e EndpointInfo) SubscribableLiteral() string {
	cfg := e.Subscribable
	watches := cfg.ResolvedWatches
	if len(watches) == 0 && len(cfg.Watches) > 0 {
		watches = make([]ir.SubscriptionWatch, len(cfg.Watches))
		for i, name := range cfg.Watches {
			watches[i] = ir.SubscriptionWatch{
				Table:    name,
				SQLTable: strings.ToLower(name),
			}
		}
	}
	watchLiterals := make([]string, len(watches))
	for i, w := range watches {
		parts := []string{
			"table: " + tsString(w.Table),
			"sqlTable: " + tsString(w.SQLTable),
		}
		if w.Key != "" {
			parts = append(parts, "key: "+tsString(w.Key))
		}
		if len(w.By) > 0 {
			byParts := make([]string, len(w.By))
			for j, f := range w.By {
				if f.Param != "" {
					byParts[j] = fmt.Sprintf("{ column: %s, param: %s }", tsString(f.Column), tsString(f.Param))
				} else {
					byParts[j] = fmt.Sprintf("{ column: %s }", tsString(f.Column))
				}
			}
			parts = append(parts, "by: ["+strings.Join(byParts, ", ")+"]")
		}
		if w.OverridePermission != "" {
			parts = append(parts, "overridePermission: "+tsString(w.OverridePermission))
		}
		if w.AudienceScoped {
			parts = append(parts, "audienceScoped: true")
		}
		watchLiterals[i] = "{ " + strings.Join(parts, ", ") + " }"
	}
	fields := []string{
		"watches: [" + strings.Join(watchLiterals, ", ") + "]",
	}
	if cfg.IsDelta() {
		fields = append(fields, "mode: 'delta'")
		if cfg.CursorField != "" {
			fields = append(fields, "cursorField: "+tsString(cfg.CursorField))
		}
		fields = append(fields, fmt.Sprintf("maxBackfillRows: %d", cfg.EffectiveMaxBackfillRows()))
	}
	if cfg.RetentionWindowSeconds != nil && *cfg.RetentionWindowSeconds > 0 {
		fields = append(fields, fmt.Sprintf("retentionWindowSeconds: %d", *cfg.RetentionWindowSeconds))
	}
	fields = append(fields,
		fmt.Sprintf("maxStreamsPerCaller: %d", cfg.EffectiveMaxStreamsPerCaller()),
		fmt.Sprintf("minIntervalMs: %d", cfg.EffectiveMinIntervalMs()),
		fmt.Sprintf("maxLifetimeSeconds: %d", cfg.EffectiveMaxLifetimeSeconds()),
	)
	if rerun := cfg.EffectiveRerunIntervalSeconds(); rerun > 0 {
		fields = append(fields, fmt.Sprintf("rerunIntervalSeconds: %d", rerun))
	}
	return "{ " + strings.Join(fields, ", ") + " }"
}
