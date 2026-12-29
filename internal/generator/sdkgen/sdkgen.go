// Package sdkgen generates TypeScript SDK code from API schema definitions.
package sdkgen

import (
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/patterndialect"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/profile"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// NamespaceInfo represents a namespace with its endpoints
type NamespaceInfo struct {
	Name                 string         // Namespace name (e.g., "auth", "orders")
	ClassName            string         // TypeScript class name (e.g., "AuthNamespace")
	Endpoints            []EndpointInfo // Endpoints in this namespace
	IsScopedNS           bool           // Whether the namespace hoists a scope path parameter to its constructor
	HasAuth              bool           // Whether any endpoint requires auth
	HasEncryptedPayload  bool           // Whether namespace has encrypted POST/PUT/PATCH endpoints
	HasFilteredEndpoints bool           // Whether an endpoint takes a filter (FilterBy, D106); the namespace then imports withFilter
	HasSortedEndpoints   bool           // Whether an endpoint takes a sort (SortBy, D60 amended); the namespace then imports withSort
	HasFileUpload        bool           // Whether namespace has a file upload endpoint, whose methods name RequestOptions
	HasFileDownload      bool           // Whether namespace has a FileDownload endpoint (D81), whose methods resolve to DownloadedFile
	HasExports           bool           // Whether namespace has an export (#820), whose method yields its rows
	HasBinaryStream      bool           // Whether namespace has an @httpBinaryStream endpoint (D167), whose methods resolve to BinaryStreamResponse
	ScopeParamName       string         // Name of the hoisted scope parameter if IsScopedNS
	Imports              []string       // Unique list of types to import from types package
	// HasMapArgs gates the validateMapArgument helper, for a map argument
	// (ScalarArg.IsMap), and HasObjectMapArgs the setObjectErrors helper,
	// for a map of an object type (ScalarArg.ValueIsObject).
	HasMapArgs       bool
	HasObjectMapArgs bool
	// HasUnionArgs gates the validateUnionArgument helper, for an argument
	// whose type is a union (ScalarArg.IsUnion).
	HasUnionArgs bool
	// HasPagedEndpoints reports whether an endpoint pages its list (D60);
	// the namespace then imports the SDK's Page, as PageType, and
	// pageItems.
	HasPagedEndpoints bool
	// HasSubscribableEndpoints reports whether an endpoint is @subscribable
	// (#696); the namespace then imports toSubscribeOptions and SubscribeOptions.
	HasSubscribableEndpoints bool
	// PageType is the name the namespace gives the SDK's Page: Page, or
	// SDKPage when the namespace imports a schema type named Page.
	PageType string
	// Members are the namespace's members that hold the operations of a
	// table's behavior uses (D103), one per use, in first-seen order:
	// sdk.order.status.transition. Their endpoints are not in Endpoints.
	Members []BehaviorMemberInfo
}

// BehaviorMemberInfo is a namespace's member holding the operations of one
// behavior use (D103), a class of its own in the namespace's file.
type BehaviorMemberInfo struct {
	// Name is the member's name, the use's in camelCase (paymentStatus).
	Name string
	// Use, Type and Behavior are the use's id, its table and its
	// behavior.
	Use, Type, Behavior string
	// ClassName is the member's class (ShipmentPaymentStatusOperations).
	ClassName string
	// Endpoints are the use's operations, each method named for its
	// operation (transition).
	Endpoints []EndpointInfo
}

// AllEndpoints returns the namespace's own endpoints and then each
// member's.
func (n NamespaceInfo) AllEndpoints() []EndpointInfo {
	out := append([]EndpointInfo(nil), n.Endpoints...)
	for _, member := range n.Members {
		out = append(out, member.Endpoints...)
	}
	return out
}

// MemberData is the namespace template's data for a member's class: the
// namespace with the member's endpoints as its own, unscoped, since a
// member takes no scope.
func (d NamespaceTemplateData) MemberData(member BehaviorMemberInfo) NamespaceTemplateData {
	ns := d.Namespace
	ns.Endpoints = member.Endpoints
	ns.Members = nil
	ns.IsScopedNS, ns.ScopeParamName = false, ""
	return NamespaceTemplateData{SDK: d.SDK, Namespace: ns}
}

// DecodeImports returns the client.ts functions namespace's methods decode
// their responses with under typescript.sdk_decode_in_place = "on", sorted;
// none without the key.
func (o *SDKOutput) DecodeImports(namespace NamespaceInfo) []string {
	if o == nil || !o.DecodesInPlace {
		return nil
	}
	seen := map[string]bool{}
	for _, endpoint := range namespace.AllEndpoints() {
		if helper := endpoint.DecodeInPlaceHelper(); helper != "" {
			seen[helper] = true
		}
	}
	helpers := make([]string, 0, len(seen))
	for helper := range seen {
		helpers = append(helpers, helper)
	}
	sort.Strings(helpers)
	return helpers
}

// NamespaceTemplateData is the data namespace.tmpl renders a namespace's
// file from.
type NamespaceTemplateData struct {
	SDK       *SDKOutput
	Namespace NamespaceInfo
}

// EndpointInfo represents a single API endpoint for the SDK
type EndpointInfo struct {
	Name           string             // Method name (e.g., "sendMagicLink")
	Member         string             // the behavior use's member holding the method (D103), e.g. "status"; "" for a namespace's own
	ToolName       string             // Tool name (apigen.ToolName, e.g., "auth.sendMagicLink")
	OperationID    string             // OpenAPI operation id (the handler name)
	Title          string             // @docs title; "" without it
	Docs           *ir.OperationDocs  // @docs record; nil without it
	MCP            *ir.OperationMCP   // resolved @mcp record; nil without it
	RequiredPerms  []string           // permissions the route requires
	Path           string             // API path (e.g., "/api/auth/send-magic-link")
	Method         string             // HTTP method (GET, POST, etc.)
	InputType      string             // TypeScript input type (if any)
	InputChecks    []string           // sentences of the input type's @check declarations
	OutputType     string             // TypeScript output type
	OutputIsArray  bool               // Whether output is an array
	HasInput       bool               // Whether endpoint has input
	InputRequired  bool               // Whether the input argument is non-null (!) in GraphQL
	RequiresAuth   bool               // Whether endpoint requires authentication
	PathParams     []PathParam        // Path parameters
	QueryParams    []QueryParam       // Query string parameters (from @query directive)
	ScalarArgs     []ScalarArg        // Scalar arguments (not input types)
	Description    string             // @docs description, else the operation's comment
	TSPath         string             // TypeScript template literal path
	ResourceTSPath string             // resource route path as TypeScript template literal
	Encrypted      bool               // Whether endpoint payload must be encrypted
	Filter         *apigen.FilterInfo // FilterBy (D106); nil when the endpoint takes no filter
	FilterType     string             // the filter's exported type (CatalogListPartsFilter); set with Filter
	Sort           *apigen.PageSort   // SortBy (D60, amended), paged or unpaged; nil when the endpoint does not sort
	SortTermType   string             // exported single-term union type (CatalogListItemsSortTerm); set with Sort
	SortType       string             // exported sort input type (CatalogListItemsSort); set with Sort
	Page           *apigen.PageInfo   // @paginated (D60); nil when the endpoint does not page
	PageType       string             // the namespace's name for the SDK's Page; set with Page

	// InputDefaults are the input type's required fields the schema gives
	// a default, which the method's input may leave out (InputTSType), and
	// InputFillsDefaults says whether the input holds any default, one of
	// its own or of a value it holds, which the method fills in before it
	// checks the input (InputDefaulter, #1055).
	InputDefaults      []string
	InputFillsDefaults bool

	// File upload configuration
	HasFileUpload    bool              // True if any input field is a file-type scalar
	FileUploadFields []FileUploadField // File upload field metadata for multipart handling

	// FileDownload is the endpoint's FileDownload result (D81), nil for
	// every other: the method resolves to a DownloadedFile, the bytes and
	// the filename the server offered.
	FileDownload *ir.FileDownloadDef
	// BinaryStream is the endpoint's @httpBinaryStream (D167), nil for
	// every other: the method resolves to a BinaryStreamResponse, the
	// success body unread, not to OutputType.
	BinaryStream *ir.HTTPBinaryStreamDef
	// Export is set for an export (#820), whose method yields the rows its
	// stream's lines hold.
	Export bool
	// Idempotent is the endpoint's @idempotent config (D140, #594), nil for
	// non-idempotent operations: the method sends an Idempotency-Key, its
	// options' idempotencyKey or a UUID it makes.
	Idempotent *ir.IdempotentConfig
	// ClientTimeout is how many seconds the client waits for the endpoint
	// when SDKConfig.timeout does not say it
	// (apigen.EndpointInfo.ClientTimeout), 0 for its default.
	ClientTimeout int
	// Subscribable is the endpoint's @subscribable config (#696), nil for
	// non-subscribable operations.
	Subscribable *ir.SubscribableConfig
	// WriteTable is the table the endpoint writes, by its name in the
	// database (writeTable): the live client marks the results that watch
	// it stale when the write is sent (#698). "" for an operation that
	// names none.
	WriteTable string
	// ReadsByPost marks a read that is a POST (readsByPost): the live
	// client lists it with no writes (#1360).
	ReadsByPost bool

	// JSON parse configuration
	HasOutputParser bool // True if the output type has a parseFromJSON function

	// OutputIsArrayOfArrays marks a T[][] response; OutputIsArray is also
	// set.
	OutputIsArrayOfArrays bool
	// OutputIsMap marks a Record<string, T> response, or, with
	// OutputIsArray, Record<string, T[]>: each value is parsed as a
	// response of the output at its list levels is.
	OutputIsMap bool
	// OutputNullable marks a response that may be null (Nullable<T>),
	// typed T | null and not parsed when null.
	OutputNullable bool
}

// ScalarArg is an argument of an endpoint without an input type: a body
// argument, or on GET a query string value.
type ScalarArg struct {
	apigen.ScalarArg
	// ValueIsObject marks a map argument whose values are of an object type
	// of the types package. Each value runs validate<T>, its errors at
	// name[key].field as the route reports them; validate<T>Required, which
	// a value of a scalar or an enum runs, would report them as one error at
	// name[key].
	ValueIsObject bool
	// IsUnion marks an argument whose type is a union, alone, in a list or
	// a map. Each value runs the types package's validate<Union>, which
	// validates the member the union picks, its errors nested under the
	// value's path (name, name[i], name[key]) as the route reports them. A
	// value no member reads is sent as it is, for the route to refuse.
	IsUnion bool
}

// FileUploadField represents a file upload field in an endpoint's input for TypeScript SDK
type FileUploadField struct {
	Name       string // Field name from the input type (camelCase)
	TSName     string // TypeScript property name (camelCase)
	ScalarType string // The file scalar type name (e.g., "Image", "PDF")
	Required   bool   // Whether this file field is required
}

// PathParam represents a path parameter
type PathParam struct {
	Name        string            // Parameter name (e.g., "orderId")
	TSName      string            // TypeScript variable name
	TSType      string            // TypeScript type
	IRType      string            // Original IR type name (for JSON Schema conversion)
	Reference   *apigen.Reference // the reference it holds (D61), for the tool documents; nil when none
	Description string            // reader-facing description from the schema argument comment
	In          []string          // the members of its enum it may hold, for the tool documents; nil for any
}

// QueryParam represents a query string parameter (from @query directive)
type QueryParam struct {
	Name     string // Parameter name (e.g., "limit")
	TSName   string // TypeScript variable name (e.g., "limit")
	TSType   string // TypeScript type (e.g., "number")
	IRType   string // Original IR type name (e.g., "number")
	Required bool   // Whether parameter is required
	IsArray  bool   // Whether the value is an array, sent as one comma-separated value
	IsMap    bool   // Whether the value is a string-keyed object
	// ItemIsText marks a list whose items are not numbers or booleans, so
	// one may be empty or hold a comma or surrounding space, which the
	// comma-separated value (?name=a,b) cannot carry.
	ItemIsText bool

	ir.ValueRules

	Reference   *apigen.Reference // the reference it holds (D61), for the tool documents; nil when none
	Search      bool              // the operation's search argument (D62)
	Description string            // reader-facing description from the schema argument comment
	// Sort is the paged operation's sort argument (D60, amended), for the
	// tool documents, which list its values; nil for every other. The
	// method sends it as the optional string it is, and the route refuses
	// a value it does not offer.
	Sort *apigen.SortParam
}

// ChecksItems reports whether the SDK checks each item of a list parameter
// before the request: that the comma-separated value carries a text item
// as it is, then the argument's rules, which the route checks per item: a
// length or pattern rule on a text item, a range rule on a number.
func (p QueryParam) ChecksItems() bool {
	if !p.IsArray {
		return false
	}
	if p.ItemIsText {
		return true
	}
	return p.HasRange()
}

// ChecksListMin reports whether listMin bounds a value the SDK sends. A
// list is sent only with at least one item, so a minimum of one or none
// bounds nothing.
func (p QueryParam) ChecksListMin() bool {
	if p.ValidateListMin == nil {
		return false
	}
	return !p.IsArray || *p.ValidateListMin > 1
}

// ChecksList reports whether the SDK checks a list parameter as a whole:
// that a required one has an item, or its listMin or listMax.
func (p QueryParam) ChecksList() bool {
	return p.IsArray && (p.Required || p.ChecksListMin() || p.ValidateListMax != nil)
}

// Validates reports whether the SDK checks the parameter before the
// request: its rules, or, for a list, that a required one has an item and
// that each item is one the comma-separated value carries.
func (p QueryParam) Validates() bool {
	if p.IsArray {
		return p.ChecksList() || p.ChecksItems()
	}
	return p.Any()
}

// Validator is the types package's function the method checks the
// argument's values with (D101): validate<T> for a union's value, which
// validates the member the union picks, and for a map's value of an object
// type; validate<T>Required for each element of a list and each value of a
// map, and for a required value; validate<T> for an optional one. It is
// "" for a language primitive, which has none.
func (a ScalarArg) Validator() string {
	if codegen.IsLanguagePrimitive(a.Type) {
		return ""
	}
	validator := "validate" + normalizeTSTypeIdentifier(a.Type)
	switch {
	case a.ValueIsObject || a.IsUnion:
		return validator
	case a.IsArray || a.IsMap || a.Required:
		return validator + "Required"
	default:
		return validator
	}
}

// SDKOutput contains all generated SDK code metadata
type SDKOutput struct {
	SchemaName                string          // Schema name (e.g., "my-api")
	Author                    string          // package.json author, from Naming.PackageAuthor
	SDKClassName              string          // Main SDK class name (e.g., "WebApiSDK")
	PackageName               string          // NPM package name (e.g., "@schemas/my-api-sdk")
	TypesPackage              string          // Types package name (e.g., "@schemas/my-api-types")
	Namespaces                []NamespaceInfo // All namespaces
	HasAuth                   bool            // Whether any endpoint requires auth
	HasFilteredEndpoints      bool            // Whether any endpoint takes a filter (FilterBy, D106), which gates filterParams and withFilter in client.ts
	HasExports                bool            // Whether any endpoint is an export (gates exportRows, #820)
	HasPagedEndpoints         bool            // Whether any endpoint is @paginated (gates Page and pageItems, D60)
	HasShareLinks             bool            // Whether a share link alone reaches an endpoint (gates SDKConfig.shareLink, #1360)
	HasOperationTimeouts      bool            // Whether an endpoint may take longer than the client's 30 seconds (gates HttpRequestOptions.operationTimeout)
	HasSubscribableEndpoints  bool            // Whether any endpoint is @subscribable (gates SubscribeOptions and HttpClient.subscribe, #696)
	HasCollaborativeEndpoints bool            // Whether any behavior member uses Collaborative (gates collaborative.ts and onSignal, #697)
	MultiplexWebSocketPath    string          // Configured outputs.api.subscriptions.multiplexWebSocket path (#927), empty when disabled
	HasSortedEndpoints        bool            // Whether a paged endpoint takes a sort (SortBy, D60 amended), which the README's paged lists then name
	HasPushDevices            bool            // Whether the API's database declares @notifier("pushDevices") (#932)
	Timestamp                 string          // Generation timestamp
	Version                   string          // Package version

	// CookieSessions reports whether the API's sessions can travel in the
	// session cookie (D50): its authDb has a User table. SDKConfig then
	// takes credentials, which the client passes to fetch, and a client
	// configured with credentials and no auth sends no Authorization.
	// Generate sets it when the API serves the user model's operations; the
	// build sets it too for an API whose authDb has a User table and which
	// serves none, whose users sign in through another API.
	CookieSessions bool
	// LoginNamespace is the namespace whose login signs a user in, empty
	// when the API has none.
	LoginNamespace string

	// LazyValidation loads the types package's validators and parsers, and
	// superscalar's WebAssembly core with them, with a dynamic import on a
	// namespace's first call rather than when the SDK is imported
	// (outputs.sdk.typescript.lazyValidation, D82): a browser bundle that
	// splits code carries them in a chunk of their own. The build sets it
	// from the API's config.
	LazyValidation bool

	// OperationPermissions writes permissions.ts, the permissions each
	// operation's route requires, which package.json exports as
	// ./permissions (typescript.sdk_operation_permissions = "on").
	OperationPermissions bool

	// DecodesInPlace decodes each response payload in place
	// (typescript.sdk_decode_in_place = "on"): a method copies what its
	// parse<Type>FromJSON returns onto the payload object the response
	// interceptor saw, and returns that object, so data a consumer files
	// under it (a WeakMap keyed by the payload) is found on the result.
	DecodesInPlace bool

	// Live is the live client written beside the SDK (#698): the store,
	// the client typed from the schema and React's binding. Generate sets
	// it for an API with a @subscribable operation, nil for one without.
	Live *LiveClient
}

// Generate generates TypeScript SDK from API output.
// parseableTypes is the set of type names that have parseFromJSON functions
// generated by tsgen. When an endpoint's output type is in this set, the SDK
// method will call parseFromJSON on the response to transform wire-format
// values (e.g. date strings) into proper runtime types (e.g. Date objects).
func Generate(apiOutput *apigen.APIOutput, parseableTypes map[string]bool, clock codegen.Clock) (*SDKOutput, error) {
	if apiOutput == nil || len(apiOutput.Endpoints) == 0 {
		return nil, nil
	}
	// The client sends credentials when any operation needs a caller, public
	// API or not: the TypeScript router enforces @auth on every API, and the
	// OpenAPI document marks such operations bearerAuth either way.
	hasAuth := apiOutput.HasAuth

	output := &SDKOutput{
		SchemaName:     apiOutput.SchemaName,
		SDKClassName:   toSDKClassName(apiOutput.SchemaName),
		PackageName:    apiOutput.Naming.OrDefault().NpmSDKPackage(apiOutput.SchemaName),
		TypesPackage:   apiOutput.Naming.OrDefault().NpmTypesPackage(apiOutput.SchemaName),
		Author:         apiOutput.Naming.OrDefault().PackageAuthor,
		Namespaces:     []NamespaceInfo{},
		HasAuth:        hasAuth,
		HasPushDevices: apiOutput.Deps.Wiring != nil && apiOutput.Deps.Wiring.PushDevices,
		Timestamp:      clock.RFC3339(),
		Version:        "1.0.0",

		OperationPermissions: apiOutput.Naming.OrDefault().TypeScript.WritesSDKOperationPermissions(),
		DecodesInPlace:       apiOutput.Naming.OrDefault().TypeScript.DecodesSDKResponsesInPlace(),
	}

	// Group endpoints by namespace
	namespaceMap := make(map[string]*NamespaceInfo)
	importsMap := make(map[string]map[string]bool) // Track unique imports per namespace
	// Each namespace's API endpoints, and the SDK endpoints of its behavior
	// operations by operation id, which its members hold (D103).
	apiEndpoints := make(map[string][]apigen.EndpointInfo)
	behaviorEndpoints := make(map[string]EndpointInfo)

	output.HasShareLinks = apiOutput.OpensToLinks()
	for _, endpoint := range apiOutput.Endpoints {
		if endpoint.IsWebhook {
			continue
		}
		ns := endpoint.Namespace
		if ns == "" {
			ns = "root"
		}

		// Initialize namespace if not exists
		if _, exists := namespaceMap[ns]; !exists {
			namespaceMap[ns] = &NamespaceInfo{
				Name:                ns,
				ClassName:           tsutil.ToClassName(ns) + "Namespace",
				Endpoints:           []EndpointInfo{},
				IsScopedNS:          endpoint.IsScopedEndpoint,
				HasAuth:             false,
				HasEncryptedPayload: false,
				Imports:             []string{},
			}
			importsMap[ns] = make(map[string]bool)
			if endpoint.IsScopedEndpoint {
				namespaceMap[ns].ScopeParamName = endpoint.ScopeParamName
			}
		}

		// Convert endpoint to SDK format. A behavior operation is a method
		// of its use's member, named for the operation (D103).
		sdkEndpoint := convertEndpoint(endpoint, parseableTypes, apiOutput.TypeUnions)
		apiEndpoints[ns] = append(apiEndpoints[ns], endpoint)
		if marker := endpoint.BehaviorOperation(); marker != nil {
			sdkEndpoint.Name = tsutil.ToCamelCase(marker.Operation)
			sdkEndpoint.Member = tsutil.ToCamelCase(marker.Use)
			sdkEndpoint.ToolName = toolsutil.BehaviorToolName(ns, marker.Use, marker.Operation)
			behaviorEndpoints[sdkEndpoint.OperationID] = sdkEndpoint
		} else {
			namespaceMap[ns].Endpoints = append(namespaceMap[ns].Endpoints, sdkEndpoint)
		}

		// The types the namespace names, from the types package.
		if endpoint.InputType != "" {
			importsMap[ns][normalizeTSTypeIdentifier(endpoint.InputType)] = true
		}
		if sdkEndpoint.InputValidator() != "" {
			importsMap[ns]["ValidationResult"] = true
		}
		if endpoint.OutputType != "" && !codegen.IsLanguagePrimitive(endpoint.OutputType) {
			// Bare language primitives are built-in TypeScript types; only
			// named types are imported from the types package.
			importsMap[ns][normalizeTSTypeIdentifier(endpoint.OutputType)] = true
		}
		for _, arg := range sdkEndpoint.ScalarArgs {
			if arg.IsMap && !arg.IsUnion {
				namespaceMap[ns].HasMapArgs = true
				importsMap[ns]["ValidationErrors"] = true
			}
			if arg.ValueIsObject {
				namespaceMap[ns].HasObjectMapArgs = true
			}
			if arg.IsUnion {
				namespaceMap[ns].HasUnionArgs = true
				importsMap[ns]["ValidationErrors"] = true
				importsMap[ns]["ValidationResult"] = true
			}
			// Bare language primitives have no generated type alias in the
			// types package; only named scalars import (e.g., Email, JWT).
			if !codegen.IsLanguagePrimitive(arg.Type) {
				importsMap[ns][normalizeTSTypeIdentifier(arg.Type)] = true
			}
		}
		// Enum and scalar types used in query parameters.
		for _, param := range sdkEndpoint.QueryParams {
			if !codegen.IsLanguagePrimitive(param.IRType) {
				importsMap[ns][IRTypeToTSType(param.IRType)] = true
			}
		}

		// Track if any endpoint in namespace requires auth
		if endpoint.RequiresAuth {
			namespaceMap[ns].HasAuth = true
		}
		if endpoint.IdentityOperation != "" {
			output.CookieSessions = true
			if endpoint.IdentityOperation == ir.IdentityOpLogin {
				output.LoginNamespace = ns
			}
		}
		if endpoint.Encrypted && apigen.EncryptedBodyMethod(endpoint.Method) {
			namespaceMap[ns].HasEncryptedPayload = true
		}
		if sdkEndpoint.Filter != nil {
			namespaceMap[ns].HasFilteredEndpoints = true
			output.HasFilteredEndpoints = true
			// A filter's enum field is typed by the enum.
			for _, name := range sdkEndpoint.filterTypeImports() {
				importsMap[ns][name] = true
			}
		}
		if sdkEndpoint.HasFileUpload {
			namespaceMap[ns].HasFileUpload = true
		}
		if sdkEndpoint.FileDownload != nil {
			namespaceMap[ns].HasFileDownload = true
		}
		if sdkEndpoint.Export {
			namespaceMap[ns].HasExports = true
			output.HasExports = true
		} else if sdkEndpoint.BinaryStream != nil {
			namespaceMap[ns].HasBinaryStream = true
		}
		if sdkEndpoint.Page != nil {
			namespaceMap[ns].HasPagedEndpoints = true
			output.HasPagedEndpoints = true
		}
		if sdkEndpoint.ClientTimeout > 0 {
			output.HasOperationTimeouts = true
		}
		if sdkEndpoint.Sort != nil {
			namespaceMap[ns].HasSortedEndpoints = true
			output.HasSortedEndpoints = true
		}
		if sdkEndpoint.Subscribable != nil {
			namespaceMap[ns].HasSubscribableEndpoints = true
			output.HasSubscribableEndpoints = true
		}
	}
	if apiOutput.HasMultiplexWebSocket() {
		output.MultiplexWebSocketPath = apiOutput.MultiplexWebSocketPath()
	}

	// Each namespace's behavior uses become its members (D103), checked
	// against its own operations.
	for _, ns := range slices.Sorted(maps.Keys(apiEndpoints)) {
		endpoints := apiEndpoints[ns]
		members, err := toolsutil.BehaviorMembers(ns, endpoints)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			info := BehaviorMemberInfo{
				Name: tsutil.ToCamelCase(member.Use), Use: member.Use, Type: member.Type, Behavior: member.Behavior,
				ClassName: tsutil.ToClassName(ns) + codegen.ToPascalCase(member.Use) + "Operations",
			}
			if member.Behavior == "Collaborative" {
				output.HasCollaborativeEndpoints = true
			}
			for _, ep := range member.Endpoints {
				info.Endpoints = append(info.Endpoints, behaviorEndpoints[ep.HandlerName])
			}
			namespaceMap[ns].Members = append(namespaceMap[ns].Members, info)
		}
	}

	// The values each namespace calls, from the types package: decided by
	// the predicates its template calls them under (D101).
	for ns, imports := range importsMap {
		for _, value := range namespaceMap[ns].typesValues() {
			imports[value] = true
		}
	}

	// Build sorted import lists for each namespace
	for ns, imports := range importsMap {
		importList := make([]string, 0, len(imports))
		for imp := range imports {
			importList = append(importList, imp)
		}
		sort.Strings(importList)
		namespaceMap[ns].Imports = importList
		if namespaceMap[ns].HasPagedEndpoints {
			setPageType(namespaceMap[ns], imports)
		}
	}

	// Convert map to sorted slice
	namespaces := make([]NamespaceInfo, 0, len(namespaceMap))
	for _, ns := range namespaceMap {
		namespaces = append(namespaces, *ns)
	}

	// Sort namespaces by name for consistent output
	sort.Slice(namespaces, func(i, j int) bool {
		return namespaces[i].Name < namespaces[j].Name
	})

	output.Namespaces = namespaces
	output.Live = buildLive(output)

	return output, nil
}

// convertEndpoint converts apigen endpoint to SDK endpoint.
func convertEndpoint(ep apigen.EndpointInfo, parseableTypes map[string]bool, unions map[string]apigen.ToolUnionInfo) EndpointInfo {
	tsPath := convertPathToTS(ep.Path, ep.PathParams)

	tsPathParams := make([]PathParam, len(ep.PathParams))
	for i, param := range ep.PathParams {
		tsPathParams[i] = PathParam{
			Name:        param.Name,
			TSName:      tsutil.ToCamelCase(param.Name),
			TSType:      tsutil.IRTypeToTSType(param.Type),
			IRType:      param.Type,
			Reference:   param.Reference,
			Description: param.Description,
			In:          param.ValidateIn,
		}
	}

	fileUploadFields := make([]FileUploadField, len(ep.FileUploadFields))
	for i, field := range ep.FileUploadFields {
		scalarType := field.ScalarType
		if codegen.IsLanguagePrimitive(scalarType) {
			// A FileUpload field (D81) is a string of no scalar.
			scalarType = ""
		}
		fileUploadFields[i] = FileUploadField{
			Name:       field.Name,
			TSName:     tsutil.ToCamelCase(field.Name),
			ScalarType: scalarType,
			Required:   field.Required,
		}
	}

	tsQueryParams := make([]QueryParam, len(ep.QueryParams))
	for i, param := range ep.QueryParams {
		tsType := IRTypeToTSType(param.Type)
		if param.IsArray {
			tsType += "[]"
		}
		tsQueryParams[i] = QueryParam{
			Name:       param.Name,
			TSName:     tsutil.ToCamelCase(param.Name),
			TSType:     tsType,
			IRType:     param.Type,
			Required:   param.Required,
			IsArray:    param.IsArray,
			IsMap:      param.IsMap,
			ItemIsText: param.IsArray && sendsText(param),

			ValueRules: param.ValueRules,

			Reference:   param.Reference,
			Search:      param.Search,
			Sort:        param.Sort,
			Description: param.Description,
		}
	}

	httpMethod := ep.Method

	// A stream (D167) is returned unread: there is no value to parse, but
	// for an export's rows.
	hasOutputParser := ep.OutputType != "" && (ep.BinaryStream == nil || ep.Exports()) &&
		!codegen.IsLanguagePrimitive(ep.OutputType) &&
		parseableTypes[ep.OutputType]

	description := ep.Description
	if ep.Docs != nil {
		description = ep.Docs.Description
	}

	// A map argument's values are validated one by one; an object type's
	// values run its own validate<T>, which the types package generates for
	// each of its types (parseableTypes).
	scalarArgs := make([]ScalarArg, len(ep.ScalarArgs))
	for i, arg := range ep.ScalarArgs {
		_, isUnion := unions[arg.Type]
		scalarArgs[i] = ScalarArg{ScalarArg: arg, ValueIsObject: arg.IsMap && parseableTypes[arg.Type] && !isUnion, IsUnion: isUnion}
	}

	return EndpointInfo{
		Name:             tsutil.ToCamelCase(ep.Name),
		ToolName:         apigen.ToolName(ep.Namespace, ep.Name),
		OperationID:      ep.HandlerName,
		Title:            ep.Title,
		Docs:             ep.Docs,
		MCP:              ep.MCP,
		RequiredPerms:    append([]string(nil), ep.RequiredPerms...),
		Path:             ep.Path,
		Method:           strings.ToUpper(httpMethod),
		InputType:        ep.InputType,
		InputChecks:      ep.InputChecks,
		OutputType:       ep.OutputType,
		OutputIsArray:    ep.OutputIsArray,
		HasInput:         ep.HasInput,
		InputRequired:    ep.InputRequired,
		RequiresAuth:     ep.RequiresAuth,
		PathParams:       tsPathParams,
		QueryParams:      tsQueryParams,
		ScalarArgs:       scalarArgs,
		Description:      description,
		TSPath:           tsPath,
		Encrypted:        ep.Encrypted,
		Filter:           ep.Filter,
		FilterType:       filterTypeName(ep),
		Sort:             ep.Sort,
		SortTermType:     sortTermTypeName(ep),
		SortType:         sortTypeName(ep),
		Page:             ep.Page,
		HasFileUpload:    ep.HasFileUpload,
		FileUploadFields: fileUploadFields,
		FileDownload:     ep.FileDownload,
		BinaryStream:     ep.BinaryStream,
		Export:           ep.Exports(),
		Idempotent:       ep.Idempotent,
		ClientTimeout:    ep.ClientTimeout(),
		Subscribable:     ep.Subscribable,
		WriteTable:       writeTable(ep.Operation),
		ReadsByPost:      readsByPost(ep.Operation),
		HasOutputParser:  hasOutputParser,

		OutputIsArrayOfArrays: ep.OutputIsArrayOfArrays,
		OutputIsMap:           ep.OutputIsMap,
		OutputNullable:        ep.OutputNullable,
		InputDefaults:         ep.InputDefaults,
		InputFillsDefaults:    ep.InputFillsDefaults,
	}
}

// setPageType names the SDK's Page in a namespace with a paged endpoint:
// Page, unless the namespace imports a schema type of that name.
func setPageType(ns *NamespaceInfo, imports map[string]bool) {
	ns.PageType = "Page"
	if imports["Page"] {
		ns.PageType = "SDKPage"
	}
	for i := range ns.Endpoints {
		if ns.Endpoints[i].Page != nil {
			ns.Endpoints[i].PageType = ns.PageType
		}
	}
}

// InputValidator is the types package's validate<Input> the method checks
// its input with, or "" when it checks none: an endpoint without an input
// type, or a file upload's, whose method sends its input as it is.
func (e EndpointInfo) InputValidator() string {
	if !e.HasInput || e.HasFileUpload {
		return ""
	}
	return "validate" + normalizeTSTypeIdentifier(e.InputType)
}

// InputDefaulter is the types package's apply<Input>Defaults, which the
// method fills its input's defaults with before it checks it, as the
// server does before it checks the request (#1055): a field the schema
// gives a default is none the caller must send. "" for a method that
// checks no input, and for an input that holds no default.
func (e EndpointInfo) InputDefaulter() string {
	if e.InputValidator() == "" || !e.InputFillsDefaults {
		return ""
	}
	return "apply" + normalizeTSTypeIdentifier(e.InputType) + "Defaults"
}

// InputTSType is the type of the method's input: the input type of the
// types package, with each required field the schema gives a default
// optional, since the server fills it in a request that leaves it out
// (#1055). The types package's own type is the value with its defaults
// filled in, where such a field is always there.
func (e EndpointInfo) InputTSType() string {
	name := normalizeTSTypeIdentifier(e.InputType)
	if len(e.InputDefaults) == 0 {
		return name
	}
	keys := make([]string, len(e.InputDefaults))
	for i, field := range e.InputDefaults {
		keys[i] = tsutil.Quote(field)
	}
	union := strings.Join(keys, " | ")
	return "Omit<" + name + ", " + union + "> & Partial<Pick<" + name + ", " + union + ">>"
}

// DecodeInPlaceHelper is the client.ts function the method decodes its
// response in place with under typescript.sdk_decode_in_place = "on", or ""
// when the output type has no parser (HasOutputParser).
func (e EndpointInfo) DecodeInPlaceHelper() string {
	switch {
	case !e.HasOutputParser:
		return ""
	case e.Page != nil:
		return "decodePayloads"
	case e.OutputIsMap:
		return "decodePayloadMap"
	case e.OutputIsArrayOfArrays:
		return "decodePayloadRows"
	case e.OutputIsArray:
		return "decodePayloads"
	default:
		return "decodePayload"
	}
}

// OutputParser is the types package's parse<T>FromJSON the method reads its
// response with, or "" when the output type has none (HasOutputParser).
func (e EndpointInfo) OutputParser() string {
	if !e.HasOutputParser {
		return ""
	}
	return "parse" + normalizeTSTypeIdentifier(e.OutputType) + "FromJSON"
}

// ValidatesArgs reports whether the method checks its body arguments
// before the request, into a ValidationErrors it builds: an endpoint
// without an input type that takes them.
func (e EndpointInfo) ValidatesArgs() bool {
	return !e.HasInput && len(e.ScalarArgs) > 0
}

// ValidatesQuery reports whether the method checks its query parameters
// before the request, into a ValidationErrors it builds: whether one of
// them is checked (QueryParam.Validates), a list's items among them.
func (e EndpointInfo) ValidatesQuery() bool {
	for _, param := range e.QueryParams {
		if param.Validates() {
			return true
		}
	}
	return false
}

// typesValues are the values of the types package the method calls: its
// input's validator, its response's parser, its body arguments'
// validators, and newValidationErrors and setFieldErrors when it builds a
// ValidationErrors of its own, for its body arguments or its query
// parameters. The template calls each under the predicate that lists it
// here, so the namespace, which declares its methods' (D101), declares
// every one a method calls.
func (e EndpointInfo) typesValues() []string {
	var values []string
	for _, value := range []string{e.InputValidator(), e.InputDefaulter(), e.OutputParser()} {
		if value != "" {
			values = append(values, value)
		}
	}
	if e.ValidatesArgs() || e.ValidatesQuery() {
		values = append(values, "newValidationErrors", "setFieldErrors")
	}
	if e.ValidatesArgs() {
		for _, arg := range e.ScalarArgs {
			if validator := arg.Validator(); validator != "" {
				values = append(values, validator)
			}
		}
	}
	return values
}

// typesValues are the values of the types package the namespace calls
// (D101): its methods' (EndpointInfo.typesValues), and its helpers':
// setFieldErrors, which validateMapArgument, validateUnionArgument and
// setObjectErrors call, and addNestedErrors, which validateUnionArgument
// calls. The template writes each helper under the flag that lists its
// values here.
func (n NamespaceInfo) typesValues() []string {
	var values []string
	for _, endpoint := range n.AllEndpoints() {
		values = append(values, endpoint.typesValues()...)
	}
	if n.HasMapArgs || n.HasUnionArgs || n.HasObjectMapArgs {
		values = append(values, "setFieldErrors")
	}
	if n.HasUnionArgs {
		values = append(values, "addNestedErrors")
	}
	return values
}

// HasQuery reports whether the method takes a query object: its query
// parameters, a paged endpoint's cursor and limit (D60), or a filtered
// endpoint's filter (D106).
func (e EndpointInfo) HasQuery() bool {
	return len(e.QueryParams) > 0 || e.Page != nil || e.Filter != nil
}

// TSItemType is the TypeScript type of one item of a paged endpoint's list
// (D60), which its <name>All yields.
func (e EndpointInfo) TSItemType() string {
	return normalizeTSTypeIdentifier(e.OutputType)
}

// MethodPath is the endpoint's method below its namespace: its name, or a
// behavior operation's member and name (status.transition, D103).
func (e EndpointInfo) MethodPath() string {
	if e.Member != "" {
		return e.Member + "." + e.Name
	}
	return e.Name
}

// AllName is the name of a paged endpoint's iterator, <name>All (D60).
func (e EndpointInfo) AllName() string {
	return e.Name + "All"
}

// SubscribeName is the name of a @subscribable endpoint's SSE async iterator,
// subscribe<PascalName> (#696).
func (e EndpointInfo) SubscribeName() string {
	return "subscribe" + codegen.ToPascalCase(e.Name)
}

// OutputArrayDepth is 0 for a T response, 1 for T[] and 2 for T[][].
func (e EndpointInfo) OutputArrayDepth() int {
	return ir.TypeRef{IsArray: e.OutputIsArray, IsArrayOfArrays: e.OutputIsArrayOfArrays}.ArrayDepth()
}

// TSOutputType is the TypeScript type of the response: the output type
// with one "[]" per list level ("GridView", "GridView[]", "string[][]"),
// in a Record<string, ...> for a map, with "| null" when the response may
// be null, or a paged endpoint's page of its items ("Page<ItemView>", D60).
func (e EndpointInfo) TSOutputType() string {
	if e.FileDownload != nil {
		return "DownloadedFile"
	}
	if e.BinaryStream != nil {
		return "BinaryStreamResponse"
	}
	if e.Page != nil {
		pageType := e.PageType
		if pageType == "" {
			pageType = "Page"
		}
		return pageType + "<" + e.TSItemType() + ">"
	}
	tsType := codegen.WrapArray(normalizeTSTypeIdentifier(e.OutputType), e.OutputArrayDepth(), func(inner string) string {
		return inner + "[]"
	})
	if e.OutputIsMap {
		tsType = "Record<string, " + tsType + ">"
	}
	if e.OutputNullable {
		tsType += " | null"
	}
	return tsType
}

// IRTypeToTSType converts an IR type-reference name to a TypeScript type for
// query parameters. The IR language primitives are spelled exactly like the
// TypeScript primitives, so they pass through.
func IRTypeToTSType(irType string) string {
	if codegen.IsLanguagePrimitive(irType) {
		return irType
	}
	// For custom scalars and enums, return an identifier-safe symbol.
	return normalizeTSTypeIdentifier(irType)
}

// convertPathToTS converts path with parameters to the body of a TypeScript
// template literal: the path's text escaped (tsutil.EscapeTemplateLiteral),
// since a route's path is free text a backquote, a backslash or a ${ in
// would otherwise end the literal or start a substitution, and each
// {param} a substitution of its value.
func convertPathToTS(path string, pathParams []apigen.Param) string {
	tsPath := tsutil.EscapeTemplateLiteral(path)
	for _, param := range pathParams {
		placeholder := fmt.Sprintf("{%s}", param.Name)
		tsPath = strings.ReplaceAll(tsPath, placeholder, tsPathSegment(tsutil.ToCamelCase(param.Name)))
	}
	return tsPath
}

// tsPathSegment is the template literal substitution that writes the value
// of expr as one path segment, percent-encoded once by encodeURIComponent.
// Every server decodes a path parameter exactly once, so a value holding %,
// /, ? or # reaches the implementation as it was passed; `new URL` would
// leave % and / as they are and cut the path at ? and #.
func tsPathSegment(expr string) string {
	return "${encodeURIComponent(" + expr + ")}"
}

// toSDKClassName converts schema name to SDK class name
// Example: "my-api" -> "MyApiSDK"
func toSDKClassName(schemaName string) string {
	return tsutil.ToClassName(schemaName) + "SDK"
}

// ClassName is the root client class the TypeScript SDK of the schema
// named schemaName exports: "my-api" is MyApiSDK.
func ClassName(schemaName string) string {
	return toSDKClassName(schemaName)
}

// WriteSDKWithTools writes the generated SDK and tool calling bindings to files.
func WriteSDKWithTools(output *SDKOutput, apiOutput *apigen.APIOutput, outputDir string, clock codegen.Clock) error {
	return WriteSDKWithToolsProfiled(output, apiOutput, outputDir, clock, nil, false)
}

// WriteSDKWithToolsProfiled writes the generated SDK and tool calling bindings with shared codegen profiling.
func WriteSDKWithToolsProfiled(output *SDKOutput, apiOutput *apigen.APIOutput, outputDir string, clock codegen.Clock, prof *profile.Profiler, skipFormat bool, phasePrefixes ...string) error {
	// Create output directory structure
	dirs := []string{
		outputDir,
		filepath.Join(outputDir, "namespaces"),
		filepath.Join(outputDir, "tools"),
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	// Get custom template functions for this generator
	customFuncs := customTemplateFuncs()
	renderer := codegen.NewFileGenerator(
		templatesFS,
		codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), customFuncs),
		codegen.WithProfiler(prof, phasePrefixes...),
		codegen.WithSkipFormat(skipFormat),
	)

	// Generate package.json
	if err := generateFile(renderer, "package.tmpl", filepath.Join(outputDir, "package.json"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate package.json: %w", err)
	}

	// Generate tsconfig.json
	if err := generateFile(renderer, "tsconfig.tmpl", filepath.Join(outputDir, "tsconfig.json"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate tsconfig.json: %w", err)
	}

	// Generate types.ts (SDK types and errors)
	if err := generateFile(renderer, "types.tmpl", filepath.Join(outputDir, "types.ts"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate types.ts: %w", err)
	}

	// Generate client.ts (HTTP client with auth)
	if err := generateFile(renderer, "client.tmpl", filepath.Join(outputDir, "client.ts"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate client.ts: %w", err)
	}

	// Generate namespace files
	for _, ns := range output.Namespaces {
		namespaceOutput := NamespaceTemplateData{
			SDK:       output,
			Namespace: ns,
		}

		filename := fmt.Sprintf("%s.ts", strings.ToLower(ns.Name))
		namespacePath := filepath.Join(outputDir, "namespaces", filename)

		if err := generateFile(renderer, "namespace.tmpl", namespacePath, namespaceOutput, customFuncs); err != nil {
			return fmt.Errorf("failed to generate namespace %s: %w", ns.Name, err)
		}
	}

	// Generate permissions.ts (each operation's required permissions), or
	// remove the one a build with the key on left.
	permissionsPath := filepath.Join(outputDir, PermissionsFile)
	if output.OperationPermissions {
		if err := generateFile(renderer, "permissions.tmpl", permissionsPath, output, customFuncs); err != nil {
			return fmt.Errorf("failed to generate %s: %w", PermissionsFile, err)
		}
	} else if err := os.Remove(permissionsPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove %s: %w", PermissionsFile, err)
	}

	// The live client (#698), or the removal of one a build with a
	// @subscribable operation left.
	if err := writeLive(renderer, output, outputDir, customFuncs); err != nil {
		return err
	}

	// Collaborative CRDT session client (#697), or removal of a stale copy.
	collaborativePath := filepath.Join(outputDir, "collaborative.ts")
	if output.HasCollaborativeEndpoints {
		if err := generateFile(renderer, "collaborative.tmpl", collaborativePath, output, customFuncs); err != nil {
			return fmt.Errorf("failed to generate collaborative.ts: %w", err)
		}
	} else if err := os.Remove(collaborativePath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove collaborative.ts: %w", err)
	}

	// Generate main SDK file (index.ts)
	if err := generateFile(renderer, "sdk.tmpl", filepath.Join(outputDir, "index.ts"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate index.ts: %w", err)
	}

	// Generate README.md
	if err := generateFile(renderer, "readme.tmpl", filepath.Join(outputDir, "README.md"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate README.md: %w", err)
	}

	// Generate tool calling bindings if apiOutput is provided
	if apiOutput != nil {
		toolsOutput, err := GenerateTools(output, apiOutput, clock)
		if err != nil {
			return fmt.Errorf("failed to generate tools: %w", err)
		}

		if toolsOutput != nil && len(toolsOutput.Tools) > 0 {
			toolsFuncs := toolsTemplateFuncs()
			toolsRenderer := codegen.NewFileGenerator(
				templatesFS,
				codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), toolsFuncs),
				codegen.WithProfiler(prof, suffixProfilePrefixes(phasePrefixes, "tools")...),
				codegen.WithSkipFormat(skipFormat),
			)

			// Generate TypeScript tools module
			if err := generateFile(toolsRenderer, "tools-index.tmpl", filepath.Join(outputDir, "tools", "index.ts"), toolsOutput, toolsFuncs); err != nil {
				return fmt.Errorf("failed to generate tools/index.ts: %w", err)
			}

			// The JSON tool documents every SDK writes alike.
			if err := toolsutil.WriteDocuments(
				filepath.Join(outputDir, "tools"),
				toolsOutput,
				[]toolsutil.Document{
					toolsutil.OpenAIDocument,
					toolsutil.AnthropicDocument,
					toolsutil.SchemaDocument,
					toolsutil.MCPAuditDocument,
					toolsutil.MCPBindingDocument,
				},
				codegen.WithProfiler(prof, suffixProfilePrefixes(phasePrefixes, "tools")...),
				codegen.WithSkipFormat(skipFormat),
			); err != nil {
				return err
			}
		}
	}

	// Write a minimal prettier config for generated TypeScript.
	if err := tsutil.CopyPrettierConfig("", outputDir); err != nil {
		return err
	}

	return nil
}

func suffixProfilePrefixes(phasePrefixes []string, suffix string) []string {
	if len(phasePrefixes) == 0 {
		return []string{"codegen." + suffix}
	}
	suffixed := make([]string, 0, len(phasePrefixes))
	for _, prefix := range phasePrefixes {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			prefix = "codegen"
		}
		suffixed = append(suffixed, prefix+"."+suffix)
	}
	return suffixed
}

// customTemplateFuncs returns custom template functions specific to the SDK generator
// These are merged with the base functions from tsutil
func customTemplateFuncs() template.FuncMap {
	return template.FuncMap{
		"jsdoc":             codegen.JSDocText,
		"tsQuote":           tsutil.Quote,
		"jsonQuote":         tsutil.QuoteDouble,
		"reactTypesVersion": func() string { return ReactTypesVersion },
		"join_params": func(params []PathParam) string {
			names := make([]string, len(params))
			for i, p := range params {
				names[i] = fmt.Sprintf("%s: %s", p.TSName, p.TSType)
			}
			return strings.Join(names, ", ")
		},
		"join_params_filtered": func(params []PathParam, isScopedNS bool, scopeParamName string) string {
			var names []string
			for _, p := range params {
				// Skip the scope parameter for scoped namespaces since the constructor holds it
				if isScopedNS && p.TSName == scopeParamName {
					continue
				}
				names = append(names, fmt.Sprintf("%s: %s", p.TSName, p.TSType))
			}
			return strings.Join(names, ", ")
		},
		"has_non_scope_params": func(params []PathParam, isScopedNS bool, scopeParamName string) bool {
			for _, p := range params {
				if isScopedNS && p.TSName == scopeParamName {
					continue
				}
				return true
			}
			return false
		},
		"scoped_path": func(path string, isScopedNS bool, scopeParamName string) string {
			// For scoped namespaces, the scope segment reads this.<scope>.
			if isScopedNS {
				return strings.ReplaceAll(path, tsPathSegment(scopeParamName), tsPathSegment("this."+scopeParamName))
			}
			return path
		},
		"tsType": func(gqlType string) string {
			return IRTypeToTSType(gqlType)
		},
		"type_imports": func(imports []string) []string {
			var typeImports []string
			for _, imp := range imports {
				if isSDKValueImport(imp) {
					continue
				}
				typeImports = append(typeImports, imp)
			}
			return typeImports
		},
		"behavior_member_doc":    toolsutil.BehaviorMemberDoc,
		"behavior_member_phrase": toolsutil.BehaviorMemberPhrase,
		"value_imports": func(imports []string) []string {
			var valueImports []string
			for _, imp := range imports {
				if isSDKValueImport(imp) {
					valueImports = append(valueImports, imp)
				}
			}
			return valueImports
		},
		"type_ref": normalizeTSTypeIdentifier,
		"file_upload_field_union": func(fields []FileUploadField) string {
			// Generate a TypeScript string union for file upload field names
			// Used for Omit<InputType, 'field1' | 'field2'>
			if len(fields) == 0 {
				return "never"
			}
			names := make([]string, len(fields))
			for i, f := range fields {
				names[i] = fmt.Sprintf("'%s'", f.Name)
			}
			return strings.Join(names, " | ")
		},
		"has_query_params": func(params []QueryParam) bool {
			return len(params) > 0
		},
		// A schema pattern is RE2's syntax: the RegExp matches what RE2
		// matches (patterndialect).
		"js_string": tsutil.Quote,
		"js_regexp": func(pattern string) string {
			source, flags := patterndialect.JavaScript(pattern)
			return "new RegExp(" + tsutil.Quote(source) + ", '" + flags + "')"
		},
		"has_encrypted_body": func(method string, encrypted bool) bool {
			return encrypted && apigen.EncryptedBodyMethod(method)
		},
		"query_params_type": func(params []QueryParam) string {
			// Generate TypeScript type for query params object
			// Example: { limit?: number; offset?: number }
			if len(params) == 0 {
				return ""
			}
			var fields []string
			for _, p := range params {
				optional := "?"
				if p.Required {
					optional = ""
				}
				fields = append(fields, fmt.Sprintf("%s%s: %s", p.TSName, optional, p.TSType))
			}
			return "{ " + strings.Join(fields, "; ") + " }"
		},
		"multipart_method": func(method string) string {
			switch method {
			case "PUT":
				return "putMultipart"
			case "PATCH":
				return "patchMultipart"
			default:
				return "postMultipart"
			}
		},
	}
}

func isSDKValueImport(name string) bool {
	return strings.HasPrefix(name, "parse") ||
		strings.HasPrefix(name, "validate") ||
		(strings.HasPrefix(name, "apply") && strings.HasSuffix(name, "Defaults")) ||
		name == "newValidationErrors" ||
		name == "addNestedErrors" ||
		name == "setFieldErrors"
}

// toolsTemplateFuncs returns template functions specific to the tools generator
func toolsTemplateFuncs() template.FuncMap {
	return codegen.MergeTemplateFuncs(toolsutil.TemplateFuncs(), template.FuncMap{
		"escapeBacktick":  tsutil.EscapeTemplateLiteral,
		"escapeBackslash": tsutil.EscapeSingleQuoted,
		"formatToolName":  formatToolNameForTS,
		"toolTypeName":    toPascalCaseToolName,
		"contains": func(slice []string, item string) bool {
			for _, s := range slice {
				if s == item {
					return true
				}
			}
			return false
		},
		"buildInvocationArgs": buildInvocationArgs,
	})
}

// buildInvocationArgs is the argument list invokeTool passes to a tool's
// SDK method, in the order the method declares its parameters: the path
// parameters (a scoped namespace takes its scope in the factory); the input
// type's fields under their names in the types package, or the body
// arguments as one object; the query parameters, with a filtered
// endpoint's filter (D106) and a paged endpoint's cursor and limit, as one
// object; and the options of an encrypted operation.
//
// The SDK method takes body arguments as positional parameters, or all of
// them as one object in the first (the object call, which also works when
// the first argument is itself an object). invokeTool makes the object
// call, which puts the query object in the second parameter, and passes
// undefined for the remaining parameters the method requires, so the call
// type-checks, and before the options of an encrypted operation, which stay
// in their declared place.
func buildInvocationArgs(tool ToolDefinition, ns ToolsNamespace) string {
	params := fmt.Sprintf("(params as %sParams)", toPascalCaseToolName(tool.Name))
	var args []string
	for _, param := range tool.PathParams {
		if ns.IsScopedNS && param.Name == ns.ScopeParam {
			continue
		}
		args = append(args, params+"."+param.TSName)
	}
	bodyStart := len(args)

	var query string
	if len(tool.QueryArgs) > 0 || tool.Page != nil || tool.Filter != nil {
		fields := make([]string, 0, len(tool.QueryArgs)+3)
		for _, arg := range tool.QueryArgs {
			fields = append(fields, fmt.Sprintf("%s: %s.%s", arg.TSName, params, arg.TSName))
		}
		// The method takes the filter (D106) as an object and writes the
		// bracket form.
		if tool.Filter != nil {
			fields = append(fields, fmt.Sprintf("%s: %s.%s", tsPropertyName(tool.FilterParam), params, tool.FilterParam))
		}
		// A paged endpoint's cursor and limit (D60) travel in the query.
		if tool.Page != nil {
			for _, name := range []string{apigen.PageCursorParam, apigen.PageLimitParam} {
				fields = append(fields, fmt.Sprintf("%s: %s.%s", name, params, name))
			}
		}
		query = "{ " + strings.Join(fields, ", ") + " }"
	}

	switch {
	case tool.HasInput:
		fields := make([]string, 0, len(tool.InputFields))
		for _, field := range tool.InputFields {
			fields = append(fields, fmt.Sprintf("%s: %s.%s", tsPropertyName(field.Name), params, field.Key))
		}
		args = append(args, "{ "+strings.Join(fields, ", ")+" }")
		if query != "" {
			args = append(args, query)
		}
	case len(tool.ScalarArgs) > 0:
		fields := make([]string, 0, len(tool.ScalarArgs))
		required := 0
		for i, arg := range tool.ScalarArgs {
			fields = append(fields, fmt.Sprintf("%s: %s.%s", arg.TSName, params, arg.TSName))
			if arg.Required {
				required = i + 1
			}
		}
		args = append(args, "{ "+strings.Join(fields, ", ")+" }")
		if query != "" {
			args = append(args, query)
		}
		// The parameters up to the options: every body argument, then
		// the query object.
		declared := required
		if tool.Encrypted || tool.IdempotencyKeyOption {
			declared = len(tool.ScalarArgs)
			if query != "" {
				declared++
			}
		}
		for len(args)-bodyStart < declared {
			args = append(args, "undefined")
		}
	case query != "":
		args = append(args, query)
	}

	switch {
	case tool.Encrypted && tool.IdempotencyKeyOption:
		args = append(args, fmt.Sprintf(
			"(%s.publicEncryptionKey || %s.idempotencyKey !== undefined) ? { ...(%s.publicEncryptionKey ? { publicEncryptionKey: %s.publicEncryptionKey as { publicKey: string; algorithm: string; keyId: string } } : {}), ...(%s.idempotencyKey !== undefined ? { idempotencyKey: %s.idempotencyKey } : {}) } : undefined",
			params, params, params, params, params, params,
		))
	case tool.Encrypted:
		args = append(args, fmt.Sprintf(
			"%s.publicEncryptionKey ? { publicEncryptionKey: %s.publicEncryptionKey as { publicKey: string; algorithm: string; keyId: string } } : undefined",
			params, params,
		))
	case tool.IdempotencyKeyOption:
		args = append(args, fmt.Sprintf(
			"%s.idempotencyKey !== undefined ? { idempotencyKey: %s.idempotencyKey } : undefined",
			params, params,
		))
	}
	return strings.Join(args, ", ")
}

// tsPropertyName is name as a TypeScript object literal key: bare when it
// is an identifier, else quoted.
func tsPropertyName(name string) string {
	for i, r := range name {
		if r == '_' || r == '$' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		quoted, _ := json.Marshal(name)
		return string(quoted)
	}
	if name == "" {
		return `""`
	}
	return name
}

// jsonSchemaToTSType is the TypeScript type of a tool parameter read from
// its JSON Schema, for a parameter that names no types-package type
// (toolParamTSTypes): a primitive or a scalar, a list or map of them, or the
// encryption key.
func jsonSchemaToTSType(prop JSONSchemaProperty) string {
	// Handle enum types - generate a union of string literals
	if len(prop.Enum) > 0 {
		var enumValues []string
		for _, v := range prop.Enum {
			enumValues = append(enumValues, tsutil.Quote(v))
		}
		return strings.Join(enumValues, " | ")
	}

	switch prop.Type {
	case "string":
		return "string"
	case "integer", "number":
		return "number"
	case "boolean":
		return "boolean"
	case "array":
		if prop.Items != nil && prop.Items.Type == "array" && prop.Items.Items != nil {
			// An array of arrays (T[][]).
			return jsonSchemaTypeToTS(prop.Items.Items.Type) + "[][]"
		}
		if prop.Items != nil {
			itemType := jsonSchemaTypeToTS(prop.Items.Type)
			return itemType + "[]"
		}
		return "unknown[]"
	case "object":
		if prop.AdditionalProperties != nil && prop.AdditionalProperties.Schema != nil {
			return "Record<string, " + mapValueTSType(*prop.AdditionalProperties.Schema) + ">"
		}
		if len(prop.Properties) > 0 {
			fields := make([]string, 0, len(prop.Properties))
			for name, nested := range prop.Properties {
				nestedType := jsonSchemaTypeToTS(nested.Type)
				if len(nested.Enum) > 0 {
					enumValues := make([]string, 0, len(nested.Enum))
					for _, v := range nested.Enum {
						enumValues = append(enumValues, tsutil.Quote(v))
					}
					nestedType = strings.Join(enumValues, " | ")
				}

				optional := "?"
				for _, requiredField := range prop.Required {
					if requiredField == name {
						optional = ""
						break
					}
				}
				fields = append(fields, fmt.Sprintf("%s%s: %s", name, optional, nestedType))
			}
			sort.Strings(fields)
			return "{ " + strings.Join(fields, "; ") + " }"
		}
		return "Record<string, unknown>"
	default:
		return "unknown"
	}
}

// mapValueTSType is the TypeScript type of a typed map's values: an enum
// union, an array of a primitive, or the primitive.
func mapValueTSType(value JSONSchemaProperty) string {
	if len(value.Enum) > 0 {
		members := make([]string, len(value.Enum))
		for i, member := range value.Enum {
			members[i] = tsutil.Quote(member)
		}
		return strings.Join(members, " | ")
	}
	if value.Type == "array" && value.Items != nil {
		return jsonSchemaTypeToTS(value.Items.Type) + "[]"
	}
	return jsonSchemaTypeToTS(value.Type)
}

// jsonSchemaTypeToTS converts JSON Schema type to TypeScript type
func jsonSchemaTypeToTS(schemaType string) string {
	switch schemaType {
	case "string":
		return "string"
	case "integer", "number":
		return "number"
	case "boolean":
		return "boolean"
	case "object":
		return "Record<string, unknown>"
	case "array":
		return "unknown[]"
	default:
		return "unknown"
	}
}

// toPascalCaseToolName converts namespaced tool name to PascalCase.
// Splits on "." (namespace separator), "-", and "_" so that names like
// "connector-requests.completeConnectorResearch" become
// "ConnectorRequestsCompleteConnectorResearch".
func toPascalCaseToolName(name string) string {
	parts := strings.Split(name, ".")
	var result strings.Builder
	for _, part := range parts {
		segments := strings.FieldsFunc(part, func(r rune) bool {
			return r == '-' || r == '_'
		})
		for _, seg := range segments {
			if len(seg) > 0 {
				result.WriteString(strings.ToUpper(seg[:1]))
				result.WriteString(seg[1:])
			}
		}
	}
	return result.String()
}

// sendsText reports whether a parameter's value is text on the wire: not a
// number or a boolean, whose text never is empty or holds a comma or
// surrounding space.
func sendsText(param apigen.Param) bool {
	return !param.IsInt && !param.IsFloat && !param.IsBool &&
		param.Type != codegen.PrimitiveNumber && param.Type != codegen.PrimitiveBoolean
}

func normalizeTSTypeIdentifier(typeName string) string {
	trimmed := strings.TrimSpace(typeName)
	if trimmed == "" || !strings.Contains(trimmed, ".") {
		return trimmed
	}

	tokens := codegen.BuildScalarTokens(trimmed)
	if symbol := strings.TrimSpace(tokens.Symbol); symbol != "" {
		return symbol
	}

	return strings.ReplaceAll(trimmed, ".", "")
}

func generateFile(generator *codegen.FileGenerator, templateName, outputPath string, data interface{}, customFuncs template.FuncMap) (err error) {
	return generator.GenerateFile(
		codegen.NewFileConfig(
			templatesFS,
			templateName,
			outputPath,
			data,
			codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), customFuncs),
		),
	)
}

// FormatSDK runs prettier on the generated TypeScript files
func FormatSDK(outputDir string) error {
	return tsutil.FormatTypeScript(outputDir)
}

// CompileSDK runs tsc to compile the generated TypeScript SDK.
// typesDir is the filesystem path to the generated TypeScript types package; if non-empty the
// types package is symlinked into node_modules AFTER bun install (before tsc) so that the
// peerDependency is resolvable even in Docker where node_modules is excluded from the build context.
func CompileSDK(outputDir, typesDir string) error {
	if _, err := exec.LookPath("bun"); err != nil {
		return fmt.Errorf("bun not found: %w", err)
	}

	// Install dependencies first. This creates/refreshes node_modules and would remove any
	// pre-existing symlinks, so the types link must be created afterwards.
	installCmd := exec.Command("bun", "install")
	installCmd.Dir = outputDir
	if installOut, err := installCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("bun install failed: %w\nOutput: %s", err, string(installOut))
	}

	// Link the types package AFTER bun install so tsc can resolve the peerDependency.
	if typesDir != "" {
		if err := linkTypesPackage(typesDir, outputDir); err != nil {
			// Non-fatal: compilation will likely fail but we surface the real tsc error.
			fmt.Printf("  Warning: failed to link types package: %v\n", err)
		}
	}

	buildCmd := exec.Command("bun", "run", "build")
	buildCmd.Dir = outputDir
	if buildOut, err := buildCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("TypeScript compilation failed: %w\nOutput: %s", err, string(buildOut))
	}

	return nil
}

func linkTypesPackage(typesDir, sdkOutputDir string) error {
	packageJSONPath := filepath.Join(typesDir, "package.json")
	packageJSON, err := os.ReadFile(packageJSONPath)
	if err != nil {
		return fmt.Errorf("read types package manifest %q: %w", packageJSONPath, err)
	}

	var manifest struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(packageJSON, &manifest); err != nil {
		return fmt.Errorf("parse types package manifest %q: %w", packageJSONPath, err)
	}

	packageName := strings.TrimSpace(manifest.Name)
	if packageName == "" {
		return fmt.Errorf("types package manifest %q is missing name", packageJSONPath)
	}

	packagePathParts := strings.Split(packageName, "/")
	linkPath := filepath.Join(append([]string{sdkOutputDir, "node_modules"}, packagePathParts...)...)
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return fmt.Errorf("create package scope directory %q: %w", filepath.Dir(linkPath), err)
	}

	if _, err := os.Lstat(linkPath); err == nil {
		if err := os.RemoveAll(linkPath); err != nil {
			return fmt.Errorf("remove existing package path %q: %w", linkPath, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect existing package path %q: %w", linkPath, err)
	}

	if err := os.Symlink(typesDir, linkPath); err != nil {
		return fmt.Errorf("symlink %q -> %q: %w", linkPath, typesDir, err)
	}

	return nil
}
